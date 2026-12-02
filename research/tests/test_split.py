"""Temporal split rules on synthetic ratings."""

from datetime import date, datetime, timezone

import numpy as np
import pandas as pd
import pytest

from cinematch_research.data import split
from cinematch_research.data.split import (
    HISTORY_LENGTH,
    build_phase_split,
    select_universe,
    split_phases,
)

TUNING, TEST = split_phases(date(2022, 1, 1), date(2023, 1, 1))


def at(day: str, seconds: int = 0) -> int:
    moment = datetime.fromisoformat(day).replace(tzinfo=timezone.utc)
    return int(moment.timestamp()) + seconds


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


def years_for(movie_ids, recent=()) -> pd.Series:
    return pd.Series(
        [2021.0 if movie in recent else 1999.0 for movie in movie_ids],
        index=list(movie_ids),
        dtype="Float64",
    )


def random_ratings(seed: int) -> pd.DataFrame:
    rng = np.random.default_rng(seed)
    start, end = at("2020-01-01"), at("2023-09-01")
    rows = []
    for user in range(1, 81):
        for movie in rng.choice(np.arange(1, 41), size=15, replace=False):
            rating = float(rng.choice([2.0, 3.0, 4.0, 4.5, 5.0]))
            rows.append((user, int(movie), rating, int(rng.integers(start, end))))
    # Events exactly on each cutoff must land in the window, never in training.
    rows.append((1, 41, 5.0, TUNING.cutoff))
    rows.append((2, 41, 5.0, TEST.cutoff))
    return ratings_frame(rows)


def event_lookup(ratings: pd.DataFrame) -> dict[tuple[int, int], tuple[float, int]]:
    return {
        (int(row.userId), int(row.movieId)): (float(row.rating), int(row.timestamp))
        for row in ratings.itertuples()
    }


@pytest.mark.parametrize("phase", [TUNING, TEST], ids=lambda phase: phase.name)
@pytest.mark.parametrize("mask_recent", [False, True])
def test_no_event_at_or_after_the_cutoff_reaches_model_inputs(phase, mask_recent):
    ratings = random_ratings(seed=4)
    movie_ids = np.arange(1, 42, dtype=np.int32)
    phase_split = build_phase_split(
        ratings, phase, movie_ids, years_for(movie_ids, recent={5, 6}), mask_recent
    )
    events = event_lookup(ratings)

    matrix = phase_split.training_matrix.tocoo()
    for row, column in zip(matrix.row, matrix.col):
        user = int(phase_split.training_user_ids[row])
        rating, timestamp = events[(user, int(phase_split.item_ids[column]))]
        assert timestamp < phase.cutoff and rating >= 4.0

    assert (phase_split.positive_timestamps < phase.cutoff).all()
    for name in ("main", "cold"):
        evaluation = phase_split.slices[name]
        for position, user in enumerate(evaluation.user_ids):
            for item in evaluation.histories.row(position):
                movie = int(phase_split.item_ids[item])
                assert events[(int(user), movie)][1] < phase.cutoff
            for item in evaluation.targets.row(position):
                timestamp = events[(int(user), int(phase_split.item_ids[item]))][1]
                assert phase.cutoff <= timestamp < phase.window_end

    if mask_recent:
        masked_columns = np.flatnonzero(phase_split.masked_items)
        assert phase_split.item_ids[masked_columns].tolist() == [5, 6]
        assert phase_split.training_matrix[:, masked_columns].nnz == 0
        histories = phase_split.slices["main"].histories.items
        assert not np.isin(histories, masked_columns).any()

    cutoff_user = 1 if phase is TUNING else 2
    cutoff_item = int(np.searchsorted(phase_split.item_ids, 41))
    main = phase_split.slices["main"]
    if cutoff_user in main.user_ids:
        position = int(np.searchsorted(main.user_ids, cutoff_user))
        assert cutoff_item in main.targets.row(position)
        assert cutoff_item not in main.histories.row(position)


@pytest.mark.parametrize("phase", [TUNING, TEST], ids=lambda phase: phase.name)
def test_training_sequences_hold_the_training_matrix_in_time_order(phase):
    ratings = random_ratings(seed=4)
    movie_ids = np.arange(1, 42, dtype=np.int32)
    phase_split = build_phase_split(ratings, phase, movie_ids, years_for(movie_ids))
    sequences = phase_split.training_sequences
    events = event_lookup(ratings)

    assert len(sequences) == phase_split.training_user_ids.size
    as_matrix = sequences.to_csr(phase_split.n_items)
    assert (as_matrix != phase_split.training_matrix).nnz == 0
    for row, user in enumerate(phase_split.training_user_ids):
        moments = [
            (events[(int(user), int(phase_split.item_ids[item]))][1], int(item))
            for item in sequences.row(row)
        ]
        assert moments == sorted(moments)
        assert all(moment < phase.cutoff for moment, _ in moments)


