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

The catalog step reads `SUPABASE_URL` and `SUPABASE_SECRET_KEY` from the environment, falling back to `--env-file` (default: the repo root `.env`). It selects eight named columns of `movies` (id, TMDB id, media type, title, release year, genres, original language and runtime) and never writes. `--use-snapshot` reuses the last fetch.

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

The masked-recent variant hides every pre-cutoff interaction with a title released in 2021 or later (MovieLens title year, else the CineMatch year) from model inputs. Those titles stay in the catalog and as targets, so they behave like live titles with no interaction data. Slices, targets and exclusions come from unmasked ratings, so both variants score the same users on the same targets; a user whose only earlier positives are on masked titles stays in `main` with an empty model history. Each result file reports how many targets are cold.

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
- **EASE:** closed-form item-item weights, `B = I - P / diag(P)` with `P = (XᵀX + λI)⁻¹` and a zero diagonal, solved in float32 with a Cholesky factorisation. λ is picked by validation NDCG@10 from 1 to 2,000 on ucm and from 10 to 32,000 on u20k (see `configs/`).
- **EASE top-20:** EASE with each title's 20 largest outgoing weights kept, the form that will be served. Its λ is picked separately on the same grid.

Each result file records whether a pick lies inside its grid (`tuning.<model>.interior`), and the harness warns when it does not. `tests/test_harness.py` fails if a committed result picked a value at either end of its grid, or came from a grid other than the one its config holds now.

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
| ucm | main | 4,126 | EASE | 0.210 [0.201, 0.218] | 0.174 [0.167, 0.181] | 0.467 [0.456, 0.477] | 0.739 | 79.0 |
| ucm | main | 4,126 | EASE top-20 | 0.197 [0.188, 0.206] | 0.164 [0.158, 0.172] | 0.440 [0.429, 0.450] | 0.718 | 82.2 |
| ucm | onboarding | 3,303 | Popularity | 0.291 [0.283, 0.299] | 0.303 [0.295, 0.312] | 0.433 [0.426, 0.439] | 0.027 | 83.1 |
| ucm | onboarding | 3,303 | EASE | 0.359 [0.350, 0.367] | 0.374 [0.364, 0.382] | 0.473 [0.466, 0.480] | 0.626 | 89.9 |
| ucm | onboarding | 3,303 | EASE top-20 | 0.350 [0.342, 0.358] | 0.365 [0.356, 0.374] | 0.453 [0.447, 0.460] | 0.610 | 90.0 |
| ucm | cold | 1,520 | Popularity | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.414 | 79.5 |
| ucm | cold | 1,520 | EASE | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.721 | 74.5 |
| ucm | cold | 1,520 | EASE top-20 | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.696 | 78.5 |
| ucm-masked | main | 4,126 | Popularity | 0.154 [0.147, 0.162] | 0.126 [0.120, 0.133] | 0.363 [0.353, 0.373] | 0.471 | 89.5 |
| ucm-masked | main | 4,126 | EASE | 0.197 [0.189, 0.206] | 0.166 [0.159, 0.173] | 0.410 [0.400, 0.421] | 0.703 | 80.6 |
| ucm-masked | main | 4,126 | EASE top-20 | 0.189 [0.181, 0.198] | 0.158 [0.152, 0.165] | 0.400 [0.389, 0.410] | 0.683 | 83.6 |
| ucm-masked | onboarding | 3,303 | Popularity | 0.330 [0.321, 0.339] | 0.339 [0.329, 0.348] | 0.445 [0.439, 0.452] | 0.027 | 95.5 |
| ucm-masked | onboarding | 3,303 | EASE | 0.357 [0.349, 0.366] | 0.372 [0.363, 0.381] | 0.470 [0.464, 0.478] | 0.594 | 90.8 |
| ucm-masked | onboarding | 3,303 | EASE top-20 | 0.353 [0.345, 0.362] | 0.368 [0.359, 0.377] | 0.450 [0.444, 0.457] | 0.585 | 90.9 |
| ucm-masked | cold | 2,653 | Popularity | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.457 | 89.1 |
| ucm-masked | cold | 2,653 | EASE | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.691 | 78.6 |
| ucm-masked | cold | 2,653 | EASE top-20 | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.669 | 81.8 |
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
| u20k-masked | main | 5,130 | EASE | 0.107 [0.102, 0.112] | 0.104 [0.099, 0.108] | 0.177 [0.171, 0.183] | 0.079 | 98.0 |
| u20k-masked | main | 5,130 | EASE top-20 | 0.101 [0.096, 0.106] | 0.097 [0.093, 0.101] | 0.166 [0.160, 0.172] | 0.131 | 95.9 |
| u20k-masked | onboarding | 3,405 | Popularity | 0.331 [0.322, 0.340] | 0.344 [0.334, 0.353] | 0.321 [0.315, 0.327] | 0.001 | 99.8 |
| u20k-masked | onboarding | 3,405 | EASE | 0.347 [0.339, 0.356] | 0.368 [0.359, 0.376] | 0.338 [0.332, 0.344] | 0.054 | 99.3 |
| u20k-masked | onboarding | 3,405 | EASE top-20 | 0.339 [0.331, 0.347] | 0.364 [0.356, 0.372] | 0.300 [0.294, 0.306] | 0.079 | 98.8 |
| u20k-masked | cold | 3,573 | Popularity | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.016 | 99.4 |
| u20k-masked | cold | 3,573 | EASE | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.075 | 97.8 |
| u20k-masked | cold | 3,573 | EASE top-20 | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.000 [0.000, 0.000] | 0.121 | 95.4 |

