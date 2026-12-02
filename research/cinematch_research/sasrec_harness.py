"""Tune, refit and test SASRec against EASE on one universe.

    python -m cinematch_research.sasrec_harness configs/sasrec-ucm.toml

The baseline config named in the file fixes the universe, split dates,
bootstrap and EASE grids. SASRec picks its learning rate and dropout on the
tuning phase, stopping each fit early on validation NDCG@10 of the main
slice. The best setting is then refit on everything before the test cutoff
for the best epoch count, once per seed, and tested once. EASE and EASE
top-20 are tuned and refit in the same run, so the paired differences
compare all three models on the same users.

Results land in ``results/<config>-<date>.json``.
"""

import argparse
import itertools
import json
import sys
import time
import tomllib
from dataclasses import asdict, dataclass, replace
from datetime import date
from pathlib import Path

import numpy as np
import torch

from cinematch_research import paths
from cinematch_research.bootstrap import paired_difference_ci, percentile_ci
from cinematch_research.data.split import EvaluationSlice, load_split_inputs
from cinematch_research.harness import (
    SELECTION_METRIC,
    ExperimentConfig,
    build_splits,
    fit_test_models,
    git_state,
    hardware_report,
    mean_validation_metrics,
    peak_memory_gb,
    per_user_metrics,
    rank_slice,
    tune_ease,
)
from cinematch_research.metrics import coverage_at_k
from cinematch_research.models.ease import is_interior
from cinematch_research.models.sasrec import (
    FitResult,
    SasrecSettings,
    fit_sasrec,
    pick_device,
    training_windows,
)

# SASRec configs share configs/ with the baseline ones and start with this.
SASREC_CONFIG_PREFIX = "sasrec-"
REFERENCE_MODELS = ("ease", "ease_top20")
GATE = {"slice": "main", "metric": "ndcg@10", "reference": "ease_top20"}


@dataclass(frozen=True)
class SasrecExperimentConfig:
    """One SASRec experiment on top of a baseline config."""

    name: str
    baseline: ExperimentConfig
    architecture: SasrecSettings
    learning_rates: tuple[float, ...]
    dropouts: tuple[float, ...]
    max_epochs: int
    patience: int
    tuning_seed: int
    seeds: tuple[int, ...]

    @classmethod
    def from_toml(cls, path: Path) -> "SasrecExperimentConfig":
        """Read a ``configs/sasrec-*.toml`` file and its baseline config."""
        settings = tomllib.loads(path.read_text(encoding="utf-8"))
        model = settings["sasrec"]
        grid = settings["tuning"]
        baseline = ExperimentConfig.from_toml(
            path.parent / f"{settings['baseline']}.toml"
        )
        return cls(
            name=settings["name"],
            baseline=baseline,
            architecture=SasrecSettings(
                dim=int(model["dim"]),
                blocks=int(model["blocks"]),
                heads=int(model["heads"]),
                max_length=int(model["max_length"]),
                dropout=float(grid["dropouts"][0]),
                learning_rate=float(grid["learning_rates"][0]),
                batch_size=int(model["batch_size"]),
                weight_decay=float(model.get("weight_decay", 0.0)),
            ),
            learning_rates=tuple(float(rate) for rate in grid["learning_rates"]),
            dropouts=tuple(float(rate) for rate in grid["dropouts"]),
            max_epochs=int(grid["max_epochs"]),
            patience=int(grid["patience"]),
            tuning_seed=int(grid["seed"]),
            seeds=tuple(int(seed) for seed in settings["test"]["seeds"]),
        )

    def describe(self) -> dict:
        """Return the settings as JSON-friendly values."""
        return {
            "baseline": self.baseline.name,
            "baseline_settings": self.baseline.describe(),
            "architecture": {
                key: value
                for key, value in self.architecture.describe().items()
                if key not in ("dropout", "learning_rate")
            },
            "learning_rates": list(self.learning_rates),
            "dropouts": list(self.dropouts),
            "max_epochs": self.max_epochs,
            "patience": self.patience,
            "tuning_seed": self.tuning_seed,
            "seeds": list(self.seeds),
        }


def _log(message: str) -> None:
    print(message, file=sys.stderr, flush=True)


