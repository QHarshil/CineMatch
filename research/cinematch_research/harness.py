"""Run the baselines on one experiment config and write a results JSON.

For each config the harness builds the tuning and test splits, picks the EASE
penalty on the validation window, refits every model on train plus
validation, ranks the full catalog for each test user, removes titles they
already rated and scores the top 50.

    python -m cinematch_research.harness configs/u20k.toml [configs/ucm.toml ...]

Results land in ``results/<config>-<date>.json`` with the git commit, the
hardware, the runtime and the peak memory of the run.
"""

import argparse
import json
import os
import platform
import resource
import subprocess
import sys
import time
import tomllib
from dataclasses import dataclass
from datetime import date
from pathlib import Path
from typing import Protocol

import numpy as np
from scipy import sparse

from cinematch_research import paths
from cinematch_research.bootstrap import paired_difference_ci, percentile_ci
from cinematch_research.data.split import (
    EvaluationSlice,
    PhaseSplit,
    RaggedItems,
    SplitInputs,
    build_phase_split,
    load_split_inputs,
    select_universe,
    split_phases,
)
from cinematch_research.metrics import (
    coverage_at_k,
    mean_popularity_percentile,
    ndcg_at_k,
    popularity_percentiles,
    recall_at_k,
)
from cinematch_research.models.ease import (
    EaseModel,
    ease_weights,
    gram_matrix,
    is_interior,
    prune_to_top_neighbors,
    select_lambda,
)
from cinematch_research.models.popularity import PopularityModel
from cinematch_research.ranking import top_k_indices

SELECTION_METRIC = "ndcg@10"
PAIRED_COMPARISONS = (("ease", "popularity"), ("ease_top20", "ease"))
PAIRED_METRICS = ("recall@10", "ndcg@10")


class Scorer(Protocol):
    """Anything that turns a batch of histories into item scores.

    Models get binary ``(users, items)`` rows, unless they set
    ``reads_sequences``, in which case they get the time-ordered lists.
    """

    def score(self, histories: sparse.csr_matrix | RaggedItems) -> np.ndarray:
        """Return a writable ``(users, items)`` score array."""


@dataclass(frozen=True)
class ExperimentConfig:
    """One experiment: universe, split dates, model settings and seed."""

    name: str
    universe: str
    mask_recent: bool
    seed: int
    validation_start: date
    test_start: date
    top_n: int
    bootstrap_resamples: int
    batch_size: int
    popularity_window_days: int
    ease_lambdas: tuple[float, ...]
    top20_lambdas: tuple[float, ...]
    top20_neighbors: int

    @classmethod
    def from_toml(cls, path: Path) -> "ExperimentConfig":
        """Read a config file from ``configs/``."""
        settings = tomllib.loads(path.read_text(encoding="utf-8"))
        models = settings["models"]
        return cls(
            name=settings["name"],
            universe=settings["universe"],
            mask_recent=bool(settings["mask_recent"]),
            seed=int(settings["seed"]),
            validation_start=settings["split"]["validation_start"],
            test_start=settings["split"]["test_start"],
            top_n=int(settings["evaluation"]["top_n"]),
            bootstrap_resamples=int(settings["evaluation"]["bootstrap_resamples"]),
            batch_size=int(settings["evaluation"]["batch_size"]),
            popularity_window_days=int(models["popularity"]["window_days"]),
            ease_lambdas=tuple(float(l2) for l2 in models["ease"]["lambdas"]),
            top20_lambdas=tuple(float(l2) for l2 in models["ease_top20"]["lambdas"]),
            top20_neighbors=int(models["ease_top20"]["neighbors"]),
        )

    def describe(self) -> dict:
        """Return the settings as JSON-friendly values."""
        return {
            "universe": self.universe,
            "mask_recent": self.mask_recent,
            "seed": self.seed,
            "validation_start": self.validation_start.isoformat(),
            "test_start": self.test_start.isoformat(),
            "top_n": self.top_n,
            "bootstrap_resamples": self.bootstrap_resamples,
            "popularity_window_days": self.popularity_window_days,
            "ease_lambdas": list(self.ease_lambdas),
            "ease_top20_lambdas": list(self.top20_lambdas),
            "ease_top20_neighbors": self.top20_neighbors,
        }


