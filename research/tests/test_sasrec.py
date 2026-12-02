"""SASRec on tiny synthetic data, on the CPU."""

from datetime import date, datetime, timezone

import numpy as np
import pandas as pd
import pytest
import torch

from cinematch_research import paths
from cinematch_research.data.split import (
    RaggedItems,
    SplitInputs,
    build_phase_split,
    split_phases,
)
from cinematch_research.harness import ExperimentConfig, rank_slice
from cinematch_research.models import sasrec
from cinematch_research.models.sasrec import (
    NO_TARGET,
    SasrecNetwork,
    SasrecSettings,
    fit_sasrec,
    left_padded_tokens,
    training_windows,
)
from cinematch_research.sasrec_harness import (
    SASREC_CONFIG_PREFIX,
    SasrecExperimentConfig,
    run_sasrec_experiment,
)

CPU = torch.device("cpu")
TUNING, TEST = split_phases(date(2022, 1, 1), date(2023, 1, 1))


def at(day: str) -> int:
    return int(datetime.fromisoformat(day).replace(tzinfo=timezone.utc).timestamp())


def ragged(lists: list[list[int]]) -> RaggedItems:
    lengths = [len(items) for items in lists]
    offsets = np.zeros(len(lists) + 1, dtype=np.int64)
    np.cumsum(lengths, out=offsets[1:])
    items = np.array([item for items in lists for item in items], dtype=np.int32)
    return RaggedItems(offsets=offsets, items=items)


def settings(**overrides) -> SasrecSettings:
    values = {
        "dim": 16,
        "blocks": 1,
        "heads": 2,
        "max_length": 4,
        "dropout": 0.0,
        "learning_rate": 0.01,
        "batch_size": 16,
    }
    values.update(overrides)
    return SasrecSettings(**values)


def test_windows_predict_every_title_after_the_first_once():
    windows = training_windows(ragged([[10, 11, 12, 13, 14], [7], [3, 4]]), 2)
    # Newest window first; tokens are item + 1 and padding is 0.
    assert windows.inputs.tolist() == [[13, 14], [11, 12], [0, 4]]
    assert windows.targets.tolist() == [[13, 14], [11, 12], [NO_TARGET, 4]]
    assert windows.sources.tolist() == [0, 0, 2]


def test_left_padding_keeps_the_newest_titles_last():
    tokens = left_padded_tokens(ragged([[3, 4, 5], [], [8]]), 2)
    assert tokens.tolist() == [[5, 6], [0, 0], [0, 9]]


def test_later_titles_never_change_earlier_positions():
    torch.manual_seed(0)
    network = SasrecNetwork(10, settings()).eval()
    tokens = torch.tensor([[0, 3, 5, 7], [0, 3, 5, 2]])
    with torch.no_grad():
        hidden = network.encode(tokens)
    assert torch.allclose(hidden[0, :3], hidden[1, :3], atol=1e-6)
    assert not torch.allclose(hidden[0, 3], hidden[1, 3])


def test_an_empty_history_still_gets_finite_scores():
    torch.manual_seed(0)
    network = SasrecNetwork(10, settings())
    model = sasrec.SasrecModel(network, CPU)
    scores = model.score(ragged([[], [1, 2]]))
    assert scores.shape == (2, 10)
    assert np.isfinite(scores).all()


def test_full_softmax_training_learns_a_planted_successor():
    # Title i is always followed by title i + 1 (mod 12).
    rng = np.random.default_rng(0)
    sequences = []
    for _ in range(64):
        start = int(rng.integers(0, 12))
        sequences.append([(start + step) % 12 for step in range(9)])
    fit = fit_sasrec(
        training_windows(ragged(sequences), 4),
        12,
        settings(),
        max_epochs=40,
        seed=1,
        device=CPU,
    )
    scores = fit.model.score(ragged([[item] for item in range(12)]))
    assert (scores.argmax(axis=1) == (np.arange(12) + 1) % 12).mean() >= 0.9
    assert fit.best_epoch == 40
    assert fit.epochs[-1].train_loss < fit.epochs[0].train_loss


