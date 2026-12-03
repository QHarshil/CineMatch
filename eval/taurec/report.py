"""Report on a directory of τ-Rec runs, one subdirectory per arm.

Prints markdown, and with --json writes the same numbers as JSON:

    .venv/bin/python report.py results/full-20261203 --baseline go --json report.json
"""

from __future__ import annotations

import offline_env  # noqa: F401  must scrub credentials before litellm or tau_rec load

import argparse
import json
import math
from collections import Counter
from collections.abc import Iterable
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from tau_rec.metrics.bootstrap import DEFAULT_SEED, bootstrap_ci
from tau_rec.metrics.pass_k import pass_at_k

from run_cinematch import ARMS, summarize

TURN_KINDS = ("terminal", "text", "asked", "gave_up", "error")
FAILURE_REASONS = ("error", "constraint", "policy", "both")
AGENT_EVENTS = ("agent text", "tool call")
SIMULATOR_EVENT = "simulator message"
PARITY_TRIAL = 0
# The runner counts a reward this close to 1 as a pass.
SCORE_TOLERANCE = 1e-6
PAIRED_METHOD = (
    f"τ-Rec bootstrap_ci over per-task differences: BCa, 95%, 10,000 "
    f"resamples, seed {DEFAULT_SEED}"
)


@dataclass
class ArmRun:
    """One arm's run, cut to the trials its numbers cover."""

    name: str
    path: Path
    manifest: dict[str, Any]
    records: list[dict[str, Any]]
    summary: dict[str, Any]
    finished: bool
    trial_indexes: list[int]
    left_out: int


def read_trials(path: Path) -> list[dict[str, Any]]:
    """The finished lines of a trials.jsonl."""
    if not path.is_file():
        return []
    # The runner writes each record and its newline at once, so a last line
    # without one is a record still being written.
    lines = path.read_text().split("\n")[:-1]
    return [json.loads(line) for line in lines if line.strip()]


def complete_trial_indexes(
    records: list[dict[str, Any]], task_ids: list[str], trials: int
) -> list[int]:
    """Trial indexes that every task has a record for."""
    seen = {(record["task"], record["trial"]) for record in records}
    return [
        trial
        for trial in range(trials)
        if all((task_id, trial) in seen for task_id in task_ids)
    ]


def load_run(path: Path) -> ArmRun:
    """Read one run directory. A run without summary.json was cut short or
    is still going, so it is scored on its complete trial indexes only."""
    manifest = json.loads((path / "manifest.json").read_text())
    records = read_trials(path / "trials.jsonl")
    planned = manifest["trials_per_task"]
    summary_path = path / "summary.json"
    if summary_path.is_file():
        summary = json.loads(summary_path.read_text())
        return ArmRun(
            name=manifest["arm"],
            path=path,
            manifest=manifest,
            records=records,
            summary=summary,
            finished=True,
            trial_indexes=list(range(planned)),
            left_out=0,
        )
    # Runs are trial-major, so the last trial index has only the tasks that
    # happened to run first. Scoring it would weight those tasks twice.
    task_ids = manifest["tasks"]
    indexes = complete_trial_indexes(records, task_ids, planned)
    kept = [record for record in records if record["trial"] in indexes]
    return ArmRun(
        name=manifest["arm"],
        path=path,
        manifest=manifest,
        records=kept,
        summary=summarize(kept, task_ids, len(indexes)),
        finished=False,
        trial_indexes=indexes,
        left_out=len(records) - len(kept),
    )


def arm_order(name: str) -> tuple[int, str]:
    """Sort key: the runner's arm order, then any other arm by name."""
    return (ARMS.index(name) if name in ARMS else len(ARMS), name)


def discover_runs(results_dir: Path) -> list[ArmRun]:
    """Every run under results_dir that has a manifest.json."""
    runs = [
        load_run(manifest.parent)
        for manifest in sorted(results_dir.glob("*/manifest.json"))
    ]
    if not runs:
        raise SystemExit(f"no runs with a manifest.json under {results_dir}")
    paths: dict[str, list[str]] = {}
    for run in runs:
        paths.setdefault(run.name, []).append(run.path.name)
    repeated = {name: dirs for name, dirs in paths.items() if len(dirs) > 1}
    if repeated:
        detail = "; ".join(
            f"{name}: {', '.join(dirs)}" for name, dirs in repeated.items()
        )
        raise SystemExit(f"more than one run of an arm under {results_dir}: {detail}")
    return sorted(runs, key=lambda run: arm_order(run.name))


