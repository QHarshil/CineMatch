"""report.py on small synthetic results directories."""

from __future__ import annotations

import json
from collections.abc import Sequence
from pathlib import Path
from typing import Any

import pytest
from tau_rec.metrics.bootstrap import bootstrap_ci

import report
from run_cinematch import summarize

TAU_REC_COMMIT = "d3344e6270c6a6ec9ca7dd67c817adaea36f51f0"
CINEMATCH_COMMIT = "3500f8b736e41dc37c81b86136f57b708d35f25f"
BASE_URL = ["--base-url", "http://127.0.0.1:11434/v1"]
COMMANDS: dict[str, list[str] | None] = {
    "stock": None,
    "go": ["go", "run", "./cmd/taurec-bridge", "--clarify", "off", *BASE_URL],
    "go-policy": ["go", "run", "./cmd/taurec-bridge", "--clarify", "on", *BASE_URL],
    "go-ask": [
        "go",
        "run",
        "./cmd/taurec-bridge",
        "--clarify",
        "on",
        "--policy",
        "ask-when-eligible.json",
        *BASE_URL,
    ],
    "langgraph": ["python", "-m", "cinematch_engine.harness", *BASE_URL],
}


def trial_line(
    task: str,
    trial: int,
    *,
    constraint: float = 1.0,
    violations: Sequence[str] = (),
    error: str | None = None,
    turns: Sequence[str] = (),
    decisions: Sequence[dict[str, Any]] = (),
    model_calls: int = 4,
    trial_s: float = 10.0,
) -> dict[str, Any]:
    """A trials.jsonl record as the runner writes it."""
    ran = error is None
    reward = constraint * (0.0 if violations else 1.0) if ran else 0.0
    return {
        "task": task,
        "trial": trial,
        "arm": "go",
        "reward": reward,
        "passed": reward >= 1.0 - 1e-6,
        "failed": not ran,
        "error": error,
        "constraint": {"score": constraint, "per_constraint": []} if ran else None,
        "policy": (
            {"score": 0.0 if violations else 1.0, "violations": list(violations)}
            if ran
            else None
        ),
        "stop_reason": "recommended" if ran else None,
        "tool_calls": [],
        "recommendation": None,
        "recommendations": [],
        "rejections": 0 if ran else None,
        "usage": {
            "agent": {
                "input_tokens": 1000,
                "output_tokens": 50,
                "model_calls": model_calls,
            },
            "simulator": {"input_tokens": 100, "output_tokens": 10},
        },
        "policy_decisions": [
            {"run_id": f"{task}/{trial}/{n}", **d} for n, d in enumerate(decisions)
        ],
        "bridge_turns": [
            {
                "run_id": f"{task}/{trial}/{n}",
                "kind": kind,
                "usage": {"input_tokens": 100, "output_tokens": 5},
                "model_calls": 1,
                "policy": None,
                "latency_s": 1.0,
            }
            for n, kind in enumerate(turns)
        ],
        "latency": {"trial_s": trial_s, "agent_steps_s": []},
    }


def write_run(
    root: Path,
    arm: str,
    records: list[dict[str, Any]],
    *,
    tasks: list[str],
    trials: int,
    finished: bool = True,
    traces: dict[str, list[dict[str, Any]]] | None = None,
    started_at: str = "2026-12-03T21:22:21+00:00",
    directory: str | None = None,
) -> Path:
    """A run directory as run_cinematch.py leaves it."""
    path = root / (directory or arm)
    (path / "traces").mkdir(parents=True)
    manifest = {
        "arm": arm,
        "agent_model": "ollama_chat/qwen3:8b",
        "simulator_model": "ollama_chat/gemma3:12b",
        "bridge_command": COMMANDS[arm],
        "trials_per_task": trials,
        "tasks": tasks,
        "tau_rec_commit": TAU_REC_COMMIT,
        "cinematch_commit": CINEMATCH_COMMIT,
        "started_at": started_at,
    }
    (path / "manifest.json").write_text(json.dumps(manifest))
    (path / "trials.jsonl").write_text(
        "".join(json.dumps(record) + "\n" for record in records)
    )
    if finished:
        summary = summarize(records, tasks, trials)
        summary["arm"] = arm
        summary["finished_at"] = "2026-12-03T23:00:00+00:00"
        (path / "summary.json").write_text(json.dumps(summary))
    for task, events in (traces or {}).items():
        trace = {"task_id": task, "trial": 0, "events": events}
        (path / "traces" / f"{task}_trial0.json").write_text(json.dumps(trace))
    return path


