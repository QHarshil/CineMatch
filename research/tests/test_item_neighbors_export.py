"""The served neighbour lists must score exactly like the EASE top-20 model."""

import re

import numpy as np
import pandas as pd
import pytest
from scipy import sparse

from cinematch_research import paths
from cinematch_research.export.item_neighbors import (
    MAX_MODEL_VERSION,
    cinematch_ids,
    neighbor_file,
    neighbor_rows,
)
from cinematch_research.models.ease import (
    EaseModel,
    ease_weights,
    prune_to_top_neighbors,
)

N_ITEMS = 12
NEIGHBORS = 4


def pruned_model(seed: int = 0) -> sparse.csr_matrix:
    rng = np.random.default_rng(seed)
    histories = (rng.random((300, N_ITEMS)) < 0.3).astype(np.float32)
    weights = ease_weights(histories.T @ histories, l2=5.0)
    return prune_to_top_neighbors(weights, NEIGHBORS)


def uuids(n: int) -> np.ndarray:
    return np.array(
        [f"00000000-0000-0000-0000-{i:012d}" for i in range(n)], dtype=object
    )


def scores_from_rows(rows: list[dict], history: set[str]) -> dict[str, float]:
    """What match_movies_by_neighbors sums for one user."""
    scores: dict[str, float] = {}
    for row in rows:
        if row["movie_id"] in history:
            scores[row["neighbor_id"]] = (
                scores.get(row["neighbor_id"], 0.0) + row["weight"]
            )
    return scores


def test_rows_rebuild_the_pruned_matrix():
    pruned = pruned_model()
    ids = uuids(N_ITEMS)
    rows = neighbor_rows(pruned, ids)
    assert len(rows) == pruned.nnz
    index = {uuid: i for i, uuid in enumerate(ids)}
    rebuilt = sparse.csr_matrix(
        (
            [row["weight"] for row in rows],
            (
                [index[row["movie_id"]] for row in rows],
                [index[row["neighbor_id"]] for row in rows],
            ),
        ),
        shape=pruned.shape,
    )
    np.testing.assert_array_equal(rebuilt.toarray(), pruned.toarray())
    assert all(row["movie_id"] != row["neighbor_id"] for row in rows)


def test_rows_are_grouped_by_title_largest_weight_first():
    rows = neighbor_rows(pruned_model(), uuids(N_ITEMS))
    frame = pd.DataFrame(rows)
    assert frame.groupby("movie_id").size().max() <= NEIGHBORS
    for _, group in frame.groupby("movie_id", sort=False):
        assert group["weight"].is_monotonic_decreasing


def test_summed_rows_match_the_model_scores():
    pruned = pruned_model(seed=3)
    ids = uuids(N_ITEMS)
    rows = neighbor_rows(pruned, ids)
    rng = np.random.default_rng(4)
    histories = sparse.csr_matrix((rng.random((20, N_ITEMS)) < 0.25).astype(np.float32))
    expected = EaseModel(pruned).score(histories)
    for user in range(histories.shape[0]):
        history = {ids[i] for i in histories[user].indices}
        got = scores_from_rows(rows, history)
        for item, uuid in enumerate(ids):
            assert got.get(uuid, 0.0) == pytest.approx(
                float(expected[user, item]), abs=1e-6
            )


def test_non_finite_weights_are_rejected():
    pruned = pruned_model()
    pruned.data[0] = np.nan
    with pytest.raises(ValueError, match="non-finite"):
        neighbor_rows(pruned, uuids(N_ITEMS))


def test_cinematch_ids_follow_the_universe_order():
    mapping = pd.DataFrame({"movie_id": [30, 10, 20], "cinematch_id": ["c", "a", "b"]})
    assert list(cinematch_ids(np.array([10, 20, 30]), mapping)) == ["a", "b", "c"]


@pytest.mark.parametrize(
    "mapping",
    [
        pd.DataFrame({"movie_id": [10, 20], "cinematch_id": ["a", "b"]}),
        pd.DataFrame({"movie_id": [10, 20, 30], "cinematch_id": ["a", "b", "a"]}),
        pd.DataFrame(
            {"movie_id": [10, 20, 30, 30], "cinematch_id": ["a", "b", "c", "d"]}
        ),
    ],
)
def test_cinematch_ids_reject_missing_or_shared_ids(mapping):
    with pytest.raises(ValueError):
        cinematch_ids(np.array([10, 20, 30]), mapping)


def test_neighbor_file_checks_the_version_length():
    document = neighbor_file([], "ease-top20-ucm-2026-12-02", 2.0, "2023-01-01", 556)
    assert document["source"] == "MovieLens 32M"
    assert document["trained_before"] == "2023-01-01"
    with pytest.raises(ValueError):
        neighbor_file([], "v" * (MAX_MODEL_VERSION + 1), 2.0, "2023-01-01", 556)
    with pytest.raises(ValueError):
        neighbor_file([], "", 2.0, "2023-01-01", 556)


def go_json_tags(path, struct: str) -> set[str]:
    source = path.read_text(encoding="utf-8")
    body = re.search(rf"type {struct} struct \{{(.*?)\n\}}", source, re.S)
    assert body, f"{struct} not found in {path}"
    return set(re.findall(r'json:"([a-z_]+)"', body.group(1)))


def test_field_names_match_the_go_loader():
    backend = paths.REPO_ROOT / "backend"
    loader = backend / "cmd" / "loadneighbors" / "main.go"
    document = neighbor_file(
        neighbor_rows(pruned_model(), uuids(N_ITEMS)), "v1", 2.0, "2023-01-01", 12
    )
    assert set(document) == go_json_tags(loader, "neighborFile")
    row_fields = set(document["neighbors"][0])
    assert row_fields == go_json_tags(loader, "neighborRow")
    # The loader sends ItemNeighbor rows, which jsonb_to_recordset reads by name.
    assert row_fields == go_json_tags(backend / "db" / "neighbors.go", "ItemNeighbor")
