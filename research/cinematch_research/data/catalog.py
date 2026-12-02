"""Map the CineMatch catalog onto MovieLens movieIds.

CineMatch stores TMDB ids, and MovieLens ``links.csv`` carries a tmdbId per
movieId, so the join key is the TMDB id. TMDB numbers movies and TV shows in
separate namespaces, so only CineMatch rows with ``media_type = 'movie'`` may
join; a TV id that equals a movie id is a different title.

Run ``python -m cinematch_research.data.catalog`` after the MovieLens ingest.
It reads Supabase (``movies`` only, named columns, no writes), writes the
mapping parquet under the data directory and the committed overlap summary
``results/catalog_overlap.json``.
"""

import argparse
import json
import os
import re
from dataclasses import dataclass
from pathlib import Path

import httpx
import numpy as np
import pandas as pd

from cinematch_research import paths

# Named columns only: the read never asks for embeddings or anything it does
# not use. original_language and runtime feed the clarify episode export.
CINEMATCH_COLUMNS = (
    "id",
    "tmdb_id",
    "media_type",
    "title",
    "release_year",
    "genres",
    "original_language",
    "runtime",
)
PAGE_SIZE = 1000
# Gaps of one year are common (festival versus theatrical release dates).
YEAR_GAP_TOLERANCE = 1
MAX_YEAR_GAP_EXAMPLES = 25
OVERLAP_REPORT_NAME = "catalog_overlap.json"
RELEASE_YEAR_BUCKETS = (
    ("before 1980", None, 1979),
    ("1980-1999", 1980, 1999),
    ("2000-2009", 2000, 2009),
    ("2010-2019", 2010, 2019),
    ("2020-2022", 2020, 2022),
    ("2023", 2023, 2023),
    ("2024 and later", 2024, None),
)

_TITLE_YEAR = re.compile(r"\((\d{4})(?:\s*[-–]\s*\d{0,4})?\)\s*$")


@dataclass(frozen=True)
class CatalogMapping:
    """CineMatch to MovieLens mapping plus the summary written to results."""

    mapping: pd.DataFrame
    overlap: dict


def load_supabase_credentials(env_file: Path) -> tuple[str, str]:
    """Return ``(SUPABASE_URL, SUPABASE_SECRET_KEY)`` from the environment.

    Falls back to ``env_file`` for any value the environment lacks. The values
    are never printed; a missing value raises with only its name.
    """
    credentials = {
        name: os.environ.get(name, "").strip()
        for name in ("SUPABASE_URL", "SUPABASE_SECRET_KEY")
    }
    if not all(credentials.values()) and env_file.exists():
        for line in env_file.read_text(encoding="utf-8").splitlines():
            name, separator, value = line.partition("=")
            name = name.strip().removeprefix("export ").strip()
            if separator and name in credentials and not credentials[name]:
                credentials[name] = value.strip().strip("'\"")
    missing = [name for name, value in credentials.items() if not value]
    if missing:
        raise RuntimeError(
            f"missing {', '.join(missing)} in environment and {env_file}"
        )
    return credentials["SUPABASE_URL"].rstrip("/"), credentials["SUPABASE_SECRET_KEY"]


def fetch_cinematch_movies(
    base_url: str,
    secret_key: str,
    page_size: int = PAGE_SIZE,
    transport: httpx.BaseTransport | None = None,
) -> pd.DataFrame:
    """Read the CineMatch ``movies`` table through PostgREST, one page at a time.

    Pages are ordered by primary key so offsets stay stable while reading.
    ``transport`` lets tests serve pages without a network.
    """
    headers = {
        "apikey": secret_key,
        "Authorization": f"Bearer {secret_key}",
        "Accept": "application/json",
    }
    movie_rows: list[dict] = []
    with httpx.Client(
        base_url=f"{base_url}/rest/v1",
        headers=headers,
        timeout=httpx.Timeout(30.0),
        transport=transport,
    ) as client:
        offset = 0
        while True:
            response = client.get(
                "/movies",
                params={
                    "select": ",".join(CINEMATCH_COLUMNS),
                    "order": "id.asc",
                    "limit": page_size,
                    "offset": offset,
                },
            )
            if response.status_code != 200:
                raise RuntimeError(
                    f"Supabase movies read failed with HTTP {response.status_code}"
                )
            page = response.json()
            movie_rows.extend(page)
            if len(page) < page_size:
                break
            offset += page_size
    movies = pd.DataFrame(movie_rows, columns=list(CINEMATCH_COLUMNS))
    movies["tmdb_id"] = movies["tmdb_id"].astype("Int64")
    movies["release_year"] = pd.to_numeric(movies["release_year"]).astype("Int64")
    movies["runtime"] = pd.to_numeric(movies["runtime"]).astype("Int64")
    movies["media_type"] = movies["media_type"].fillna("movie")
    return movies


