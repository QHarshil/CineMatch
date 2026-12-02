"""The harness end to end on synthetic splits."""

import math
from datetime import date, datetime, timezone
from pathlib import Path

import numpy as np
import pandas as pd
import pytest

from cinematch_research import paths
from cinematch_research.data.split import (
    SplitInputs,
    build_phase_split,
    split_phases,
)
from cinematch_research.harness import (
    ExperimentConfig,
    per_user_metrics,
    rank_slice,
    run_experiment,
    summarise_slice,
)
from cinematch_research.models.popularity import PopularityModel
from cinematch_research.report import latest_results
from cinematch_research.sasrec_harness import SASREC_CONFIG_PREFIX

TUNING, TEST = split_phases(date(2022, 1, 1), date(2023, 1, 1))


def at(day: str) -> int:
    return int(datetime.fromisoformat(day).replace(tzinfo=timezone.utc).timestamp())


def ratings_frame(rows: list[tuple[int, int, float, int]]) -> pd.DataFrame:
    frame = pd.DataFrame(rows, columns=["userId", "movieId", "rating", "timestamp"])
    return frame.astype(
        {
            "userId": "int32",
            "movieId": "int32",
            "rating": "float32",
            "timestamp": "int64",
        }
    )


def config(**overrides) -> ExperimentConfig:
    settings = {
        "name": "synthetic",
        "universe": "ucm",
        "mask_recent": False,
        "seed": 3,
        "validation_start": date(2022, 1, 1),
        "test_start": date(2023, 1, 1),
        "top_n": 50,
        "bootstrap_resamples": 50,
        "batch_size": 4,
        "popularity_window_days": 365,
        "ease_lambdas": (1.0, 10.0),
        "top20_lambdas": (1.0, 10.0),
        "top20_neighbors": 3,
    }
    settings.update(overrides)
    return ExperimentConfig(**settings)


def test_popularity_on_a_hand_built_split_gives_the_expected_metrics():
    # Movie m gets 16 - m positives during 2022 from users who never return,
    # so the popularity order is 1, 2, ..., 15.
    rows = []
    filler = 1000
    for movie in range(1, 16):
        for _ in range(16 - movie):
            rows.append((filler, movie, 5.0, at("2022-06-01")))
            filler += 1
    # The test user already rated movie 1, then liked movies 3 and 14 in 2023.
    rows += [
        (7, 1, 5.0, at("2021-05-01")),
        (7, 3, 4.0, at("2023-02-01")),
        (7, 14, 4.5, at("2023-03-01")),
    ]
    movie_ids = np.arange(1, 16, dtype=np.int32)
    years = pd.Series(2000.0, index=movie_ids, dtype="Float64")
    phase_split = build_phase_split(ratings_frame(rows), TEST, movie_ids, years)
    main = phase_split.slices["main"]
    assert main.user_ids.tolist() == [7]

    model = PopularityModel.fit(
        phase_split.positive_items,
        phase_split.positive_timestamps,
        TEST.cutoff,
        phase_split.n_items,
    )
    ranked = rank_slice(model, main, phase_split.n_items, top_n=50, batch_size=8)
    # Movie 1 is excluded; movie 3 lands at rank 2 and movie 14 at rank 13.
    assert phase_split.item_ids[ranked[0][ranked[0] >= 0]].tolist() == list(
        range(2, 16)
    )
    per_user = per_user_metrics(ranked, main)
    assert per_user["recall@10"][0] == pytest.approx(0.5)
    assert per_user["ndcg@10"][0] == pytest.approx(
        (1 / math.log2(3)) / (1 + 1 / math.log2(3))
    )
    assert per_user["recall@50"][0] == pytest.approx(1.0)

    summary = summarise_slice(
        {"popularity": ranked},
        main,
        phase_split,
        np.linspace(1, 100, phase_split.n_items),
        config(),
    )
    recall = summary["models"]["popularity"]["recall@10"]
    assert (recall["estimate"], recall["low"], recall["high"]) == pytest.approx(
        (0.5, 0.5, 0.5)
    )
    assert summary["models"]["popularity"]["coverage@10"]["estimate"] == (
        pytest.approx(10 / 15)
    )