| Config | Items | Training users | Interactions | Density | Median history | Main targets | Cold targets | Lambda (EASE / top-20) |
|---|---|---|---|---|---|---|---|---|
| ucm | 556 | 157,428 | 4,295,251 | 0.0491 | 50 | 25,206 | 2,927 (11.6%) | 50 / 2 |
| ucm-masked | 556 | 157,410 | 4,279,557 | 0.0489 | 50 | 25,206 | 6,490 (25.7%) | 100 / 25 |
| u20k | 20,102 | 195,527 | 15,472,051 | 0.0039 | 50 | 86,787 | 4,586 (5.3%) | 1000 / 100 |
| u20k-masked | 20,102 | 195,525 | 15,439,072 | 0.0039 | 50 | 86,787 | 14,860 (17.1%) | 16000 / 100 |

Runtime and peak memory per config: ucm 9s / 3.4 GB, ucm-masked 9s / 3.4 GB, u20k 218s / 12.6 GB, u20k-masked 219s / 12.7 GB.
<!-- results:end -->

Reading the tables:
- Recall@k divides by min(k, targets). u20k onboarding users average 80 targets, so their Recall@50 can come out below Recall@10.
- Neither baseline can score a title with no positives before the cutoff, so the cold slice is zero by construction. It is the bar for content-based models.
- Every λ is inside its grid. On ucm, validation NDCG@10 moves by less than 0.001 between λ = 1 and λ = 250. The median ucm title has about 2,700 positives on the Gram diagonal, so a small penalty barely changes the solve, and the ucm picks (50 for EASE, 2 for top-20) are weakly identified. Against the old λ = 100, main-slice test metrics move by at most 0.001 and top-20 onboarding NDCG@10 drops from 0.369 to 0.365, inside both intervals.
- On u20k, EASE peaks at λ = 1,000 and top-20 at 100, as before. u20k-masked EASE now peaks at 16,000, past the old cap of 2,000. Its main-slice NDCG@10 rises from 0.102 to 0.104, while coverage@10 falls from 0.111 to 0.079 and the popularity percentile rises from 96.8 to 98.0. A large λ pulls EASE towards raw co-occurrence counts, which favour popular titles.
- Masking raises popularity's onboarding Recall@10 (ucm 0.291 to 0.330, u20k 0.290 to 0.331) while it lowers main Recall@10 (ucm 0.214 to 0.154). It is not a leak. Both variants score the same onboarding users with the same seeds, targets and exclusions; only the popularity list changes. Unmasked, three of the ucm top 10 are 2021 and 2022 releases (Dune, Spider-Man: No Way Home, Everything Everywhere All at Once). Masking hides their positives, so Pulp Fiction and two Lord of the Rings films take those slots. Onboarding users are new MovieLens accounts rating older favourites: 5.2% of their ucm targets are 2021+ releases, against 25.7% for main users (4.0% and 17.1% on u20k). Last year's most-liked titles are a poor prior for them, and masking removes the recent ones.

## SASRec

SASRec (Kang and McAuley, ICDM 2018) trained with a full-softmax cross-entropy loss (Klenitskiy and Vasilev, RecSys 2023), on item IDs only.

