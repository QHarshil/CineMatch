"""The Python clarify policy must match the Go one.

The fixture logs were written by ``backend/cmd/clarifysim`` over synthetic
episodes: ``log-v0.jsonl`` with ``-policy weights-v0.json`` and
``log-uniform.jsonl`` with ``-policy uniform``. Each row's ``logging`` field
holds the probabilities Go computed.
"""

import json
import re
from pathlib import Path

import numpy as np
import pytest

from cinematch_research import paths
from cinematch_research.clarify.policy import (
    ACTIONS,
    FEATURE_NAMES,
    MAX_VERSION,
    POLICY_FLOOR,
    load_decisions,
    policy_file,
    probabilities,
    weights_matrix,
)

FIXTURES = Path(__file__).parent / "fixtures" / "clarify"
GO_POLICY = paths.REPO_ROOT / "backend" / "assistant" / "policy.go"


def go_string_list(source: str, name: str) -> list[str]:
    block = re.search(rf"{name} = \[\]string\{{(.*?)\}}", source, re.S)
    assert block, f"{name} not found in policy.go"
    return re.findall(r'"([^"]+)"', block.group(1))


def test_names_and_floor_match_the_go_source():
    source = GO_POLICY.read_text(encoding="utf-8")
    assert tuple(go_string_list(source, "clarifyFeatureNames")) == FEATURE_NAMES
    actions = re.search(r"clarifyActions = \[\]string\{(.*?)\}", source).group(1)
    constants = dict(re.findall(r'(Action\w+)\s*=\s*"(\w+)"', source))
    assert tuple(constants[name.strip()] for name in actions.split(",")) == ACTIONS
    floor = re.search(r"policyFloor = ([0-9.]+)", source).group(1)
    assert float(floor) == POLICY_FLOOR


def test_probabilities_match_what_go_logged():
    weights = weights_matrix(json.loads((FIXTURES / "weights-v0.json").read_text()))
    rows = [json.loads(line) for line in (FIXTURES / "log-v0.jsonl").open()]
    decisions = load_decisions(FIXTURES / "log-v0.jsonl")
    pi = probabilities(weights, decisions.features, decisions.eligible)
    go = np.array([[row["logging"].get(a, 0.0) for a in ACTIONS] for row in rows])
    np.testing.assert_allclose(pi, go, atol=1e-12)
    assert len({tuple(r) for r in np.round(go, 6)}) > 5, "fixture rows are too alike"


def test_probabilities_keep_the_floor_and_sum_to_one():
    rng = np.random.default_rng(3)
    weights = rng.normal(0, 5, size=(len(ACTIONS), len(FEATURE_NAMES)))
    features = rng.normal(0, 3, size=(500, len(FEATURE_NAMES)))
    eligible = rng.random((500, len(ACTIONS))) < 0.6
    eligible[:, 0] = True
    pi = probabilities(weights, features, eligible)
    np.testing.assert_allclose(pi.sum(axis=1), 1.0)
    assert (pi[eligible] >= POLICY_FLOOR - 1e-12).all()
    assert (pi[~eligible] == 0).all()


def test_uniform_log_has_uniform_propensities():
    decisions = load_decisions(FIXTURES / "log-uniform.jsonl")
    np.testing.assert_allclose(decisions.propensity, 1 / decisions.eligible.sum(axis=1))
    logged = decisions.oracle_hit[np.arange(len(decisions)), decisions.action]
    np.testing.assert_array_equal(logged, decisions.hit)


def test_policy_file_round_trips_and_drops_zero_weights():
    weights = np.zeros((len(ACTIONS), len(FEATURE_NAMES)))
    weights[1, 2] = 1.23456
    out = policy_file("clarify-test", weights)
    assert out == {"version": "clarify-test", "weights": {"ask": {"top_gain": 1.2346}}}
    np.testing.assert_allclose(weights_matrix(out), np.round(weights, 4))
    with pytest.raises(ValueError):
        policy_file("v" * (MAX_VERSION + 1), weights)


@pytest.mark.parametrize(
    "change",
    [
        lambda row: row["features"].pop("top_gain"),
        lambda row: row.update(propensity=0),
        lambda row: row.update(action="wait"),
    ],
)
def test_load_decisions_rejects_bad_rows(tmp_path, change):
    row = json.loads((FIXTURES / "log-uniform.jsonl").open().readline())
    change(row)
    log = tmp_path / "log.jsonl"
    log.write_text(json.dumps(row) + "\n")
    with pytest.raises(ValueError):
        load_decisions(log)