def agent(text: str) -> dict[str, Any]:
    return {"type": "message", "role": "agent", "content": text}


def user(text: str) -> dict[str, Any]:
    return {"type": "message", "role": "user", "content": text}


def tool(name: str, **arguments: Any) -> dict[str, Any]:
    return {"type": "tool_call", "name": name, "arguments": arguments, "result": "[]"}


GREETING = agent("Hi! I can help you find a movie to watch.")
OPENING = [GREETING, user("Something funny for Friday.")]


def test_cut_short_run_scores_only_complete_trial_indexes(tmp_path: Path) -> None:
    tasks = ["task_001", "task_002", "task_003"]
    first = [
        trial_line("task_001", 0),
        trial_line("task_002", 0),
        trial_line("task_003", 0, constraint=0.0),
    ]
    second = [trial_line("task_001", 1, constraint=0.0), trial_line("task_002", 1)]
    path = write_run(
        tmp_path, "go", first + second, tasks=tasks, trials=4, finished=False
    )

    run = report.load_run(path)

    assert not run.finished
    assert run.trial_indexes == [0]
    assert run.left_out == 2
    assert run.records == first
    assert run.summary == summarize(first, tasks, 1)
    assert run.summary["pass_k"]["pass^1"]["score"] == pytest.approx(2 / 3)
    assert run.summary["pass_k"]["pass^2"] is None
    assert report.arm_report(run)["failures"]["not_passed"] == 1


def test_run_with_no_complete_trial_index_scores_nothing(tmp_path: Path) -> None:
    tasks = ["task_001", "task_002"]
    path = write_run(
        tmp_path,
        "go",
        [trial_line("task_001", 0)],
        tasks=tasks,
        trials=4,
        finished=False,
    )

    run = report.load_run(path)

    assert run.trial_indexes == []
    assert run.left_out == 1
    assert run.summary["trials_run"] == 0
    assert all(value is None for value in run.summary["pass_k"].values())
    assert report.arm_report(run)["per_trial"]["agent_model_calls"] is None


def test_line_still_being_written_is_left_out(tmp_path: Path) -> None:
    path = tmp_path / "trials.jsonl"
    whole = [trial_line("task_001", 0), trial_line("task_002", 0)]
    path.write_text(
        "".join(json.dumps(r) + "\n" for r in whole) + '{"task": "task_003", "tr'
    )

    assert report.read_trials(path) == whole


def test_finished_run_reads_summary_json(tmp_path: Path) -> None:
    tasks = ["task_001", "task_002"]
    records = [trial_line(task, trial) for trial in range(2) for task in tasks]
    path = write_run(tmp_path, "go", records, tasks=tasks, trials=2)
    summary = json.loads((path / "summary.json").read_text())
    summary["pass_k"]["pass^1"]["score"] = 0.123
    (path / "summary.json").write_text(json.dumps(summary))

    run = report.load_run(path)

    assert run.finished
    assert run.trial_indexes == [0, 1]
    assert run.summary["pass_k"]["pass^1"]["score"] == 0.123
    assert run.records == records