def sorted_counts(counts: Counter[str]) -> dict[str, int]:
    """Counts from most to least, ties by name."""
    return dict(sorted(counts.items(), key=lambda pair: (-pair[1], pair[0])))


def failure_breakdown(records: list[dict[str, Any]]) -> dict[str, Any]:
    """Why trials did not pass, and policy violations by type.

    The reward is constraint score times policy score, and the policy score
    is 0 on any violation, so a trial that ran and did not pass has a
    constraint score below 1, a violation, or both."""
    reasons = Counter({reason: 0 for reason in FAILURE_REASONS})
    violations: Counter[str] = Counter()
    for record in records:
        flagged = (record["policy"] or {}).get("violations") or []
        violations.update(flagged)
        if record["passed"]:
            continue
        if record["failed"]:
            reasons["error"] += 1
            continue
        score = (record["constraint"] or {}).get("score", 0.0)
        short = score < 1.0 - SCORE_TOLERANCE
        if short and flagged:
            reasons["both"] += 1
        elif flagged:
            reasons["policy"] += 1
        else:
            reasons["constraint"] += 1
    return {
        "not_passed": sum(reasons.values()),
        "reasons": dict(reasons),
        "violations": sorted_counts(violations),
    }


def turn_counts(records: list[dict[str, Any]]) -> dict[str, Any]:
    """How a bridge's turns ended, over all trials."""
    kinds = Counter(
        str(turn["kind"]) for record in records for turn in record["bridge_turns"]
    )
    by_kind = {kind: kinds[kind] for kind in TURN_KINDS}
    by_kind.update(
        (kind, count) for kind, count in sorted(kinds.items()) if kind not in by_kind
    )
    return {
        "turns": sum(kinds.values()),
        "kinds": by_kind,
        "gave_up_per_trial": kinds["gave_up"] / len(records) if records else None,
    }


def clarify_stats(records: list[dict[str, Any]]) -> dict[str, Any]:
    """The clarify policy's logged decisions and the asks it executed."""
    decisions = [
        decision for record in records for decision in record["policy_decisions"]
    ]
    asks = [
        decision
        for decision in decisions
        if decision.get("action") == "ask" and decision.get("executed")
    ]
    propensities = [
        float(decision["propensity"])
        for decision in asks
        if isinstance(decision.get("propensity"), (int, float))
    ]
    facets = Counter(str(decision.get("facet") or "none") for decision in asks)
    return {
        "decisions": len(decisions),
        "asks_executed": len(asks),
        "mean_ask_propensity": (
            sum(propensities) / len(propensities) if propensities else None
        ),
        "facets_asked": sorted_counts(facets),
    }


def clarify_on(command: list[str] | None) -> bool:
    """Whether a bridge command line turns the clarify policy on."""
    args = command or []
    return any(
        flag == "--clarify" and value == "on" for flag, value in zip(args, args[1:])
    )


def _per_trial(total: int, trials: int) -> float | None:
    return total / trials if trials else None


def arm_report(run: ArmRun) -> dict[str, Any]:
    """Everything the report says about one arm."""
    summary = run.summary
    trials = summary["trials_run"]
    usage = summary["usage"]
    command = run.manifest.get("bridge_command")
    has_decisions = any(record["policy_decisions"] for record in run.records)
    return {
        "path": str(run.path),
        "finished": run.finished,
        "trials_per_task_planned": run.manifest["trials_per_task"],
        "trial_indexes": run.trial_indexes,
        "trials_left_out": run.left_out,
        "summary": summary,
        "per_trial": {
            "trial_s": summary["mean_trial_s"],
            "agent_model_calls": _per_trial(usage["agent_model_calls"], trials),
            "agent_input_tokens": _per_trial(usage["agent_input_tokens"], trials),
            "agent_output_tokens": _per_trial(usage["agent_output_tokens"], trials),
        },
        "failures": failure_breakdown(run.records),
        "bridge_turns": turn_counts(run.records) if command is not None else None,
        "clarify": (
            clarify_stats(run.records) if clarify_on(command) or has_decisions else None
        ),
    }


