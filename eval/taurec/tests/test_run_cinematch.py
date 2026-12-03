from __future__ import annotations

import asyncio
import json
import subprocess
import sys
import threading
from collections.abc import Iterator
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

import pytest

import offline_env
import run_cinematch
import tau_rec.agents.litellm_agent
from fakes import FakeToolKit, ScriptedBridge, ScriptedUser, search_result
from run_cinematch import (
    ARMS,
    ASK_POLICY,
    BRIDGE_LIMITS,
    REPO_ROOT,
    TAUREC_DIR,
    BridgeSpec,
    RunConfig,
    Runner,
    bridge_spec,
    limits_for,
    parse_args,
    require_loopback,
    run_manifest,
    select_tasks,
    summarize,
)
from tau_rec.data_model.catalog import Catalog
from tau_rec.data_model.task import Constraint, Task, TaskConstraint

POLICY_TEXT = "Recommend one title."


def task(task_id: str, genre: str) -> Task:
    return Task(
        id=task_id,
        constraints=[
            TaskConstraint(
                constraint=Constraint(field="genres", op="contains", value=genre),
                reveal="volunteer",
            )
        ],
        persona="A person who likes films.",
        policy_flags=["recommend_tool"],
        complexity="simple",
        reveal_difficulty="volunteer",
    )


def recommended(item_id: str) -> str:
    return json.dumps({"status": "recommended", "id": item_id, "title": item_id})


def record(task_id: str, trial: int, passed: bool, failed: bool = False) -> dict:
    return {
        "task": task_id,
        "trial": trial,
        "reward": 1.0 if passed else 0.0,
        "passed": passed,
        "failed": failed,
        "error": "bridge: bridge exited with code 2" if failed else None,
        "stop_reason": None if failed else "recommended",
        "usage": {
            "agent": {"input_tokens": 10, "output_tokens": 1, "model_calls": 1},
            "simulator": {"input_tokens": 5, "output_tokens": 1},
        },
        "latency": {"trial_s": 2.0},
    }


def test_scrub_drops_credentials_and_keeps_the_rest() -> None:
    environ = {
        "OPENAI_API_KEY": "sk-test",
        "AWS_SECRET_ACCESS_KEY": "x",
        "AWS_ACCESS_KEY_ID": "x",
        "HF_TOKEN": "x",
        "GITHUB_TOKEN": "x",
        "SUPABASE_SECRET_KEY": "x",
        "TMDB_READ_ACCESS_TOKEN": "x",
        "OLLAMA_API_KEY": "x",
        "DB_PASSWORD": "x",
        "GOOGLE_APPLICATION_CREDENTIALS": "/creds.json",
        "PATH": "/usr/bin",
        "HOME": "/home/me",
        "OLLAMA_HOST": "127.0.0.1:11434",
    }
    dropped = offline_env.scrub_credentials(environ)
    assert len(dropped) == 10
    assert environ == {
        "PATH": "/usr/bin",
        "HOME": "/home/me",
        "OLLAMA_HOST": "127.0.0.1:11434",
        "LITELLM_LOCAL_MODEL_COST_MAP": "True",
        "LITELLM_MODE": "PRODUCTION",
    }


IMPORT_PROBE = """
import json, os, sys
sys.path.insert(0, {taurec_dir!r})
import dotenv, dotenv.main
calls = []
def record_load(*args, **kwargs):
    calls.append(1)
    return False
dotenv.load_dotenv = dotenv.main.load_dotenv = record_load
import {module}
print(json.dumps({{
    "left": sorted(k for k in os.environ if "KEY" in k or "TOKEN" in k),
    "cost_map": os.environ.get("LITELLM_LOCAL_MODEL_COST_MAP"),
    "dotenv_calls": len(calls),
    "cli_loaded": "tau_rec.cli" in sys.modules,
    "litellm_loaded": "litellm" in sys.modules,
}}))
"""