def random_inputs(seed: int) -> SplitInputs:
    rng = np.random.default_rng(seed)
    rows = []
    start, end = at("2020-01-01"), at("2023-09-01")
    for user in range(1, 121):
        taste = rng.integers(0, 2)
        movies = rng.choice(np.arange(1, 13) + 12 * taste, size=10, replace=False)
        for movie in movies:
            rating = float(rng.choice([3.0, 4.0, 5.0], p=[0.2, 0.4, 0.4]))
            rows.append((user, int(movie), rating, int(rng.integers(start, end))))
    movie_ids = np.arange(1, 25, dtype=np.int32)
    return SplitInputs(
        ratings=ratings_frame(rows),
        release_year_by_movie=pd.Series(
            np.where(movie_ids % 5 == 0, 2022.0, 2005.0),
            index=movie_ids,
            dtype="Float64",
        ),
        cinematch_movie_ids=movie_ids,
    )


@pytest.mark.parametrize("mask_recent", [False, True])
def test_run_experiment_reports_every_slice_and_model(mask_recent: bool):
    inputs = random_inputs(seed=12)
    report = run_experiment(config(mask_recent=mask_recent), inputs)

    assert set(report["test"]) == {"main", "onboarding", "cold"}
    assert report["regime"]["test"]["items"] == 24
    for variant in ("ease", "ease_top20"):
        validation = report["tuning"][variant]["validation"]
        best = max(validation, key=lambda l2: validation[l2]["ndcg@10"])
        assert report["tuning"][variant]["selected_lambda"] == float(best)
        # A two-value grid has no interior.
        assert report["tuning"][variant]["interior"] is False
    main = report["test"]["main"]
    assert set(main["models"]) == {"popularity", "ease", "ease_top20"}
    for metrics in main["models"].values():
        assert set(metrics) == {
            "recall@10",
            "ndcg@10",
            "recall@50",
            "popularity_pct@10",
            "coverage@10",
        }
        assert set(metrics["coverage@10"]) == {"estimate"}
        for name in ("recall@10", "ndcg@10", "recall@50", "popularity_pct@10"):
            interval = metrics[name]
            assert interval["low"] <= interval["estimate"] <= interval["high"]
    assert set(main["paired_differences"]) == {
        "ease - popularity",
        "ease_top20 - ease",
    }
    if mask_recent:
        assert report["regime"]["test"]["masked_items"] == 4
        assert report["test"]["cold"]["users"] > 0
    assert run_experiment(config(mask_recent=mask_recent), inputs)["test"] == (
        report["test"]
    )


@pytest.mark.parametrize(
    "config_path",
    sorted(
        config_path
        for config_path in paths.CONFIGS_DIR.glob("*.toml")
        if not config_path.name.startswith(SASREC_CONFIG_PREFIX)
    ),
    ids=lambda config_path: config_path.stem,
)
def test_committed_baseline_results_picked_an_interior_lambda(config_path: Path):
    experiment = ExperimentConfig.from_toml(config_path)
    committed = latest_results(paths.RESULTS_DIR)
    assert experiment.name in committed, f"no results file for {experiment.name}"
    result = committed[experiment.name]
    for variant, grid in (
        ("ease", experiment.ease_lambdas),
        ("ease_top20", experiment.top20_lambdas),
    ):
        tuning = result["tuning"][variant]
        # The results must come from the grid the config holds now.
        assert sorted(float(l2) for l2 in tuning["validation"]) == sorted(grid)
        assert tuning["interior"], f"{experiment.name} {variant} is on the grid edge"
        assert min(grid) < tuning["selected_lambda"] < max(grid)
