"""README results rendering."""

import json
from pathlib import Path

import pytest

from cinematch_research.report import (
    END_MARKER,
    SASREC_END_MARKER,
    SASREC_START_MARKER,
    START_MARKER,
    latest_results,
    render_results,
    render_sasrec,
    update_readme,
)


def interval(estimate: float) -> dict[str, float]:
    return {"estimate": estimate, "low": estimate - 0.01, "high": estimate + 0.01}


def experiment(name: str, run_date: str, recall: float) -> dict:
    metrics = {
        "recall@10": interval(recall),
        "ndcg@10": interval(0.2),
        "recall@50": interval(0.4),
        "coverage@10": {"estimate": 0.5},
        "popularity_pct@10": interval(80.0),
    }
    evaluation = {"users": 1200, "models": {"popularity": metrics}}
    return {
        "config": name,
        "date": run_date,
        "test": {"main": evaluation, "onboarding": evaluation, "cold": evaluation},
        "regime": {
            "test": {
                "items": 556,
                "users": 157428,
                "interactions": 4295251,
                "density": 0.049,
                "median_history_length": 50.0,
                "main_targets": 100,
                "main_cold_targets": 25,
            }
        },
        "tuning": {
            "ease": {"selected_lambda": 100.0},
            "ease_top20": {"selected_lambda": 250.0},
        },
        "runtime": {"total_seconds": 5.0},
        "peak_memory_gb": 3.4,
        "hardware": {"cpu": "Test CPU", "memory_gb": 24.0},
    }


def test_latest_results_keeps_the_newest_file_per_config(tmp_path: Path):
    for run_date, recall in (("2026-11-30", 0.1), ("2026-12-02", 0.3)):
        (tmp_path / f"ucm-{run_date}.json").write_text(
            json.dumps(experiment("ucm", run_date, recall))
        )
    (tmp_path / "catalog_overlap.json").write_text("{}")
    newest = latest_results(tmp_path)
    assert list(newest) == ["ucm"]
    assert newest["ucm"]["date"] == "2026-12-02"


def test_rendered_tables_show_intervals_and_cold_share():
    markdown = render_results({"ucm": experiment("ucm", "2026-12-02", 0.25)})
    assert "| ucm | main | 1,200 | Popularity | 0.250 [0.240, 0.260] |" in markdown
    assert "| 0.400 [0.390, 0.410] | 0.500 | 80.0 |" in markdown
    assert "25 (25.0%)" in markdown
    assert "100 / 250" in markdown


def test_update_readme_replaces_only_the_marked_section(tmp_path: Path):
    readme = tmp_path / "README.md"
    readme.write_text(f"intro\n{START_MARKER}\nold\n{END_MARKER}\noutro\n")
    update_readme(readme, "new table")
    assert (
        readme.read_text() == f"intro\n{START_MARKER}\nnew table\n{END_MARKER}\noutro\n"
    )
    readme.write_text("no markers")
    with pytest.raises(ValueError):
        update_readme(readme, "new table")


def test_update_readme_leaves_the_other_section_alone(tmp_path: Path):
    readme = tmp_path / "README.md"
    readme.write_text(
        f"{START_MARKER}\nbaseline\n{END_MARKER}\n"
        f"{SASREC_START_MARKER}\nold\n{SASREC_END_MARKER}\n"
    )
    update_readme(readme, "sasrec", SASREC_START_MARKER, SASREC_END_MARKER)
    assert readme.read_text() == (
        f"{START_MARKER}\nbaseline\n{END_MARKER}\n"
        f"{SASREC_START_MARKER}\nsasrec\n{SASREC_END_MARKER}\n"
    )


def sasrec_experiment(run_date: str, low: float) -> dict:
    metrics = {
        "recall@10": interval(0.22),
        "ndcg@10": interval(0.18),
        "recall@50": interval(0.47),
    }
    difference = {"estimate": 0.01, "low": low, "high": 0.02}
    differences = {
        f"{model} - {reference}": {"recall@10": difference, "ndcg@10": difference}
        for model in ("sasrec", "sasrec_seed1", "sasrec_seed2", "sasrec_seed3")
        for reference in ("ease", "ease_top20")
    }
    evaluation = {
        "users": 4126,
        "models": {name: metrics for name in ("ease", "ease_top20", "sasrec")},
        "paired_differences": differences,
    }
    return {
        "kind": "sasrec",
        "config": "sasrec-ucm",
        "date": run_date,
        "settings": {"seeds": [1, 2, 3]},
        "test": {"main": evaluation, "onboarding": evaluation},
        "sasrec_tuning": {
            "selected": {
                "learning_rate": 0.001,
                "dropout": 0.3,
                "best_epoch": 12,
                "validation_ndcg@10": 0.1712,
            }
        },
        "refit": {"training_windows": 170000},
        "gate": {"passes": low > 0},
        "runtime": {"total_seconds": 7200.0},
        "hardware": {
            "cpu": "Test CPU",
            "memory_gb": 24.0,
            "torch": "2.15.0",
            "device": "mps",
        },
    }


def test_latest_results_keeps_baseline_and_sasrec_files_apart(tmp_path: Path):
    (tmp_path / "ucm-2026-12-02.json").write_text(
        json.dumps(experiment("ucm", "2026-12-02", 0.2))
    )
    (tmp_path / "sasrec-ucm-2026-12-03.json").write_text(
        json.dumps(sasrec_experiment("2026-12-03", 0.004))
    )
    assert list(latest_results(tmp_path)) == ["ucm"]
    assert list(latest_results(tmp_path, kind="sasrec")) == ["sasrec-ucm"]


def test_sasrec_tables_show_paired_differences_and_the_gate():
    markdown = render_sasrec({"sasrec-ucm": sasrec_experiment("2026-12-03", 0.004)})
    assert "| sasrec-ucm | main | 4,126 | SASRec | 0.220 [0.210, 0.230] |" in markdown
    assert (
        "| sasrec-ucm | main | SASRec - EASE top-20 | +0.010 [+0.004, +0.020] |"
        in markdown
    )
    assert "+0.010, +0.010, +0.010" in markdown
    assert "| sasrec-ucm | 170,000 | 0.001 | 0.3 | 12 | 0.1712 | passes |" in markdown
    failing = render_sasrec({"sasrec-ucm": sasrec_experiment("2026-12-03", -0.002)})
    assert "| 0.1712 | fails |" in failing
    assert render_sasrec({}) == "No SASRec result files yet."