def test_to_csr_leaves_the_lists_in_time_order():
    lists = split.RaggedItems(
        offsets=np.array([0, 3, 5]), items=np.array([7, 2, 5, 4, 1], dtype=np.int32)
    )
    matrix = lists.to_csr(8)
    assert matrix[0].indices.tolist() == [2, 5, 7]
    assert lists.items.tolist() == [7, 2, 5, 4, 1]


def test_rows_returns_a_run_of_lists_in_order():
    phase_split = build_phase_split(
        random_ratings(seed=4),
        TEST,
        np.arange(1, 42, dtype=np.int32),
        years_for(range(1, 42)),
    )
    sequences = phase_split.training_sequences
    part = sequences.rows(2, 5)
    assert len(part) == 3
    for offset in range(3):
        assert part.row(offset).tolist() == sequences.row(2 + offset).tolist()


def test_history_keeps_the_last_fifty_with_movie_id_tie_breaks():
    shared_time = at("2021-03-01")
    rows = [(1, movie, 5.0, shared_time) for movie in range(1, 53)]
    rows.append((1, 60, 4.0, at("2021-06-01")))
    rows.append((1, 61, 4.0, at("2022-02-01")))
    ratings = ratings_frame(rows)
    movie_ids = np.arange(1, 62, dtype=np.int32)

    histories = []
    for seed in range(3):
        shuffled = ratings.sample(frac=1.0, random_state=seed)
        phase_split = build_phase_split(
            shuffled, TUNING, movie_ids, years_for(movie_ids)
        )
        main = phase_split.slices["main"]
        histories.append(phase_split.item_ids[main.histories.row(0)].tolist())

    # 53 positives before the cutoff: the 50 most recent drop movies 1, 2, 3.
    assert histories[0] == list(range(4, 53)) + [60]
    assert len(histories[0]) == HISTORY_LENGTH
    assert histories[0] == histories[1] == histories[2]


def test_onboarding_seeds_with_the_first_five_window_positives():
    rows = [
        (7, 100, 2.0, at("2021-05-01")),
        (7, 9, 5.0, at("2022-01-03")),
        (7, 3, 4.0, at("2022-01-02")),
        (7, 4, 4.5, at("2022-01-02")),
        (7, 1, 4.0, at("2022-01-05")),
        (7, 8, 5.0, at("2022-01-05")),
        (7, 2, 4.0, at("2022-02-01")),
        (7, 6, 3.0, at("2022-02-02")),
        (7, 5, 4.0, at("2022-03-01")),
        # Five window positives and nothing else: no target is left.
        *[(8, movie, 5.0, at("2022-04-01", movie)) for movie in range(1, 6)],
        # A prior positive makes user 9 a main user.
        (9, 1, 5.0, at("2021-01-01")),
        *[(9, movie, 5.0, at("2022-04-01", movie)) for movie in range(2, 9)],
    ]
    movie_ids = np.array(list(range(1, 10)) + [100], dtype=np.int32)
    phase_split = build_phase_split(
        ratings_frame(rows), TUNING, movie_ids, years_for(movie_ids)
    )
    onboarding = phase_split.slices["onboarding"]
    to_movies = phase_split.item_ids

    assert onboarding.user_ids.tolist() == [7]
    # Ties on 2022-01-02 and 2022-01-05 resolve by movieId.
    assert to_movies[onboarding.histories.row(0)].tolist() == [3, 4, 9, 1, 8]
    assert sorted(to_movies[onboarding.targets.row(0)].tolist()) == [2, 5]
    assert sorted(to_movies[onboarding.exclusions.row(0)].tolist()) == [
        1,
        3,
        4,
        8,
        9,
        100,
    ]
    assert phase_split.slices["main"].user_ids.tolist() == [9]


def test_exclusions_cover_every_rating_before_the_cutoff():
    rows = [
        (1, 1, 5.0, at("2021-01-01")),
        (1, 2, 1.0, at("2021-02-01")),
        (1, 3, 5.0, at("2022-05-01")),
        (1, 2, 5.0, at("2022-06-01")),
    ]
    movie_ids = np.arange(1, 4, dtype=np.int32)
    phase_split = build_phase_split(
        ratings_frame(rows), TUNING, movie_ids, years_for(movie_ids)
    )
    main = phase_split.slices["main"]
    assert phase_split.item_ids[main.exclusions.row(0)].tolist() == [1, 2]
    assert phase_split.item_ids[main.histories.row(0)].tolist() == [1]
    # Movie 2 was rated before the cutoff, so a later rating is not a target.
    assert phase_split.item_ids[main.targets.row(0)].tolist() == [3]


