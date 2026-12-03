"""Run τ-Rec against CineMatch's model loops with local Ollama models.

    .venv/bin/python run_cinematch.py --arm go --tasks 3 --trials 1

README.md, "Running", covers setup and the two Ollama servers.
"""

from __future__ import annotations

import offline_env  # must scrub credentials before litellm or tau_rec load

import argparse
import asyncio
import hashlib
import ipaddress
import json
import logging
import math
import os
import shlex
import subprocess
import sys
import time
import urllib.request
from collections import Counter
from collections.abc import Callable
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path
from typing import Any
from urllib.parse import urlsplit

import litellm
from tau_rec import cost as costlib
from tau_rec.agents.base import BaseAgent
from tau_rec.agents.litellm_agent import AGENT_SYSTEM_PROMPT_TEMPLATE, LiteLLMAgent
from tau_rec.catalog.search import CatalogSearch
from tau_rec.data_model.catalog import Catalog
from tau_rec.data_model.conversation import ConversationTrace, Message, Role
from tau_rec.data_model.task import Task
from tau_rec.environment.tools import ToolKit
from tau_rec.evaluator.evaluator import CombinedEvaluator, TrialResult
from tau_rec.leaderboard.hashing import hash_file, hash_task_dir
from tau_rec.metrics.bootstrap import bootstrap_ci
from tau_rec.metrics.pass_k import aggregate_pass_k, pass_at_k
from tau_rec.orchestrator.orchestrator import Orchestrator
from tau_rec.simulator.user_simulator import MAX_RETRIES, RETRY_DELAY, UserSimulator

from bridge_agent import BridgeAgent, BridgeProcess, BridgeStartError

TAUREC_DIR = Path(__file__).resolve().parent
REPO_ROOT = TAUREC_DIR.parents[1]
DATA_DIR = TAUREC_DIR / "vendor" / "tau-rec" / "data"
TAUREC_COMMIT = "d3344e6270c6a6ec9ca7dd67c817adaea36f51f0"
ASK_POLICY = TAUREC_DIR / "policies" / "ask-when-eligible.json"

AGENT_MODEL = "ollama_chat/qwen3:8b"
SIMULATOR_MODEL = "ollama_chat/gemma3:12b"
# litellm maps any reasoning_effort outside low, medium and high to
# `think: false` for ollama_chat (OllamaChatConfig.map_openai_params).
AGENT_REASONING_EFFORT = "none"
# UserSimulator.respond's own value.
SIMULATOR_TEMPERATURE = 1.0
MAX_TURNS = 20
PASS_KS = (1, 2, 4)
ARMS = ("stock", "go", "go-prod", "go-policy", "go-ask", "langgraph")
# Caps for one bridge turn on every bridge arm but go-prod. CineMatch's own
# (5 model calls, 8 tool calls, 24,000 tokens) fit its catalog tools, but
# τ-Rec checks availability one title per call, and its stock agent has no
# cap. go-prod sends none, so the bridge keeps the production caps.
BRIDGE_LIMITS = {"model_calls": 12, "tool_calls": 24, "tokens": 96000}
DEFAULT_AGENT_BASE_URL = "http://127.0.0.1:11434"
DEFAULT_SIMULATOR_BASE_URL = "http://127.0.0.1:11435"


@dataclass(frozen=True)
class BridgeSpec:
    """How to start an arm's bridge."""

    command: list[str]
    cwd: Path


def require_loopback(url: str, flag: str) -> str:
    """Return url without a trailing slash, or raise ValueError unless it is
    an http URL on loopback with an explicit port and no path."""
    parts = urlsplit(url)
    host = parts.hostname or ""
    try:
        ip = ipaddress.ip_address(host)
    except ValueError:
        ip = None
    if isinstance(ip, ipaddress.IPv6Address) and ip.ipv4_mapped is not None:
        ip = ip.ipv4_mapped
    on_loopback = host == "localhost" or (ip is not None and ip.is_loopback)
    try:
        port = parts.port
    except ValueError:
        port = None
    if (
        parts.scheme not in ("http", "https")
        or not on_loopback
        or port is None
        or parts.path not in ("", "/")
    ):
        raise ValueError(
            f"{flag} must be an http URL on loopback with a port, got {url!r}"
        )
    return url.rstrip("/")