- **Network:** item and learned position embeddings, pre-norm causal self-attention blocks with 2 heads, a ReLU position-wise layer, and the item embeddings reused as the output layer. ucm uses dim 64 and u20k dim 128, both with 2 blocks and sequences of up to 50 titles.
- **Data:** each training user's positives before the cutoff, in time order with ties broken by movieId. Every title after a user's first is a next-title target once, in windows of 50 cut from the newest end. Scoring reads the same last-50 history EASE gets.
- **Loss:** every position predicts the next title with a softmax over the whole catalog. No negatives are sampled.
- **Tuning:** Adam with a grid over learning rate and dropout (`configs/sasrec-*.toml`). Each fit is scored on validation NDCG@10 of the tuning main slice after every epoch and stops after 3 epochs without a gain. The best setting is refit on everything before the test cutoff for its best epoch count, once per seed, and tested once.
- **Comparison:** the same run tunes and refits EASE and EASE top-20, so differences are paired over the same users and the same bootstrap resamples. SASRec's row is the per-user mean over 3 seeds; each seed also gets its own paired difference.
- **Serving gate:** SASRec replaces EASE top-20 on ucm only if the paired NDCG@10 difference on the main slice has a 95% interval above zero (plan section S-B).

```sh
.venv/bin/python -m cinematch_research.sasrec_harness configs/sasrec-ucm.toml
.venv/bin/python -m cinematch_research.sasrec_harness configs/sasrec-u20k.toml
.venv/bin/python -m cinematch_research.report
```

Training uses MPS when it is available and the CPU otherwise (`--device`). CI installs the CPU wheel and trains only on tiny synthetic sequences.

<!-- sasrec:start -->
Test window metrics. SASRec is the per-user mean over its seeds; differences are paired over the same users and resamples. Generated 2026-12-02 on Apple M4 Pro with torch 2.15.0 on mps by `python -m cinematch_research.report`.

| Config | Slice | Users | Model | Recall@10 | NDCG@10 | Recall@50 |
|---|---|---|---|---|---|---|
| sasrec-ucm | main | 4,126 | EASE | 0.210 [0.201, 0.218] | 0.174 [0.167, 0.181] | 0.467 [0.456, 0.477] |
| sasrec-ucm | main | 4,126 | EASE top-20 | 0.197 [0.188, 0.206] | 0.164 [0.158, 0.172] | 0.440 [0.429, 0.450] |
| sasrec-ucm | main | 4,126 | SASRec | 0.213 [0.206, 0.222] | 0.173 [0.167, 0.180] | 0.479 [0.469, 0.489] |
| sasrec-ucm | onboarding | 3,303 | EASE | 0.359 [0.350, 0.367] | 0.374 [0.364, 0.382] | 0.473 [0.466, 0.480] |
| sasrec-ucm | onboarding | 3,303 | EASE top-20 | 0.350 [0.342, 0.358] | 0.365 [0.356, 0.374] | 0.453 [0.447, 0.460] |
| sasrec-ucm | onboarding | 3,303 | SASRec | 0.356 [0.348, 0.364] | 0.374 [0.365, 0.383] | 0.489 [0.483, 0.496] |
| sasrec-u20k | main | 5,130 | EASE | 0.114 [0.109, 0.118] | 0.110 [0.105, 0.114] | 0.190 [0.185, 0.197] |
| sasrec-u20k | main | 5,130 | EASE top-20 | 0.108 [0.103, 0.113] | 0.105 [0.100, 0.109] | 0.183 [0.176, 0.188] |
| sasrec-u20k | main | 5,130 | SASRec | 0.118 [0.114, 0.123] | 0.116 [0.111, 0.120] | 0.206 [0.200, 0.212] |
| sasrec-u20k | onboarding | 3,405 | EASE | 0.346 [0.338, 0.354] | 0.369 [0.361, 0.378] | 0.326 [0.320, 0.332] |
| sasrec-u20k | onboarding | 3,405 | EASE top-20 | 0.341 [0.333, 0.349] | 0.366 [0.358, 0.374] | 0.304 [0.298, 0.309] |
| sasrec-u20k | onboarding | 3,405 | SASRec | 0.335 [0.327, 0.343] | 0.354 [0.346, 0.363] | 0.331 [0.325, 0.338] |

