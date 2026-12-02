"""Behaviour of the user-level bootstrap."""

import numpy as np
import pytest

from cinematch_research.bootstrap import paired_difference_ci, percentile_ci


def test_constant_values_give_a_zero_width_interval():
    interval = percentile_ci(np.full(50, 0.25))
    assert (interval.estimate, interval.low, interval.high) == pytest.approx(
        (0.25, 0.25, 0.25)
    )


def test_same_seed_gives_the_same_interval():
    values = np.random.default_rng(3).random(200)
    assert percentile_ci(values, seed=7) == percentile_ci(values, seed=7)
    assert percentile_ci(values, seed=7) != percentile_ci(values, seed=8)


def test_interval_matches_the_normal_approximation_for_a_proportion():
    rng = np.random.default_rng(11)
    hits = (rng.random(4000) < 0.3).astype(float)
    interval = percentile_ci(hits, seed=1)
    half_width = 1.96 * np.sqrt(hits.mean() * (1 - hits.mean()) / hits.size)
    assert interval.low == pytest.approx(hits.mean() - half_width, abs=0.004)
    assert interval.high == pytest.approx(hits.mean() + half_width, abs=0.004)


def test_paired_difference_of_a_constant_shift_is_exact():
    values = np.random.default_rng(5).random(300)
    interval = paired_difference_ci(values, values - 0.1)
    assert (interval.estimate, interval.low, interval.high) == pytest.approx(
        (0.1, 0.1, 0.1)
    )


def test_pairing_narrows_the_interval_for_correlated_models():
    rng = np.random.default_rng(9)
    user_difficulty = rng.random(500)
    model_a = user_difficulty + rng.normal(0, 0.01, 500)
    model_b = user_difficulty + rng.normal(0, 0.01, 500) - 0.02
    paired = paired_difference_ci(model_a, model_b)
    separate_a = percentile_ci(model_a)
    assert paired.high - paired.low < (separate_a.high - separate_a.low) / 5
    assert paired.low > 0


def test_paired_difference_rejects_mismatched_users():
    with pytest.raises(ValueError):
        paired_difference_ci(np.zeros(3), np.zeros(4))


def test_empty_input_is_rejected():
    with pytest.raises(ValueError):
        percentile_ci(np.array([]))
