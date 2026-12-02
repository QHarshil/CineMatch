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

## License

See [NOTICE-MovieLens.md](NOTICE-MovieLens.md). MovieLens data is for non-commercial use only and is never committed.
