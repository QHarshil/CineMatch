"""EASE, popularity and top-k selection on tiny hand-built inputs."""

import numpy as np
import pytest
from scipy import sparse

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

DAY = 86_400


def planted_matrix() -> sparse.csr_matrix:
    """Items 0 and 1 always appear together, as do 2 and 3; item 4 is noise."""
    rng = np.random.default_rng(0)
    rows = []
    for _ in range(40):
        rows.append([1, 1, 0, 0, int(rng.random() < 0.3)])
    for _ in range(40):
        rows.append([0, 0, 1, 1, int(rng.random() < 0.3)])
    for _ in range(10):
        rows.append([int(rng.random() < 0.5) for _ in range(5)])
    return sparse.csr_matrix(np.array(rows, dtype=np.float32))


def test_ease_matches_the_closed_form_in_float64():
    matrix = planted_matrix()
    weights = ease_weights(gram_matrix(matrix), l2=5.0)
    dense = matrix.toarray().astype(np.float64)
    precision = np.linalg.inv(dense.T @ dense + 5.0 * np.eye(5))
    expected = np.eye(5) - precision / np.diag(precision)[np.newaxis, :]
    np.fill_diagonal(expected, 0.0)
    assert weights.dtype == np.float32
    assert np.allclose(weights, expected, atol=1e-5)
    assert np.all(np.diag(weights) == 0.0)


def test_ease_recovers_the_planted_co_occurrence():
    model = EaseModel(ease_weights(gram_matrix(planted_matrix()), l2=5.0))
    assert np.argmax(model.weights[0]) == 1
    assert np.argmax(model.weights[2]) == 3
    histories = sparse.csr_matrix(np.array([[1, 0, 0, 0, 0], [0, 0, 0, 1, 0]]))
    scores = model.score(histories)
    assert np.argsort(-scores[0])[0] == 1
    assert np.argsort(-scores[1])[0] == 2


def test_ease_rejects_a_non_positive_penalty():
    with pytest.raises(ValueError):
        ease_weights(np.eye(3, dtype=np.float32), 0.0)


def test_pruning_keeps_the_strongest_outgoing_weights():
    weights = np.array(
        [
            [0.0, 0.5, 0.9, 0.1],
            [0.2, 0.0, 0.2, 0.2],
            [0.3, -0.4, 0.0, 0.8],
            [0.0, 0.0, 0.0, 0.0],
        ],
        dtype=np.float32,
    )
    pruned = prune_to_top_neighbors(weights, neighbors=2).toarray()
    assert np.allclose(pruned[0], [0.0, 0.5, 0.9, 0.0])
    # Three-way tie: the lower item indices win.
    assert np.allclose(pruned[1], [0.2, 0.0, 0.2, 0.0])
    assert np.allclose(pruned[2], [0.3, 0.0, 0.0, 0.8])
    assert np.allclose(pruned[3], 0.0)
    assert np.all(np.diag(pruned) == 0.0)


def test_pruned_model_scores_through_the_sparse_weights():
    weights = ease_weights(gram_matrix(planted_matrix()), l2=5.0)
    pruned = EaseModel(prune_to_top_neighbors(weights, neighbors=1))
    scores = pruned.score(sparse.csr_matrix(np.array([[1, 0, 0, 0, 0]])))
    assert scores.shape == (1, 5)
    assert np.flatnonzero(scores[0]).tolist() == [1]


def test_select_lambda_picks_the_best_validation_score():
    validation = {100.0: 0.11, 250.0: 0.14, 500.0: 0.13, 1000.0: 0.14, 2000.0: 0.09}
    best, scores = select_lambda(validation, validation.__getitem__)
    assert best == 250.0
    assert scores == validation


def test_is_interior_flags_picks_at_either_end_of_the_grid():
    grid = (10.0, 50.0, 100.0)
    assert is_interior(grid, 50.0)
    assert not is_interior(grid, 10.0)
    assert not is_interior(grid, 100.0)
    # Grid order does not matter.
    assert not is_interior((100.0, 10.0, 50.0), 100.0)


def test_popularity_counts_only_the_last_year_before_the_cutoff():
    cutoff = 1000 * DAY
    items = np.array([0, 0, 0, 1, 1, 2, 2, 2, 2])
    timestamps = np.array(
        [cutoff - 10 * DAY] * 3
        + [cutoff - 20 * DAY] * 2
        # Item 2 was popular more than a year ago, which only breaks ties.
        + [cutoff - 400 * DAY] * 4
    )
    model = PopularityModel.fit(items, timestamps, cutoff, n_items=4)
    assert np.argsort(-model.item_scores).tolist()[:3] == [0, 1, 2]
    assert np.floor(model.item_scores).tolist() == [3.0, 2.0, 0.0, 0.0]
    assert model.item_scores[2] > model.item_scores[3]
    assert model.score(sparse.csr_matrix((2, 4))).shape == (2, 4)


def test_popularity_refuses_events_from_the_window():
    with pytest.raises(ValueError):
        PopularityModel.fit(np.array([0]), np.array([10]), cutoff=10, n_items=1)


def test_top_k_breaks_ties_by_index_and_drops_exclusions():
    scores = np.array(
        [
            [0.5, 0.9, 0.5, 0.5, 0.1],
            [-np.inf, 0.2, -np.inf, -np.inf, -np.inf],
        ]
    )
    ranked = top_k_indices(scores, 3)
    assert ranked.tolist() == [[1, 0, 2], [1, -1, -1]]
    assert top_k_indices(scores, 8)[0].tolist() == [1, 0, 2, 3, 4, -1, -1, -1]