def tune_sasrec(
    tuning_split, config: SasrecExperimentConfig, device: torch.device
) -> dict:
    """Early-stopped fits over the learning rate and dropout grid."""
    windows = training_windows(
        tuning_split.training_sequences, config.architecture.max_length
    )

    def validate(model) -> float:
        return mean_validation_metrics(model, tuning_split, config.baseline)[
            SELECTION_METRIC
        ]

    trials = []
    for learning_rate, dropout in itertools.product(
        config.learning_rates, config.dropouts
    ):
        settings = replace(
            config.architecture, learning_rate=learning_rate, dropout=dropout
        )
        _log(f"{config.name} tuning lr {learning_rate:g} dropout {dropout:g}")
        fit = fit_sasrec(
            windows,
            tuning_split.n_items,
            settings,
            config.max_epochs,
            config.tuning_seed,
            device,
            validate=validate,
            patience=config.patience,
            log=_log,
        )
        trials.append(
            {
                "learning_rate": learning_rate,
                "dropout": dropout,
                "best_epoch": fit.best_epoch,
                "validation_ndcg@10": max(record.validation for record in fit.epochs),
                "stopped_early": len(fit.epochs) < config.max_epochs,
                "epochs": [asdict(record) for record in fit.epochs],
            }
        )
        del fit
    # Ties keep the earlier grid point.
    best = max(
        range(len(trials)),
        key=lambda index: (trials[index]["validation_ndcg@10"], -index),
    )
    selected = {
        key: trials[best][key]
        for key in ("learning_rate", "dropout", "best_epoch", "validation_ndcg@10")
    }
    selected["interior"] = {
        "learning_rate": is_interior(config.learning_rates, selected["learning_rate"]),
        "dropout": is_interior(config.dropouts, selected["dropout"]),
    }
    for name, inside in selected["interior"].items():
        if not inside:
            _log(f"warning: {config.name} picked {name} at the edge of its grid")
    if not trials[best]["stopped_early"]:
        _log(f"warning: {config.name} best fit ran all {config.max_epochs} epochs")
    return {
        "training_windows": len(windows),
        "trials": trials,
        "selected": selected,
    }


def _model_summary(
    per_user: dict[str, np.ndarray], ranked: np.ndarray | None, n_items: int, seed
) -> dict:
    summary = {
        name: percentile_ci(values, **seed).to_dict()
        for name, values in per_user.items()
    }
    if ranked is not None:
        summary["coverage@10"] = {"estimate": coverage_at_k(ranked[:, :10], n_items)}
    return summary


def summarise_sasrec_slice(
    evaluation: EvaluationSlice,
    reference_rankings: dict[str, np.ndarray],
    sasrec_rankings: dict[int, np.ndarray],
    n_items: int,
    resampling: dict,
) -> dict:
    """CIs per model and paired differences of SASRec against each reference.

    ``sasrec`` is the per-user mean over seeds; each seed also gets its own
    interval and its own paired difference against every reference.
    """
    summary = {
        "users": len(evaluation),
        "targets": int(evaluation.targets.items.size),
        "models": {},
        "paired_differences": {},
    }
    if len(evaluation) == 0:
        return summary
    reference_metrics = {}
    for name, ranked in reference_rankings.items():
        reference_metrics[name] = per_user_metrics(ranked, evaluation)
        summary["models"][name] = _model_summary(
            reference_metrics[name], ranked, n_items, resampling
        )
    seed_metrics = {}
    for seed, ranked in sasrec_rankings.items():
        seed_metrics[seed] = per_user_metrics(ranked, evaluation)
        summary["models"][f"sasrec_seed{seed}"] = _model_summary(
            seed_metrics[seed], ranked, n_items, resampling
        )
    metric_names = list(next(iter(reference_metrics.values())))
    mean_metrics = {
        name: np.mean([metrics[name] for metrics in seed_metrics.values()], axis=0)
        for name in metric_names
    }
    summary["models"]["sasrec"] = _model_summary(
        mean_metrics, None, n_items, resampling
    )
    for reference, metrics in reference_metrics.items():
        summary["paired_differences"][f"sasrec - {reference}"] = {
            name: paired_difference_ci(
                mean_metrics[name], metrics[name], **resampling
            ).to_dict()
            for name in metric_names
        }
        for seed, per_seed in seed_metrics.items():
            summary["paired_differences"][f"sasrec_seed{seed} - {reference}"] = {
                name: paired_difference_ci(
                    per_seed[name], metrics[name], **resampling
                ).to_dict()
                for name in metric_names
            }
    return summary


def serving_gate(test: dict, seeds: tuple[int, ...]) -> dict:
    """Whether SASRec beats EASE top-20 with a paired interval above zero."""
    differences = test[GATE["slice"]]["paired_differences"]
    key = f"sasrec - {GATE['reference']}"
    interval = differences[key][GATE["metric"]]
    per_seed = {
        str(seed): differences[f"sasrec_seed{seed} - {GATE['reference']}"][
            GATE["metric"]
        ]["low"]
        > 0
        for seed in seeds
    }
    return {
        **GATE,
        "difference": interval,
        "passes": interval["low"] > 0,
        "passes_per_seed": per_seed,
    }


