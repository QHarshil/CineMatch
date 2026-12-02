"""Deterministic top-k selection over score rows."""

import numpy as np


def top_k_indices(scores: np.ndarray, k: int) -> np.ndarray:
    """Return each row's ``k`` highest-scoring column indices, best first.

    Ties go to the lower column index, so a run gives the same lists on any
    machine. Columns scored ``-inf`` (excluded titles) are never returned;
    rows with fewer than ``k`` finite scores are padded with ``-1``.
    """
    n_rows, n_columns = scores.shape
    keep = min(k, n_columns)
    ranked = np.full((n_rows, k), -1, dtype=np.int32)
    if keep == 0:
        return ranked
    # argpartition finds the k-th best value fast but splits boundary ties
    # arbitrarily, so each row is rebuilt from that threshold.
    candidates = np.argpartition(-scores, keep - 1, axis=1)[:, :keep]
    for row in range(n_rows):
        values = scores[row]
        threshold = values[candidates[row]].min()
        above = np.flatnonzero(values > threshold)
        tied = np.flatnonzero(values == threshold)[: keep - above.size]
        chosen = np.concatenate([above, tied])
        chosen = chosen[np.lexsort((chosen, -values[chosen]))]
        chosen = chosen[np.isfinite(values[chosen])]
        ranked[row, : chosen.size] = chosen
    return ranked
