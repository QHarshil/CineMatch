"""EASE: a closed-form item-item linear autoencoder (Steck, WWW 2019).

With ``P = (X^T X + lambda I)^-1`` the weights are ``B = I - P / diag(P)``,
which is ``B_ij = -P_ij / P_jj`` off the diagonal and zero on it. A user's
scores are their history row times ``B``.

Everything stays in float32: a 20,000-item model needs 1.6 GB per dense
matrix, and the solve holds three of them at peak (the Gram matrix, its
Cholesky factor and ``P``).
"""

from collections.abc import Callable, Sequence
from dataclasses import dataclass

import numpy as np
from scipy import linalg, sparse

from cinematch_research.ranking import top_k_indices

SERVED_NEIGHBORS = 20
# Rows pruned per block, so the argpartition index array stays near 160 MB.
_PRUNE_BLOCK_ROWS = 1024


def gram_matrix(training_matrix: sparse.csr_matrix) -> np.ndarray:
    """Return the dense float32 item co-occurrence matrix ``X^T X``.

    Counts stay exact in float32 up to 2^24, far above any co-occurrence in
    MovieLens.
    """
    binary = training_matrix.astype(np.float32)
    co_occurrence = (binary.T @ binary).tocsr()
    return co_occurrence.toarray()


def ease_weights(gram: np.ndarray, l2: float) -> np.ndarray:
    """Solve the EASE weights for one regularisation strength.

    ``gram`` is left untouched so several strengths can reuse it.
    """
    if l2 <= 0:
        raise ValueError("EASE needs a positive l2 penalty")
    regularised = gram.astype(np.float32, copy=True)
    regularised[np.diag_indices_from(regularised)] += np.float32(l2)
    # LAPACK works in Fortran order. The matrix is symmetric, so its transpose
    # is the same matrix in Fortran order, and the identity is built in that
    # order too; both are then overwritten in place instead of copied.
    factor = linalg.cho_factor(regularised.T, overwrite_a=True, check_finite=False)
    identity = np.zeros(gram.shape, dtype=np.float32, order="F")
    np.fill_diagonal(identity, 1.0)
    solved = linalg.cho_solve(factor, identity, overwrite_b=True, check_finite=False)
    del factor, regularised
    # P is symmetric too, so the C-ordered view of the solution is P itself.
    precision = solved.T
    diagonal = np.diag(precision).copy()
    precision /= -diagonal[np.newaxis, :]
    np.fill_diagonal(precision, 0.0)
    return precision


def prune_to_top_neighbors(
    weights: np.ndarray, neighbors: int = SERVED_NEIGHBORS
) -> sparse.csr_matrix:
    """Keep each item's ``neighbors`` largest outgoing weights.

    Row ``i`` holds what a liked title ``i`` adds to every candidate, so a
    served model stores one short neighbour list per title. Ties at the
    boundary go to the lower item index.
    """
    n_items = weights.shape[0]
    keep = min(neighbors, n_items - 1)
    columns = np.empty((n_items, keep), dtype=np.int32)
    for start in range(0, n_items, _PRUNE_BLOCK_ROWS):
        block = weights[start : start + _PRUNE_BLOCK_ROWS].copy()
        # The zero self-weight must not take a neighbour slot.
        block[np.arange(block.shape[0]), np.arange(start, start + block.shape[0])] = (
            -np.inf
        )
        columns[start : start + block.shape[0]] = top_k_indices(block, keep)
    rows = np.repeat(np.arange(n_items), keep)
    values = weights[rows, columns.ravel()]
    pruned = sparse.csr_matrix(
        (values.astype(np.float32), (rows, columns.ravel())), shape=weights.shape
    )
    pruned.eliminate_zeros()
    return pruned


@dataclass(frozen=True)
class EaseModel:
    """Item-item weights, dense for full EASE or sparse for the served top-k."""

    weights: np.ndarray | sparse.csr_matrix

    def score(self, histories: sparse.csr_matrix) -> np.ndarray:
        """Return dense ``(users, items)`` scores for binary history rows."""
        rows = histories.astype(np.float32)
        if sparse.issparse(self.weights):
            return (rows @ self.weights).toarray()
        # A dense BLAS product beats scipy's single-threaded sparse-dense one.
        return rows.toarray() @ self.weights


def select_lambda(
    lambdas: Sequence[float], validation_score: Callable[[float], float]
) -> tuple[float, dict[float, float]]:
    """Return the strength with the best validation score and every score.

    Ties keep the earlier, smaller strength in ``lambdas``.
    """
    scores = {float(l2): float(validation_score(float(l2))) for l2 in lambdas}
    best = max(scores, key=lambda l2: (scores[l2], -list(scores).index(l2)))
    return best, scores


def is_interior(lambdas: Sequence[float], selected: float) -> bool:
    """Whether ``selected`` lies strictly inside the grid's range.

    A pick at either end means the best strength may lie outside the grid,
    so the grid should be widened before the test run is trusted.
    """
    return min(lambdas) < selected < max(lambdas)
