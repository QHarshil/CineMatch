"""Rewrite the README results tables from the newest result file per config.

python -m cinematch_research.report
"""

import json
from pathlib import Path

from cinematch_research import paths

README_PATH = paths.RESEARCH_ROOT / "README.md"
START_MARKER = "<!-- results:start -->"
END_MARKER = "<!-- results:end -->"
CONFIG_ORDER = ("ucm", "ucm-masked", "u20k", "u20k-masked")
SLICE_ORDER = ("main", "onboarding", "cold")
MODEL_LABELS = {
    "popularity": "Popularity",
    "ease": "EASE",
    "ease_top20": "EASE top-20",
}
INTERVAL_COLUMNS = (
    ("recall@10", "Recall@10"),
    ("ndcg@10", "NDCG@10"),
    ("recall@50", "Recall@50"),
)


def latest_results(results_dir: Path) -> dict[str, dict]:
    """Newest result file per config, keyed by config name."""
    newest: dict[str, dict] = {}
    for result_path in sorted(results_dir.glob("*-????-??-??.json")):
        experiment = json.loads(result_path.read_text(encoding="utf-8"))
        name = experiment["config"]
        if name not in newest or experiment["date"] >= newest[name]["date"]:
            newest[name] = experiment
    return newest


def _ordered(experiments: dict[str, dict]) -> list[dict]:
    known = [experiments[name] for name in CONFIG_ORDER if name in experiments]
    extra = [experiments[name] for name in sorted(set(experiments) - set(CONFIG_ORDER))]
    return known + extra


def _interval(interval: dict) -> str:
    return f"{interval['estimate']:.3f} [{interval['low']:.3f}, {interval['high']:.3f}]"


def metrics_table(experiments: dict[str, dict]) -> str:
    """Markdown table of test metrics with 95% CIs."""
    header = ["Config", "Slice", "Users", "Model"]
    header += [label for _, label in INTERVAL_COLUMNS]
    header += ["Coverage@10", "Pop. pct@10"]
    lines = ["| " + " | ".join(header) + " |", "|" + "---|" * len(header)]
    for experiment in _ordered(experiments):
        for slice_name in SLICE_ORDER:
            evaluation = experiment["test"][slice_name]
            for model_name, label in MODEL_LABELS.items():
                if model_name not in evaluation["models"]:
                    continue
                metrics = evaluation["models"][model_name]
                cells = [
                    experiment["config"],
                    slice_name,
                    f"{evaluation['users']:,}",
                    label,
                ]
                cells += [_interval(metrics[key]) for key, _ in INTERVAL_COLUMNS]
                cells.append(f"{metrics['coverage@10']['estimate']:.3f}")
                cells.append(f"{metrics['popularity_pct@10']['estimate']:.1f}")
                lines.append("| " + " | ".join(cells) + " |")
    return "\n".join(lines)


def regime_table(experiments: dict[str, dict]) -> str:
    """Markdown table describing the data each test run fit and scored."""
    header = [
        "Config",
        "Items",
        "Training users",
        "Interactions",
        "Density",
        "Median history",
        "Main targets",
        "Cold targets",
        "Lambda (EASE / top-20)",
    ]
    lines = ["| " + " | ".join(header) + " |", "|" + "---|" * len(header)]
    for experiment in _ordered(experiments):
        regime = experiment["regime"]["test"]
        tuning = experiment["tuning"]
        cold_share = regime["main_cold_targets"] / max(regime["main_targets"], 1)
        cells = [
            experiment["config"],
            f"{regime['items']:,}",
            f"{regime['users']:,}",
            f"{regime['interactions']:,}",
            f"{regime['density']:.4f}",
            f"{regime['median_history_length']:.0f}",
            f"{regime['main_targets']:,}",
            f"{regime['main_cold_targets']:,} ({cold_share:.1%})",
            f"{tuning['ease']['selected_lambda']:g} / "
            f"{tuning['ease_top20']['selected_lambda']:g}",
        ]
        lines.append("| " + " | ".join(cells) + " |")
    return "\n".join(lines)


def render_results(experiments: dict[str, dict]) -> str:
    """Both tables plus the run details, ready to sit between the markers."""
    if not experiments:
        return "No result files yet."
    newest = max(experiment["date"] for experiment in experiments.values())
    hardware = next(iter(experiments.values()))["hardware"]
    runs = ", ".join(
        f"{experiment['config']} {experiment['runtime']['total_seconds']:.0f}s / "
        f"{experiment['peak_memory_gb']:.1f} GB"
        for experiment in _ordered(experiments)
    )
    return "\n\n".join(
        [
            "Test window metrics. Recall and NDCG show 95% user-bootstrap "
            "intervals; coverage and popularity percentile are point estimates. "
            f"Generated "
            f"{newest} on {hardware['cpu']} ({hardware['memory_gb']:g} GB) by "
            "`python -m cinematch_research.report`.",
            metrics_table(experiments),
            regime_table(experiments),
            f"Runtime and peak memory per config: {runs}.",
        ]
    )


def update_readme(readme_path: Path, results_markdown: str) -> None:
    """Replace the text between the results markers in the README."""
    readme = readme_path.read_text(encoding="utf-8")
    before, start, rest = readme.partition(START_MARKER)
    _, end, after = rest.partition(END_MARKER)
    if not start or not end:
        raise ValueError(f"{readme_path} lacks the results markers")
    readme_path.write_text(
        f"{before}{START_MARKER}\n{results_markdown}\n{END_MARKER}{after}",
        encoding="utf-8",
    )


def main() -> None:
    """Regenerate the README results section."""
    update_readme(README_PATH, render_results(latest_results(paths.RESULTS_DIR)))
    print(f"updated {README_PATH}")


if __name__ == "__main__":
    main()
