"""Global temporal split, item universes, histories and targets.

One cutoff applies to every user, so no model ever sees an interaction from
after the moment it is evaluated at. Two phases share the same rules:

- tuning: fit on ratings before ``validation_start``, evaluate on the
  validation window ``[validation_start, test_start)``;
- test: refit on everything before ``test_start``, evaluate from
  ``test_start`` to the end of the data.

A positive is a rating of at least 4.0. Each phase produces three evaluation
slices: ``main`` (users with history and targets), ``onboarding`` (users with
no positives before the cutoff, seeded with their first window positives) and
``cold`` (main users scored only on titles with no positives before the
cutoff).
"""

from dataclasses import dataclass
from datetime import date, datetime, timezone

import numpy as np
import pandas as pd
from scipy import sparse

from cinematch_research import paths
from cinematch_research.data.catalog import movielens_years

POSITIVE_RATING = 4.0
HISTORY_LENGTH = 50
ONBOARDING_HISTORY_LENGTH = 5
MIN_TRAINING_POSITIVES = 5
TOP_TITLE_COUNT = 20_000
NEW_TITLE_MIN_POSITIVES = 20
RECENT_RELEASE_YEAR = 2021
UNIVERSES = ("ucm", "u20k")
SLICES = ("main", "onboarding", "cold")
_END_OF_DATA = np.iinfo(np.int64).max


@dataclass(frozen=True)
class Phase:
    """One fit/evaluate pair: fit on ratings before ``cutoff``, score the window."""

    name: str
    cutoff: int
    window_end: int

    def describe(self) -> dict[str, str]:
        """Return the phase boundaries as ISO dates for result files."""
        end = (
            "end of data" if self.window_end == _END_OF_DATA else _iso(self.window_end)
        )
        return {"cutoff": _iso(self.cutoff), "window_end": end}


def _iso(timestamp: int) -> str:
    return datetime.fromtimestamp(timestamp, tz=timezone.utc).date().isoformat()


def _unix_seconds(day: date) -> int:
    return int(datetime(day.year, day.month, day.day, tzinfo=timezone.utc).timestamp())


def split_phases(validation_start: date, test_start: date) -> tuple[Phase, Phase]:
    """Return the tuning and test phases for the two split dates (UTC)."""
    if validation_start >= test_start:
        raise ValueError("validation must start before the test window")
    validation_cutoff = _unix_seconds(validation_start)
    test_cutoff = _unix_seconds(test_start)
    return (
        Phase("tuning", validation_cutoff, test_cutoff),
        Phase("test", test_cutoff, _END_OF_DATA),
    )


@dataclass(frozen=True)
class RaggedItems:
    """Variable-length lists of item indices, one list per user, CSR style.

    Lists keep their construction order, so histories stay chronological for
    sequence models that need it.
    """

    offsets: np.ndarray
    items: np.ndarray

    def __len__(self) -> int:
        return self.offsets.size - 1

    def row(self, position: int) -> np.ndarray:
        """Return the item indices of the user at ``position``."""
        return self.items[self.offsets[position] : self.offsets[position + 1]]

    def lengths(self) -> np.ndarray:
        """Return the list length of every user."""
        return np.diff(self.offsets)

    def rows(self, start: int, stop: int) -> "RaggedItems":
        """Return the lists at positions ``start`` to ``stop`` on their own."""
        offsets = self.offsets[start : stop + 1]
        return RaggedItems(
            offsets=offsets - offsets[0],
            items=self.items[offsets[0] : offsets[-1]],
        )

    def to_csr(self, n_items: int) -> sparse.csr_matrix:
        """Return a binary ``(users, n_items)`` float32 matrix of the lists."""
        # scipy keeps the index arrays it is given and sum_duplicates sorts
        # them in place, so the lists are copied to keep their time order.
        matrix = sparse.csr_matrix(
            (
                np.ones(self.items.size, dtype=np.float32),
                self.items.copy(),
                self.offsets.copy(),
            ),
            shape=(len(self), n_items),
        )
        matrix.sum_duplicates()
        matrix.data[:] = 1.0
        return matrix