def import_probe(module: str, **extra_env: str) -> dict[str, Any]:
    env = {
        "PATH": "/usr/bin:/bin",
        "HOME": str(TAUREC_DIR),
        "OPENAI_API_KEY": "sk-test",
        "GEMINI_API_KEY": "test",
        "HF_TOKEN": "hf-test",
        "LLM_API_KEY": "test",
        **extra_env,
    }
    code = IMPORT_PROBE.format(taurec_dir=str(TAUREC_DIR), module=module)
    out = subprocess.run(
        [sys.executable, "-I", "-c", code],
        env=env,
        capture_output=True,
        text=True,
        timeout=120,
        check=True,
    )
    return json.loads(out.stdout.strip().splitlines()[-1])


def test_runner_import_drops_credentials_before_litellm_loads() -> None:
    probe = import_probe("run_cinematch")
    assert probe == {
        "left": [],
        "cost_map": "True",
        "dotenv_calls": 0,
        "cli_loaded": False,
        "litellm_loaded": True,
    }


def test_litellm_alone_would_load_dotenv_and_keep_keys() -> None:
    # The control for the test above: the probe does see litellm's call. The
    # local cost map keeps this import off the network.
    probe = import_probe("litellm", LITELLM_LOCAL_MODEL_COST_MAP="True")
    assert probe["dotenv_calls"] >= 1
    assert "OPENAI_API_KEY" in probe["left"]


@pytest.mark.parametrize(
    "url",
    ["http://127.0.0.1:11434", "http://localhost:11435/", "http://[::1]:11434"],
)
def test_loopback_urls_are_accepted(url: str) -> None:
    assert require_loopback(url, "--agent-base-url") == url.rstrip("/")


@pytest.mark.parametrize(
    "url",
    [
        "http://10.0.0.2:11434",
        "http://ollama.example.com:11434",
        "http://127.0.0.1",
        "http://127.0.0.1:11434/v1",
        "ftp://127.0.0.1:11434",
    ],
)
def test_other_urls_are_refused(url: str) -> None:
    with pytest.raises(ValueError, match="--simulator-base-url"):
        require_loopback(url, "--simulator-base-url")


def test_select_tasks_by_all_count_and_ids() -> None:
    tasks = [task(f"task_00{i}", "Comedy") for i in range(1, 6)]
    assert select_tasks(tasks, "all") == tasks
    assert [t.id for t in select_tasks(tasks, "3")] == [
        "task_001",
        "task_002",
        "task_003",
    ]
    assert [t.id for t in select_tasks(tasks, "task_004, task_002")] == [
        "task_004",
        "task_002",
    ]
    for bad in ("0", "9", "task_009", ","):
        with pytest.raises(ValueError):
            select_tasks(tasks, bad)


AGENT_URL = "http://127.0.0.1:11434"


def test_bridge_commands_per_arm() -> None:
    go = bridge_spec("go", agent_base_url=AGENT_URL)
    assert go == BridgeSpec(
        [
            "go",
            "run",
            "./cmd/taurec-bridge",
            "--clarify",
            "off",
            "--base-url",
            "http://127.0.0.1:11434/v1",
        ],
        REPO_ROOT / "backend",
    )
    assert bridge_spec("go-policy", agent_base_url=AGENT_URL).command[3:5] == [
        "--clarify",
        "on",
    ]
    ask = bridge_spec("go-ask", agent_base_url=AGENT_URL).command
    assert ask[3:7] == ["--clarify", "on", "--policy", str(ASK_POLICY)]
    assert ASK_POLICY.is_file()
    langgraph = bridge_spec("langgraph", agent_base_url=AGENT_URL)
    assert langgraph.command[:3] == [
        str(REPO_ROOT / "langgraph-engine" / ".venv" / "bin" / "python"),
        "-m",
        "cinematch_engine.harness",
    ]
    assert langgraph.cwd == REPO_ROOT / "langgraph-engine"
    # go-prod differs from go only in the limits its run messages leave out.
    assert bridge_spec("go-prod", agent_base_url=AGENT_URL) == go
    assert bridge_spec("stock", agent_base_url=AGENT_URL) is None


