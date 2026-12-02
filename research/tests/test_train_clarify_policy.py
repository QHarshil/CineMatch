"""Off-policy estimators and training on a toy bandit with known outcomes."""

import json
from pathlib import Path

import numpy as np

from cinematch_research.clarify.policy import (
    ACTIONS,
    ASK,
    FEATURE_NAMES,
    RECOMMEND,
    Decisions,
    load_decisions,
    weights_matrix,
)
from cinematch_research.clarify.train_policy import (
    always_recommend,
    ask_when_eligible,
    dr_terms,
    fit_reward_model,
    fit_ridge,
    ips_terms,
    is_validation,
    oracle_terms,
    snips,
    softmax_policy,
    train,
)

FIXTURES = Path(__file__).parent / "fixtures" / "clarify"
TOP_GAIN = FEATURE_NAMES.index("top_gain")
LAMBDA = 0.1


def toy_decisions(n: int = 6000, seed: int = 0) -> Decisions:
    """Uniform logging over three actions. Asking pays off when the gain is high.

    Recommend hits 30% of the time. Asking hits ``0.1 + 0.4 * gain`` and costs
    a turn, so it beats recommending above a gain of 0.75 at lambda 0.1. The
    slate hits 20% and costs a turn.
    """
    rng = np.random.default_rng(seed)
    features = np.zeros((n, len(FEATURE_NAMES)))
    features[:, 0] = 1.0
    features[:, TOP_GAIN] = rng.uniform(0, 2, n)
    eligible = np.ones((n, len(ACTIONS)), dtype=bool)
    hit_rate = np.stack(
        [np.full(n, 0.3), 0.1 + 0.4 * features[:, TOP_GAIN], np.full(n, 0.2)], axis=1
    )
    oracle_hit = (rng.random((n, len(ACTIONS))) < hit_rate).astype(float)
    oracle_asked = np.tile([0.0, 1.0, 1.0], (n, 1))
    action = rng.integers(0, len(ACTIONS), n)
    rows = np.arange(n)
    return Decisions(
        episodes=tuple(f"toy-{seed}-{i}" for i in range(n)),
        features=features,
        eligible=eligible,
        action=action,
        propensity=np.full(n, 1 / 3),
        hit=oracle_hit[rows, action],
        asked=oracle_asked[rows, action],
        oracle_hit=oracle_hit,
        oracle_asked=oracle_asked,
    )


def test_fit_ridge_recovers_coefficients_and_zeroes_unused_features():
    rng = np.random.default_rng(1)
    features = np.column_stack([np.ones(500), rng.normal(size=500), np.zeros(500)])
    target = 0.5 + 2.0 * features[:, 1]
    w = fit_ridge(features, target, alpha=1e-6)
    np.testing.assert_allclose(w, [0.5, 2.0, 0.0], atol=1e-4)


def test_estimators_recover_the_true_value():
    decisions = toy_decisions()
    model = fit_reward_model(toy_decisions(seed=1), alpha=1.0)
    target = ask_when_eligible(decisions)
    truth = oracle_terms(target, decisions, LAMBDA).mean()
    ips = ips_terms(target, decisions, LAMBDA)
    dr = dr_terms(target, decisions, model, LAMBDA)
    se = ips.std(ddof=1) / np.sqrt(len(ips))
    assert abs(ips.mean() - truth) < 4 * se
    assert abs(snips(target, decisions, LAMBDA) - truth) < 4 * se
    assert abs(dr.mean() - truth) < 4 * se
    # A good reward model makes the doubly robust terms less noisy.
    assert dr.std() < ips.std()


def test_dr_corrects_a_wrong_reward_model():
    decisions = toy_decisions()
    model = fit_reward_model(toy_decisions(seed=1), alpha=1.0)
    wrong = type(model)(hit=model.hit + 0.3, asked=model.asked)
    target = ask_when_eligible(decisions)
    truth = oracle_terms(target, decisions, LAMBDA).mean()
    dr = dr_terms(target, decisions, wrong, LAMBDA)
    assert abs(dr.mean() - truth) < 4 * dr.std(ddof=1) / np.sqrt(len(dr))
    direct = (target * wrong.predict(decisions.features, LAMBDA)).sum(axis=1).mean()
    assert abs(direct - truth) > 0.2


def test_training_learns_to_ask_when_the_gain_is_high():
    decisions = toy_decisions()
    v0 = {"version": "clarify-v0", "weights": {"recommend": {"bias": 1.5}}}
    weights, results = train(decisions, LAMBDA, alpha=1.0, v0=v0)
    assert weights["version"] == "clarify-v1-l010"
    assert set(weights["weights"]) <= set(ACTIONS)
    for row in weights["weights"].values():
        assert set(row) <= set(FEATURE_NAMES)

    policy = softmax_policy(weights_matrix(weights))
    low, high = (toy_decisions(n=1000, seed=5) for _ in range(2))
    low.features[:, TOP_GAIN], high.features[:, TOP_GAIN] = 0.2, 1.9
    assert policy(high)[:, ASK].mean() > 0.5 > policy(low)[:, ASK].mean()

    scores = results["policies"]
    trained, recommend = scores["clarify-v1-l010"], scores["always-recommend"]
    assert trained["oracle"] > recommend["oracle"]
    assert trained["dr_minus"]["always-recommend"]["low"] > 0
    assert trained["dr_minus"]["clarify-v0"]["low"] > 0
    assert recommend["action_rates"] == {"recommend": 1.0, "ask": 0.0, "slate": 0.0}
    assert abs(recommend["oracle"] - 0.3) < 0.03
    assert results["decisions"]["validation"] + results["decisions"]["training"] == len(
        decisions
    )


def test_training_runs_on_a_clarifysim_log():
    decisions = load_decisions(FIXTURES / "log-uniform.jsonl")
    v0 = json.loads((FIXTURES / "weights-v0.json").read_text())
    weights, results = train(decisions, LAMBDA, alpha=1.0, v0=v0)
    assert set(results["policies"]) >= {"clarify-v0", "always-recommend"}
    for scores in results["policies"].values():
        assert np.isfinite(scores["dr"]["estimate"])


def test_validation_split_is_stable_and_about_a_fifth():
    episodes = [f"ucm-{i}" for i in range(5000)]
    first = [is_validation(e) for e in episodes]
    assert first == [is_validation(e) for e in episodes]
    assert 0.17 < np.mean(first) < 0.23


def test_always_recommend_never_asks():
    decisions = toy_decisions(n=10)
    pi = always_recommend(decisions)
    assert (pi[:, RECOMMEND] == 1).all() and (pi[:, ASK] == 0).all()
