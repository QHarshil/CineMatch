"""Full-catalog ranking metrics.

Each per-user function takes one user's ranking over the whole catalog after
their already-rated titles were removed, so every unrated title competes and
no negatives are sampled. Targets that fall outside the ranked list still
count against recall and NDCG.
"""

from collections.abc import Iterable, Sequence

import numpy as np
from scipy.stats import rankdata


def _hits(ranked_ids: Sequence[int], target_ids: Iterable[int], k: int) -> np.ndarray:
    """Return a boolean array marking which of the top ``k`` ids are targets."""
    targets = set(int(target) for target in target_ids)
    return np.fromiter(
        (int(ranked) in targets for ranked in ranked_ids[:k]), dtype=bool
    )


def recall_at_k(ranked_ids: Sequence[int], target_ids: Iterable[int], k: int) -> float:
    """Hits in the top ``k`` divided by ``min(k, |targets|)``.

    Capping the denominator at ``k`` keeps a perfect top-k list at 1.0 for
    users with more targets than slots.
    """
    targets = set(int(target) for target in target_ids)
    if not targets:
        return 0.0
    hits = _hits(ranked_ids, targets, k)
    return float(hits.sum()) / min(k, len(targets))


def ndcg_at_k(ranked_ids: Sequence[int], target_ids: Iterable[int], k: int) -> float:
    """NDCG@k with binary gains.

    The ideal DCG places ``min(k, |targets|)`` hits at the top, so targets the
    model never ranked lower the score instead of disappearing.
    """
    targets = set(int(target) for target in target_ids)
    if not targets:
        return 0.0
    hits = _hits(ranked_ids, targets, k)
    discounts = 1.0 / np.log2(np.arange(2, k + 2))
    dcg = float(np.sum(discounts[: hits.size][hits]))
    idcg = float(np.sum(discounts[: min(k, len(targets))]))
    return dcg / idcg


def coverage_at_k(all_users_topk: Iterable[Sequence[int]], catalog_size: int) -> float:
    """Share of the catalog that appears in at least one user's top-k list.

    ``all_users_topk`` holds lists already cut to ``k``. Negative ids are
    padding for users with fewer rankable titles than ``k`` and are ignored.
    """
    if catalog_size <= 0:
        raise ValueError("catalog_size must be positive")
    recommended = set()
    for topk in all_users_topk:
        recommended.update(int(movie) for movie in topk if movie >= 0)
    return len(recommended) / catalog_size


def popularity_percentiles(item_popularity: np.ndarray) -> np.ndarray:
    """Convert per-item popularity counts into percentiles in (0, 100].

    Ties share their average rank, so the many titles with zero interactions
    sit together at the bottom instead of being spread by index.
    """
    counts = np.asarray(item_popularity, dtype=np.float64)
    if counts.size == 0:
        return counts
    return 100.0 * rankdata(counts, method="average") / counts.size


def mean_popularity_percentile(
    topk: Sequence[int], item_percentiles: np.ndarray
) -> float:
    """Mean popularity percentile of one user's top-k titles.

    ``item_percentiles`` comes from ``popularity_percentiles`` and is indexed
    by catalog position. Higher values mean the list leans on popular titles.
    Negative padding ids are ignored; an empty list scores 0.
    """
    positions = np.asarray([movie for movie in topk if movie >= 0], dtype=np.int64)
    if positions.size == 0:
        return 0.0
    return float(np.mean(item_percentiles[positions]))