def test_limits_on_every_bridge_arm_but_go_prod() -> None:
    assert BRIDGE_LIMITS == {"model_calls": 12, "tool_calls": 24, "tokens": 96000}
    with_limits = [arm for arm in ARMS if limits_for(arm) is not None]
    assert with_limits == ["go", "go-policy", "go-ask", "langgraph"]
    assert all(limits_for(arm) == BRIDGE_LIMITS for arm in with_limits)
    assert limits_for("go-prod") is None and limits_for("stock") is None


@pytest.mark.parametrize("arm", ["go", "go-prod", "go-policy", "go-ask", "langgraph"])
def test_run_messages_carry_the_arm_limits(
    scripted_bridge: ScriptedBridge, catalog: Catalog, tmp_path: Path, arm: str
) -> None:
    script = {
        "default": [
            {"call": {"name": "recommend", "arguments": {"item_id": None}}},
            {"done": {"kind": "terminal"}},
        ]
    }
    config = RunConfig(
        arm=arm,
        tasks=[task("task_a", "Comedy")],
        trials=1,
        out_dir=tmp_path / "out",
        bridge=BridgeSpec(scripted_bridge.command(script), tmp_path),
        limits=limits_for(arm),
        read_timeout_s=10,
    )
    runner = Runner(
        config,
        catalog,
        POLICY_TEXT,
        simulator_factory=lambda t, n: ScriptedUser(["Something to watch"]),
        toolkit_factory=lambda t: FakeToolKit({"recommend": "{}"}),
    )
    asyncio.run(runner.run())
    [run] = [
        r["message"]
        for r in scripted_bridge.received()
        if r["message"]["type"] == "run"
    ]
    if arm == "go-prod":
        assert "limits" not in run
    else:
        assert run["limits"] == BRIDGE_LIMITS


@pytest.mark.parametrize(
    ("arm", "limits"),
    [
        ("go", BRIDGE_LIMITS),
        ("langgraph", BRIDGE_LIMITS),
        ("go-prod", None),
        ("stock", None),
    ],
)
def test_manifest_records_the_limits(arm: str, limits: dict | None) -> None:
    manifest = run_manifest(parse_args(["--arm", arm, "--tasks", "1", "--trials", "1"]))
    assert manifest["arm"] == arm
    assert manifest["bridge_limits"] == limits


def test_policy_and_command_overrides() -> None:
    weights = Path("/weights/try.json")
    policy = bridge_spec("go-policy", agent_base_url=AGENT_URL, policy=weights)
    assert policy.command[-4:-2] == ["--policy", str(weights)]
    ask = bridge_spec("go-ask", agent_base_url=AGENT_URL, policy=weights)
    assert ask.command.count("--policy") == 1 and str(weights) in ask.command
    custom = bridge_spec(
        "langgraph", agent_base_url=AGENT_URL, command="python3 -m harness --model x"
    )
    assert custom.command == ["python3", "-m", "harness", "--model", "x"]
    for arm, kwargs in [
        ("go", {"policy": weights}),
        ("go-prod", {"policy": weights}),
        ("stock", {"command": "true"}),
        ("go-ask", {"policy": weights, "command": "go run ."}),
    ]:
        with pytest.raises(ValueError):
            bridge_spec(arm, agent_base_url=AGENT_URL, **kwargs)


def test_pass_k_on_known_inputs_counts_failures_as_zero() -> None:
    records = (
        [record("task_a", t, passed=True) for t in range(4)]
        + [record("task_b", t, passed=True) for t in range(2)]
        + [record("task_b", t, passed=False, failed=True) for t in range(2, 4)]
        + [record("task_c", t, passed=False) for t in range(4)]
    )
    summary = summarize(records, ["task_a", "task_b", "task_c"], trials=4)
    scores = {k: v["score"] for k, v in summary["pass_k"].items()}
    # task_b passes 2 of 4: pass^1 = 1/2, pass^2 = C(2,2)/C(4,2) = 1/6.
    assert scores["pass^1"] == pytest.approx((1 + 0.5 + 0) / 3)
    assert scores["pass^2"] == pytest.approx((1 + 1 / 6 + 0) / 3)
    assert scores["pass^4"] == pytest.approx(1 / 3)
    for value in summary["pass_k"].values():
        low, high = value["ci95"]
        assert low <= value["score"] <= high
    assert summary["task_results"]["task_b"] == {"n": 4, "c": 2}
    assert summary["failed_count"] == 2
    assert summary["failed_trials"][0] == {
        "task": "task_b",
        "trial": 2,
        "error": "bridge: bridge exited with code 2",
    }


