"""Recent-popularity baseline: rank titles by positives in the last year.

The same list goes to every user, so it is the floor any personalised model
must beat. A one-year window favours what is popular at the cutoff over
titles that piled up ratings decades ago.
"""

from dataclasses import dataclass

import numpy as np
from scipy import sparse

WINDOW_DAYS = 365
_SECONDS_PER_DAY = 86_400


@dataclass(frozen=True)
class PopularityModel:
    """Item scores shared by every user."""

    item_scores: np.ndarray

    @classmethod
    def fit(
        cls,
        positive_items: np.ndarray,
        positive_timestamps: np.ndarray,
        cutoff: int,
        n_items: int,
        window_days: int = WINDOW_DAYS,
    ) -> "PopularityModel":
        """Count each item's positives in the ``window_days`` before ``cutoff``.

        Ties on the recent count are broken by the all-time count before the
        cutoff, which is folded in as a fraction below one so it never
        outranks a whole recent positive.
        """
        if (positive_timestamps >= cutoff).any():
            raise ValueError("popularity must be fit on events before the cutoff")
        recent = positive_timestamps >= cutoff - window_days * _SECONDS_PER_DAY
        recent_counts = np.bincount(positive_items[recent], minlength=n_items)
        all_counts = np.bincount(positive_items, minlength=n_items)
        tie_break = all_counts / (all_counts.max(initial=0) + 1.0)
        return cls(item_scores=(recent_counts + tie_break).astype(np.float64))

    def score(self, histories: sparse.csr_matrix) -> np.ndarray:
        """Return a ``(users, items)`` score array; histories are ignored."""
        return np.tile(self.item_scores, (histories.shape[0], 1))
