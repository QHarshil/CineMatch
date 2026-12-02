"""Hand-computed checks for the full-catalog metrics."""

import math

import numpy as np
import pytest

from cinematch_research.metrics import (
    coverage_at_k,
    mean_popularity_percentile,
    ndcg_at_k,
    popularity_percentiles,
    recall_at_k,
)

RANKED = [1, 2, 3, 4, 5]
TARGETS = {2, 5, 9}
# Ideal DCG for three targets: hits at ranks 1, 2 and 3.
IDCG_THREE = 1.0 + 1.0 / math.log2(3) + 1.0 / math.log2(4)


def test_recall_divides_by_the_smaller_of_k_and_target_count():
    assert recall_at_k(RANKED, TARGETS, 3) == pytest.approx(1 / 3)
    assert recall_at_k(RANKED, TARGETS, 5) == pytest.approx(2 / 3)
    assert recall_at_k([1, 2], {1, 2, 3, 4}, 2) == pytest.approx(1.0)


def test_ndcg_counts_targets_missing_from_the_list_in_the_ideal():
    assert ndcg_at_k(RANKED, TARGETS, 3) == pytest.approx(
        (1.0 / math.log2(3)) / IDCG_THREE
    )
    assert ndcg_at_k(RANKED, TARGETS, 5) == pytest.approx(
        (1.0 / math.log2(3) + 1.0 / math.log2(6)) / IDCG_THREE
    )


def test_perfect_top_k_scores_one_when_targets_outnumber_k():
    assert ndcg_at_k([1, 2], {1, 2, 3, 4}, 2) == pytest.approx(1.0)


def test_no_hits_and_no_targets_score_zero():
    assert recall_at_k([7, 8, 9], {1}, 3) == 0.0
    assert ndcg_at_k([7, 8, 9], {1}, 3) == 0.0
    assert recall_at_k([7, 8, 9], set(), 3) == 0.0
    assert ndcg_at_k([7, 8, 9], set(), 3) == 0.0


def test_short_lists_do_not_index_past_their_end():
    assert recall_at_k([4], {4, 6}, 10) == pytest.approx(0.5)
    assert ndcg_at_k([4], {4, 6}, 10) == pytest.approx(1.0 / (1.0 + 1.0 / math.log2(3)))


def test_coverage_ignores_padding():
    topk = [[0, 1], [1, 2], [2, -1]]
    assert coverage_at_k(topk, 10) == pytest.approx(0.3)


def test_coverage_rejects_an_empty_catalog():
    with pytest.raises(ValueError):
        coverage_at_k([[0]], 0)


def test_popularity_percentiles_share_ranks_on_ties():
    percentiles = popularity_percentiles(np.array([0, 0, 5, 10]))
    assert percentiles.tolist() == pytest.approx([37.5, 37.5, 75.0, 100.0])


def test_mean_popularity_percentile_averages_the_list():
    percentiles = popularity_percentiles(np.array([0, 0, 5, 10]))
    assert mean_popularity_percentile([3, 2], percentiles) == pytest.approx(87.5)
    assert mean_popularity_percentile([3, -1], percentiles) == pytest.approx(100.0)
    assert mean_popularity_percentile([-1], percentiles) == 0.0