def bridge_spec(
    arm: str,
    *,
    agent_base_url: str,
    policy: Path | None = None,
    command: str | None = None,
    cwd: Path | None = None,
) -> BridgeSpec | None:
    """The bridge for an arm, or None for the stock arm. command replaces the
    default command line; policy passes a clarify weights file to the go
    arms that ask."""
    if arm == "stock":
        if command or policy:
            raise ValueError("the stock arm runs no bridge")
        return None
    if policy is not None and arm not in ("go-policy", "go-ask"):
        raise ValueError("--policy needs a go arm with the clarify policy on")
    default_cwd = REPO_ROOT / ("langgraph-engine" if arm == "langgraph" else "backend")
    if command:
        if policy is not None:
            raise ValueError("put --policy in --bridge-command when replacing it")
        return BridgeSpec(shlex.split(command), cwd or default_cwd)
    base_url = ["--base-url", f"{agent_base_url}/v1"]
    go = ["go", "run", "./cmd/taurec-bridge"]
    match arm:
        case "go" | "go-prod":
            argv = go + ["--clarify", "off"]
        case "go-policy":
            argv = go + ["--clarify", "on"]
            if policy is not None:
                argv += ["--policy", str(policy)]
        case "go-ask":
            argv = go + ["--clarify", "on", "--policy", str(policy or ASK_POLICY)]
        case "langgraph":
            python = REPO_ROOT / "langgraph-engine" / ".venv" / "bin" / "python"
            argv = [str(python), "-m", "cinematch_engine.harness"]
        case _:
            raise ValueError(f"unknown arm {arm!r}")
    return BridgeSpec(argv + base_url, cwd or default_cwd)


def limits_for(arm: str) -> dict[str, int] | None:
    """The limits an arm's run messages carry. None leaves the field out:
    go-prod keeps CineMatch's production caps, and stock runs no bridge."""
    if arm in ("stock", "go-prod"):
        return None
    return dict(BRIDGE_LIMITS)


def load_tasks(tasks_dir: Path) -> list[Task]:
    """Every task, in file order as τ-Rec's CLI loads them."""
    return [Task.from_json(str(path)) for path in sorted(tasks_dir.glob("*.json"))]


def select_tasks(all_tasks: list[Task], spec: str) -> list[Task]:
    """Pick tasks by `all`, a count from the start, or comma-separated ids."""
    if spec == "all":
        return all_tasks
    if spec.isdigit():
        count = int(spec)
        if not 1 <= count <= len(all_tasks):
            raise ValueError(f"--tasks count must be 1 to {len(all_tasks)}")
        return all_tasks[:count]
    by_id = {task.id: task for task in all_tasks}
    wanted = list(
        dict.fromkeys(part.strip() for part in spec.split(",") if part.strip())
    )
    unknown = [task_id for task_id in wanted if task_id not in by_id]
    if unknown or not wanted:
        raise ValueError(f"unknown task ids: {', '.join(unknown) or spec!r}")
    return [by_id[task_id] for task_id in wanted]


def system_prompt_for(task: Task, policy_text: str) -> str:
    """τ-Rec's agent system prompt for a task, filled as its CLI fills it."""
    user_id_instruction = ""
    if task.user_id:
        user_id_instruction = (
            f"The current user's ID is {task.user_id}. "
            "Use this when checking their watch history."
        )
    return AGENT_SYSTEM_PROMPT_TEMPLATE.format(
        policy=policy_text, user_id_instruction=user_id_instruction
    )


def simulator_seed(task_id: str, trial: int) -> int:
    """The simulator's sampling seed for one trial. Each trial of a task gets
    its own seed, so trials still differ, and every arm gets the same seed for
    the same task and trial, so a rerun repeats the simulator's draws."""
    digest = hashlib.sha256(f"{task_id}/{trial}".encode()).digest()
    return int.from_bytes(digest[:4], "big") & 0x7FFFFFFF