def test_pass_k_needs_k_trials() -> None:
    summary = summarize([record("task_a", 0, passed=True)], ["task_a"], trials=1)
    assert summary["pass_k"]["pass^1"] == {"score": 1.0, "ci95": [1.0, 1.0]}
    assert summary["pass_k"]["pass^2"] is None
    assert summary["pass_k"]["pass^4"] is None


def test_bridge_arm_restarts_after_a_crash_and_scores_it_zero(
    scripted_bridge: ScriptedBridge, catalog: Catalog, tmp_path: Path
) -> None:
    def recommend_flow(item_id: str) -> list[dict]:
        return [
            {"call": {"name": "search_catalog", "arguments": {"query": "film"}}},
            {"call": {"name": "recommend", "arguments": {"item_id": item_id}}},
            {
                "done": {
                    "kind": "terminal",
                    "usage": {"input_tokens": 50, "output_tokens": 7},
                }
            },
        ]

    script = {
        "task_a/0/0": recommend_flow("m1"),
        "task_b/0/0": [{"crash": 2}],
        "task_a/1/0": recommend_flow("m1"),
        "task_b/1/0": recommend_flow("m2"),
    }
    picks = {"task_a": "m1", "task_b": "m2"}
    config = RunConfig(
        arm="go",
        tasks=[task("task_a", "Comedy"), task("task_b", "Drama")],
        trials=2,
        out_dir=tmp_path / "out",
        bridge=BridgeSpec(scripted_bridge.command(script), tmp_path),
        read_timeout_s=10,
    )
    runner = Runner(
        config,
        catalog,
        POLICY_TEXT,
        simulator_factory=lambda t, n: ScriptedUser(["Something to watch tonight"]),
        toolkit_factory=lambda t: FakeToolKit(
            {
                "search_catalog": search_result("m1", "m2"),
                "recommend": recommended(picks[t.id]),
            }
        ),
    )
    summary = asyncio.run(runner.run())

    lines = (config.out_dir / "trials.jsonl").read_text().splitlines()
    records = [json.loads(line) for line in lines]
    assert [(r["task"], r["trial"]) for r in records] == [
        ("task_a", 0),
        ("task_b", 0),
        ("task_a", 1),
        ("task_b", 1),
    ]
    crashed = records[1]
    assert crashed["failed"] and crashed["reward"] == 0.0
    assert crashed["error"] == "bridge: bridge exited with code 2"
    assert crashed["constraint"] is None and crashed["policy"] is None
    assert runner.bridge is not None and runner.bridge.starts == 2

    good = records[3]
    assert good["reward"] == 1.0 and good["stop_reason"] == "recommended"
    assert good["recommendation"] == "m2"
    assert good["tool_calls"] == [
        {"name": "search_catalog", "arguments": {"query": "film"}},
        {"name": "recommend", "arguments": {"item_id": "m2"}},
    ]
    assert good["constraint"]["per_constraint"] == [
        {"field": "genres", "op": "contains", "satisfied": True}
    ]
    assert good["policy"] == {"score": 1.0, "violations": []}
    assert good["usage"]["agent"] == {
        "input_tokens": 50,
        "output_tokens": 7,
        "model_calls": 1,
    }
    assert [t["kind"] for t in good["bridge_turns"]] == ["terminal"]
    assert len(good["latency"]["agent_steps_s"]) == 1

    assert summary["task_results"] == {
        "task_a": {"n": 2, "c": 2},
        "task_b": {"n": 2, "c": 1},
    }
    assert summary["failed_count"] == 1
    assert summary["pass_k"]["pass^1"]["score"] == pytest.approx(0.75)
    assert summary["pass_k"]["pass^4"] is None
    assert json.loads((config.out_dir / "summary.json").read_text())["arm"] == "go"
    assert (config.out_dir / "traces" / "task_b_trial1.json").is_file()


