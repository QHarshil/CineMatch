# CineMatch research

Offline evaluation of CineMatch recommenders on MovieLens ml-32m with a global temporal split and full-catalog metrics.

The ranking number in `eval/` (NDCG@10 0.81) comes from synthetic users re-sorting their own ~42 rated rows, so it never measures retrieval. This package ranks every unrated title in the catalog for real MovieLens users and scores the result against what they rated next.

## Setup

```sh
cd research
uv venv --python 3.13 .venv
uv pip install --python .venv/bin/python -r requirements.txt
.venv/bin/python -m pytest -q
```

## Data

Downloads and derived files go under `$CINEMATCH_RESEARCH_DATA`, which defaults to `research/data/` and is gitignored. Point it outside the checkout to share one copy across worktrees.

```sh
.venv/bin/python -m cinematch_research.data.movielens  # download ml-32m, check md5, write parquet
.venv/bin/python -m cinematch_research.data.catalog    # read CineMatch movies, map to MovieLens
```

The download lands in an otherwise empty `raw/ml-32m/` directory. The archive must match the published md5, and every member path is checked before extraction. Nothing from it is executed.

The catalog step reads `SUPABASE_URL` and `SUPABASE_SECRET_KEY` from the environment, falling back to `--env-file` (default: the repo root `.env`). It selects six columns of `movies` and never writes. `--use-snapshot` reuses the last fetch.

Mapping rules:
- Join on TMDB id, for `media_type = 'movie'` rows only. TMDB numbers movies and TV separately, and 313 CineMatch TV ids collide with a MovieLens movie id.
- MovieLens links without a tmdbId are dropped. When several movieIds share a tmdbId, the most-rated one is kept.
- A mapped title whose MovieLens year (in parentheses) and CineMatch year differ by more than one year is flagged.

`results/catalog_overlap.json` holds the counts. 556 of 1,124 CineMatch movies map. 547 of the 568 unmapped titles were released in 2024 or later, after the last MovieLens rating (October 2023).

## Split

One global cutoff per phase, the same for every user. A positive is a rating of 4.0 or higher.

| Phase | Fit on | Evaluate on |
|---|---|---|
| tuning | ratings before 2022-01-01 | 2022-01-01 to 2022-12-31 |
| test | ratings before 2023-01-01 (train plus validation) | 2023-01-01 to the last rating (2023-10-13) |

- **History:** a user's last 50 positives before the cutoff, by timestamp, ties broken by movieId.
- **Targets:** every positive in the window on a title the user had not rated before the cutoff.
- **Exclusions:** every title the user rated before the cutoff, at any rating, is removed from their ranking.
- **Training matrix:** positives before the cutoff from users with at least 5 of them in the universe.

Slices:
- `main`: at least one positive before the cutoff and at least one target.
- `onboarding`: no positives before the cutoff. The first 5 window positives are the history and the rest are targets.
- `cold`: `main` users scored only on targets with no positives before the cutoff.

Universes are rebuilt per phase from counts before that phase's cutoff:
- `ucm`: CineMatch movies mapped to MovieLens (534 titles in tuning, 556 in test).
- `u20k`: the 20,000 titles with the most positives before the cutoff, plus every `ucm` title, plus titles first rated inside the window with 20 or more window positives (about 20,100 titles).

The masked-recent variant hides every pre-cutoff interaction with a title released in 2021 or later (MovieLens title year, else the CineMatch year) from model inputs. Those titles stay in the catalog and as targets, so they behave like live titles with no interaction data. Each result file reports how many targets are cold.

## Metrics

Every metric takes one user's ranking over the full catalog after their already-rated titles are removed. Nothing is sampled.

| Metric | Definition |
|---|---|
| Recall@k | hits in the top k / min(k, number of targets) |
| NDCG@k | binary gains; the ideal DCG uses min(k, number of targets) hits, so unranked targets still lower the score |
| Coverage@k | distinct titles in any user's top k / catalog size |
| Popularity percentile | mean popularity percentile of a user's top k, with tied counts sharing their average rank |

When every target appears in the ranked list, NDCG matches `eval/eval_rankers.py::ndcg_at_k` on the binary relevance vector. `tests/test_ndcg_parity.py` checks this.

Confidence intervals resample users with replacement (1,000 seeded resamples, 95% percentile intervals). Model comparisons use paired differences on the same users and the same resamples.