def test_masked_recent_titles_stay_as_cold_targets():
    rows = [
        (1, 1, 5.0, at("2021-01-01")),
        (1, 2, 5.0, at("2021-03-01")),
        (2, 2, 5.0, at("2021-03-02")),
        (1, 3, 5.0, at("2022-03-01")),
        (1, 2 + 10, 5.0, at("2022-03-02")),
    ]
    movie_ids = np.array([1, 2, 3, 12], dtype=np.int32)
    years = years_for(movie_ids, recent={2, 12})
    plain = build_phase_split(ratings_frame(rows), TUNING, movie_ids, years)
    masked = build_phase_split(ratings_frame(rows), TUNING, movie_ids, years, True)

    assert plain.cold_items.tolist() == [False, False, True, True]
    assert masked.cold_items.tolist() == [False, True, True, True]
    assert masked.training_matrix[:, 1].nnz == 0
    main = masked.slices["main"]
    assert masked.item_ids[main.histories.row(0)].tolist() == [1]
    assert masked.item_ids[main.exclusions.row(0)].tolist() == [1, 2]
    cold = masked.slices["cold"]
    assert sorted(masked.item_ids[cold.targets.row(0)].tolist()) == [3, 12]
    assert masked.regime()["main_cold_targets"] == 2


def ragged_equal(first, second) -> bool:
    return np.array_equal(first.offsets, second.offsets) and np.array_equal(
        first.items, second.items
    )


@pytest.mark.parametrize("phase", [TUNING, TEST], ids=lambda phase: phase.name)
def test_masking_changes_model_inputs_but_not_who_is_scored_or_on_what(phase):
    # User 500's only positive before the cutoff is on a masked title, so
    # masked models see no history for them. They still had one, so they
    # stay in main instead of moving to onboarding with different targets.
    extra = [(500, 5, 5.0, phase.cutoff - 30 * 86_400)]
    extra += [(500, movie, 4.0, phase.cutoff + movie) for movie in range(10, 18)]
    ratings = pd.concat(
        [random_ratings(seed=9), ratings_frame(extra)], ignore_index=True
    )
    movie_ids = np.arange(1, 42, dtype=np.int32)
    years = years_for(movie_ids, recent={5, 6})
    plain = build_phase_split(ratings, phase, movie_ids, years, mask_recent=False)
    masked = build_phase_split(ratings, phase, movie_ids, years, mask_recent=True)

    # Cold targets depend on what models see, so only the cold slice may
    # differ between the variants.
    for slice_name in ("main", "onboarding"):
        first, second = plain.slices[slice_name], masked.slices[slice_name]
        assert np.array_equal(first.user_ids, second.user_ids), slice_name
        assert ragged_equal(first.targets, second.targets), slice_name
        assert ragged_equal(first.exclusions, second.exclusions), slice_name
    assert ragged_equal(
        plain.slices["onboarding"].histories, masked.slices["onboarding"].histories
    )

    main = masked.slices["main"]
    assert 500 in main.user_ids
    assert 500 not in masked.slices["onboarding"].user_ids
    row = int(np.searchsorted(main.user_ids, 500))
    assert main.histories.row(row).size == 0
    assert plain.item_ids[plain.slices["main"].histories.row(row)].tolist() == [5]


def test_training_matrix_needs_five_positives():
    rows = [(1, movie, 5.0, at("2021-01-01", movie)) for movie in range(1, 6)]
    rows += [(2, movie, 5.0, at("2021-01-01", movie)) for movie in range(1, 5)]
    rows += [(2, 5, 2.0, at("2021-02-01"))]
    movie_ids = np.arange(1, 6, dtype=np.int32)
    phase_split = build_phase_split(
        ratings_frame(rows), TUNING, movie_ids, years_for(movie_ids)
    )
    assert phase_split.training_user_ids.tolist() == [1]
    assert phase_split.training_matrix.nnz == 5
    assert phase_split.positive_items.size == 9


def test_u20k_adds_top_titles_catalog_titles_and_new_releases(
    monkeypatch: pytest.MonkeyPatch,
):
    monkeypatch.setattr(split, "TOP_TITLE_COUNT", 2)
    monkeypatch.setattr(split, "NEW_TITLE_MIN_POSITIVES", 3)
    rows = []
    # Training positives: movie 1 x3, movie 2 x2, movie 3 x1 (movie 4 is negative).
    for movie, fans in [(1, 3), (2, 2), (3, 1)]:
        rows += [(user, movie, 5.0, at("2021-01-01")) for user in range(fans)]
    rows.append((9, 4, 1.0, at("2021-01-01")))
    # Movie 5 is new in the window with three positives; movie 6 has two.
    rows += [(user, 5, 5.0, at("2022-02-01")) for user in range(3)]
    rows += [(user, 6, 5.0, at("2022-02-01")) for user in range(2)]
    # Movie 7 first appears after the tuning window ends.
    rows += [(user, 7, 5.0, at("2023-02-01")) for user in range(5)]
    ratings = ratings_frame(rows)
    catalog = np.array([4, 7], dtype=np.int32)

    tuning = select_universe(ratings, "u20k", TUNING, catalog).tolist()
    assert tuning == [1, 2, 4, 5]
    assert select_universe(ratings, "ucm", TUNING, catalog).tolist() == [4]
    assert select_universe(ratings, "ucm", TEST, catalog).tolist() == [4, 7]
    with pytest.raises(ValueError):
        select_universe(ratings, "u10", TUNING, catalog)