def ragged_from_sorted(
    user_ids: np.ndarray, row_users: np.ndarray, row_items: np.ndarray
) -> RaggedItems:
    """Group ``row_items`` by user into lists aligned with sorted ``user_ids``.

    ``row_users`` must already be ordered by user; the order of items within a
    user is kept.
    """
    codes = np.searchsorted(user_ids, row_users)
    counts = np.bincount(codes, minlength=user_ids.size)
    offsets = np.zeros(user_ids.size + 1, dtype=np.int64)
    np.cumsum(counts, out=offsets[1:])
    return RaggedItems(offsets=offsets, items=row_items.astype(np.int32))


@dataclass(frozen=True)
class EvaluationSlice:
    """Users scored together, with what each model sees and what it must find.

    ``histories`` is the model input, ``targets`` the titles to retrieve and
    ``exclusions`` the titles removed from the ranking because the user had
    already rated them (plus the onboarding seed titles).
    """

    name: str
    user_ids: np.ndarray
    histories: RaggedItems
    targets: RaggedItems
    exclusions: RaggedItems

    def __len__(self) -> int:
        return self.user_ids.size


@dataclass(frozen=True)
class PhaseSplit:
    """Everything a model may fit on and every slice it is scored on.

    ``training_matrix`` rows are users with at least five visible positives
    before the cutoff. ``training_sequences`` holds the same positives as one
    time-ordered list per training user (ties by movieId), for sequence
    models. ``positive_items`` and ``positive_timestamps`` list every visible
    positive before the cutoff (all users), for count-based models.
    """

    phase: Phase
    item_ids: np.ndarray
    training_user_ids: np.ndarray
    training_matrix: sparse.csr_matrix
    training_sequences: RaggedItems
    positive_items: np.ndarray
    positive_timestamps: np.ndarray
    masked_items: np.ndarray
    cold_items: np.ndarray
    slices: dict[str, EvaluationSlice]

    @property
    def n_items(self) -> int:
        """Catalog size of the universe."""
        return self.item_ids.size

    def regime(self) -> dict:
        """Summarise the size and sparsity of this phase for result files."""
        n_users, n_items = self.training_matrix.shape
        interactions = int(self.training_matrix.nnz)
        main = self.slices["main"]
        cold_targets = int(self.cold_items[main.targets.items].sum())
        return {
            **self.phase.describe(),
            "items": int(n_items),
            "users": int(n_users),
            "interactions": interactions,
            "density": interactions / (n_users * n_items) if n_users else 0.0,
            "median_history_length": (
                float(np.median(main.histories.lengths())) if len(main) else 0.0
            ),
            "masked_items": int(self.masked_items.sum()),
            "cold_items": int(self.cold_items.sum()),
            "main_targets": int(main.targets.items.size),
            "main_cold_targets": cold_targets,
            "evaluation_users": {
                name: len(evaluation) for name, evaluation in self.slices.items()
            },
        }


@dataclass(frozen=True)
class SplitInputs:
    """Ratings plus the catalog facts the split needs."""

    ratings: pd.DataFrame
    release_year_by_movie: pd.Series
    cinematch_movie_ids: np.ndarray


def release_years(movielens_movies: pd.DataFrame, mapping: pd.DataFrame) -> pd.Series:
    """Release year per movieId: the MovieLens title year, else CineMatch's."""
    years = movielens_years(movielens_movies).astype("Float64")
    cinematch_years = mapping.set_index("movie_id")["cinematch_release_year"]
    fallback = cinematch_years.reindex(years.index).astype("Float64")
    return years.fillna(fallback)


def load_split_inputs() -> SplitInputs:
    """Read the ingested ratings, MovieLens titles and catalog mapping."""
    parquet_dir = paths.movielens_parquet_dir()
    mapping = pd.read_parquet(paths.catalog_mapping_path())
    return SplitInputs(
        ratings=pd.read_parquet(parquet_dir / "ratings.parquet"),
        release_year_by_movie=release_years(
            pd.read_parquet(parquet_dir / "movies.parquet"), mapping
        ),
        cinematch_movie_ids=np.sort(mapping["movie_id"].to_numpy(dtype=np.int32)),
    )


