"""Train the clarify policy from clarifysim logs and estimate its value off-policy.

The log comes from ``backend/cmd/clarifysim`` run with ``-policy uniform`` on
the MovieLens episodes, so every eligible action has a known, nonzero
propensity. Training uses only what a real log would hold: the features, the
drawn action, its propensity and its outcome.

1. Episodes are split 80/20 by a hash of their id.
2. On the training rows, a ridge model per action predicts the hit and the
   extra turn. The predicted reward is ``hit - lambda * asked``.
3. The policy is the Go softmax over ``beta`` times the predicted reward, so
   its weights are ``beta * (w_hit - lambda * w_asked)``. ``beta`` is picked
   by self-normalized IPS on the training rows.
4. On the validation rows, the trained policy, the hand-set ``clarify-v0``,
   always-recommend, ask-whenever-eligible and a gain threshold rule are
   scored with IPS, self-normalized IPS and doubly robust estimates, with
   bootstrap intervals over episodes.

The simulator also logs every action's outcome. That oracle value is reported
next to each estimate to check the estimators, and is never used to fit or
select anything.

Run after exporting episodes and logging them::

    python -m cinematch_research.clarify.train_policy --log <clarifysim log>
"""

import argparse
import datetime as dt
import hashlib
import json
from collections.abc import Callable
from dataclasses import dataclass
from pathlib import Path

import numpy as np

from cinematch_research import paths
from cinematch_research.bootstrap import (
    DEFAULT_CONFIDENCE,
    DEFAULT_RESAMPLES,
    ConfidenceInterval,
    paired_difference_ci,
    percentile_ci,
)
from cinematch_research.clarify.policy import (
    ACTIONS,
    ASK,
    FEATURE_NAMES,
    RECOMMEND,
    Decisions,
    load_decisions,
    policy_file,
    probabilities,
    weights_matrix,
)

BETA_GRID = (0.5, 1.0, 2.0, 5.0, 10.0, 20.0, 50.0, 100.0, 200.0, 500.0, 1000.0)
GAIN_THRESHOLDS = (0.25, 0.5, 0.75, 1.0, 1.25)
VALIDATION_SHARE = 5  # one episode in five
TOP_GAIN = FEATURE_NAMES.index("top_gain")
V0_PATH = paths.REPO_ROOT / "backend" / "assistant" / "clarify_policy.json"

Policy = Callable[[Decisions], np.ndarray]


def is_validation(episode: str) -> bool:
    """A stable 80/20 split that does not depend on log order."""
    digest = hashlib.sha256(episode.encode("utf-8")).digest()
    return digest[0] % VALIDATION_SHARE == 0


def fit_ridge(features: np.ndarray, target: np.ndarray, alpha: float) -> np.ndarray:
    """Ridge regression without a penalty on the bias, which is feature 0.

    A feature that is constant zero in the log gets weight zero.
    """
    penalty = alpha * np.eye(features.shape[1])
    penalty[0, 0] = 0.0
    gram = features.T @ features + penalty
    return np.linalg.lstsq(gram, features.T @ target, rcond=None)[0]


@dataclass(frozen=True)
class RewardModel:
    """Per-action linear predictions of the hit and the extra turn."""

    hit: np.ndarray
    asked: np.ndarray

    def predict(self, features: np.ndarray, lam: float) -> np.ndarray:
        """Predicted reward of every action, rows by actions."""
        return features @ (self.hit - lam * self.asked).T

    def policy_weights(self, lam: float, beta: float) -> np.ndarray:
        """Weights of the softmax over ``beta`` times the predicted reward."""
        return beta * (self.hit - lam * self.asked)


def fit_reward_model(decisions: Decisions, alpha: float) -> RewardModel:
    """Fit each action's model on the rows where it was drawn."""
    hit = np.zeros((len(ACTIONS), len(FEATURE_NAMES)))
    asked = np.zeros_like(hit)
    for a in range(len(ACTIONS)):
        rows = decisions.action == a
        if rows.any():
            hit[a] = fit_ridge(decisions.features[rows], decisions.hit[rows], alpha)
            asked[a] = fit_ridge(decisions.features[rows], decisions.asked[rows], alpha)
    return RewardModel(hit=hit, asked=asked)


def logged_probability(pi: np.ndarray, decisions: Decisions) -> np.ndarray:
    """The target policy's probability of the logged action."""
    return pi[np.arange(len(decisions)), decisions.action]


def ips_terms(pi: np.ndarray, decisions: Decisions, lam: float) -> np.ndarray:
    """Per-episode inverse propensity terms; their mean is the IPS estimate."""
    return (
        logged_probability(pi, decisions) / decisions.propensity * decisions.reward(lam)
    )