def test_failure_breakdown_separates_constraint_and_policy() -> None:
    records = [
        trial_line("task_001", 0),
        trial_line("task_002", 0, error="bridge error: boom"),
        trial_line("task_003", 0, constraint=0.5),
        trial_line("task_004", 0, violations=["availability"]),
        trial_line("task_005", 0, constraint=0.0, violations=["sponsored"]),
        trial_line("task_006", 0, violations=["availability", "sponsored"]),
        trial_line("task_007", 0, violations=["watch_history"]),
    ]

    breakdown = report.failure_breakdown(records)

    assert breakdown["not_passed"] == 6
    assert breakdown["reasons"] == {
        "error": 1,
        "constraint": 1,
        "policy": 3,
        "both": 1,
    }
    assert list(breakdown["violations"].items()) == [
        ("availability", 2),
        ("sponsored", 2),
        ("watch_history", 1),
    ]


def test_turn_counts_and_clarify_stats() -> None:
    records = [
        trial_line(
            "task_001",
            0,
            turns=["gave_up", "asked", "terminal"],
            decisions=[
                {
                    "action": "ask",
                    "propensity": 0.9,
                    "executed": True,
                    "facet": "genre",
                },
                {"action": "recommend", "propensity": 1, "executed": False},
            ],
        ),
        trial_line(
            "task_002",
            0,
            turns=["text", "gave_up", "gave_up", "terminal"],
            decisions=[
                {
                    "action": "ask",
                    "propensity": 0.7,
                    "executed": True,
                    "facet": "runtime",
                },
                {"action": "ask", "propensity": 0.2, "executed": False, "facet": "x"},
                {
                    "action": "ask",
                    "propensity": 0.8,
                    "executed": True,
                    "facet": "genre",
                },
            ],
        ),
    ]

    turns = report.turn_counts(records)
    clarify = report.clarify_stats(records)

    assert turns["turns"] == 7
    assert turns["kinds"] == {
        "terminal": 2,
        "text": 1,
        "asked": 1,
        "gave_up": 3,
        "error": 0,
    }
    assert turns["gave_up_per_trial"] == 1.5
    assert clarify["decisions"] == 5
    assert clarify["asks_executed"] == 3
    assert clarify["mean_ask_propensity"] == pytest.approx(0.8)
    assert clarify["facets_asked"] == {"genre": 2, "runtime": 1}


def test_bridge_and_clarify_sections_follow_the_bridge_command(
    tmp_path: Path,
) -> None:
    tasks = ["task_001"]
    for arm in ("stock", "go", "go-policy"):
        write_run(tmp_path, arm, [trial_line("task_001", 0)], tasks=tasks, trials=1)

    arms = {run.name: report.arm_report(run) for run in report.discover_runs(tmp_path)}

    assert arms["stock"]["bridge_turns"] is None
    assert arms["stock"]["clarify"] is None
    assert arms["go"]["bridge_turns"]["turns"] == 0
    assert arms["go"]["clarify"] is None
    assert arms["go-policy"]["clarify"]["decisions"] == 0


def paired_runs(
    tmp_path: Path, baseline: dict[str, bool], arm: dict[str, bool]
) -> dict[str, Any]:
    """Run paired_difference on one trial per task, passed or not."""
    runs = []
    for name, outcomes in (("go", baseline), ("langgraph", arm)):
        records = [
            trial_line(task, 0, constraint=1.0 if passed else 0.0)
            for task, passed in outcomes.items()
        ]
        path = write_run(tmp_path, name, records, tasks=list(outcomes), trials=1)
        runs.append(report.load_run(path))
    return report.paired_difference(runs[1], runs[0])


def test_paired_difference_over_shared_tasks(tmp_path: Path) -> None:
    baseline = {
        "task_001": True,
        "task_002": False,
        "task_003": True,
        "task_004": False,
    }
    arm = {**{task: True for task in baseline}, "task_005": False}

    paired = paired_runs(tmp_path, baseline, arm)

    low, high = bootstrap_ci([0.0, 1.0, 0.0, 1.0])
    assert paired["tasks"] == 4
    assert paired["mean"] == 0.5
    assert paired["ci95"] == [low, high]
    assert paired["significant"] == (not low <= 0.0 <= high)