def select_universe(
    ratings: pd.DataFrame,
    universe: str,
    phase: Phase,
    cinematch_movie_ids: np.ndarray,
) -> np.ndarray:
    """Return the sorted movieIds a phase ranks over.

    ``ucm`` is every mapped CineMatch title first rated before the window
    ends. ``u20k`` adds the 20,000 titles with the most positives before the
    cutoff and titles first rated inside the window with at least 20 window
    positives, so new releases are present the way they are in a live
    catalog. Counts come from unmasked ratings so the masked variant ranks
    over the same titles.
    """
    if universe not in UNIVERSES:
        raise ValueError(f"unknown universe {universe!r}; expected one of {UNIVERSES}")
    movie_ids = ratings["movieId"].to_numpy()
    timestamps = ratings["timestamp"].to_numpy()
    first_rated = pd.Series(timestamps).groupby(movie_ids).min()
    released = first_rated.index[first_rated.to_numpy() < phase.window_end]
    catalog = np.intersect1d(cinematch_movie_ids, released.to_numpy())
    if universe == "ucm":
        return catalog.astype(np.int32)

    positive = ratings["rating"].to_numpy() >= POSITIVE_RATING
    before = positive & (timestamps < phase.cutoff)
    training_counts = pd.Series(movie_ids[before]).value_counts()
    ranked = pd.DataFrame(
        {"movie_id": training_counts.index, "positives": training_counts.to_numpy()}
    ).sort_values(["positives", "movie_id"], ascending=[False, True])
    top_titles = ranked["movie_id"].to_numpy()[:TOP_TITLE_COUNT]

    in_window = (
        positive & (timestamps >= phase.cutoff) & (timestamps < phase.window_end)
    )
    window_counts = pd.Series(movie_ids[in_window]).value_counts()
    first_in_window = first_rated.index[
        (first_rated.to_numpy() >= phase.cutoff)
        & (first_rated.to_numpy() < phase.window_end)
    ]
    popular_in_window = window_counts.index[
        window_counts.to_numpy() >= NEW_TITLE_MIN_POSITIVES
    ]
    new_titles = np.intersect1d(
        first_in_window.to_numpy(), popular_in_window.to_numpy()
    )
    return np.union1d(np.union1d(top_titles, catalog), new_titles).astype(np.int32)


def _positions_in_run(sorted_users: np.ndarray) -> tuple[np.ndarray, np.ndarray]:
    """Each row's position within its user's run, and that run's length."""
    run_start = np.r_[0, np.flatnonzero(np.diff(sorted_users)) + 1]
    run_length = np.diff(np.r_[run_start, sorted_users.size])
    position = np.arange(sorted_users.size) - np.repeat(run_start, run_length)
    return position, np.repeat(run_length, run_length)


def _take_last_per_user(sorted_users: np.ndarray, keep: int) -> np.ndarray:
    """Boolean mask selecting the last ``keep`` rows of each user's run."""
    position, run_length = _positions_in_run(sorted_users)
    return position >= run_length - keep


def _take_first_per_user(sorted_users: np.ndarray, keep: int) -> np.ndarray:
    """Boolean mask selecting the first ``keep`` rows of each user's run."""
    position, _ = _positions_in_run(sorted_users)
    return position < keep


def _unique_pairs(users: np.ndarray, items: np.ndarray, n_items: int) -> np.ndarray:
    """Sorted unique ``user * n_items + item`` keys."""
    return np.unique(users.astype(np.int64) * n_items + items)


