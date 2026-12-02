"""User-level bootstrap confidence intervals.

Users are the unit of resampling because one user's targets are correlated.
Every function draws its resamples from the same seeded generator, so two
models scored on the same users with the same seed see identical resamples,
which is what makes the paired difference meaningful.

Only per-user means get intervals. Catalog coverage counts distinct titles
across users, and a resample drawn with replacement holds about 63% of the
distinct users, so resampled coverage is biased low and its percentile
interval would not contain the estimate.
"""

from collections.abc import Iterator
from dataclasses import asdict, dataclass

import numpy as np

DEFAULT_RESAMPLES = 1000
DEFAULT_CONFIDENCE = 0.95
# Caps the index block drawn at once so memory stays near 16 MB per block.
_MAX_BLOCK_ELEMENTS = 2_000_000


@dataclass(frozen=True)
class ConfidenceInterval:
    """A point estimate with a percentile bootstrap interval."""

    estimate: float
    low: float
    high: float

    def to_dict(self) -> dict[str, float]:
        """Return the interval as a JSON-friendly dict."""
        return asdict(self)


def _resample_index_blocks(
    n_users: int, n_resamples: int, seed: int
) -> Iterator[np.ndarray]:
    """Yield ``(block, n_users)`` arrays of user indices drawn with replacement."""
    rng = np.random.default_rng(seed)
    block = max(1, _MAX_BLOCK_ELEMENTS // max(n_users, 1))
    drawn = 0
    while drawn < n_resamples:
        size = min(block, n_resamples - drawn)
        yield rng.integers(0, n_users, size=(size, n_users))
        drawn += size


def _interval(
    estimate: float, resampled: np.ndarray, confidence: float
) -> ConfidenceInterval:
    tail = 100.0 * (1.0 - confidence) / 2.0
    low, high = np.percentile(resampled, [tail, 100.0 - tail])
    return ConfidenceInterval(float(estimate), float(low), float(high))


def _check_users(n_users: int) -> None:
    if n_users == 0:
        raise ValueError("bootstrap needs at least one user")


def percentile_ci(
    per_user_values: np.ndarray,
    n_resamples: int = DEFAULT_RESAMPLES,
    seed: int = 0,
    confidence: float = DEFAULT_CONFIDENCE,
) -> ConfidenceInterval:
    """Percentile bootstrap CI for the mean of a per-user metric."""
    values = np.asarray(per_user_values, dtype=np.float64)
    _check_users(values.size)
    resampled_means = np.concatenate(
        [
            values[indices].mean(axis=1)
            for indices in _resample_index_blocks(values.size, n_resamples, seed)
        ]
    )
    return _interval(values.mean(), resampled_means, confidence)


def paired_difference_ci(
    values_a: np.ndarray,
    values_b: np.ndarray,
    n_resamples: int = DEFAULT_RESAMPLES,
    seed: int = 0,
    confidence: float = DEFAULT_CONFIDENCE,
) -> ConfidenceInterval:
    """CI for ``mean(a) - mean(b)`` where both models scored the same users.

    Resampling per-user differences keeps each user's two scores together, so
    the interval reflects model differences instead of user mix.
    """
    first = np.asarray(values_a, dtype=np.float64)
    second = np.asarray(values_b, dtype=np.float64)
    if first.shape != second.shape:
        raise ValueError("paired values must cover the same users")
    return percentile_ci(first - second, n_resamples, seed, confidence)