| Config | Slice | Comparison | Recall@10 | NDCG@10 | NDCG@10 per seed |
|---|---|---|---|---|---|
| sasrec-ucm | main | SASRec - EASE | +0.004 [-0.006, +0.014] | -0.001 [-0.009, +0.007] | +0.003, +0.000, -0.006 |
| sasrec-ucm | main | SASRec - EASE top-20 | +0.017 [+0.007, +0.027] | +0.008 [+0.000, +0.017] | +0.012, +0.009, +0.004 |
| sasrec-ucm | onboarding | SASRec - EASE | -0.003 [-0.008, +0.002] | +0.001 [-0.005, +0.006] | +0.002, +0.001, -0.000 |
| sasrec-ucm | onboarding | SASRec - EASE top-20 | +0.006 [+0.000, +0.011] | +0.009 [+0.004, +0.015] | +0.011, +0.009, +0.008 |
| sasrec-u20k | main | SASRec - EASE | +0.005 [-0.000, +0.010] | +0.006 [+0.001, +0.011] | +0.006, +0.007, +0.004 |
| sasrec-u20k | main | SASRec - EASE top-20 | +0.010 [+0.005, +0.015] | +0.011 [+0.006, +0.016] | +0.011, +0.012, +0.009 |
| sasrec-u20k | onboarding | SASRec - EASE | -0.011 [-0.016, -0.006] | -0.015 [-0.021, -0.010] | -0.015, -0.012, -0.017 |
| sasrec-u20k | onboarding | SASRec - EASE top-20 | -0.006 [-0.011, -0.000] | -0.011 [-0.017, -0.006] | -0.012, -0.009, -0.014 |

| Config | Training windows | Learning rate | Dropout | Epochs | Validation NDCG@10 | Gate |
|---|---|---|---|---|---|---|
| sasrec-ucm | 182,008 | 0.001 | 0.1 | 10 | 0.1882 | passes |
| sasrec-u20k | 408,628 | 0.0005 | 0.1 | 9 | 0.1149 | passes |

Runtime per config, tuning included: sasrec-ucm 0.3 h, sasrec-u20k 3.1 h.
<!-- sasrec:end -->

Reading the SASRec tables:
- ucm main, the serving gate: SASRec minus EASE top-20 NDCG@10 is +0.0084 [+0.0004, +0.0166], so the gate passes, narrowly. Seed 3 fails on its own (+0.0038 [-0.0041, +0.0119]). SASRec does not beat full EASE: -0.0009 [-0.0089, +0.0070].
- u20k main: SASRec beats full EASE, +0.0060 [+0.0012, +0.0110] NDCG@10, and EASE top-20, +0.0107 [+0.0057, +0.0156]. All 3 seeds beat EASE top-20 on their own. Against full EASE, seed 3's interval includes 0 (+0.0042 [-0.0008, +0.0091]).
- u20k onboarding: SASRec is worse than both EASE models. SASRec minus EASE is -0.0151 [-0.0212, -0.0097] and SASRec minus EASE top-20 is -0.0112 [-0.0173, -0.0058]. Onboarding histories hold only the 5 seed titles, and nearly every training window holds 50. On ucm onboarding, SASRec ties full EASE.
- Cold is 0 for every model and seed, as expected. No ID-only model can score a title with no positives before the cutoff.
- Limit: u20k tuning chose the edge of both grids (learning rate 0.0005, dropout 0.1, `interior` false for both), so a lower learning rate and a lower dropout were not tried. ucm chose the lowest dropout, 0.1, with an interior learning rate of 0.001. The test ran once with these picks, as planned. The next SASRec run should extend both grids downward. `tests/test_harness.py` checks interior picks for EASE only.
- On ucm, validation overstates SASRec. On 2022 its best NDCG@10 is 0.188 against 0.160 for EASE. On 2023 the two tie. On u20k, validation and test agree: 0.115 against 0.106 on 2022, 0.116 against 0.110 on 2023.
- Validation NDCG@10 moves by up to 0.01 from one epoch to the next. The moves line up across trials, because every trial uses the same shuffle seed. On ucm, 8 of 9 trials peak at epoch 10 and drop at epoch 11. On u20k every trial peaks at epoch 5 or 9. So the chosen epoch count partly reflects the shuffle order, and patience 3 can stop a fit that is still improving. Each refit uses its own seed.

### SASRec detail