def test_early_stopping_restores_the_best_epoch(monkeypatch: pytest.MonkeyPatch):
    scripted = iter([0.1, 0.3, 0.2, 0.25, 0.9])
    snapshots = {}

    def validate(model) -> float:
        epoch = len(snapshots) + 1
        snapshots[epoch] = {
            name: tensor.clone() for name, tensor in model.network.state_dict().items()
        }
        return next(scripted)

    fit = fit_sasrec(
        training_windows(ragged([[1, 2, 3, 4, 5]] * 8), 4),
        6,
        settings(),
        max_epochs=10,
        seed=2,
        device=CPU,
        validate=validate,
        patience=2,
    )
    assert [record.epoch for record in fit.epochs] == [1, 2, 3, 4]
    assert fit.best_epoch == 2
    restored = fit.model.network.state_dict()
    for name, tensor in snapshots[2].items():
        assert torch.equal(restored[name], tensor)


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


def random_ratings(seed: int) -> pd.DataFrame:
    rng = np.random.default_rng(seed)
    start, end = at("2020-01-01"), at("2023-09-01")
    rows = []
    for user in range(1, 81):
        taste = int(rng.integers(0, 2))
        for movie in rng.choice(np.arange(1, 11) + 10 * taste, size=8, replace=False):
            rating = float(rng.choice([3.0, 4.0, 5.0], p=[0.2, 0.4, 0.4]))
            rows.append((user, int(movie), rating, int(rng.integers(start, end))))
    # Events exactly on the cutoff belong to the window.
    rows.append((1, 3, 5.0, TEST.cutoff))
    rows.append((2, 4, 5.0, TUNING.cutoff))
    return ratings_frame(rows)


@pytest.mark.parametrize("phase", [TUNING, TEST], ids=lambda phase: phase.name)
def test_no_model_input_holds_an_event_after_the_cutoff(
    phase, monkeypatch: pytest.MonkeyPatch
):
    ratings = random_ratings(seed=5)
    movie_ids = np.arange(1, 21, dtype=np.int32)
    years = pd.Series(2000.0, index=movie_ids, dtype="Float64")
    phase_split = build_phase_split(ratings, phase, movie_ids, years)
    events = {
        (int(row.userId), int(row.movieId)): (float(row.rating), int(row.timestamp))
        for row in ratings.itertuples()
    }

    def assert_before_cutoff(user: int, item: int) -> None:
        rating, timestamp = events[(user, int(phase_split.item_ids[item]))]
        assert timestamp < phase.cutoff and rating >= 4.0

    windows = training_windows(phase_split.training_sequences, 4)
    for window in range(len(windows)):
        user = int(phase_split.training_user_ids[windows.sources[window]])
        for token in windows.inputs[window][windows.inputs[window] > 0]:
            assert_before_cutoff(user, token - 1)
        for item in windows.targets[window][windows.targets[window] != NO_TARGET]:
            assert_before_cutoff(user, item)

    seen: list[np.ndarray] = []
    original_encode = SasrecNetwork.encode

    def recording_encode(self, tokens):
        seen.append(tokens.cpu().numpy().copy())
        return original_encode(self, tokens)

    monkeypatch.setattr(SasrecNetwork, "encode", recording_encode)
    fit = fit_sasrec(windows, phase_split.n_items, settings(), 2, 3, CPU)
    window_rows = {tuple(row) for row in windows.inputs.tolist()}
    assert seen and all(
        tuple(row) in window_rows for batch in seen for row in batch.tolist()
    )

    # Main and cold users are scored from history before the cutoff. The
    # onboarding slice is seeded from the window by design, so it is left out.
    for slice_name in ("main", "cold"):
        evaluation = phase_split.slices[slice_name]
        seen.clear()
        rank_slice(fit.model, evaluation, phase_split.n_items, 5, 4)
        fed = np.concatenate(seen) if seen else np.zeros((0, 4), dtype=np.int64)
        expected = left_padded_tokens(evaluation.histories, 4)
        assert np.array_equal(fed, expected)
        for row, user in enumerate(evaluation.user_ids):
            for item in evaluation.histories.row(row):
                assert_before_cutoff(int(user), item)