Coverage is reported without an interval. It counts distinct titles across users, and a resample drawn with replacement holds only about 63% of the distinct users, so resampled coverage sits below the full-sample value and a percentile interval would not contain it.

## Models

- **Popularity:** positives in the 365 days before the cutoff, the same list for every user. Ties fall back to all-time positives.
- **EASE:** closed-form item-item weights, `B = I - P / diag(P)` with `P = (XᵀX + λI)⁻¹` and a zero diagonal, solved in float32 with a Cholesky factorisation. λ is picked from {100, 250, 500, 1000, 2000} by validation NDCG@10.
- **EASE top-20:** EASE with each title's 20 largest outgoing weights kept, the form that will be served. Its λ is picked separately on the same grid.

Each config in `configs/` fixes the universe, masking, split dates, model grid and seed. One run tunes on 2022, refits on everything before 2023, ranks the top 50 for every test user and writes `results/<config>-<date>.json` with metrics per slice, paired differences, the regime summary, the git commit, the hardware, the runtime and the peak memory.

```sh
.venv/bin/python -m cinematch_research.harness configs/ucm.toml configs/ucm-masked.toml
.venv/bin/python -m cinematch_research.harness configs/u20k.toml
.venv/bin/python -m cinematch_research.harness configs/u20k-masked.toml
.venv/bin/python -m cinematch_research.report  # rewrite the tables below
```

Run the u20k configs one per process: a 20,000-item EASE holds about three 1.6 GB matrices at once.

## Results

<!-- results:start -->
Test window metrics. Recall and NDCG show 95% user-bootstrap intervals; coverage and popularity percentile are point estimates. Generated 2026-12-02 on Apple M4 Pro (24 GB) by `python -m cinematch_research.report`.