def build_phase_split(
    ratings: pd.DataFrame,
    phase: Phase,
    universe_ids: np.ndarray,
    release_year_by_movie: pd.Series,
    mask_recent: bool = False,
) -> PhaseSplit:
    """Build the training data and evaluation slices for one phase.

    With ``mask_recent``, every interaction before the cutoff with a title
    released in 2021 or later is hidden from model inputs (training matrix,
    histories, counts), while window positives on those titles stay as
    targets. That mimics live titles that have no interaction data yet.
    Exclusions always use every pre-cutoff rating, since a title the user
    already rated cannot be a target either way, and slice membership uses
    every pre-cutoff positive, so both variants score the same users.
    """
    item_ids = np.asarray(universe_ids, dtype=np.int32)
    n_items = item_ids.size
    scoped = ratings[ratings["movieId"].isin(item_ids)]
    users = scoped["userId"].to_numpy(dtype=np.int64)
    items = np.searchsorted(item_ids, scoped["movieId"].to_numpy()).astype(np.int32)
    timestamps = scoped["timestamp"].to_numpy(dtype=np.int64)
    positive = scoped["rating"].to_numpy() >= POSITIVE_RATING
    before = timestamps < phase.cutoff
    in_window = (timestamps >= phase.cutoff) & (timestamps < phase.window_end)

    years = release_year_by_movie.reindex(item_ids).to_numpy(
        dtype=np.float64, na_value=np.nan
    )
    masked_items = (
        np.nan_to_num(years, nan=-1.0) >= RECENT_RELEASE_YEAR
        if mask_recent
        else np.zeros(n_items, dtype=bool)
    )
    visible_positive = before & positive & ~masked_items[items]
    user_space = int(users.max()) + 1 if users.size else 1
    visible_per_user = np.bincount(users[visible_positive], minlength=user_space)

    trainable = visible_positive & (visible_per_user[users] >= MIN_TRAINING_POSITIVES)
    training_user_ids = np.unique(users[trainable])
    training_matrix = sparse.csr_matrix(
        (
            np.ones(int(trainable.sum()), dtype=np.float32),
            (np.searchsorted(training_user_ids, users[trainable]), items[trainable]),
        ),
        shape=(training_user_ids.size, n_items),
    )
    training_matrix.sum_duplicates()
    training_matrix.data[:] = 1.0
    # Item index order equals movieId order, so it breaks timestamp ties.
    sequence_order = np.lexsort(
        (items[trainable], timestamps[trainable], users[trainable])
    )
    training_sequences = ragged_from_sorted(
        training_user_ids,
        users[trainable][sequence_order],
        items[trainable][sequence_order],
    )
    cold_items = np.bincount(items[visible_positive], minlength=n_items) == 0

    window_positive = in_window & positive
    window_users = np.unique(users[window_positive])
    # Only users with window positives can be evaluated, so their earlier
    # ratings are the only exclusions needed.
    rated = before & np.isin(users, window_users, kind="table")
    rated_users = users[rated]
    rated_items = items[rated]
    rated_before = _unique_pairs(rated_users, rated_items, n_items)
    window_keys = users[window_positive] * n_items + items[window_positive]
    unseen = ~np.isin(window_keys, rated_before)
    target_users = users[window_positive][unseen]
    target_items = items[window_positive][unseen]
    target_times = timestamps[window_positive][unseen]

    # Slice membership counts every positive before the cutoff, masked or
    # not, so masking changes what models see but never who is scored or on
    # what. A user whose only positives are on masked titles stays in main
    # with an empty model history.
    positives_per_user = np.bincount(users[before & positive], minlength=user_space)
    has_history = positives_per_user[target_users] > 0
    main = _main_slice(
        target_users[has_history],
        target_items[has_history],
        users[visible_positive],
        items[visible_positive],
        timestamps[visible_positive],
        rated_users,
        rated_items,
    )
    onboarding = _onboarding_slice(
        target_users[~has_history],
        target_items[~has_history],
        target_times[~has_history],
        rated_users,
        rated_items,
    )
    return PhaseSplit(
        phase=phase,
        item_ids=item_ids,
        training_user_ids=training_user_ids,
        training_matrix=training_matrix,
        training_sequences=training_sequences,
        positive_items=items[visible_positive],
        positive_timestamps=timestamps[visible_positive],
        masked_items=masked_items,
        cold_items=cold_items,
        slices={
            "main": main,
            "onboarding": onboarding,
            "cold": _cold_slice(main, cold_items),
        },
    )


def _exclusions(
    user_ids: np.ndarray, rated_users: np.ndarray, rated_items: np.ndarray
) -> RaggedItems:
    selected = np.isin(rated_users, user_ids, kind="table")
    order = np.lexsort((rated_items[selected], rated_users[selected]))
    pair_users = rated_users[selected][order]
    pair_items = rated_items[selected][order]
    first = np.ones(pair_users.size, dtype=bool)
    first[1:] = (np.diff(pair_users) != 0) | (np.diff(pair_items) != 0)
    return ragged_from_sorted(user_ids, pair_users[first], pair_items[first])