def per_task_pass1(summary: dict[str, Any]) -> dict[str, float]:
    """pass^1 for each task that ran at least one trial."""
    return {
        task_id: pass_at_k(counts["n"], counts["c"], 1)
        for task_id, counts in summary["task_results"].items()
        if counts["n"] > 0
    }


def _finite(value: float) -> float | None:
    return value if math.isfinite(value) else None


def paired_difference(run: ArmRun, baseline: ArmRun) -> dict[str, Any]:
    """Mean per-task pass^1 of run minus baseline over the tasks both ran,
    with a bootstrap CI. It is significant when the CI excludes 0."""
    ours = per_task_pass1(run.summary)
    theirs = per_task_pass1(baseline.summary)
    tasks = sorted(ours.keys() & theirs.keys())
    differences = [ours[task] - theirs[task] for task in tasks]
    paired: dict[str, Any] = {
        "tasks": len(tasks),
        "mean": sum(differences) / len(differences) if differences else None,
        "ci95": None,
        "significant": None,
    }
    # bootstrap_ci returns (v, v) for a single task, which is no interval.
    if len(differences) < 2:
        return paired
    low, high = (_finite(bound) for bound in bootstrap_ci(differences))
    if low is None or high is None:
        return paired
    paired["ci95"] = [low, high]
    paired["significant"] = not low <= 0.0 <= high
    return paired


def event_kind(event: dict[str, Any] | None) -> str:
    """Which side produced a trace event."""
    if event is None:
        return "end"
    if event.get("type") == "tool_call":
        return "tool call"
    role = event.get("role")
    if role == "agent":
        return "agent text"
    if role == "user":
        return SIMULATOR_EVENT
    return f"{role} message"


def describe_event(event: dict[str, Any] | None) -> dict[str, Any]:
    """A trace event cut down for the report."""
    described: dict[str, Any] = {"kind": event_kind(event)}
    if event is None:
        return described
    if event.get("type") == "tool_call":
        described["name"] = event.get("name")
        described["arguments"] = event.get("arguments")
    else:
        described["content"] = str(event.get("content", ""))[:200]
    return described


def first_divergence(
    left: list[dict[str, Any]], right: list[dict[str, Any]]
) -> dict[str, Any] | None:
    """The first event at which two traces differ, or None if they match.

    Events compare as parsed JSON, so tool arguments in another key order
    are the same call."""
    for index in range(max(len(left), len(right))):
        ours = left[index] if index < len(left) else None
        theirs = right[index] if index < len(right) else None
        if ours == theirs:
            continue
        kinds = {event_kind(ours), event_kind(theirs)}
        # The common prefix fixes whose move comes next, so both sides are
        # the agent's or both the simulator's. "end" is a trial that stopped
        # where the other kept going, and takes the other side's producer.
        if kinds & set(AGENT_EVENTS):
            source = "agent"
        elif SIMULATOR_EVENT in kinds:
            source = "simulator"
        else:
            source = "other"
        return {
            "index": index,
            "source": source,
            "events": [describe_event(ours), describe_event(theirs)],
        }
    return None


def load_events(run: ArmRun, task_id: str, trial: int) -> list[dict[str, Any]] | None:
    """A trial's trace events, or None when the trace is missing."""
    path = run.path / "traces" / f"{task_id}_trial{trial}.json"
    if not path.is_file():
        return None
    return json.loads(path.read_text())["events"]