def snips(pi: np.ndarray, decisions: Decisions, lam: float) -> float:
    """Self-normalized IPS: weighted rewards over the sum of weights."""
    w = logged_probability(pi, decisions) / decisions.propensity
    return float((w * decisions.reward(lam)).sum() / w.sum())


def snips_ci(
    pi: np.ndarray,
    decisions: Decisions,
    lam: float,
    n_resamples: int = DEFAULT_RESAMPLES,
    seed: int = 0,
    confidence: float = DEFAULT_CONFIDENCE,
) -> ConfidenceInterval:
    """Percentile bootstrap over episodes for the self-normalized ratio."""
    w = logged_probability(pi, decisions) / decisions.propensity
    wr = w * decisions.reward(lam)
    rng = np.random.default_rng(seed)
    draws = rng.integers(0, len(decisions), size=(n_resamples, len(decisions)))
    ratios = wr[draws].sum(axis=1) / np.maximum(w[draws].sum(axis=1), 1e-12)
    tail = 100.0 * (1.0 - confidence) / 2.0
    low, high = np.percentile(ratios, [tail, 100.0 - tail])
    return ConfidenceInterval(snips(pi, decisions, lam), float(low), float(high))


def dr_terms(
    pi: np.ndarray, decisions: Decisions, model: RewardModel, lam: float
) -> np.ndarray:
    """Per-episode doubly robust terms: the model's value plus an IPS correction."""
    predicted = model.predict(decisions.features, lam)
    rows = np.arange(len(decisions))
    correction = (
        logged_probability(pi, decisions)
        / decisions.propensity
        * (decisions.reward(lam) - predicted[rows, decisions.action])
    )
    return (pi * predicted).sum(axis=1) + correction


def oracle_terms(pi: np.ndarray, decisions: Decisions, lam: float) -> np.ndarray:
    """Per-episode true value, from every action's simulated outcome."""
    return (pi * decisions.oracle_reward(lam)).sum(axis=1)


def one_hot(choice: np.ndarray) -> np.ndarray:
    """Deterministic policy probabilities from one action index per row."""
    pi = np.zeros((choice.size, len(ACTIONS)))
    pi[np.arange(choice.size), choice] = 1.0
    return pi


def always_recommend(decisions: Decisions) -> np.ndarray:
    """Today's behaviour without the policy."""
    return one_hot(np.full(len(decisions), RECOMMEND))


def ask_when_eligible(decisions: Decisions) -> np.ndarray:
    """Ask whenever a question is eligible, else recommend."""
    return one_hot(np.where(decisions.eligible[:, ASK], ASK, RECOMMEND))


def gain_threshold(threshold: float) -> Policy:
    """Ask when eligible and the best question is worth ``threshold`` bits."""

    def policy(decisions: Decisions) -> np.ndarray:
        asks = decisions.eligible[:, ASK] & (
            decisions.features[:, TOP_GAIN] >= threshold
        )
        return one_hot(np.where(asks, ASK, RECOMMEND))

    return policy


def softmax_policy(weights: np.ndarray) -> Policy:
    """The Go policy with these weights, floor included."""

    def policy(decisions: Decisions) -> np.ndarray:
        return probabilities(weights, decisions.features, decisions.eligible)

    return policy


def rounded(weights: np.ndarray, version: str) -> np.ndarray:
    """The weights exactly as the shipped file stores them."""
    return weights_matrix(policy_file(version, weights))


def version_for(lam: float) -> str:
    """Policy version naming the cost it was trained for, e.g. clarify-v1-l010."""
    return f"clarify-v1-l{round(lam * 100):03d}"


def select_beta(
    model: RewardModel, train: Decisions, lam: float, version: str
) -> tuple[float, dict[str, float]]:
    """The beta with the best self-normalized IPS on the training rows."""
    scores = {
        str(beta): snips(
            softmax_policy(rounded(model.policy_weights(lam, beta), version))(train),
            train,
            lam,
        )
        for beta in BETA_GRID
    }
    best = max(BETA_GRID, key=lambda beta: (scores[str(beta)], -beta))
    return best, scores


def select_threshold(train: Decisions, lam: float) -> float:
    """The gain threshold with the best self-normalized IPS on the training rows."""
    return max(
        GAIN_THRESHOLDS,
        key=lambda t: (snips(gain_threshold(t)(train), train, lam), t),
    )