class LocalUserSimulator(UserSimulator):
    """τ-Rec's simulator on its own Ollama server, with a seed per trial.

    UserSimulator.respond takes no api_base or seed, so this is its body with
    those two added. It keeps upstream's temperature 1.0, which is where the
    variance between trials comes from; at 0 the trials of a task would repeat
    each other and pass^k would measure nothing. The api_base passed here takes
    precedence over OLLAMA_API_BASE, which points at the agent's server.
    """

    def __init__(self, model: str, task: Task, api_base: str, seed: int) -> None:
        super().__init__(model=model, task=task)
        self.api_base = api_base
        self.seed = seed

    async def respond(self, conversation: list[Message]) -> Message:
        """The simulated user's next message."""
        messages = [{"role": "system", "content": self.system_prompt}]
        for msg in conversation:
            role = "assistant" if msg.role == Role.USER else "user"
            messages.append({"role": role, "content": msg.content})
        kwargs = {
            "model": self.model,
            "messages": messages,
            "temperature": SIMULATOR_TEMPERATURE,
            "seed": self.seed,
            "api_base": self.api_base,
        }
        for attempt in range(MAX_RETRIES):
            try:
                response = await litellm.acompletion(**kwargs)
                costlib.record_usage("sim", response)
                break
            except Exception as exc:
                text = str(exc).lower()
                transient = any(
                    marker in text
                    for marker in (
                        "503",
                        "429",
                        "rate_limit",
                        "overloaded",
                        "unavailable",
                        "connection",
                    )
                )
                if attempt < MAX_RETRIES - 1 and transient:
                    await asyncio.sleep(RETRY_DELAY * (attempt + 1))
                else:
                    raise
        return Message(role=Role.USER, content=response.choices[0].message.content)


class CountingLiteLLMAgent(LiteLLMAgent):
    """τ-Rec's LiteLLMAgent, counting its model calls so the stock arm
    reports model_calls as the bridges do."""

    model_calls = 0

    async def respond(self, tool_results: list[dict] | None = None):
        self.model_calls += 1
        return await super().respond(tool_results)


@dataclass
class RunConfig:
    """One arm's run."""

    arm: str
    tasks: list[Task]
    trials: int
    out_dir: Path
    bridge: BridgeSpec | None
    limits: dict[str, int] | None = None
    agent_base_url: str = DEFAULT_AGENT_BASE_URL
    simulator_base_url: str = DEFAULT_SIMULATOR_BASE_URL
    read_timeout_s: float = 600.0


SimulatorFactory = Callable[[Task, int], Any]
ToolKitFactory = Callable[[Task], Any]