def parity(left: ArmRun, right: ArmRun, trial: int = PARITY_TRIAL) -> dict[str, Any]:
    """Compare two arms' traces of one trial index, task by task."""
    shared = set(right.manifest["tasks"])
    task_ids = [task_id for task_id in left.manifest["tasks"] if task_id in shared]
    rows = []
    for task_id in task_ids:
        events = [load_events(run, task_id, trial) for run in (left, right)]
        if events[0] is None or events[1] is None:
            missing = [run.name for run, ev in zip((left, right), events) if ev is None]
            rows.append({"task": task_id, "status": "missing", "missing": missing})
            continue
        divergence = first_divergence(events[0], events[1])
        if divergence is None:
            rows.append({"task": task_id, "status": "identical"})
        else:
            rows.append({"task": task_id, "status": divergence["source"], **divergence})
    counts = Counter(row["status"] for row in rows)
    return {
        "arms": [left.name, right.name],
        "trial": trial,
        "tasks": len(task_ids),
        "identical": counts["identical"],
        "agent": counts["agent"],
        "simulator": counts["simulator"],
        "other": counts["other"],
        "missing": counts["missing"],
        "rows": rows,
    }


def _distinct(values: Iterable[Any]) -> list[str]:
    return sorted({"unknown" if value is None else str(value) for value in values})


def header(runs: list[ArmRun]) -> dict[str, Any]:
    """Models, commits and dates, from the manifests and summaries."""
    started = sorted(
        run.manifest["started_at"] for run in runs if run.manifest.get("started_at")
    )
    finished = sorted(
        run.summary["finished_at"]
        for run in runs
        if run.finished and run.summary.get("finished_at")
    )
    unfinished = [run.name for run in runs if not run.finished]
    return {
        "agent_models": _distinct(run.manifest.get("agent_model") for run in runs),
        "simulator_models": _distinct(
            run.manifest.get("simulator_model") for run in runs
        ),
        "tau_rec_commits": _distinct(
            run.manifest.get("tau_rec_commit") for run in runs
        ),
        "cinematch_commits": _distinct(
            run.manifest.get("cinematch_commit") for run in runs
        ),
        "started_at": started[0] if started else None,
        "finished_at": finished[-1] if finished and not unfinished else None,
        "unfinished_arms": unfinished,
        "comparable_with_leaderboard": False,
    }


def build_report(
    results_dir: Path, *, baseline: str, parity_arms: tuple[str, str]
) -> dict[str, Any]:
    """The whole report as one JSON-ready dict."""
    runs = discover_runs(results_dir)
    by_name = {run.name: run for run in runs}
    paired: dict[str, Any] = {"baseline": baseline, "method": PAIRED_METHOD}
    if baseline in by_name:
        paired["arms"] = {
            run.name: paired_difference(run, by_name[baseline])
            for run in runs
            if run.name != baseline
        }
    else:
        paired["arms"] = None
    left, right = parity_arms
    return {
        "results_dir": str(results_dir),
        "header": header(runs),
        "arms": {run.name: arm_report(run) for run in runs},
        "paired": paired,
        "parity": (
            parity(by_name[left], by_name[right])
            if left in by_name and right in by_name
            else {"arms": [left, right], "trial": PARITY_TRIAL, "tasks": None}
        ),
    }


def table(headers: list[str], rows: list[list[str]]) -> list[str]:
    """A markdown table."""
    lines = ["| " + " | ".join(headers) + " |", "|" + "---|" * len(headers)]
    lines.extend("| " + " | ".join(row) + " |" for row in rows)
    return lines


def _number(value: float | None, spec: str) -> str:
    return "n/a" if value is None else format(value, spec)


def _pass_cell(entry: dict[str, Any] | None) -> str:
    if entry is None:
        return "n/a"
    low, high = entry["ci95"]
    if low is None or high is None:
        return f"{entry['score']:.3f}"
    return f"{entry['score']:.3f} [{low:.3f}, {high:.3f}]"


def _counts_cell(counts: dict[str, int]) -> str:
    return ", ".join(f"{name} {count}" for name, count in counts.items()) or "none"


def _short_commit(commit: str) -> str:
    return commit if commit == "unknown" else commit[:7]