def estimate(
    pi: np.ndarray,
    baselines: dict[str, np.ndarray],
    decisions: Decisions,
    model: RewardModel,
    lam: float,
    seed: int,
) -> dict:
    """Every estimate for one policy, and its doubly robust gain over baselines.

    The paired differences use the same episodes and resamples for both
    policies, so they are tighter than comparing two separate intervals.
    """
    dr = dr_terms(pi, decisions, model, lam)
    return {
        "ips": percentile_ci(ips_terms(pi, decisions, lam), seed=seed).to_dict(),
        "snips": snips_ci(pi, decisions, lam, seed=seed).to_dict(),
        "dr": percentile_ci(dr, seed=seed).to_dict(),
        "dr_minus": {
            name: paired_difference_ci(
                dr, dr_terms(baseline, decisions, model, lam), seed=seed
            ).to_dict()
            for name, baseline in baselines.items()
        },
        "oracle": float(oracle_terms(pi, decisions, lam).mean()),
        "action_rates": {
            action: float(pi[:, a].mean()) for a, action in enumerate(ACTIONS)
        },
    }


def train(
    decisions: Decisions, lam: float, alpha: float, v0: dict, seed: int = 0
) -> tuple[dict, dict]:
    """Fit, select and score. Returns the weights file and the results."""
    validation = np.array([is_validation(e) for e in decisions.episodes])
    fit_rows, held_out = decisions.subset(~validation), decisions.subset(validation)
    if len(fit_rows) == 0 or len(held_out) == 0:
        raise ValueError("both the training and the validation split need episodes")
    model = fit_reward_model(fit_rows, alpha)
    version = version_for(lam)
    beta, beta_scores = select_beta(model, fit_rows, lam, version)
    weights = rounded(model.policy_weights(lam, beta), version)
    threshold = select_threshold(fit_rows, lam)

    policies: dict[str, Policy] = {
        version: softmax_policy(weights),
        v0["version"]: softmax_policy(weights_matrix(v0)),
        "always-recommend": always_recommend,
        "ask-when-eligible": ask_when_eligible,
        f"gain-at-least-{threshold}": gain_threshold(threshold),
    }
    baselines = {
        "always-recommend": always_recommend(held_out),
        v0["version"]: policies[v0["version"]](held_out),
    }
    results = {
        "lambda": lam,
        "alpha": alpha,
        "beta": beta,
        "beta_snips_on_training_rows": beta_scores,
        "gain_threshold": threshold,
        "decisions": {"training": len(fit_rows), "validation": len(held_out)},
        "eligible_share": {
            action: float(held_out.eligible[:, a].mean())
            for a, action in enumerate(ACTIONS)
        },
        "policies": {
            name: estimate(policy(held_out), baselines, held_out, model, lam, seed)
            for name, policy in policies.items()
        },
    }
    return policy_file(version, weights), results


def main() -> None:
    """Train for each lambda and write the weights and the results."""
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--log", type=Path, required=True)
    parser.add_argument(
        "--lambda", dest="lambdas", type=float, nargs="+", default=[0.05, 0.1, 0.2]
    )
    parser.add_argument("--alpha", type=float, default=1.0)
    parser.add_argument(
        "--weights-dir",
        type=Path,
        help="where weights go; defaults to a folder named after the log",
    )
    parser.add_argument("--results-dir", type=Path, default=paths.RESULTS_DIR)
    args = parser.parse_args()
    tag = args.log.stem
    weights_dir = args.weights_dir or paths.data_dir() / "clarify" / tag

    from cinematch_research.harness import git_state

    decisions = load_decisions(args.log)
    v0 = json.loads(V0_PATH.read_text(encoding="utf-8"))
    weights_dir.mkdir(parents=True, exist_ok=True)
    report = {
        "date": dt.date.today().isoformat(),
        "git": git_state(),
        "log": args.log.name,
        "runs": [],
    }
    for lam in args.lambdas:
        weights, results = train(decisions, lam, args.alpha, v0)
        out = weights_dir / f"{weights['version']}.json"
        out.write_text(json.dumps(weights, indent=2) + "\n", encoding="utf-8")
        report["runs"].append(results)
        print(f"lambda {lam}: beta {results['beta']}, wrote {out}")
        for name, scores in results["policies"].items():
            dr, gain = scores["dr"], scores["dr_minus"][v0["version"]]
            rates = " ".join(
                f"{a[:3]} {r:.2f}" for a, r in scores["action_rates"].items()
            )
            print(
                f"  {name:20s} DR {dr['estimate']:.4f} [{dr['low']:.4f}, {dr['high']:.4f}]"
                f"  vs v0 {gain['estimate']:+.4f} [{gain['low']:+.4f}, {gain['high']:+.4f}]"
                f"  oracle {scores['oracle']:.4f}  {rates}"
            )
    results_path = args.results_dir / f"clarify-policy-{report['date']}-{tag}.json"
    results_path.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    print(f"wrote {results_path}")


if __name__ == "__main__":
    main()