def rank_slice(
    model: Scorer,
    evaluation: EvaluationSlice,
    n_items: int,
    top_n: int,
    batch_size: int,
) -> np.ndarray:
    """Rank the full catalog for every user in a slice, minus their exclusions."""
    reads_sequences = getattr(model, "reads_sequences", False)
    histories = (
        evaluation.histories
        if reads_sequences
        else evaluation.histories.to_csr(n_items)
    )
    ranked = np.full((len(evaluation), top_n), -1, dtype=np.int32)
    for start in range(0, len(evaluation), batch_size):
        stop = min(start + batch_size, len(evaluation))
        batch = (
            histories.rows(start, stop) if reads_sequences else histories[start:stop]
        )
        scores = model.score(batch)
        offsets = evaluation.exclusions.offsets
        excluded = evaluation.exclusions.items[offsets[start] : offsets[stop]]
        rows = np.repeat(
            np.arange(stop - start), evaluation.exclusions.lengths()[start:stop]
        )
        scores[rows, excluded] = -np.inf
        ranked[start:stop] = top_k_indices(scores, top_n)
    return ranked


def per_user_metrics(
    ranked: np.ndarray,
    evaluation: EvaluationSlice,
    item_percentiles: np.ndarray | None = None,
) -> dict[str, np.ndarray]:
    """Recall and NDCG for every user in the slice.

    Recall at the full list length is added when the lists are longer than
    10, and the popularity percentile when ``item_percentiles`` is given.
    """
    top_n = ranked.shape[1]
    metric_names = ["recall@10", "ndcg@10"]
    if top_n > 10:
        metric_names.append(f"recall@{top_n}")
    if item_percentiles is not None:
        metric_names.append("popularity_pct@10")
    per_user = {name: np.zeros(len(evaluation)) for name in metric_names}
    for row in range(len(evaluation)):
        ranked_ids = ranked[row][ranked[row] >= 0]
        targets = evaluation.targets.row(row)
        per_user["recall@10"][row] = recall_at_k(ranked_ids, targets, 10)
        per_user["ndcg@10"][row] = ndcg_at_k(ranked_ids, targets, 10)
        if top_n > 10:
            per_user[f"recall@{top_n}"][row] = recall_at_k(ranked_ids, targets, top_n)
        if item_percentiles is not None:
            per_user["popularity_pct@10"][row] = mean_popularity_percentile(
                ranked_ids[:10], item_percentiles
            )
    return per_user


def summarise_slice(
    rankings: dict[str, np.ndarray],
    evaluation: EvaluationSlice,
    phase_split: PhaseSplit,
    item_percentiles: np.ndarray,
    config: ExperimentConfig,
) -> dict:
    """Metrics with bootstrap CIs per model, plus paired model differences."""
    summary = {
        "users": len(evaluation),
        "targets": int(evaluation.targets.items.size),
        "cold_targets": int(phase_split.cold_items[evaluation.targets.items].sum()),
        "models": {},
        "paired_differences": {},
    }
    if len(evaluation) == 0:
        return summary
    resampling = {"n_resamples": config.bootstrap_resamples, "seed": config.seed}
    per_model = {}
    for model_name, ranked in rankings.items():
        per_user = per_user_metrics(ranked, evaluation, item_percentiles)
        per_model[model_name] = per_user
        model_summary = {
            name: percentile_ci(values, **resampling).to_dict()
            for name, values in per_user.items()
        }
        # Coverage is a set statistic with no valid percentile interval; see
        # the bootstrap module.
        model_summary["coverage@10"] = {
            "estimate": coverage_at_k(ranked[:, :10], phase_split.n_items)
        }
        summary["models"][model_name] = model_summary
    for first, second in PAIRED_COMPARISONS:
        if first in per_model and second in per_model:
            summary["paired_differences"][f"{first} - {second}"] = {
                name: paired_difference_ci(
                    per_model[first][name], per_model[second][name], **resampling
                ).to_dict()
                for name in PAIRED_METRICS
            }
    return summary