The same results to four decimals, with each seed and the cold slice. Intervals are 95% user-bootstrap intervals with 1,000 resamples.

| Config | Slice | Users | Model | Recall@10 | NDCG@10 |
|---|---|---|---|---|---|
| sasrec-ucm | main | 4,126 | EASE | 0.2096 [0.2006, 0.2183] | 0.1737 [0.1667, 0.1812] |
| sasrec-ucm | main | 4,126 | EASE top-20 | 0.1969 [0.1885, 0.2059] | 0.1644 [0.1575, 0.1717] |
| sasrec-ucm | main | 4,126 | SASRec mean | 0.2134 [0.2057, 0.2218] | 0.1728 [0.1669, 0.1797] |
| sasrec-ucm | main | 4,126 | SASRec seed 1 | 0.2153 [0.2071, 0.2246] | 0.1765 [0.1700, 0.1835] |
| sasrec-ucm | main | 4,126 | SASRec seed 2 | 0.2167 [0.2084, 0.2255] | 0.1738 [0.1676, 0.1810] |
| sasrec-ucm | main | 4,126 | SASRec seed 3 | 0.2082 [0.1998, 0.2170] | 0.1682 [0.1618, 0.1751] |
| sasrec-ucm | onboarding | 3,303 | EASE | 0.3588 [0.3502, 0.3672] | 0.3736 [0.3643, 0.3822] |
| sasrec-ucm | onboarding | 3,303 | EASE top-20 | 0.3503 [0.3419, 0.3584] | 0.3649 [0.3560, 0.3736] |
| sasrec-ucm | onboarding | 3,303 | SASRec mean | 0.3560 [0.3476, 0.3643] | 0.3744 [0.3652, 0.3830] |
| sasrec-ucm | onboarding | 3,303 | SASRec seed 1 | 0.3572 [0.3486, 0.3654] | 0.3757 [0.3661, 0.3843] |
| sasrec-ucm | onboarding | 3,303 | SASRec seed 2 | 0.3562 [0.3476, 0.3646] | 0.3743 [0.3645, 0.3829] |
| sasrec-ucm | onboarding | 3,303 | SASRec seed 3 | 0.3545 [0.3462, 0.3630] | 0.3732 [0.3642, 0.3820] |
| sasrec-ucm | cold | 1,520 | EASE | 0.0000 [0.0000, 0.0000] | 0.0000 [0.0000, 0.0000] |
| sasrec-ucm | cold | 1,520 | EASE top-20 | 0.0000 [0.0000, 0.0000] | 0.0000 [0.0000, 0.0000] |
| sasrec-ucm | cold | 1,520 | SASRec mean | 0.0000 [0.0000, 0.0000] | 0.0000 [0.0000, 0.0000] |
| sasrec-ucm | cold | 1,520 | SASRec seed 1 | 0.0000 [0.0000, 0.0000] | 0.0000 [0.0000, 0.0000] |
| sasrec-ucm | cold | 1,520 | SASRec seed 2 | 0.0000 [0.0000, 0.0000] | 0.0000 [0.0000, 0.0000] |
| sasrec-ucm | cold | 1,520 | SASRec seed 3 | 0.0000 [0.0000, 0.0000] | 0.0000 [0.0000, 0.0000] |
| sasrec-u20k | main | 5,130 | EASE | 0.1135 [0.1087, 0.1185] | 0.1096 [0.1051, 0.1139] |
| sasrec-u20k | main | 5,130 | EASE top-20 | 0.1083 [0.1034, 0.1130] | 0.1049 [0.1004, 0.1093] |
| sasrec-u20k | main | 5,130 | SASRec mean | 0.1184 [0.1142, 0.1229] | 0.1156 [0.1115, 0.1202] |
| sasrec-u20k | main | 5,130 | SASRec seed 1 | 0.1180 [0.1134, 0.1230] | 0.1160 [0.1117, 0.1208] |
| sasrec-u20k | main | 5,130 | SASRec seed 2 | 0.1201 [0.1152, 0.1249] | 0.1170 [0.1126, 0.1217] |
| sasrec-u20k | main | 5,130 | SASRec seed 3 | 0.1171 [0.1124, 0.1219] | 0.1138 [0.1094, 0.1186] |
| sasrec-u20k | onboarding | 3,405 | EASE | 0.3461 [0.3383, 0.3543] | 0.3695 [0.3612, 0.3782] |
| sasrec-u20k | onboarding | 3,405 | EASE top-20 | 0.3408 [0.3329, 0.3488] | 0.3655 [0.3575, 0.3741] |
| sasrec-u20k | onboarding | 3,405 | SASRec mean | 0.3353 [0.3270, 0.3432] | 0.3543 [0.3457, 0.3628] |
| sasrec-u20k | onboarding | 3,405 | SASRec seed 1 | 0.3350 [0.3267, 0.3429] | 0.3540 [0.3453, 0.3626] |
| sasrec-u20k | onboarding | 3,405 | SASRec seed 2 | 0.3376 [0.3294, 0.3456] | 0.3570 [0.3484, 0.3656] |
| sasrec-u20k | onboarding | 3,405 | SASRec seed 3 | 0.3332 [0.3249, 0.3420] | 0.3520 [0.3432, 0.3610] |
| sasrec-u20k | cold | 1,866 | EASE | 0.0000 [0.0000, 0.0000] | 0.0000 [0.0000, 0.0000] |
| sasrec-u20k | cold | 1,866 | EASE top-20 | 0.0000 [0.0000, 0.0000] | 0.0000 [0.0000, 0.0000] |
| sasrec-u20k | cold | 1,866 | SASRec mean | 0.0000 [0.0000, 0.0000] | 0.0000 [0.0000, 0.0000] |
| sasrec-u20k | cold | 1,866 | SASRec seed 1 | 0.0000 [0.0000, 0.0000] | 0.0000 [0.0000, 0.0000] |
| sasrec-u20k | cold | 1,866 | SASRec seed 2 | 0.0000 [0.0000, 0.0000] | 0.0000 [0.0000, 0.0000] |
| sasrec-u20k | cold | 1,866 | SASRec seed 3 | 0.0000 [0.0000, 0.0000] | 0.0000 [0.0000, 0.0000] |