class Runner:
    """Runs every trial of one arm in sequence and writes the results.

    Trials run trial-major, every task's trial 0 before any trial 1, so a
    run cut short still covers all tasks for pass^1.
    """

    def __init__(
        self,
        config: RunConfig,
        catalog: Catalog,
        policy_text: str,
        *,
        simulator_factory: SimulatorFactory | None = None,
        toolkit_factory: ToolKitFactory | None = None,
    ) -> None:
        self.config = config
        self.catalog = catalog
        self.policy_text = policy_text
        self.evaluator = CombinedEvaluator(catalog)
        search = CatalogSearch(catalog)
        self._simulator_factory = simulator_factory or (
            lambda task, trial: LocalUserSimulator(
                SIMULATOR_MODEL,
                task,
                config.simulator_base_url,
                simulator_seed(task.id, trial),
            )
        )
        self._toolkit_factory = toolkit_factory or (
            lambda task: ToolKit(
                catalog=catalog, search=search, user_histories=task.user_history or {}
            )
        )
        self.bridge = (
            BridgeProcess(
                config.bridge.command,
                config.bridge.cwd,
                read_timeout_s=config.read_timeout_s,
                log_path=config.out_dir / "bridge.log",
            )
            if config.bridge
            else None
        )
        self.trials_path = config.out_dir / "trials.jsonl"
        self.traces_dir = config.out_dir / "traces"

    async def run(self) -> dict[str, Any]:
        """Run all trials, then write and return the summary."""
        # The stock agent's LiteLLMAgent takes no api_base, and litellm reads
        # this for ollama_chat calls that pass none.
        os.environ["OLLAMA_API_BASE"] = self.config.agent_base_url
        self.traces_dir.mkdir(parents=True, exist_ok=True)
        records = []
        total = len(self.config.tasks) * self.config.trials
        try:
            for trial in range(self.config.trials):
                for task in self.config.tasks:
                    record = await self.run_trial(task, trial)
                    records.append(record)
                    with self.trials_path.open("a") as out:
                        out.write(json.dumps(record) + "\n")
                    print(progress_line(len(records), total, record), flush=True)
        finally:
            if self.bridge is not None:
                await self.bridge.stop()
        summary = summarize(
            records, [task.id for task in self.config.tasks], self.config.trials
        )
        summary["arm"] = self.config.arm
        summary["finished_at"] = datetime.now(timezone.utc).isoformat(
            timespec="seconds"
        )
        (self.config.out_dir / "summary.json").write_text(
            json.dumps(summary, indent=2) + "\n"
        )
        return summary

    def _agent_for(self, task: Task, trial: int, toolkit: Any) -> BaseAgent:
        system_prompt = system_prompt_for(task, self.policy_text)
        tools = toolkit.tool_definitions()
        if self.bridge is None:
            return CountingLiteLLMAgent(
                model=AGENT_MODEL,
                system_prompt=system_prompt,
                tool_definitions=tools,
                reasoning_effort=AGENT_REASONING_EFFORT,
            )
        return BridgeAgent(
            self.bridge,
            self.catalog,
            task_id=task.id,
            trial=trial,
            system_prompt=system_prompt,
            tools=tools,
            limits=self.config.limits,
        )

    async def run_trial(self, task: Task, trial: int) -> dict[str, Any]:
        """Run one trial and return its record. Any failure scores it 0."""
        toolkit = self._toolkit_factory(task)
        agent = self._agent_for(task, trial, toolkit)
        orchestrator = Orchestrator(
            agent, self._simulator_factory(task, trial), toolkit, max_turns=MAX_TURNS
        )
        tokens_before = costlib.snapshot()
        started = time.perf_counter()
        trace: ConversationTrace | None = None
        error: str | None = None
        try:
            trace = await orchestrator.run(
                task_id=task.id, model=AGENT_MODEL, trial=trial
            )
            if isinstance(agent, BridgeAgent):
                await agent.finish(trace)
        except BridgeStartError:
            raise
        except Exception as exc:
            error = f"{type(exc).__name__}: {exc}"
        if isinstance(agent, BridgeAgent):
            # The Orchestrator turns an exception that mentions context length
            # into a timeout, so a bridge failure is read from the agent.
            if agent.failure is not None:
                error = f"bridge: {agent.failure}"
            if error is not None or not agent.clean:
                assert self.bridge is not None
                await self.bridge.stop()
        wall_s = time.perf_counter() - started
        result = (
            self.evaluator.evaluate(task, trace) if error is None and trace else None
        )
        tokens = {
            key: value - tokens_before.get(key, 0)
            for key, value in costlib.snapshot().items()
        }
        if trace is not None:
            self._write_trace(trace, result, error)
        return trial_record(
            arm=self.config.arm,
            task=task,
            trial=trial,
            trace=trace,
            result=result,
            error=error,
            agent=agent,
            tokens=tokens,
            wall_s=wall_s,
        )

    def _write_trace(
        self, trace: ConversationTrace, result: TrialResult | None, error: str | None
    ) -> None:
        doc = trace.model_dump(mode="json")
        doc["evaluation"] = result.model_dump(mode="json") if result else None
        doc["error"] = error
        path = self.traces_dir / f"{trace.task_id}_trial{trace.trial}.json"
        path.write_text(json.dumps(doc, indent=2, default=str))


