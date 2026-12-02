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
