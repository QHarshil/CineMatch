"""README results rendering."""

import json
from pathlib import Path

import pytest

from cinematch_research.report import (
    END_MARKER,
    START_MARKER,
    latest_results,
    render_results,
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