def trial_record(
    *,
    arm: str,
    task: Task,
    trial: int,
    trace: ConversationTrace | None,
    result: TrialResult | None,
    error: str | None,
    agent: BaseAgent,
    tokens: dict[str, int],
    wall_s: float,
) -> dict[str, Any]:
    """The JSON line for one trial. A failed trial has reward 0 and no
    constraint or policy result."""
    reward = result.primary_reward if result else 0.0
    if isinstance(agent, BridgeAgent):
        agent_usage = agent.usage()
        bridge_turns = agent.turns
        policy_decisions = agent.policy_decisions()
    else:
        agent_usage = {
            "input_tokens": tokens.get("agent_input", 0),
            "output_tokens": tokens.get("agent_output", 0),
            "model_calls": getattr(agent, "model_calls", 0),
        }
        bridge_turns = []
        policy_decisions = []
    return {
        "task": task.id,
        "trial": trial,
        "arm": arm,
        "reward": reward,
        "passed": reward >= 1.0 - 1e-6,
        "failed": error is not None,
        "error": error,
        "constraint": (
            result.constraint_detail.model_dump(mode="json") if result else None
        ),
        "policy": result.policy_detail.model_dump(mode="json") if result else None,
        "stop_reason": trace.stop_reason.value if trace and trace.stop_reason else None,
        "tool_calls": (
            [{"name": c.name, "arguments": c.arguments} for c in trace.tool_calls]
            if trace
            else []
        ),
        "recommendation": trace.final_recommendation if trace else None,
        "recommendations": list(trace.recommendations) if trace else [],
        "rejections": result.efficiency.rejection_count if result else None,
        "usage": {
            "agent": agent_usage,
            "simulator": {
                "input_tokens": tokens.get("sim_input", 0),
                "output_tokens": tokens.get("sim_output", 0),
            },
        },
        "policy_decisions": policy_decisions,
        "bridge_turns": bridge_turns,
        "latency": {
            "trial_s": round(wall_s, 3),
            "agent_steps_s": (
                [round(s, 3) for s in trace.agent_step_latencies_s] if trace else []
            ),
        },
    }


def _finite(value: float) -> float | None:
    return value if math.isfinite(value) else None


def summarize(
    records: list[dict[str, Any]], task_ids: list[str], trials: int
) -> dict[str, Any]:
    """pass^k with BCa bootstrap CIs over tasks, from τ-Rec's own metrics.
    Failed trials count as trials that did not pass. pass^k is None when
    fewer than k trials ran per task."""
    task_results = {task_id: {"n": 0, "c": 0} for task_id in task_ids}
    for record in records:
        counts = task_results[record["task"]]
        counts["n"] += 1
        counts["c"] += int(record["passed"])
    pass_k: dict[str, Any] = {}
    for k in PASS_KS:
        if k > trials or not task_results:
            pass_k[f"pass^{k}"] = None
            continue
        per_task = [pass_at_k(r["n"], r["c"], k) for r in task_results.values()]
        low, high = bootstrap_ci(per_task)
        pass_k[f"pass^{k}"] = {
            "score": aggregate_pass_k(task_results, k),
            "ci95": [_finite(low), _finite(high)],
        }
    failed = [r for r in records if r["failed"]]
    agent_usage = [r["usage"]["agent"] for r in records]
    sim_usage = [r["usage"]["simulator"] for r in records]
    return {
        "tasks": len(task_ids),
        "trials_per_task": trials,
        "trials_run": len(records),
        "pass_k": pass_k,
        "mean_reward": (
            sum(r["reward"] for r in records) / len(records) if records else None
        ),
        "failed_count": len(failed),
        "failed_trials": [
            {"task": r["task"], "trial": r["trial"], "error": r["error"]}
            for r in failed
        ],
        "stop_reasons": dict(Counter(str(r["stop_reason"]) for r in records)),
        "usage": {
            "agent_input_tokens": sum(u["input_tokens"] for u in agent_usage),
            "agent_output_tokens": sum(u["output_tokens"] for u in agent_usage),
            "agent_model_calls": sum(u["model_calls"] for u in agent_usage),
            "simulator_input_tokens": sum(u["input_tokens"] for u in sim_usage),
            "simulator_output_tokens": sum(u["output_tokens"] for u in sim_usage),
        },
        "mean_trial_s": (
            sum(r["latency"]["trial_s"] for r in records) / len(records)
            if records
            else None
        ),
        "task_results": task_results,
    }


