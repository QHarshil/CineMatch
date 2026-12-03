"""Rewrite the README results tables from the newest result file per config.

python -m cinematch_research.report
"""

import json
from pathlib import Path

from cinematch_research import paths

README_PATH = paths.RESEARCH_ROOT / "README.md"
START_MARKER = "<!-- results:start -->"
END_MARKER = "<!-- results:end -->"
SASREC_START_MARKER = "<!-- sasrec:start -->"
SASREC_END_MARKER = "<!-- sasrec:end -->"
BASELINE_KIND = "baseline"
SASREC_KIND = "sasrec"
CONFIG_ORDER = ("ucm", "ucm-masked", "u20k", "u20k-masked")
SASREC_CONFIG_ORDER = ("sasrec-ucm", "sasrec-u20k")
SLICE_ORDER = ("main", "onboarding", "cold")
SASREC_SLICES = ("main", "onboarding")
MODEL_LABELS = {
    "popularity": "Popularity",
    "ease": "EASE",
    "ease_top20": "EASE top-20",
}
SASREC_MODEL_LABELS = {
    "ease": "EASE",
    "ease_top20": "EASE top-20",
    "sasrec": "SASRec",
}
SASREC_REFERENCES = (("ease", "EASE"), ("ease_top20", "EASE top-20"))
INTERVAL_COLUMNS = (
    ("recall@10", "Recall@10"),
    ("ndcg@10", "NDCG@10"),
    ("recall@50", "Recall@50"),
)


def latest_results(results_dir: Path, kind: str = BASELINE_KIND) -> dict[str, dict]:
    """Newest result file per config of one kind, keyed by config name.

    Baseline files carry no ``kind``; SASRec files say ``"sasrec"``.
    """
    newest: dict[str, dict] = {}
    for result_path in sorted(results_dir.glob("*-????-??-??.json")):
        experiment = json.loads(result_path.read_text(encoding="utf-8"))
        if experiment.get("kind", BASELINE_KIND) != kind:
            continue
        name = experiment["config"]
        if name not in newest or experiment["date"] >= newest[name]["date"]:
            newest[name] = experiment
    return newest


def _ordered(
    experiments: dict[str, dict], order: tuple[str, ...] = CONFIG_ORDER
) -> list[dict]:
    known = [experiments[name] for name in order if name in experiments]
    extra = [experiments[name] for name in sorted(set(experiments) - set(order))]
    return known + extra


def _interval(interval: dict) -> str:
    return f"{interval['estimate']:.3f} [{interval['low']:.3f}, {interval['high']:.3f}]"


def _signed_interval(interval: dict) -> str:
    return (
        f"{interval['estimate']:+.3f} [{interval['low']:+.3f}, {interval['high']:+.3f}]"
    )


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


def sasrec_metrics_table(experiments: dict[str, dict]) -> str:
    """Markdown table of SASRec and its EASE references with 95% CIs."""
    header = ["Config", "Slice", "Users", "Model"]
    header += [label for _, label in INTERVAL_COLUMNS]
    lines = ["| " + " | ".join(header) + " |", "|" + "---|" * len(header)]
    for experiment in _ordered(experiments, SASREC_CONFIG_ORDER):
        for slice_name in SASREC_SLICES:
            evaluation = experiment["test"][slice_name]
            for model_name, label in SASREC_MODEL_LABELS.items():
                metrics = evaluation["models"][model_name]
                cells = [
                    experiment["config"],
                    slice_name,
                    f"{evaluation['users']:,}",
                    label,
                ]
                cells += [_interval(metrics[key]) for key, _ in INTERVAL_COLUMNS]
                lines.append("| " + " | ".join(cells) + " |")
    return "\n".join(lines)