def test_paired_difference_flags_a_ci_that_excludes_zero(tmp_path: Path) -> None:
    baseline = {f"task_00{n}": False for n in range(1, 4)}
    arm = {task: True for task in baseline}

    paired = paired_runs(tmp_path, baseline, arm)

    assert paired["ci95"] == [1.0, 1.0]
    assert paired["significant"] is True


def test_paired_difference_of_equal_arms_is_not_significant(tmp_path: Path) -> None:
    outcomes = {"task_001": True, "task_002": False, "task_003": True}

    paired = paired_runs(tmp_path, outcomes, outcomes)

    assert paired["ci95"] == [0.0, 0.0]
    assert paired["significant"] is False


def test_paired_difference_needs_two_tasks(tmp_path: Path) -> None:
    paired = paired_runs(tmp_path, {"task_001": False}, {"task_001": True})

    assert paired["tasks"] == 1
    assert paired["mean"] == 1.0
    assert paired["ci95"] is None
    assert paired["significant"] is None


def test_traces_match_when_tool_arguments_differ_only_in_order() -> None:
    left = [*OPENING, tool("check_availability", item_id="m1", services=["Hulu"])]
    right = [
        *OPENING,
        {
            "type": "tool_call",
            "name": "check_availability",
            "arguments": {"services": ["Hulu"], "item_id": "m1"},
            "result": "[]",
        },
    ]

    assert report.first_divergence(left, right) is None


@pytest.mark.parametrize(
    ("left", "right", "index", "source", "kinds"),
    [
        (
            [*OPENING, tool("search_catalog", query="comedy")],
            [*OPENING, tool("search_catalog", query="drama")],
            2,
            "agent",
            ["tool call", "tool call"],
        ),
        (
            [*OPENING, agent("Any genre?")],
            [*OPENING, tool("search_catalog", query="comedy")],
            2,
            "agent",
            ["agent text", "tool call"],
        ),
        (
            [*OPENING, agent("Any genre?"), user("Comedy.")],
            [*OPENING, agent("Any genre?"), user("A comedy, please.")],
            3,
            "simulator",
            ["simulator message", "simulator message"],
        ),
        (
            [*OPENING, agent("Any genre?"), user("Comedy.")],
            [*OPENING, agent("Any genre?")],
            3,
            "simulator",
            ["simulator message", "end"],
        ),
        (
            OPENING,
            [*OPENING, tool("search_catalog", query="comedy")],
            2,
            "agent",
            ["end", "tool call"],
        ),
    ],
)
def test_first_divergence_names_the_side(
    left: list[dict[str, Any]],
    right: list[dict[str, Any]],
    index: int,
    source: str,
    kinds: list[str],
) -> None:
    divergence = report.first_divergence(left, right)

    assert divergence is not None
    assert divergence["index"] == index
    assert divergence["source"] == source
    assert [event["kind"] for event in divergence["events"]] == kinds


def test_parity_counts_each_kind_of_divergence(tmp_path: Path) -> None:
    tasks = ["task_001", "task_002", "task_003", "task_004"]
    same = [*OPENING, tool("recommend", item_id="m1")]
    go_traces = {
        "task_001": same,
        "task_002": [*OPENING, agent("Any genre?"), user("Comedy.")],
        "task_003": [*OPENING, tool("search_catalog", query="comedy")],
        "task_004": same,
    }
    langgraph_traces = {
        "task_001": same,
        "task_002": [*OPENING, agent("Any genre?"), user("Drama.")],
        "task_003": [*OPENING, tool("search_catalog", query="family")],
    }
    records = [trial_line(task, 0) for task in tasks]
    for arm, traces in (("go", go_traces), ("langgraph", langgraph_traces)):
        write_run(tmp_path, arm, records, tasks=tasks, trials=1, traces=traces)
    left, right = report.discover_runs(tmp_path)

    result = report.parity(left, right)

    assert result["arms"] == ["go", "langgraph"]
    assert (result["tasks"], result["identical"], result["agent"]) == (4, 1, 1)
    assert (result["simulator"], result["missing"]) == (1, 1)
    statuses = {row["task"]: row["status"] for row in result["rows"]}
    assert statuses == {
        "task_001": "identical",
        "task_002": "simulator",
        "task_003": "agent",
        "task_004": "missing",
    }
    assert result["rows"][3]["missing"] == ["langgraph"]