| Config | Slice | Users | Model | Recall@10 | NDCG@10 | Recall@50 | Coverage@10 | Pop. pct@10 |
|---|---|---|---|---|---|---|---|---|
| ucm | main | 4,126 | Popularity | 0.214 [0.206, 0.223] | 0.162 [0.156, 0.169] | 0.460 [0.449, 0.471] | 0.433 | 77.9 |
| ucm | main | 4,126 | EASE | 0.209 [0.200, 0.218] | 0.174 [0.167, 0.181] | 0.468 [0.457, 0.478] | 0.727 | 79.2 |
| ucm | main | 4,126 | EASE top-20 | 0.197 [0.189, 0.206] | 0.164 [0.157, 0.171] | 0.441 [0.431, 0.451] | 0.687 | 82.5 |
| ucm | onboarding | 3,303 | Popularity | 0.291 [0.283, 0.299] | 0.303 [0.295, 0.312] | 0.433 [0.426, 0.439] | 0.027 | 83.1 |
| ucm | onboarding | 3,303 | EASE | 0.359 [0.351, 0.368] | 0.374 [0.364, 0.382] | 0.474 [0.467, 0.480] | 0.619 | 89.9 |
| ucm | onboarding | 3,303 | EASE top-20 | 0.354 [0.346, 0.363] | 0.369 [0.360, 0.378] | 0.455 [0.448, 0.461] | 0.595 | 90.1 |
| ucm | cold | 1,520 | Popularity | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.414 | 79.5 |
| ucm | cold | 1,520 | EASE | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.707 | 74.7 |
| ucm | cold | 1,520 | EASE top-20 | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.658 | 78.8 |
| ucm-masked | main | 4,126 | Popularity | 0.154 [0.147, 0.162] | 0.126 [0.120, 0.133] | 0.363 [0.353, 0.373] | 0.471 | 89.5 |
| ucm-masked | main | 4,126 | EASE | 0.197 [0.189, 0.206] | 0.166 [0.159, 0.173] | 0.410 [0.400, 0.421] | 0.703 | 80.6 |
| ucm-masked | main | 4,126 | EASE top-20 | 0.189 [0.181, 0.198] | 0.158 [0.152, 0.165] | 0.400 [0.389, 0.410] | 0.673 | 83.7 |
| ucm-masked | onboarding | 3,303 | Popularity | 0.330 [0.321, 0.339] | 0.339 [0.329, 0.348] | 0.445 [0.439, 0.452] | 0.027 | 95.5 |
| ucm-masked | onboarding | 3,303 | EASE | 0.357 [0.349, 0.366] | 0.372 [0.363, 0.381] | 0.470 [0.464, 0.478] | 0.594 | 90.8 |
| ucm-masked | onboarding | 3,303 | EASE top-20 | 0.353 [0.345, 0.362] | 0.368 [0.359, 0.377] | 0.450 [0.444, 0.457] | 0.574 | 90.9 |
| ucm-masked | cold | 2,653 | Popularity | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.457 | 89.1 |
| ucm-masked | cold | 2,653 | EASE | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.691 | 78.6 |
| ucm-masked | cold | 2,653 | EASE top-20 | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.662 | 82.0 |
| u20k | main | 5,130 | Popularity | 0.108 [0.103, 0.113] | 0.099 [0.095, 0.103] | 0.173 [0.167, 0.180] | 0.014 | 97.0 |
| u20k | main | 5,130 | EASE | 0.114 [0.109, 0.118] | 0.110 [0.105, 0.114] | 0.190 [0.185, 0.197] | 0.119 | 95.8 |
| u20k | main | 5,130 | EASE top-20 | 0.108 [0.103, 0.113] | 0.105 [0.100, 0.109] | 0.183 [0.176, 0.188] | 0.129 | 95.5 |
| u20k | onboarding | 3,405 | Popularity | 0.290 [0.282, 0.298] | 0.308 [0.299, 0.316] | 0.315 [0.308, 0.321] | 0.001 | 97.6 |
| u20k | onboarding | 3,405 | EASE | 0.346 [0.338, 0.354] | 0.369 [0.361, 0.378] | 0.326 [0.320, 0.332] | 0.071 | 98.9 |
| u20k | onboarding | 3,405 | EASE top-20 | 0.341 [0.333, 0.349] | 0.366 [0.358, 0.374] | 0.304 [0.298, 0.309] | 0.077 | 98.6 |
| u20k | cold | 1,866 | Popularity | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.013 | 97.3 |
| u20k | cold | 1,866 | EASE | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.092 | 94.4 |
| u20k | cold | 1,866 | EASE top-20 | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.099 | 94.3 |
| u20k-masked | main | 5,130 | Popularity | 0.085 [0.081, 0.090] | 0.082 [0.078, 0.086] | 0.141 [0.136, 0.147] | 0.016 | 99.4 |
| u20k-masked | main | 5,130 | EASE | 0.106 [0.102, 0.111] | 0.102 [0.098, 0.107] | 0.172 [0.166, 0.178] | 0.111 | 96.8 |
| u20k-masked | main | 5,130 | EASE top-20 | 0.101 [0.096, 0.106] | 0.097 [0.093, 0.101] | 0.166 [0.160, 0.172] | 0.131 | 95.9 |
| u20k-masked | onboarding | 3,405 | Popularity | 0.331 [0.322, 0.340] | 0.344 [0.334, 0.353] | 0.321 [0.315, 0.327] | 0.001 | 99.8 |
| u20k-masked | onboarding | 3,405 | EASE | 0.345 [0.338, 0.353] | 0.369 [0.361, 0.378] | 0.326 [0.320, 0.332] | 0.067 | 99.1 |
| u20k-masked | onboarding | 3,405 | EASE top-20 | 0.339 [0.331, 0.347] | 0.364 [0.356, 0.372] | 0.300 [0.294, 0.306] | 0.079 | 98.8 |
| u20k-masked | cold | 3,573 | Popularity | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.016 | 99.4 |
| u20k-masked | cold | 3,573 | EASE | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.103 | 96.4 |
| u20k-masked | cold | 3,573 | EASE top-20 | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.121 | 95.4 |

| Config | Items | Training users | Interactions | Density | Median history | Main targets | Cold targets | Lambda (EASE / top-20) |
|---|---|---|---|---|---|---|---|---|
| ucm | 556 | 157,428 | 4,295,251 | 0.0491 | 50 | 25,206 | 2,927 (11.6%) | 100 / 100 |
| ucm-masked | 556 | 157,410 | 4,279,557 | 0.0489 | 50 | 25,206 | 6,490 (25.7%) | 100 / 100 |
| u20k | 20,102 | 195,527 | 15,472,051 | 0.0039 | 50 | 86,787 | 4,586 (5.3%) | 1000 / 100 |
| u20k-masked | 20,102 | 195,525 | 15,439,072 | 0.0039 | 50 | 86,787 | 14,860 (17.1%) | 2000 / 100 |