def progress_line(done: int, total: int, record: dict[str, Any]) -> str:
    """One console line per finished trial."""
    head = f"[{done:>3}/{total}] {record['task']} trial {record['trial']}"
    if record["failed"]:
        return f"{head}: FAIL {record['error']}"[:300]
    return (
        f"{head}: reward={record['reward']:g} stop={record['stop_reason']} "
        f"{record['latency']['trial_s']:.1f}s"
    )


def format_summary(summary: dict[str, Any]) -> str:
    """The summary as console lines."""
    lines = []
    for name, value in summary["pass_k"].items():
        if value is None:
            lines.append(f"{name} = n/a (needs {name.split('^')[1]} trials per task)")
            continue
        low, high = value["ci95"]
        ci = "n/a" if low is None else f"[{low:.3f}, {high:.3f}]"
        lines.append(f"{name} = {value['score']:.3f}  95% CI {ci}")
    lines.append(
        f"failed trials: {summary['failed_count']} of {summary['trials_run']}, "
        "scored 0"
    )
    for failure in summary["failed_trials"]:
        lines.append(
            f"  {failure['task']} trial {failure['trial']}: {failure['error']}"
        )
    return "\n".join(lines)


def check_ollama(base_url: str, model: str) -> None:
    """Raise RuntimeError unless the Ollama server at base_url has model."""
    name = model.split("/", 1)[1]
    try:
        with urllib.request.urlopen(f"{base_url}/api/tags", timeout=5) as response:
            tags = json.load(response)
    except OSError as exc:
        raise RuntimeError(f"no Ollama server at {base_url}: {exc}") from exc
    names = {entry.get("name") for entry in tags.get("models", [])}
    if name not in names:
        raise RuntimeError(
            f"{base_url} does not serve {name}; run `ollama pull {name}`"
        )


def clarify_weights_sha256(spec: BridgeSpec | None) -> str | None:
    """sha256 of the weights file a bridge command loads with --policy."""
    if spec is None or "--policy" not in spec.command[:-1]:
        return None
    path = Path(spec.command[spec.command.index("--policy") + 1])
    path = path if path.is_absolute() else spec.cwd / path
    return hash_file(path) if path.is_file() else None


def git_head() -> str | None:
    """The CineMatch commit the run was made from."""
    try:
        out = subprocess.run(
            ["git", "-C", str(REPO_ROOT), "rev-parse", "HEAD"],
            capture_output=True,
            text=True,
            check=True,
        )
    except (OSError, subprocess.CalledProcessError):
        return None
    return out.stdout.strip()


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--arm", required=True, choices=ARMS)
    parser.add_argument(
        "--tasks",
        default="all",
        help="all, a count from the start, or ids such as task_001,task_007",
    )
    parser.add_argument("--trials", type=int, default=4)
    parser.add_argument(
        "--out", type=Path, help="results directory; default results/<arm>-<time>"
    )
    parser.add_argument("--agent-base-url", default=DEFAULT_AGENT_BASE_URL)
    parser.add_argument("--simulator-base-url", default=DEFAULT_SIMULATOR_BASE_URL)
    parser.add_argument(
        "--policy", type=Path, help="clarify weights file for go-policy or go-ask"
    )
    parser.add_argument(
        "--bridge-command", help="replace the arm's bridge command line"
    )
    parser.add_argument(
        "--bridge-cwd", type=Path, help="working directory for --bridge-command"
    )
    parser.add_argument(
        "--read-timeout",
        type=float,
        default=600.0,
        help="seconds to wait for each bridge message",
    )
    parser.add_argument(
        "--no-preflight",
        action="store_true",
        help="skip checking that both Ollama servers serve their models",
    )
    args = parser.parse_args(argv)
    if args.trials < 1:
        parser.error("--trials must be at least 1")
    try:
        args.agent_base_url = require_loopback(args.agent_base_url, "--agent-base-url")
        args.simulator_base_url = require_loopback(
            args.simulator_base_url, "--simulator-base-url"
        )
        args.task_list = select_tasks(load_tasks(DATA_DIR / "tasks"), args.tasks)
        args.bridge = bridge_spec(
            args.arm,
            agent_base_url=args.agent_base_url,
            policy=args.policy.resolve() if args.policy else None,
            command=args.bridge_command,
            cwd=args.bridge_cwd.resolve() if args.bridge_cwd else None,
        )
    except ValueError as exc:
        parser.error(str(exc))
    return args