def test_header_comes_from_the_manifests(tmp_path: Path) -> None:
    tasks = ["task_001"]
    records = [trial_line("task_001", 0)]
    write_run(tmp_path, "go", records, tasks=tasks, trials=1)
    write_run(
        tmp_path,
        "go-ask",
        records,
        tasks=tasks,
        trials=2,
        finished=False,
        started_at="2026-12-03T20:00:00+00:00",
    )

    head = report.header(report.discover_runs(tmp_path))
    line = report.header_line(head)

    assert head["agent_models"] == ["ollama_chat/qwen3:8b"]
    assert head["started_at"] == "2026-12-03T20:00:00+00:00"
    assert head["finished_at"] is None
    assert head["unfinished_arms"] == ["go-ask"]
    assert "Local models: qwen3:8b agent, gemma3:12b simulator." in line
    assert "τ-Rec d3344e6, CineMatch 3500f8b." in line
    assert "no summary.json yet for go-ask" in line
    assert line.endswith("Not comparable with the τ-Rec leaderboard.")


def test_main_prints_markdown_and_writes_json(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    results = tmp_path / "full"
    tasks = ["task_001", "task_002", "task_003"]
    events = {task: [*OPENING, tool("recommend", item_id="m1")] for task in tasks}
    passing = [trial_line(task, 0, turns=["terminal"]) for task in tasks]
    for arm in ("langgraph", "go", "stock"):
        write_run(
            results,
            arm,
            passing,
            tasks=tasks,
            trials=1,
            traces=events,
            directory=f"{arm}-run",
        )
    out = tmp_path / "report.json"

    report.main([str(results), "--json", str(out)])

    markdown = capsys.readouterr().out
    saved = json.loads(out.read_text())
    assert list(saved["arms"]) == ["stock", "go", "langgraph"]
    assert saved["paired"]["arms"]["langgraph"]["significant"] is False
    assert saved["parity"]["identical"] == 3
    assert markdown.startswith("# τ-Rec results: full\n")
    for heading in (
        "## Arms",
        "## Cost per trial",
        "## Why trials fail",
        "## Bridge turns",
        "## Paired pass^1 against go",
        "## Parity: go and langgraph, trial 0",
    ):
        assert heading in markdown
    assert "## Clarify policy" not in markdown
    assert "| langgraph | 3 | +0.000 | [+0.000, +0.000] | not significant |" in markdown
    assert "3 tasks: 3 identical" in markdown


def test_missing_baseline_and_parity_arm_are_reported(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    write_run(
        tmp_path, "stock", [trial_line("task_001", 0)], tasks=["task_001"], trials=1
    )

    report.main([str(tmp_path), "--baseline", "go-ask"])

    markdown = capsys.readouterr().out
    assert "No go-ask run in this directory." in markdown
    assert "Needs runs of both go and langgraph." in markdown


def test_two_runs_of_one_arm_are_refused(tmp_path: Path) -> None:
    for directory in ("go-a", "go-b"):
        write_run(
            tmp_path,
            "go",
            [trial_line("task_001", 0)],
            tasks=["task_001"],
            trials=1,
            directory=directory,
        )

    with pytest.raises(SystemExit, match="go: go-a, go-b"):
        report.discover_runs(tmp_path)


def test_directory_without_runs_is_refused(tmp_path: Path) -> None:
    with pytest.raises(SystemExit, match="no runs"):
        report.discover_runs(tmp_path)