def sasrec_difference_table(experiments: dict[str, dict]) -> str:
    """Paired differences of SASRec against each EASE reference."""
    header = ["Config", "Slice", "Comparison", "Recall@10", "NDCG@10"]
    header.append("NDCG@10 per seed")
    lines = ["| " + " | ".join(header) + " |", "|" + "---|" * len(header)]
    for experiment in _ordered(experiments, SASREC_CONFIG_ORDER):
        seeds = experiment["settings"]["seeds"]
        for slice_name in SASREC_SLICES:
            differences = experiment["test"][slice_name]["paired_differences"]
            for reference, label in SASREC_REFERENCES:
                pooled = differences[f"sasrec - {reference}"]
                per_seed = ", ".join(
                    f"{differences[f'sasrec_seed{seed} - {reference}']['ndcg@10']['estimate']:+.3f}"
                    for seed in seeds
                )
                cells = [
                    experiment["config"],
                    slice_name,
                    f"SASRec - {label}",
                    _signed_interval(pooled["recall@10"]),
                    _signed_interval(pooled["ndcg@10"]),
                    per_seed,
                ]
                lines.append("| " + " | ".join(cells) + " |")
    return "\n".join(lines)


def sasrec_tuning_table(experiments: dict[str, dict]) -> str:
    """What each SASRec run picked on the tuning phase and the serving gate."""
    header = [
        "Config",
        "Training windows",
        "Learning rate",
        "Dropout",
        "Epochs",
        "Validation NDCG@10",
        "Gate",
    ]
    lines = ["| " + " | ".join(header) + " |", "|" + "---|" * len(header)]
    for experiment in _ordered(experiments, SASREC_CONFIG_ORDER):
        selected = experiment["sasrec_tuning"]["selected"]
        gate = experiment["gate"]
        cells = [
            experiment["config"],
            f"{experiment['refit']['training_windows']:,}",
            f"{selected['learning_rate']:g}",
            f"{selected['dropout']:g}",
            str(selected["best_epoch"]),
            f"{selected['validation_ndcg@10']:.4f}",
            "passes" if gate["passes"] else "fails",
        ]
        lines.append("| " + " | ".join(cells) + " |")
    return "\n".join(lines)


def render_sasrec(experiments: dict[str, dict]) -> str:
    """The SASRec tables plus run details, ready to sit between its markers."""
    if not experiments:
        return "No SASRec result files yet."
    newest = max(experiment["date"] for experiment in experiments.values())
    hardware = next(iter(experiments.values()))["hardware"]
    runs = ", ".join(
        f"{experiment['config']} {experiment['runtime']['total_seconds'] / 3600:.1f} h"
        for experiment in _ordered(experiments, SASREC_CONFIG_ORDER)
    )
    return "\n\n".join(
        [
            "Test window metrics. SASRec is the per-user mean over its seeds; "
            "differences are paired over the same users and resamples. "
            f"Generated {newest} on {hardware['cpu']} with torch "
            f"{hardware['torch']} on {hardware['device']} by "
            "`python -m cinematch_research.report`.",
            sasrec_metrics_table(experiments),
            sasrec_difference_table(experiments),
            sasrec_tuning_table(experiments),
            f"Runtime per config, tuning included: {runs}.",
        ]
    )


def update_readme(
    readme_path: Path,
    results_markdown: str,
    start_marker: str = START_MARKER,
    end_marker: str = END_MARKER,
) -> None:
    """Replace the text between one pair of markers in the README."""
    readme = readme_path.read_text(encoding="utf-8")
    before, start, rest = readme.partition(start_marker)
    _, end, after = rest.partition(end_marker)
    if not start or not end:
        raise ValueError(f"{readme_path} lacks the {start_marker} markers")
    readme_path.write_text(
        f"{before}{start_marker}\n{results_markdown}\n{end_marker}{after}",
        encoding="utf-8",
    )


def main() -> None:
    """Regenerate the README baseline and SASRec results sections."""
    update_readme(README_PATH, render_results(latest_results(paths.RESULTS_DIR)))
    update_readme(
        README_PATH,
        render_sasrec(latest_results(paths.RESULTS_DIR, kind=SASREC_KIND)),
        SASREC_START_MARKER,
        SASREC_END_MARKER,
    )
    print(f"updated {README_PATH}")


if __name__ == "__main__":
    main()
