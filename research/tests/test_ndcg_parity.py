"""Parity between the full-catalog NDCG and the legacy re-ranking NDCG.

``eval/eval_rankers.py`` scores a re-sorted list that always contains every
relevant row. When every target is inside the ranked list, both definitions
must agree; they differ only when targets fall outside it.
"""

import importlib.util
import sys
import types
from pathlib import Path

import numpy as np
import pytest

from cinematch_research.metrics import ndcg_at_k

EVAL_DIR = Path(__file__).resolve().parents[2] / "eval"
sys.path.insert(0, str(EVAL_DIR))

# The research CI does not install lightgbm, and ndcg_at_k never touches it.
# eval_rankers only needs the name to exist at import time.
if importlib.util.find_spec("lightgbm") is None:
    sys.modules["lightgbm"] = types.SimpleNamespace(Booster=object)

from eval_rankers import ndcg_at_k as legacy_ndcg_at_k  # noqa: E402


@pytest.mark.parametrize("seed", range(20))
@pytest.mark.parametrize("k", [1, 5, 10, 50])
def test_ndcg_matches_legacy_when_all_targets_are_ranked(seed: int, k: int):
    rng = np.random.default_rng(seed)
    list_length = int(rng.integers(1, 80))
    ranked_ids = rng.permutation(1000)[:list_length].tolist()
    target_count = int(rng.integers(1, list_length + 1))
    target_ids = set(rng.choice(ranked_ids, size=target_count, replace=False))
    relevance = np.array([1.0 if movie in target_ids else 0.0 for movie in ranked_ids])
    assert ndcg_at_k(ranked_ids, target_ids, k) == pytest.approx(
        legacy_ndcg_at_k(relevance, k)
    )


def test_ndcg_is_lower_than_legacy_when_a_target_is_unranked():
    ranked_ids = [10, 11, 12]
    relevance = np.array([0.0, 1.0, 0.0])
    assert ndcg_at_k(ranked_ids, {11, 99}, 3) < legacy_ndcg_at_k(relevance, 3)