def test_rank_slice_removes_exclusions_for_a_sequence_model():
    torch.manual_seed(0)
    ratings = random_ratings(seed=6)
    movie_ids = np.arange(1, 21, dtype=np.int32)
    years = pd.Series(2000.0, index=movie_ids, dtype="Float64")
    phase_split = build_phase_split(ratings, TEST, movie_ids, years)
    main = phase_split.slices["main"]
    model = sasrec.SasrecModel(SasrecNetwork(phase_split.n_items, settings()), CPU)
    ranked = rank_slice(model, main, phase_split.n_items, 20, 3)
    for row in range(len(main)):
        listed = ranked[row][ranked[row] >= 0]
        assert not set(listed) & set(main.exclusions.row(row).tolist())
        assert listed.size == phase_split.n_items - main.exclusions.row(row).size


def experiment_config() -> SasrecExperimentConfig:
    baseline = ExperimentConfig(
        name="synthetic",
        universe="ucm",
        mask_recent=False,
        seed=3,
        validation_start=date(2022, 1, 1),
        test_start=date(2023, 1, 1),
        top_n=10,
        bootstrap_resamples=50,
        batch_size=8,
        popularity_window_days=365,
        ease_lambdas=(1.0, 10.0, 100.0),
        top20_lambdas=(1.0, 10.0, 100.0),
        top20_neighbors=3,
    )
    return SasrecExperimentConfig(
        name="sasrec-synthetic",
        baseline=baseline,
        architecture=settings(),
        learning_rates=(0.01, 0.003),
        dropouts=(0.1,),
        max_epochs=3,
        patience=1,
        tuning_seed=1,
        seeds=(1, 2),
    )


def test_run_sasrec_experiment_reports_seeds_differences_and_the_gate():
    ratings = random_ratings(seed=7)
    movie_ids = np.arange(1, 21, dtype=np.int32)
    inputs = SplitInputs(
        ratings=ratings,
        release_year_by_movie=pd.Series(2000.0, index=movie_ids, dtype="Float64"),
        cinematch_movie_ids=movie_ids,
    )
    report = run_sasrec_experiment(experiment_config(), inputs, CPU)

    trials = report["sasrec_tuning"]["trials"]
    assert len(trials) == 2
    selected = report["sasrec_tuning"]["selected"]
    best = max(trials, key=lambda trial: trial["validation_ndcg@10"])
    assert selected["learning_rate"] == best["learning_rate"]
    assert 1 <= selected["best_epoch"] <= 3
    # Two grid points leave no interior, so both picks sit on an edge.
    assert selected["interior"] == {"learning_rate": False, "dropout": False}
    assert all(trial["stopped_early"] == (len(trial["epochs"]) < 3) for trial in trials)
    assert report["refit"]["epochs"] == selected["best_epoch"]
    assert set(report["refit"]["per_seed"]) == {"1", "2"}

    main = report["test"]["main"]
    assert {"ease", "ease_top20", "sasrec", "sasrec_seed1", "sasrec_seed2"} <= set(
        main["models"]
    )
    assert {"sasrec - ease", "sasrec - ease_top20", "sasrec_seed2 - ease_top20"} <= (
        set(main["paired_differences"])
    )
    gate = report["gate"]
    assert gate["reference"] == "ease_top20" and gate["metric"] == "ndcg@10"
    assert gate["passes"] == (gate["difference"]["low"] > 0)


@pytest.mark.parametrize(
    "config_path",
    sorted(paths.CONFIGS_DIR.glob(f"{SASREC_CONFIG_PREFIX}*.toml")),
    ids=lambda config_path: config_path.stem,
)
def test_committed_sasrec_configs_follow_the_plan(config_path):
    config = SasrecExperimentConfig.from_toml(config_path)
    expected_dim = {"ucm": 64, "u20k": 128}[config.baseline.universe]
    assert config.architecture.dim == expected_dim
    assert config.architecture.blocks == 2
    assert config.architecture.max_length == 50
    assert len(config.seeds) == 3 and not config.baseline.mask_recent