def header_line(head: dict[str, Any]) -> str:
    """The line under the title: models, commits, dates and the caveat."""
    agents = ", ".join(model.split("/", 1)[-1] for model in head["agent_models"])
    simulators = ", ".join(
        model.split("/", 1)[-1] for model in head["simulator_models"]
    )
    tau_rec = ", ".join(_short_commit(c) for c in head["tau_rec_commits"])
    cinematch = ", ".join(_short_commit(c) for c in head["cinematch_commits"])
    if head["unfinished_arms"]:
        ended = f"no summary.json yet for {', '.join(head['unfinished_arms'])}"
    else:
        ended = f"last finished {head['finished_at'] or 'unknown'}"
    return (
        f"Local models: {agents} agent, {simulators} simulator. "
        f"τ-Rec {tau_rec}, CineMatch {cinematch}. "
        f"Started {head['started_at'] or 'unknown'}, {ended}. "
        "Not comparable with the τ-Rec leaderboard."
    )


def render_markdown(report: dict[str, Any]) -> str:
    """The report as markdown."""
    arms = report["arms"]
    lines = [
        f"# τ-Rec results: {Path(report['results_dir']).name}",
        "",
        header_line(report["header"]),
        "",
        "## Arms",
        "",
    ]
    rows = []
    for name, arm in arms.items():
        summary = arm["summary"]
        planned = arm["trials_per_task_planned"]
        per_task = (
            str(planned)
            if arm["finished"]
            else f"{len(arm['trial_indexes'])} of {planned}"
        )
        rows.append(
            [
                name,
                str(summary["tasks"]),
                per_task,
                str(summary["trials_run"]),
                _pass_cell(summary["pass_k"].get("pass^1")),
                _pass_cell(summary["pass_k"].get("pass^2")),
                _pass_cell(summary["pass_k"].get("pass^4")),
                _number(summary["mean_reward"], ".3f"),
                str(summary["failed_count"]),
                _counts_cell(summary["stop_reasons"]),
            ]
        )
    lines += table(
        [
            "Arm",
            "Tasks",
            "Trials/task",
            "Trials run",
            "pass^1",
            "pass^2",
            "pass^4",
            "Mean reward",
            "Failed",
            "Stop reasons",
        ],
        rows,
    )
    lines += ["", "pass^k cells are the score and its 95% BCa interval over tasks."]
    for name, arm in arms.items():
        if arm["finished"]:
            continue
        indexes = ", ".join(str(index) for index in arm["trial_indexes"]) or "none"
        lines.append(
            f"{name} has no summary.json, so it is scored on the trial indexes "
            f"every task finished ({indexes}). "
            f"{arm['trials_left_out']} later trials are left out."
        )

    lines += ["", "## Cost per trial", ""]
    lines += table(
        [
            "Arm",
            "Seconds",
            "Agent model calls",
            "Agent input tokens",
            "Agent output tokens",
        ],
        [
            [
                name,
                _number(arm["per_trial"]["trial_s"], ".1f"),
                _number(arm["per_trial"]["agent_model_calls"], ".1f"),
                _number(arm["per_trial"]["agent_input_tokens"], ",.0f"),
                _number(arm["per_trial"]["agent_output_tokens"], ",.0f"),
            ]
            for name, arm in arms.items()
        ],
    )

    lines += ["", "## Why trials fail", ""]
    lines += table(
        [
            "Arm",
            "Not passed",
            "Error",
            "Constraint < 1 only",
            "Policy violation only",
            "Both",
            "Violations by type",
        ],
        [
            [
                name,
                str(arm["failures"]["not_passed"]),
                *(str(arm["failures"]["reasons"][r]) for r in FAILURE_REASONS),
                _counts_cell(arm["failures"]["violations"]),
            ]
            for name, arm in arms.items()
        ],
    )
    lines += [
        "",
        "A trial that breaks two policies counts under both violation types.",
    ]

    bridge_arms = {name: arm for name, arm in arms.items() if arm["bridge_turns"]}
    if bridge_arms:
        lines += ["", "## Bridge turns", ""]
        lines += table(
            ["Arm", "Turns", *TURN_KINDS, "gave_up per trial"],
            [
                [
                    name,
                    str(arm["bridge_turns"]["turns"]),
                    *(str(arm["bridge_turns"]["kinds"][k]) for k in TURN_KINDS),
                    _number(arm["bridge_turns"]["gave_up_per_trial"], ".2f"),
                ]
                for name, arm in bridge_arms.items()
            ],
        )

    clarify_arms = {name: arm for name, arm in arms.items() if arm["clarify"]}
    if clarify_arms:
        lines += ["", "## Clarify policy", ""]
        lines += table(
            [
                "Arm",
                "Decisions",
                "Asks executed",
                "Mean propensity of executed asks",
                "Facets asked",
            ],
            [
                [
                    name,
                    str(arm["clarify"]["decisions"]),
                    str(arm["clarify"]["asks_executed"]),
                    _number(arm["clarify"]["mean_ask_propensity"], ".3f"),
                    _counts_cell(arm["clarify"]["facets_asked"]),
                ]
                for name, arm in clarify_arms.items()
            ],
        )

    lines += render_paired(report["paired"])
    lines += render_parity(report["parity"])
    return "\n".join(lines) + "\n"


