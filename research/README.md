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
<!-- results:end -->

## License

See [NOTICE-MovieLens.md](NOTICE-MovieLens.md). MovieLens data is for non-commercial use only and is never committed.