def run_sasrec_experiment(
    config: SasrecExperimentConfig, inputs, device: torch.device
) -> dict:
    """Tune, refit and evaluate SASRec and the EASE references for one config."""
    timings = {}
    started = time.perf_counter()
    tuning_split, test_split = build_splits(inputs, config.baseline)
    timings["split_seconds"] = time.perf_counter() - started

    stage_start = time.perf_counter()
    ease_tuning = tune_ease(tuning_split, config.baseline)
    references = fit_test_models(test_split, config.baseline, ease_tuning)
    top_n = config.baseline.top_n
    batch_size = config.baseline.batch_size
    reference_rankings = {
        slice_name: {
            name: rank_slice(
                references[name], evaluation, test_split.n_items, top_n, batch_size
            )
            for name in REFERENCE_MODELS
        }
        for slice_name, evaluation in test_split.slices.items()
    }
    del references
    timings["ease_seconds"] = time.perf_counter() - stage_start

    stage_start = time.perf_counter()
    sasrec_tuning = tune_sasrec(tuning_split, config, device)
    timings["sasrec_tuning_seconds"] = time.perf_counter() - stage_start

    selected = sasrec_tuning["selected"]
    settings = replace(
        config.architecture,
        learning_rate=selected["learning_rate"],
        dropout=selected["dropout"],
    )
    windows = training_windows(test_split.training_sequences, settings.max_length)
    sasrec_rankings = {slice_name: {} for slice_name in test_split.slices}
    refits = {}
    stage_start = time.perf_counter()
    for seed in config.seeds:
        _log(f"{config.name} refit seed {seed} for {selected['best_epoch']} epochs")
        fit: FitResult = fit_sasrec(
            windows,
            test_split.n_items,
            settings,
            selected["best_epoch"],
            seed,
            device,
            log=_log,
        )
        refits[str(seed)] = [asdict(record) for record in fit.epochs]
        for slice_name, evaluation in test_split.slices.items():
            sasrec_rankings[slice_name][seed] = rank_slice(
                fit.model, evaluation, test_split.n_items, top_n, batch_size
            )
        del fit
    timings["sasrec_refit_seconds"] = time.perf_counter() - stage_start

    resampling = {
        "n_resamples": config.baseline.bootstrap_resamples,
        "seed": config.baseline.seed,
    }
    test = {
        slice_name: summarise_sasrec_slice(
            evaluation,
            reference_rankings[slice_name],
            sasrec_rankings[slice_name],
            test_split.n_items,
            resampling,
        )
        for slice_name, evaluation in test_split.slices.items()
    }
    timings["total_seconds"] = time.perf_counter() - started
    return {
        "kind": "sasrec",
        "config": config.name,
        "settings": config.describe(),
        "regime": {"tuning": tuning_split.regime(), "test": test_split.regime()},
        "ease_tuning": ease_tuning,
        "sasrec_tuning": sasrec_tuning,
        "refit": {
            "training_windows": len(windows),
            "epochs": selected["best_epoch"],
            "per_seed": refits,
        },
        "test": test,
        "gate": serving_gate(test, config.seeds),
        "runtime": {name: round(seconds, 1) for name, seconds in timings.items()},
    }


def main() -> None:
    """Run each SASRec config given on the command line."""
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("configs", nargs="+", type=Path)
    parser.add_argument("--device", default="auto", help="auto, mps or cpu")
    args = parser.parse_args()
    device = pick_device(args.device)
    inputs = load_split_inputs()
    for config_path in args.configs:
        config = SasrecExperimentConfig.from_toml(config_path)
        report = {
            **run_sasrec_experiment(config, inputs, device),
            "date": date.today().isoformat(),
            "git": git_state(),
            "hardware": {
                **hardware_report(),
                "torch": torch.__version__,
                "device": device.type,
            },
            "peak_memory_gb": peak_memory_gb(),
        }
        paths.RESULTS_DIR.mkdir(parents=True, exist_ok=True)
        output = paths.RESULTS_DIR / f"{config.name}-{report['date']}.json"
        output.write_text(json.dumps(report, indent=2) + "\n")
        print(f"{config.name}: {report['runtime']['total_seconds']}s -> {output}")


if __name__ == "__main__":
    main()