def _main_slice(
    target_users: np.ndarray,
    target_items: np.ndarray,
    positive_users: np.ndarray,
    positive_items: np.ndarray,
    positive_times: np.ndarray,
    rated_users: np.ndarray,
    rated_items: np.ndarray,
) -> EvaluationSlice:
    user_ids = np.unique(target_users)
    target_order = np.lexsort((target_items, target_users))

    selected = np.isin(positive_users, user_ids, kind="table")
    history_users = positive_users[selected]
    # Item index order equals movieId order, so it breaks timestamp ties.
    order = np.lexsort(
        (positive_items[selected], positive_times[selected], history_users)
    )
    history_users = history_users[order]
    history_items = positive_items[selected][order]
    recent = _take_last_per_user(history_users, HISTORY_LENGTH)
    return EvaluationSlice(
        name="main",
        user_ids=user_ids,
        histories=ragged_from_sorted(
            user_ids, history_users[recent], history_items[recent]
        ),
        targets=ragged_from_sorted(
            user_ids, target_users[target_order], target_items[target_order]
        ),
        exclusions=_exclusions(user_ids, rated_users, rated_items),
    )


def _onboarding_slice(
    window_users: np.ndarray,
    window_items: np.ndarray,
    window_times: np.ndarray,
    rated_users: np.ndarray,
    rated_items: np.ndarray,
) -> EvaluationSlice:
    order = np.lexsort((window_items, window_times, window_users))
    sorted_users = window_users[order]
    sorted_items = window_items[order]
    per_user = np.bincount(sorted_users) if sorted_users.size else np.zeros(1, int)
    enough = per_user[sorted_users] > ONBOARDING_HISTORY_LENGTH
    sorted_users = sorted_users[enough]
    sorted_items = sorted_items[enough]
    user_ids = np.unique(sorted_users)

    seed = _take_first_per_user(sorted_users, ONBOARDING_HISTORY_LENGTH)
    histories = ragged_from_sorted(user_ids, sorted_users[seed], sorted_items[seed])
    target_order = np.lexsort((sorted_items[~seed], sorted_users[~seed]))
    targets = ragged_from_sorted(
        user_ids,
        sorted_users[~seed][target_order],
        sorted_items[~seed][target_order],
    )
    exclusions = _exclusions(
        user_ids,
        np.concatenate([rated_users, sorted_users[seed]]),
        np.concatenate([rated_items, sorted_items[seed]]),
    )
    return EvaluationSlice(
        name="onboarding",
        user_ids=user_ids,
        histories=histories,
        targets=targets,
        exclusions=exclusions,
    )


def _cold_slice(main: EvaluationSlice, cold_items: np.ndarray) -> EvaluationSlice:
    """Main users restricted to targets on titles with no visible positives."""
    lengths = main.targets.lengths()
    row_users = np.repeat(main.user_ids, lengths)
    is_cold = cold_items[main.targets.items]
    user_ids = np.unique(row_users[is_cold])
    keep_rows = np.flatnonzero(np.isin(main.user_ids, user_ids))
    return EvaluationSlice(
        name="cold",
        user_ids=user_ids,
        histories=_select_rows(main.histories, keep_rows),
        targets=ragged_from_sorted(
            user_ids, row_users[is_cold], main.targets.items[is_cold]
        ),
        exclusions=_select_rows(main.exclusions, keep_rows),
    )


def _select_rows(lists: RaggedItems, rows: np.ndarray) -> RaggedItems:
    lengths = lists.lengths()[rows]
    offsets = np.zeros(rows.size + 1, dtype=np.int64)
    np.cumsum(lengths, out=offsets[1:])
    items = (
        np.concatenate([lists.row(row) for row in rows])
        if rows.size
        else np.zeros(0, dtype=np.int32)
    )
    return RaggedItems(offsets=offsets, items=items.astype(np.int32))
