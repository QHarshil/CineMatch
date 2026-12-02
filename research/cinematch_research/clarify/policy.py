"""The clarify policy as the Go backend runs it, and the logs clarifysim writes.

The names, the floor and the probability formula mirror
``backend/assistant/policy.go``. ``tests/test_clarify_policy.py`` checks the
names against the Go source and the probabilities against values the Go code
logged, so a change on either side fails a test.
"""

import json
from dataclasses import dataclass
from pathlib import Path

import numpy as np

ACTIONS = ("recommend", "ask", "slate")
FEATURE_NAMES = (
    "bias",
    "log_candidates",
    "top_gain",
    "second_gain",
    "top_similarity",
    "similarity_gap",
    "constrained_facets",
    "log_query_words",
    "turn_index",
    "known_preferences",
    "asked_last_turn",
)
POLICY_FLOOR = 0.05
MAX_VERSION = 40
RECOMMEND = ACTIONS.index("recommend")
ASK = ACTIONS.index("ask")


@dataclass(frozen=True)
class Decisions:
    """Logged clarify decisions, one row per episode.

    ``hit`` and ``asked`` are the logged action's outcome, the only one a real
    log has. ``oracle_hit`` and ``oracle_asked`` hold every eligible action's
    outcome (NaN where ineligible). Only a simulator knows them, so they are
    used to check estimators and never to train or select a policy.
    """

    episodes: tuple[str, ...]
    features: np.ndarray
    eligible: np.ndarray
    action: np.ndarray
    propensity: np.ndarray
    hit: np.ndarray
    asked: np.ndarray
    oracle_hit: np.ndarray
    oracle_asked: np.ndarray

    def __len__(self) -> int:
        return len(self.episodes)

    def subset(self, rows: np.ndarray) -> "Decisions":
        """The decisions at ``rows``, a boolean mask or index array."""
        return Decisions(
            episodes=tuple(np.asarray(self.episodes, dtype=object)[rows]),
            features=self.features[rows],
            eligible=self.eligible[rows],
            action=self.action[rows],
            propensity=self.propensity[rows],
            hit=self.hit[rows],
            asked=self.asked[rows],
            oracle_hit=self.oracle_hit[rows],
            oracle_asked=self.oracle_asked[rows],
        )

    def reward(self, lam: float) -> np.ndarray:
        """Logged reward: hit minus ``lam`` for an extra turn."""
        return self.hit - lam * self.asked

    def oracle_reward(self, lam: float) -> np.ndarray:
        """Every action's reward, zero where the action was ineligible."""
        return np.nan_to_num(self.oracle_hit - lam * self.oracle_asked)


def load_decisions(path: Path) -> Decisions:
    """Read a clarifysim log. Every row must carry every feature."""
    episodes, features, eligible, action, propensity = [], [], [], [], []
    hit, asked, oracle_hit, oracle_asked = [], [], [], []
    with path.open(encoding="utf-8") as lines:
        for number, line in enumerate(lines, start=1):
            if not line.strip():
                continue
            row = json.loads(line)
            missing = set(FEATURE_NAMES) - set(row["features"])
            if missing:
                raise ValueError(f"line {number}: missing features {sorted(missing)}")
            if row["action"] not in row["eligible"] or not 0 < row["propensity"] <= 1:
                raise ValueError(f"line {number}: action or propensity is invalid")
            episodes.append(row["episode"])
            features.append([row["features"][name] for name in FEATURE_NAMES])
            eligible.append([a in row["eligible"] for a in ACTIONS])
            action.append(ACTIONS.index(row["action"]))
            propensity.append(row["propensity"])
            hit.append(row["outcome"]["hit"])
            asked.append(row["outcome"]["asked"])
            oracle = row["oracle"]
            oracle_hit.append([oracle.get(a, {}).get("hit", np.nan) for a in ACTIONS])
            oracle_asked.append(
                [oracle.get(a, {}).get("asked", np.nan) for a in ACTIONS]
            )
    if not episodes:
        raise ValueError(f"{path} has no decisions")
    return Decisions(
        episodes=tuple(episodes),
        features=np.asarray(features, dtype=np.float64),
        eligible=np.asarray(eligible, dtype=bool),
        action=np.asarray(action, dtype=np.int64),
        propensity=np.asarray(propensity, dtype=np.float64),
        hit=np.asarray(hit, dtype=np.float64),
        asked=np.asarray(asked, dtype=np.float64),
        oracle_hit=np.asarray(oracle_hit, dtype=np.float64),
        oracle_asked=np.asarray(oracle_asked, dtype=np.float64),
    )


def weights_matrix(policy: dict) -> np.ndarray:
    """A weights file's ``{action: {feature: w}}`` as an actions by features array."""
    matrix = np.zeros((len(ACTIONS), len(FEATURE_NAMES)))
    for action, weights in policy.get("weights", {}).items():
        for name, w in weights.items():
            matrix[ACTIONS.index(action), FEATURE_NAMES.index(name)] = w
    return matrix


def policy_file(version: str, weights: np.ndarray, digits: int = 4) -> dict:
    """A weights file for ``backend/assistant/clarify_policy.json``.

    Zero weights are left out, which the Go loader reads as zero.
    """
    if not 0 < len(version) <= MAX_VERSION:
        raise ValueError(f"version must be 1 to {MAX_VERSION} characters")
    out: dict[str, dict[str, float]] = {}
    for a, action in enumerate(ACTIONS):
        row = {
            name: round(float(weights[a, f]), digits)
            for f, name in enumerate(FEATURE_NAMES)
            if round(float(weights[a, f]), digits) != 0
        }
        if row:
            out[action] = row
    return {"version": version, "weights": out}


def probabilities(
    weights: np.ndarray, features: np.ndarray, eligible: np.ndarray
) -> np.ndarray:
    """Softmax over eligible actions mixed with the floor, as Go computes it.

    Each eligible action gets ``floor + (1 - k * floor) * softmax``, where k is
    the number of eligible actions; ineligible actions get zero.
    """
    logits = features @ weights.T
    logits = np.where(eligible, logits, -np.inf)
    logits -= logits.max(axis=1, keepdims=True)
    exp = np.where(eligible, np.exp(logits), 0.0)
    soft = exp / exp.sum(axis=1, keepdims=True)
    k = eligible.sum(axis=1, keepdims=True)
    return np.where(eligible, POLICY_FLOOR + (1 - k * POLICY_FLOOR) * soft, 0.0)