def movielens_title_year(title: str) -> int | None:
    """Return the release year MovieLens appends to a title, if any.

    Handles ``"Heat (1995)"`` and series ranges such as ``"Show (2006-2007)"``.
    """
    match = _TITLE_YEAR.search(title or "")
    return int(match.group(1)) if match else None


def movielens_years(movielens_movies: pd.DataFrame) -> pd.Series:
    """Release year per MovieLens movieId parsed from titles, as nullable ints."""
    years = movielens_movies["title"].map(movielens_title_year)
    return pd.Series(
        pd.array(years.tolist(), dtype="Int64"),
        index=movielens_movies["movieId"].to_numpy(),
        name="movielens_year",
    )


def dedupe_links(
    links: pd.DataFrame, rating_counts: pd.Series
) -> tuple[pd.DataFrame, dict]:
    """Drop links without a tmdbId and keep one movieId per tmdbId.

    When several movieIds share a tmdbId, the most-rated one wins (lowest
    movieId on ties), because it carries the interactions a model learns from.
    """
    with_tmdb = links.dropna(subset=["tmdbId"]).copy()
    with_tmdb["tmdbId"] = with_tmdb["tmdbId"].astype(np.int64)
    with_tmdb["rating_count"] = (
        with_tmdb["movieId"].map(rating_counts).fillna(0).astype(np.int64)
    )
    ordered = with_tmdb.sort_values(
        ["tmdbId", "rating_count", "movieId"], ascending=[True, False, True]
    )
    kept = ordered.drop_duplicates("tmdbId", keep="first")
    shared = with_tmdb.groupby("tmdbId")["movieId"].size()
    summary = {
        "movielens_titles": int(len(links)),
        "movielens_links_missing_tmdb_id": int(len(links) - len(with_tmdb)),
        "duplicate_tmdb_ids": int((shared > 1).sum()),
        "movielens_ids_dropped_as_duplicates": int(len(with_tmdb) - len(kept)),
    }
    return kept[["movieId", "tmdbId", "rating_count"]], summary


def _release_year_bucket(year: object) -> str:
    if pd.isna(year):
        return "unknown"
    for label, first, last in RELEASE_YEAR_BUCKETS:
        if (first is None or year >= first) and (last is None or year <= last):
            return label
    raise ValueError(f"no bucket for release year {year}")


def build_catalog_mapping(
    cinematch_movies: pd.DataFrame,
    links: pd.DataFrame,
    movielens_movies: pd.DataFrame,
    rating_counts: pd.Series,
) -> CatalogMapping:
    """Join CineMatch movies to MovieLens and summarise the overlap.

    ``rating_counts`` is the number of MovieLens ratings per movieId. The
    mapping has one row per mapped CineMatch movie, with both release years
    and a ``year_gap`` flag when they differ by more than one year.
    """
    is_movie = cinematch_movies["media_type"] == "movie"
    films = cinematch_movies[is_movie].dropna(subset=["tmdb_id"]).copy()
    tv_rows = cinematch_movies[~is_movie]
    films["tmdb_id"] = films["tmdb_id"].astype(np.int64)
    deduped_links, link_summary = dedupe_links(links, rating_counts)

    joined = films.merge(
        deduped_links, how="left", left_on="tmdb_id", right_on="tmdbId"
    )
    mapped = joined.dropna(subset=["movieId"]).copy()
    mapped["movieId"] = mapped["movieId"].astype(np.int32)
    titles = movielens_movies.set_index("movieId")["title"]
    years = movielens_years(movielens_movies)
    mapping = pd.DataFrame(
        {
            "cinematch_id": mapped["id"].to_numpy(),
            "tmdb_id": mapped["tmdb_id"].to_numpy(),
            "movie_id": mapped["movieId"].to_numpy(),
            "cinematch_title": mapped["title"].to_numpy(),
            "movielens_title": titles.reindex(mapped["movieId"]).to_numpy(),
            "cinematch_release_year": mapped["release_year"].astype("Int64").array,
            "movielens_year": years.reindex(mapped["movieId"]).array,
            "movielens_rating_count": mapped["rating_count"].astype(np.int64).array,
        }
    ).sort_values("movie_id", ignore_index=True)
    mapping["release_year"] = mapping["movielens_year"].fillna(
        mapping["cinematch_release_year"]
    )
    gap = (mapping["movielens_year"] - mapping["cinematch_release_year"]).abs()
    mapping["year_gap"] = (gap > YEAR_GAP_TOLERANCE).fillna(False).astype(bool)

    tv_collisions = tv_rows["tmdb_id"].dropna().astype(np.int64)
    overlap = {
        "cinematch_rows": int(len(cinematch_movies)),
        "cinematch_movies": int(is_movie.sum()),
        "tv_rows_skipped": int(len(tv_rows)),
        "tv_rows_sharing_a_movielens_tmdb_id": int(
            tv_collisions.isin(deduped_links["tmdbId"]).sum()
        ),
        "cinematch_movies_missing_tmdb_id": int(is_movie.sum() - len(films)),
        "mapped_titles": int(len(mapping)),
        "unmapped_titles": int(len(films) - len(mapping)),
        **link_summary,
        "movielens_ratings_on_mapped_titles": int(
            mapping["movielens_rating_count"].sum()
        ),
        "movielens_ratings_total": int(rating_counts.sum()),
        "year_gaps": _year_gap_summary(mapping, gap),
        "titles_by_release_year": _bucket_summary(joined),
    }
    return CatalogMapping(mapping=mapping, overlap=overlap)