def render_paired(paired: dict[str, Any]) -> list[str]:
    """The paired pass^1 section."""
    baseline = paired["baseline"]
    lines = ["", f"## Paired pass^1 against {baseline}", ""]
    if paired["arms"] is None:
        return lines + [f"No {baseline} run in this directory."]
    rows = []
    for name, diff in paired["arms"].items():
        ci = diff["ci95"]
        if diff["significant"] is None:
            verdict = "n/a"
        else:
            verdict = "yes" if diff["significant"] else "not significant"
        rows.append(
            [
                name,
                str(diff["tasks"]),
                _number(diff["mean"], "+.3f"),
                "n/a" if ci is None else f"[{ci[0]:+.3f}, {ci[1]:+.3f}]",
                verdict,
            ]
        )
    lines += table(["Arm", "Tasks", "Mean difference", "95% CI", "Significant"], rows)
    return lines + [
        "",
        f"Per-task pass^1 of each arm minus {baseline}, over the tasks both ran. "
        f"CI from {paired['method']}. Not significant when the CI includes 0.",
    ]


def render_parity(result: dict[str, Any]) -> list[str]:
    """The parity section, listing each task whose traces differ."""
    left, right = result["arms"]
    lines = ["", f"## Parity: {left} and {right}, trial {result['trial']}", ""]
    if result["tasks"] is None:
        return lines + [f"Needs runs of both {left} and {right}."]
    summary = (
        f"{result['tasks']} tasks: {result['identical']} identical, "
        f"{result['agent']} first differ in an agent event (agent text or tool "
        f"call), {result['simulator']} in a simulator message"
    )
    if result["other"]:
        summary += f", {result['other']} in another event"
    if result["missing"]:
        summary += f", {result['missing']} missing a trace"
    lines.append(summary + ".")
    diverged = [row for row in result["rows"] if "index" in row]
    if diverged:
        lines.append("")
        lines += table(
            ["Task", "Event", "Side", left, right],
            [
                [
                    row["task"],
                    str(row["index"]),
                    row["source"],
                    *(_event_cell(event) for event in row["events"]),
                ]
                for row in diverged
            ],
        )
    return lines + [
        "",
        "A divergence that starts in a simulator message is not an engine "
        "difference: Ollama's prompt cache can change a seeded sampled reply "
        "(README, Running).",
    ]


def _event_cell(event: dict[str, Any]) -> str:
    if event["kind"] == "tool call":
        return f"tool call `{event['name']}`"
    return event["kind"]


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    """The command line: a results directory and the report options."""
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("results_dir", type=Path)
    parser.add_argument("--baseline", default="go")
    parser.add_argument(
        "--parity", nargs=2, default=["go", "langgraph"], metavar=("ARM", "ARM")
    )
    parser.add_argument("--json", type=Path, dest="json_path")
    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> None:
    """Print the report, and write it as JSON with --json."""
    args = parse_args(argv)
    report = build_report(
        args.results_dir, baseline=args.baseline, parity_arms=tuple(args.parity)
    )
    if args.json_path is not None:
        args.json_path.write_text(json.dumps(report, indent=2) + "\n")
    print(render_markdown(report), end="")


if __name__ == "__main__":
    main()