def mean_validation_metrics(
    model: Scorer, phase_split: PhaseSplit, config: ExperimentConfig
) -> dict[str, float]:
    """Mean Recall@10 and NDCG@10 on the tuning phase's main slice."""
    main = phase_split.slices["main"]
    if len(main) == 0:
        raise ValueError("the validation window has no main-slice users to tune on")
    ranked = rank_slice(model, main, phase_split.n_items, 10, config.batch_size)
    per_user = per_user_metrics(ranked, main)
    return {name: float(per_user[name].mean()) for name in ("recall@10", "ndcg@10")}


def tune_ease(phase_split: PhaseSplit, config: ExperimentConfig) -> dict:
    """Score every penalty on validation for full EASE and the top-20 variant."""
    gram = gram_matrix(phase_split.training_matrix)
    validation = {"ease": {}, "ease_top20": {}}
    for l2 in sorted(set(config.ease_lambdas) | set(config.top20_lambdas)):
        weights = ease_weights(gram, l2)
        if l2 in config.ease_lambdas:
            validation["ease"][l2] = mean_validation_metrics(
                EaseModel(weights), phase_split, config
            )
        if l2 in config.top20_lambdas:
            pruned = prune_to_top_neighbors(weights, config.top20_neighbors)
            validation["ease_top20"][l2] = mean_validation_metrics(
                EaseModel(pruned), phase_split, config
            )
        del weights
    tuning = {}
    for variant, grid in (
        ("ease", config.ease_lambdas),
        ("ease_top20", config.top20_lambdas),
    ):
        best, _ = select_lambda(
            grid, lambda l2: validation[variant][l2][SELECTION_METRIC]
        )
        interior = is_interior(grid, best)
        if not interior:
            print(
                f"warning: {config.name} {variant} picked lambda {best:g} at the "
                f"edge of its grid {min(grid):g} to {max(grid):g}",
                file=sys.stderr,
            )
        tuning[variant] = {
            "selected_lambda": best,
            "interior": interior,
            "validation": {str(l2): validation[variant][l2] for l2 in grid},
        }
    return tuning


def fit_test_models(
    phase_split: PhaseSplit, config: ExperimentConfig, tuning: dict
) -> dict[str, Scorer]:
    """Refit popularity and both EASE variants on the test phase's training data."""
    models: dict[str, Scorer] = {
        "popularity": PopularityModel.fit(
            phase_split.positive_items,
            phase_split.positive_timestamps,
            phase_split.phase.cutoff,
            phase_split.n_items,
            config.popularity_window_days,
        )
    }
    gram = gram_matrix(phase_split.training_matrix)
    ease_l2 = tuning["ease"]["selected_lambda"]
    top20_l2 = tuning["ease_top20"]["selected_lambda"]
    # The pruned model is built first so its dense weights are freed before
    # the full model's solve; at most three dense matrices exist at once.
    if top20_l2 != ease_l2:
        pruned = prune_to_top_neighbors(
            ease_weights(gram, top20_l2), config.top20_neighbors
        )
    weights = ease_weights(gram, ease_l2)
    del gram
    if top20_l2 == ease_l2:
        pruned = prune_to_top_neighbors(weights, config.top20_neighbors)
    models["ease"] = EaseModel(weights)
    models["ease_top20"] = EaseModel(pruned)
    return models


def build_splits(
    inputs: SplitInputs, config: ExperimentConfig
) -> tuple[PhaseSplit, PhaseSplit]:
    """Build the tuning and test splits for a config."""
    built = []
    for phase in split_phases(config.validation_start, config.test_start):
        universe_ids = select_universe(
            inputs.ratings, config.universe, phase, inputs.cinematch_movie_ids
        )
        built.append(
            build_phase_split(
                inputs.ratings,
                phase,
                universe_ids,
                inputs.release_year_by_movie,
                config.mask_recent,
            )
        )
    return built[0], built[1]