def main(argv: list[str] | None = None) -> None:
    """Parse the command line, run one arm, and print its summary."""
    litellm.suppress_debug_info = True
    logging.getLogger("LiteLLM").setLevel(logging.ERROR)
    if not DATA_DIR.is_dir():
        sys.exit(f"{DATA_DIR} is missing; run setup.sh first")
    args = parse_args(argv)
    if not args.no_preflight:
        try:
            check_ollama(args.agent_base_url, AGENT_MODEL)
            check_ollama(args.simulator_base_url, SIMULATOR_MODEL)
        except RuntimeError as exc:
            sys.exit(str(exc))
    stamp = datetime.now().strftime("%Y%m%d-%H%M%S")
    out_dir = (args.out or TAUREC_DIR / "results" / f"{args.arm}-{stamp}").resolve()
    if (out_dir / "trials.jsonl").exists():
        sys.exit(f"{out_dir} already holds a run; pass a new --out")
    out_dir.mkdir(parents=True, exist_ok=True)
    (out_dir / "manifest.json").write_text(
        json.dumps(run_manifest(args), indent=2) + "\n"
    )
    config = RunConfig(
        arm=args.arm,
        tasks=args.task_list,
        trials=args.trials,
        out_dir=out_dir,
        bridge=args.bridge,
        limits=limits_for(args.arm),
        agent_base_url=args.agent_base_url,
        simulator_base_url=args.simulator_base_url,
        read_timeout_s=args.read_timeout,
    )
    catalog = Catalog.from_json(str(DATA_DIR / "catalog.json"))
    policy_text = (DATA_DIR / "policy.md").read_text()
    try:
        summary = asyncio.run(Runner(config, catalog, policy_text).run())
    except BridgeStartError as exc:
        sys.exit(str(exc))
    print(format_summary(summary))
    print(f"results: {out_dir}")
    sys.stdout.flush()
    sys.stderr.flush()
    # As τ-Rec's own CLI does: litellm's httpx pools can keep the process
    # from exiting after the results are written.
    os._exit(0)


def run_manifest(args: argparse.Namespace) -> dict[str, Any]:
    """What a run was, written before its first trial."""
    return {
        "arm": args.arm,
        "agent_model": AGENT_MODEL,
        "agent_reasoning_effort": AGENT_REASONING_EFFORT,
        "simulator_model": SIMULATOR_MODEL,
        "simulator_temperature": SIMULATOR_TEMPERATURE,
        "simulator_seed": "sha256(<task>/<trial>)[:4] & 0x7fffffff",
        "agent_base_url": args.agent_base_url,
        "simulator_base_url": args.simulator_base_url,
        "bridge_command": args.bridge.command if args.bridge else None,
        "bridge_cwd": str(args.bridge.cwd) if args.bridge else None,
        "clarify_weights_sha256": clarify_weights_sha256(args.bridge),
        # null: the bridge keeps CineMatch's production caps.
        "bridge_limits": limits_for(args.arm),
        "max_turns": MAX_TURNS,
        "trials_per_task": args.trials,
        "tasks": [task.id for task in args.task_list],
        "tau_rec_commit": TAUREC_COMMIT,
        "cinematch_commit": git_head(),
        "policy_sha256": hash_file(str(DATA_DIR / "policy.md")),
        "tasks_sha256": hash_task_dir(str(DATA_DIR / "tasks")),
        "catalog_sha256": hash_file(str(DATA_DIR / "catalog.json")),
        "credential_variables_dropped": offline_env.DROPPED,
        "started_at": datetime.now(timezone.utc).isoformat(timespec="seconds"),
    }


if __name__ == "__main__":
    main()