def _year_gap_summary(mapping: pd.DataFrame, gap: pd.Series) -> dict:
    flagged = mapping.assign(gap_years=gap)[mapping["year_gap"]]
    examples = flagged.sort_values(["gap_years", "movie_id"], ascending=[False, True])
    return {
        "tolerance_years": YEAR_GAP_TOLERANCE,
        "count": int(len(flagged)),
        "examples": [
            {
                "movie_id": int(row.movie_id),
                "movielens_title": row.movielens_title,
                "cinematch_title": row.cinematch_title,
                "movielens_year": int(row.movielens_year),
                "cinematch_release_year": int(row.cinematch_release_year),
            }
            for row in examples.head(MAX_YEAR_GAP_EXAMPLES).itertuples()
        ],
    }


def _bucket_summary(joined: pd.DataFrame) -> dict:
    buckets = joined["release_year"].map(_release_year_bucket)
    is_mapped = joined["movieId"].notna()
    labels = [label for label, _, _ in RELEASE_YEAR_BUCKETS] + ["unknown"]
    return {
        label: {
            "mapped": int((is_mapped & (buckets == label)).sum()),
            "unmapped": int((~is_mapped & (buckets == label)).sum()),
        }
        for label in labels
    }


def main() -> None:
    """Fetch the CineMatch catalog, map it to MovieLens and write the outputs."""
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument(
        "--env-file",
        type=Path,
        default=paths.REPO_ROOT / ".env",
        help="file to read SUPABASE_URL and SUPABASE_SECRET_KEY from when unset",
    )
    parser.add_argument(
        "--use-snapshot",
        action="store_true",
        help="reuse the last fetched CineMatch catalog instead of reading Supabase",
    )
    args = parser.parse_args()

    snapshot_path = paths.cinematch_movies_path()
    if args.use_snapshot:
        cinematch_movies = pd.read_parquet(snapshot_path)
    else:
        cinematch_movies = fetch_cinematch_movies(
            *load_supabase_credentials(args.env_file)
        )
        snapshot_path.parent.mkdir(parents=True, exist_ok=True)
        cinematch_movies.to_parquet(snapshot_path, index=False)

    parquet_dir = paths.movielens_parquet_dir()
    ratings = pd.read_parquet(parquet_dir / "ratings.parquet", columns=["movieId"])
    catalog = build_catalog_mapping(
        cinematch_movies,
        pd.read_parquet(parquet_dir / "links.parquet"),
        pd.read_parquet(parquet_dir / "movies.parquet"),
        ratings["movieId"].value_counts(),
    )
    mapping_path = paths.catalog_mapping_path()
    mapping_path.parent.mkdir(parents=True, exist_ok=True)
    catalog.mapping.to_parquet(mapping_path, index=False)
    paths.RESULTS_DIR.mkdir(parents=True, exist_ok=True)
    report_path = paths.RESULTS_DIR / OVERLAP_REPORT_NAME
    report_path.write_text(json.dumps(catalog.overlap, indent=2) + "\n")
    print(
        f"mapped {catalog.overlap['mapped_titles']:,} of "
        f"{catalog.overlap['cinematch_movies']:,} CineMatch movies -> {mapping_path}"
    )


if __name__ == "__main__":
    main()
