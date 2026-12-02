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

Runtime and peak memory per config: ucm 6s / 3.4 GB, ucm-masked 6s / 3.4 GB, u20k 208s / 9.9 GB, u20k-masked 215s / 10.1 GB.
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
<!-- sasrec:end -->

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

## License

See [NOTICE-MovieLens.md](NOTICE-MovieLens.md). MovieLens data is for non-commercial use only and is never committed.