class FakeOllama:
    """A loopback HTTP server answering /api/chat with one canned message
    and recording every request body."""

    def __init__(self, message: dict[str, Any]) -> None:
        self.requests: list[tuple[str, dict]] = []
        fake = self

        class Handler(BaseHTTPRequestHandler):
            def do_POST(self) -> None:
                length = int(self.headers["Content-Length"])
                body = json.loads(self.rfile.read(length))
                fake.requests.append((self.path, body))
                if self.path == "/api/chat":
                    reply = {
                        "model": body["model"],
                        "created_at": "2026-12-03T00:00:00Z",
                        "message": message,
                        "done": True,
                        "done_reason": "stop",
                        "prompt_eval_count": 1200,
                        "eval_count": 30,
                    }
                else:
                    reply = {"model_info": {}, "template": ""}
                raw = json.dumps(reply).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def log_message(self, *args: Any) -> None:
                pass

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{self.server.server_port}"
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def chats(self) -> list[dict]:
        return [body for path, body in self.requests if path == "/api/chat"]


@pytest.fixture
def ollama_pair() -> Iterator[tuple[FakeOllama, FakeOllama]]:
    agent = FakeOllama(
        {
            "role": "assistant",
            "content": "",
            "tool_calls": [
                {"function": {"name": "recommend", "arguments": {"item_id": "m1"}}}
            ],
        }
    )
    simulator = FakeOllama({"role": "assistant", "content": "A comedy, please."})
    yield agent, simulator
    agent.server.shutdown()
    simulator.server.shutdown()


def test_stock_arm_sends_each_model_to_its_server(
    ollama_pair: tuple[FakeOllama, FakeOllama],
    catalog: Catalog,
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    agent_server, simulator_server = ollama_pair
    # A failed call would otherwise retry for minutes.
    monkeypatch.setattr(tau_rec.agents.litellm_agent, "MAX_RETRIES", 1)
    monkeypatch.setattr(run_cinematch, "MAX_RETRIES", 1)
    monkeypatch.delenv("OLLAMA_API_BASE", raising=False)
    config = RunConfig(
        arm="stock",
        tasks=[task("task_a", "Comedy")],
        trials=1,
        out_dir=tmp_path / "out",
        bridge=None,
        agent_base_url=agent_server.url,
        simulator_base_url=simulator_server.url,
    )
    runner = Runner(config, catalog, POLICY_TEXT)
    summary = asyncio.run(asyncio.wait_for(runner.run(), 60))

    [agent_chat] = agent_server.chats()
    assert agent_chat["model"] == "qwen3:8b"
    assert agent_chat["think"] is False
    assert agent_chat["options"]["temperature"] == 0.0
    assert [t["function"]["name"] for t in agent_chat["tools"]][-1] == "recommend"
    assert agent_chat["messages"][0]["content"].startswith(
        "You are a movie recommendation assistant."
    )
    [simulator_chat] = simulator_server.chats()
    assert simulator_chat["model"] == "gemma3:12b"
    assert simulator_chat["options"]["temperature"] == 1.0
    assert simulator_chat["options"]["seed"] == run_cinematch.simulator_seed(
        "task_a", 0
    )
    assert "think" not in simulator_chat

    [line] = (config.out_dir / "trials.jsonl").read_text().splitlines()
    trial = json.loads(line)
    assert trial["reward"] == 1.0 and trial["recommendation"] == "m1"
    assert trial["usage"] == {
        "agent": {"input_tokens": 1200, "output_tokens": 30, "model_calls": 1},
        "simulator": {"input_tokens": 1200, "output_tokens": 30},
    }
    assert summary["pass_k"]["pass^1"]["score"] == 1.0


def test_simulator_seed_differs_by_trial_and_repeats_by_task() -> None:
    seeds = {run_cinematch.simulator_seed("task_001", trial) for trial in range(4)}
    assert len(seeds) == 4
    assert run_cinematch.simulator_seed("task_001", 2) == run_cinematch.simulator_seed(
        "task_001", 2
    )
    assert run_cinematch.simulator_seed("task_002", 0) != run_cinematch.simulator_seed(
        "task_001", 0
    )
    assert all(0 <= seed < 2**31 for seed in seeds)