Runtime and peak memory per config: ucm 5s / 3.4 GB, ucm-masked 5s / 3.4 GB, u20k 128s / 7.6 GB, u20k-masked 127s / 7.8 GB.
<!-- results:end -->

Reading the tables:
- Recall@k divides by min(k, targets). u20k onboarding users average 80 targets, so their Recall@50 can come out below Recall@10.
- Neither baseline can score a title with no positives before the cutoff, so the cold slice is zero by construction. It is the bar for content-based models.
- λ sits on the edge of the grid for ucm (100), u20k-masked (2000) and every top-20 run (100).

## Clarify policy

The assistant's clarify policy (`backend/assistant/policy.go`) decides once per run whether to recommend, ask one question, or show a slate. It is trained here from simulated decisions and never from live traffic.

```sh
cd backend
go run ./cmd/clarifysim -episodes "$CINEMATCH_RESEARCH_DATA/clarify/episodes-ucm.jsonl" \
  -policy uniform -out "$CINEMATCH_RESEARCH_DATA/clarify/log-uniform.jsonl"
cd ../research
.venv/bin/python -m cinematch_research.clarify.train_policy \
  --log "$CINEMATCH_RESEARCH_DATA/clarify/log-uniform.jsonl"
```

- **Logging:** clarifysim draws every eligible action with equal probability and records the propensity.
- **Split:** episodes go 80/20 by a hash of their id.
- **Reward model:** ridge per action (alpha 1, bias unpenalized) for the hit and for the extra turn, fit on the training rows where that action was drawn. Reward is `hit - lambda * asked`.
- **Policy:** the Go softmax over `beta` times the predicted reward, with the 0.05 floor. Its weights are `beta * (w_hit - lambda * w_asked)`, so the file drops into `backend/assistant/clarify_policy.json`. `beta` is chosen from 0.5 to 50 by self-normalized IPS on the training rows.
- **Evaluation:** on the validation rows, IPS, self-normalized IPS and doubly robust estimates with 1,000-resample intervals, and the doubly robust difference from always-recommend. Baselines are always-recommend, ask whenever eligible, a top-gain threshold picked on the training rows, and the hand-set `clarify-v0`.
- **Sensitivity:** the simulated person's answers are optimistic, since a right answer can never lose a hit. Log at `-wrong-answer` 0, 0.2 and 0.4 and train on each; each log gets its own weights folder and results file.
- **Oracle check:** the simulator also logs every action's outcome. Its exact policy value sits next to each estimate to show whether the estimators are right. It is never used to fit or select.

Results on the ucm test users (4,126 episodes, 3,970 decided, 798 held out), as the trained policy's doubly robust gain over `clarify-v0` with a paired 95% interval:

| Wrong answers | λ 0.05 | λ 0.1 | λ 0.2 |
|---|---|---|---|
| 0% | +0.131 [+0.072, +0.191] | +0.103 [+0.041, +0.164] | +0.048 [−0.011, +0.108] |
| 20% (default) | +0.088 [+0.026, +0.149] | +0.060 [−0.003, +0.121] | −0.018 [−0.064, +0.027] |
| 40% | +0.042 [−0.020, +0.102] | −0.003 [−0.056, +0.052] | +0.005 [−0.024, +0.032] |

- The trained policy shows the slate 70 to 90% of the time. Part of the slate's edge is mechanical: a missed slate is followed by six more titles, so the person sees up to ten.
- The doubly robust estimates sit within 0.03 of the oracle value in every run.
- At the default setting (20% wrong answers, λ 0.1) the interval includes 0, so `clarify-v0` stays the shipped policy. Production keeps the policy in shadow to log real decisions.
- The temperature ends at the top of its grid in most runs. Above about 100 the softmax is effectively greedy, so a larger grid would not change the policy.

Features the simulator cannot produce (search similarity, turn index, known preferences) are constant zero in the log, so they get weight zero. Weights land in `$CINEMATCH_RESEARCH_DATA/clarify/` and the estimates in `results/clarify-policy-<date>.json`. The fixtures in `tests/fixtures/clarify/` are clarifysim output over synthetic episodes, and the tests check the Python probabilities against the ones Go logged.

## License

See [NOTICE-MovieLens.md](NOTICE-MovieLens.md). MovieLens data is for non-commercial use only and is never committed.