Paired differences. Cold differences are 0 for every pair and are left out.

| Config | Slice | Comparison | Recall@10 | NDCG@10 |
|---|---|---|---|---|
| sasrec-ucm | main | SASRec mean - EASE | +0.0039 [-0.0061, +0.0145] | -0.0009 [-0.0089, +0.0070] |
| sasrec-ucm | main | SASRec seed 1 - EASE | +0.0058 [-0.0049, +0.0174] | +0.0028 [-0.0059, +0.0112] |
| sasrec-ucm | main | SASRec seed 2 - EASE | +0.0072 [-0.0031, +0.0180] | +0.0001 [-0.0080, +0.0082] |
| sasrec-ucm | main | SASRec seed 3 - EASE | -0.0014 [-0.0112, +0.0090] | -0.0055 [-0.0133, +0.0023] |
| sasrec-ucm | main | SASRec mean - EASE top-20 | +0.0166 [+0.0066, +0.0271] | +0.0084 [+0.0004, +0.0166] |
| sasrec-ucm | main | SASRec seed 1 - EASE top-20 | +0.0185 [+0.0077, +0.0302] | +0.0121 [+0.0036, +0.0208] |
| sasrec-ucm | main | SASRec seed 2 - EASE top-20 | +0.0199 [+0.0098, +0.0309] | +0.0094 [+0.0014, +0.0179] |
| sasrec-ucm | main | SASRec seed 3 - EASE top-20 | +0.0113 [+0.0014, +0.0218] | +0.0038 [-0.0041, +0.0119] |
| sasrec-ucm | onboarding | SASRec mean - EASE | -0.0028 [-0.0083, +0.0024] | +0.0008 [-0.0047, +0.0062] |
| sasrec-ucm | onboarding | SASRec seed 1 - EASE | -0.0016 [-0.0074, +0.0042] | +0.0021 [-0.0038, +0.0079] |
| sasrec-ucm | onboarding | SASRec seed 2 - EASE | -0.0026 [-0.0085, +0.0029] | +0.0007 [-0.0055, +0.0058] |
| sasrec-ucm | onboarding | SASRec seed 3 - EASE | -0.0043 [-0.0101, +0.0011] | -0.0004 [-0.0063, +0.0053] |
| sasrec-ucm | onboarding | SASRec mean - EASE top-20 | +0.0056 [+0.0000, +0.0114] | +0.0095 [+0.0036, +0.0149] |
| sasrec-ucm | onboarding | SASRec seed 1 - EASE top-20 | +0.0069 [+0.0010, +0.0132] | +0.0107 [+0.0046, +0.0163] |
| sasrec-ucm | onboarding | SASRec seed 2 - EASE top-20 | +0.0059 [-0.0003, +0.0119] | +0.0093 [+0.0030, +0.0149] |
| sasrec-ucm | onboarding | SASRec seed 3 - EASE top-20 | +0.0041 [-0.0020, +0.0101] | +0.0083 [+0.0025, +0.0140] |
| sasrec-u20k | main | SASRec mean - EASE | +0.0049 [-0.0004, +0.0100] | +0.0060 [+0.0012, +0.0110] |
| sasrec-u20k | main | SASRec seed 1 - EASE | +0.0045 [-0.0009, +0.0102] | +0.0065 [+0.0012, +0.0115] |
| sasrec-u20k | main | SASRec seed 2 - EASE | +0.0065 [+0.0005, +0.0121] | +0.0074 [+0.0024, +0.0122] |
| sasrec-u20k | main | SASRec seed 3 - EASE | +0.0036 [-0.0019, +0.0089] | +0.0042 [-0.0008, +0.0091] |
| sasrec-u20k | main | SASRec mean - EASE top-20 | +0.0101 [+0.0047, +0.0154] | +0.0107 [+0.0057, +0.0156] |
| sasrec-u20k | main | SASRec seed 1 - EASE top-20 | +0.0097 [+0.0043, +0.0155] | +0.0111 [+0.0058, +0.0162] |
| sasrec-u20k | main | SASRec seed 2 - EASE top-20 | +0.0117 [+0.0059, +0.0174] | +0.0121 [+0.0069, +0.0173] |
| sasrec-u20k | main | SASRec seed 3 - EASE top-20 | +0.0088 [+0.0031, +0.0144] | +0.0089 [+0.0037, +0.0141] |
| sasrec-u20k | onboarding | SASRec mean - EASE | -0.0109 [-0.0160, -0.0055] | -0.0151 [-0.0212, -0.0097] |
| sasrec-u20k | onboarding | SASRec seed 1 - EASE | -0.0111 [-0.0169, -0.0054] | -0.0155 [-0.0218, -0.0096] |
| sasrec-u20k | onboarding | SASRec seed 2 - EASE | -0.0085 [-0.0142, -0.0026] | -0.0124 [-0.0184, -0.0064] |
| sasrec-u20k | onboarding | SASRec seed 3 - EASE | -0.0130 [-0.0185, -0.0074] | -0.0175 [-0.0234, -0.0119] |
| sasrec-u20k | onboarding | SASRec mean - EASE top-20 | -0.0055 [-0.0110, -0.0004] | -0.0112 [-0.0173, -0.0058] |
| sasrec-u20k | onboarding | SASRec seed 1 - EASE top-20 | -0.0058 [-0.0115, -0.0001] | -0.0116 [-0.0182, -0.0054] |
| sasrec-u20k | onboarding | SASRec seed 2 - EASE top-20 | -0.0032 [-0.0091, +0.0024] | -0.0085 [-0.0150, -0.0025] |
| sasrec-u20k | onboarding | SASRec seed 3 - EASE top-20 | -0.0076 [-0.0133, -0.0021] | -0.0135 [-0.0200, -0.0077] |

