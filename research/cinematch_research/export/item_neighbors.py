"""Write the EASE top-20 neighbour lists the backend serves.

    python -m cinematch_research.export.item_neighbors

The model is the ucm EASE top-20 the test run scored: refit on every positive
before the test cutoff with the penalty the tuning phase picks, each title
keeping its 20 largest outgoing weights. A user's score for a candidate is the
sum of the weights from the titles in their history, which is what
``match_movies_by_neighbors`` in migration 0018 computes.

The file is derived from MovieLens ratings, so it lands under the data
directory and is never committed. ``backend/cmd/loadneighbors`` loads it.
"""

import argparse
import hashlib
import json
from datetime import date
from pathlib import Path

import numpy as np
import pandas as pd
from scipy import sparse

from cinematch_research import paths
from cinematch_research.data.split import load_split_inputs
from cinematch_research.harness import ExperimentConfig, build_splits, tune_ease
from cinematch_research.models.ease import (
    ease_weights,
    gram_matrix,
    prune_to_top_neighbors,
)

UNIVERSE = "ucm"
# migrations/0018_item_neighbors.sql caps model_version at 60 characters.
MAX_MODEL_VERSION = 60


def cinematch_ids(item_ids: np.ndarray, mapping: pd.DataFrame) -> np.ndarray:
    """The CineMatch movie UUID of each universe index.

    Every universe title must map to exactly one CineMatch movie, or two
    MovieLens titles would write to the same neighbour key.
    """
    if (
        mapping["movie_id"].duplicated().any()
        or mapping["cinematch_id"].duplicated().any()
    ):
        raise ValueError("the catalog mapping must be one to one")
    ids = mapping.set_index("movie_id")["cinematch_id"].reindex(item_ids)
    if ids.isna().any():
        raise ValueError(
            f"{int(ids.isna().sum())} universe titles have no CineMatch id"
        )
    return ids.to_numpy(dtype=object)


def neighbor_rows(pruned: sparse.csr_matrix, ids: np.ndarray) -> list[dict]:
    """One row per stored weight, by title and then by weight, largest first.

    Row ``i`` of ``pruned`` holds what liking title ``i`` adds to each
    neighbour, so ``movie_id`` is the liked title and ``neighbor_id`` the
    candidate.
    """
    rows = []
    for item in range(pruned.shape[0]):
        start, end = pruned.indptr[item], pruned.indptr[item + 1]
        columns, weights = pruned.indices[start:end], pruned.data[start:end]
        if not np.isfinite(weights).all():
            raise ValueError(f"title {ids[item]} has a non-finite weight")
        for order in np.lexsort((columns, -weights)):
            rows.append(
                {
                    "movie_id": ids[item],
                    "neighbor_id": ids[columns[order]],
                    "weight": float(weights[order]),
                }
            )
    return rows


def neighbor_file(
    rows: list[dict], model_version: str, l2: float, trained_before: str, titles: int
) -> dict:
    """The JSON document ``backend/cmd/loadneighbors`` reads."""
    if not 0 < len(model_version) <= MAX_MODEL_VERSION:
        raise ValueError(f"model_version must be 1 to {MAX_MODEL_VERSION} characters")
    return {
        "model_version": model_version,
        "source": "MovieLens 32M",
        "lambda": l2,
        "trained_before": trained_before,
        "titles": titles,
        "neighbors": rows,
    }


def main() -> None:
    """Fit EASE top-20 on ucm and write its neighbour lists."""
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument(
        "--out",
        type=Path,
        default=paths.served_neighbors_path(UNIVERSE),
        help="JSON file to write",
    )
    args = parser.parse_args()

    inputs = load_split_inputs()
    config = ExperimentConfig.from_toml(paths.CONFIGS_DIR / f"{UNIVERSE}.toml")
    tuning_split, test_split = build_splits(inputs, config)
    l2 = tune_ease(tuning_split, config)["ease_top20"]["selected_lambda"]
    weights = ease_weights(gram_matrix(test_split.training_matrix), l2)
    pruned = prune_to_top_neighbors(weights, config.top20_neighbors)
    del weights
    ids = cinematch_ids(
        test_split.item_ids, pd.read_parquet(paths.catalog_mapping_path())
    )
    rows = neighbor_rows(pruned, ids)
    trained_before = test_split.phase.describe()["cutoff"]
    document = neighbor_file(
        rows,
        f"ease-top20-{UNIVERSE}-{date.today().isoformat()}",
        l2,
        trained_before,
        int(test_split.n_items),
    )

    args.out.parent.mkdir(parents=True, exist_ok=True)
    encoded = json.dumps(document, separators=(",", ":")).encode("utf-8")
    args.out.write_bytes(encoded)
    print(
        f"{len(rows):,} neighbours over {test_split.n_items:,} titles, lambda {l2:g}, "
        f"trained before {trained_before}, sha256 {hashlib.sha256(encoded).hexdigest()} "
        f"-> {args.out}"
    )


if __name__ == "__main__":
    main()