def run_experiment(config: ExperimentConfig, inputs: SplitInputs) -> dict:
    """Tune, refit and evaluate every model for one config."""
    timings = {}
    started = time.perf_counter()
    tuning_split, test_split = build_splits(inputs, config)
    timings["split_seconds"] = time.perf_counter() - started

    stage_start = time.perf_counter()
    tuning = tune_ease(tuning_split, config)
    timings["tuning_seconds"] = time.perf_counter() - stage_start

    stage_start = time.perf_counter()
    models = fit_test_models(test_split, config, tuning)
    timings["test_fit_seconds"] = time.perf_counter() - stage_start

    stage_start = time.perf_counter()
    item_percentiles = popularity_percentiles(
        np.bincount(test_split.positive_items, minlength=test_split.n_items)
    )
    slices = {}
    for slice_name, evaluation in test_split.slices.items():
        rankings = {
            model_name: rank_slice(
                model, evaluation, test_split.n_items, config.top_n, config.batch_size
            )
            for model_name, model in models.items()
        }
        slices[slice_name] = summarise_slice(
            rankings, evaluation, test_split, item_percentiles, config
        )
    timings["test_evaluation_seconds"] = time.perf_counter() - stage_start
    timings["total_seconds"] = time.perf_counter() - started

    return {
        "config": config.name,
        "settings": config.describe(),
        "regime": {"tuning": tuning_split.regime(), "test": test_split.regime()},
        "tuning": tuning,
        "test": slices,
        "runtime": {name: round(seconds, 1) for name, seconds in timings.items()},
    }


def _sysctl(name: str) -> str | None:
    try:
        completed = subprocess.run(
            ["sysctl", "-n", name], capture_output=True, text=True, check=True
        )
    except (OSError, subprocess.CalledProcessError):
        return None
    return completed.stdout.strip() or None


def hardware_report() -> dict:
    """CPU model and installed memory, from sysctl on macOS."""
    memory = _sysctl("hw.memsize")
    if memory is None:
        memory = str(os.sysconf("SC_PAGE_SIZE") * os.sysconf("SC_PHYS_PAGES"))
    return {
        "cpu": _sysctl("machdep.cpu.brand_string") or platform.processor(),
        "memory_gb": round(int(memory) / 2**30, 1),
        "platform": platform.platform(),
        "python": platform.python_version(),
    }


CODE_PATHS = ("research/cinematch_research", "research/configs")


def git_state() -> dict:
    """Current commit, the tree ids of the code, and whether the code differs.

    Result files are left out of the check, so earlier runs in the same
    session do not mark later ones as dirty. The tree ids stay valid when a
    results file is added to the commit afterwards: any commit whose package
    and configs have these ids ran the same code.
    """

    def git(*args: str) -> str:
        return subprocess.run(
            ["git", *args],
            cwd=paths.REPO_ROOT,
            capture_output=True,
            text=True,
            check=True,
        ).stdout.strip()

    return {
        "commit": git("rev-parse", "HEAD"),
        "code_trees": {path: git("rev-parse", f"HEAD:{path}") for path in CODE_PATHS},
        "code_dirty": bool(git("status", "--porcelain", "--", *CODE_PATHS)),
    }


def peak_memory_gb() -> float:
    """Peak resident memory of this process so far."""
    peak = resource.getrusage(resource.RUSAGE_SELF).ru_maxrss
    # macOS reports bytes, Linux reports kilobytes.
    scale = 1 if sys.platform == "darwin" else 1024
    return round(peak * scale / 2**30, 2)


def main() -> None:
    """Run each config given on the command line and write its results file."""
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("configs", nargs="+", type=Path)
    args = parser.parse_args()
    inputs = load_split_inputs()
    for config_path in args.configs:
        config = ExperimentConfig.from_toml(config_path)
        report = {
            **run_experiment(config, inputs),
            "date": date.today().isoformat(),
            "git": git_state(),
            "hardware": hardware_report(),
            "peak_memory_gb": peak_memory_gb(),
        }
        paths.RESULTS_DIR.mkdir(parents=True, exist_ok=True)
        output = paths.RESULTS_DIR / f"{config.name}-{report['date']}.json"
        output.write_text(json.dumps(report, indent=2) + "\n")
        print(f"{config.name}: {report['runtime']['total_seconds']}s -> {output}")


if __name__ == "__main__":
    main()