Regime of each phase. Training windows are the 50-title windows SASRec trains on.

| Config | Phase | Cutoff | Items | Training users | Interactions | Density | Median history | Training windows |
|---|---|---|---|---|---|---|---|---|
| sasrec-ucm | tuning | 2022-01-01 | 534 | 153,561 | 4,133,237 | 0.0504 | 50 | 176,707 |
| sasrec-ucm | test | 2023-01-01 | 556 | 157,428 | 4,295,251 | 0.0491 | 50 | 182,008 |
| sasrec-u20k | tuning | 2022-01-01 | 20,132 | 191,599 | 15,055,103 | 0.0039 | 50 | 398,450 |
| sasrec-u20k | test | 2023-01-01 | 20,102 | 195,527 | 15,472,051 | 0.0039 | 50 | 408,628 |

Both configs ran in one process on an Apple M4 Pro (24 GB, macOS 26.6.2) with Python 3.13.13 and torch 2.15.0 on MPS, from commit 9d5806c with a clean tree, on 2026-12-02, with seeds 1, 2 and 3.
- sasrec-ucm: 17 minutes in all, 14 for SASRec tuning and 4 for the three refits. Peak memory 6.65 GB.
- sasrec-u20k: 184 minutes in all, 125 for SASRec tuning and 55 for the three refits. One epoch takes about 2 minutes. Peak memory 8.66 GB, which also counts the ucm run before it.

