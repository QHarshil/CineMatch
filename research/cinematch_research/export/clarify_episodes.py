"""Write clarify-simulator episodes from ucm test users.

    python -m cinematch_research.export.clarify_episodes

Each line is one ucm ``main`` test-phase user. The target is the first title
they liked in the test window (ties by movieId). The candidates are the 200
titles EASE ranks highest from their history before the cutoff, best first,
with every title they had already rated removed. EASE is refit on
everything before the test cutoff with the penalty the tuning phase picks.

The Go simulator in ``backend/cmd/clarifysim`` reads the file, and rejects
unknown fields, so each title carries exactly the fields of its
``episodeTitle``. The file lands under the data directory and is never
committed, because it is derived from MovieLens ratings.
"""

import argparse
import json
from collections.abc import Iterator
from pathlib import Path

import numpy as np
import pandas as pd

from cinematch_research import paths
from cinematch_research.data.split import (
    POSITIVE_RATING,
    EvaluationSlice,
    Phase,
    load_split_inputs,
)
from cinematch_research.harness import (
    ExperimentConfig,
    build_splits,
    rank_slice,
    tune_ease,
)
from cinematch_research.models.ease import EaseModel, ease_weights, gram_matrix

UNIVERSE = "ucm"
CANDIDATES = 200
EPISODE_PREFIX = "ucm-"


def earliest_targets(
    evaluation: EvaluationSlice,
    item_ids: np.ndarray,
    ratings: pd.DataFrame,
    phase: Phase,
) -> np.ndarray:
    """Universe index of each user's first target, ties to the lower movieId.

    A target's time is the user's positive rating of it inside the window.
    """
    lengths = evaluation.targets.lengths()
    targets = pd.DataFrame(
        {
            "userId": np.repeat(evaluation.user_ids, lengths),
            "movieId": item_ids[evaluation.targets.items],
            "item": evaluation.targets.items,
        }
    )
    in_window = ratings[
        (ratings["timestamp"] >= phase.cutoff)
        & (ratings["timestamp"] < phase.window_end)
        & (ratings["rating"] >= POSITIVE_RATING)
    ]
    timed = targets.merge(
        in_window[["userId", "movieId", "timestamp"]], on=["userId", "movieId"]
    )
    first = (
        timed.sort_values(["userId", "timestamp", "movieId"])
        .drop_duplicates("userId")
        .set_index("userId")["item"]
    )
    missing = np.setdiff1d(evaluation.user_ids, first.index.to_numpy())
    if missing.size:
        raise ValueError(f"{missing.size} users have no timed target in the window")
    return first.reindex(evaluation.user_ids).to_numpy(dtype=np.int32)


def _optional_int(value) -> int | None:
    return None if pd.isna(value) else int(value)


def _optional_text(value) -> str | None:
    return None if pd.isna(value) else str(value)


def title_objects(
    item_ids: np.ndarray, mapping: pd.DataFrame, movies: pd.DataFrame
) -> list[dict]:
    """One CineMatch title object per universe index, in the episode schema.

    ``movies`` is the CineMatch catalog snapshot and ``mapping`` the
    MovieLens join. Values the catalog lacks are written as null, which the
    simulator reads as unknown.
    """
    joined = (
        mapping.set_index("movie_id")[["cinematch_id"]]
        .reindex(item_ids)
        .merge(
            movies.set_index("id"),
            how="left",
            left_on="cinematch_id",
            right_index=True,
        )
    )
    if len(joined) != item_ids.size or joined["media_type"].isna().any():
        raise ValueError("every universe title needs a CineMatch catalog row")
    return [
        {
            "id": row.cinematch_id,
            "title": row.title,
            "media_type": row.media_type,
            "genres": (
                [] if row.genres is None else [str(genre) for genre in row.genres]
            ),
            "release_year": _optional_int(row.release_year),
            "original_language": _optional_text(row.original_language),
            "runtime": _optional_int(row.runtime),
        }
        for row in joined.itertuples()
    ]


def build_episodes(
    evaluation: EvaluationSlice,
    ranked: np.ndarray,
    targets: np.ndarray,
    titles: list[dict],
) -> Iterator[dict]:
    """One episode per user, in user order."""
    for row, user_id in enumerate(evaluation.user_ids):
        candidates = ranked[row][ranked[row] >= 0]
        yield {
            "episode": f"{EPISODE_PREFIX}{int(user_id)}",
            "target": titles[targets[row]],
            "candidates": [titles[item] for item in candidates],
        }


def main() -> None:
    """Fit EASE on ucm, rank every main test user and write the episodes."""
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument(
        "--out",
        type=Path,
        default=paths.clarify_episodes_path(UNIVERSE),
        help="JSON lines file to write",
    )
    args = parser.parse_args()

    inputs = load_split_inputs()
    config = ExperimentConfig.from_toml(paths.CONFIGS_DIR / f"{UNIVERSE}.toml")
    tuning_split, test_split = build_splits(inputs, config)
    l2 = tune_ease(tuning_split, config)["ease"]["selected_lambda"]
    model = EaseModel(ease_weights(gram_matrix(test_split.training_matrix), l2))
    main_slice = test_split.slices["main"]
    ranked = rank_slice(
        model, main_slice, test_split.n_items, CANDIDATES, config.batch_size
    )
    targets = earliest_targets(
        main_slice, test_split.item_ids, inputs.ratings, test_split.phase
    )
    titles = title_objects(
        test_split.item_ids,
        pd.read_parquet(paths.catalog_mapping_path()),
        pd.read_parquet(paths.cinematch_movies_path()),
    )

    args.out.parent.mkdir(parents=True, exist_ok=True)
    in_pool = 0
    with args.out.open("w", encoding="utf-8") as episodes_file:
        for row, episode in enumerate(
            build_episodes(main_slice, ranked, targets, titles)
        ):
            in_pool += bool(np.isin(targets[row], ranked[row]))
            episodes_file.write(json.dumps(episode, ensure_ascii=False) + "\n")
    print(
        f"{len(main_slice):,} episodes, EASE lambda {l2:g}, target in the top "
        f"{CANDIDATES} for {in_pool:,} -> {args.out}"
    )


if __name__ == "__main__":
    main()