## Served neighbours

```sh
.venv/bin/python -m cinematch_research.export.item_neighbors
cd ../backend
go run ./cmd/loadneighbors -file ../research/data/serving/item-neighbors-ucm.json
```

The backend serves the ucm EASE top-20 model exactly as the test run scored it: fit on every positive before 2023-01-01 with the λ the tuning phase picks (2), each title keeping its 20 largest outgoing weights. The export writes one row per weight, `{movie_id, neighbor_id, weight}` with CineMatch movie UUIDs, to `$CINEMATCH_RESEARCH_DATA/serving/item-neighbors-ucm.json`. It is derived from MovieLens ratings and never committed.

- On the current data: 10,560 rows over 528 of the 556 ucm titles (28 have no positives before the cutoff), every weight positive, 1.4 MB.
- `match_movies_by_neighbors` (migration 0018) sums a user's weights over their 50 latest likes and watches, which is the harness's EASE top-20 score. `tests/test_item_neighbors_export.py` checks the rows rebuild the pruned matrix and reproduce its scores.
- The site shows these weights on title pages ("Fans also liked") and uses them in `/recommend` with `RECOMMEND_CF_SOURCE=ease`, so it must stay non-commercial while it serves them. See [NOTICE-MovieLens.md](NOTICE-MovieLens.md).

## Clarify episodes

```sh
.venv/bin/python -m cinematch_research.export.clarify_episodes
cd ../backend
go run ./cmd/clarifysim -episodes "$CINEMATCH_RESEARCH_DATA/clarify/episodes-ucm.jsonl" -policy uniform
```

With `CINEMATCH_RESEARCH_DATA` set, the export writes the episodes the Go clarify simulator (`backend/cmd/clarifysim`) replays, one JSON line per ucm `main` test user, to `$CINEMATCH_RESEARCH_DATA/clarify/episodes-ucm.jsonl`. The file is derived from MovieLens ratings and is never committed. On the current split it holds 4,126 episodes, and the target is among the candidates for 3,377 of them (82%).

- `episode`: `ucm-<userId>`.
- `target`: the first title the user liked in the test window, ties broken by movieId.
- `candidates`: the 200 titles full EASE ranks highest from the user's history before 2023, best first, after removing every title they rated before the cutoff. Users who rated more than 356 of the 556 titles get fewer than 200. EASE is refit on all ratings before the test cutoff with the λ the tuning phase picks.
- Each title has the CineMatch movie UUID, title, media type, stored genre names, release year, original language and runtime, read from the catalog snapshot. Missing values are null, which the simulator reads as unknown. `similarity` is left out because there is no search query.

The simulator rejects unknown fields, so the export writes exactly the fields of its `episodeTitle`. It reads `original_language` and `runtime` from the snapshot, so the catalog step must have run with the current column list.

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
- **Policy:** the Go softmax over `beta` times the predicted reward, with the 0.05 floor. Its weights are `beta * (w_hit - lambda * w_asked)`, so the file drops into `backend/assistant/clarify_policy.json`. `beta` is chosen from 0.5 to 1,000 by self-normalized IPS on the training rows.
- **Evaluation:** on the validation rows, IPS, self-normalized IPS and doubly robust estimates with 1,000-resample intervals, and the paired doubly robust differences from always-recommend and `clarify-v0`. Baselines are always-recommend, ask whenever eligible, a top-gain threshold picked on the training rows, and the hand-set `clarify-v0`.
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

Features the simulator cannot produce (search similarity, turn index, known preferences) are constant zero in the log, so they get weight zero. Weights land in `$CINEMATCH_RESEARCH_DATA/clarify/` and the estimates in `results/clarify-policy-<date>-<log name>.json`. The fixtures in `tests/fixtures/clarify/` are clarifysim output over synthetic episodes, and the tests check the Python probabilities against the ones Go logged.

## License

See [NOTICE-MovieLens.md](NOTICE-MovieLens.md). MovieLens data is for non-commercial use only and is never committed.
