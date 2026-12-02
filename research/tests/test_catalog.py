"""Catalog mapping edge cases, on synthetic rows only."""

from pathlib import Path

import httpx
import pandas as pd
import pytest

from cinematch_research.data.catalog import (
    build_catalog_mapping,
    fetch_cinematch_movies,
    load_supabase_credentials,
    movielens_title_year,
)


def cinematch_rows(rows: list[tuple]) -> pd.DataFrame:
    frame = pd.DataFrame(
        rows, columns=["id", "tmdb_id", "media_type", "title", "release_year"]
    )
    frame["tmdb_id"] = frame["tmdb_id"].astype("Int64")
    frame["release_year"] = frame["release_year"].astype("Int64")
    frame["genres"] = [["Drama"]] * len(frame)
    return frame


MOVIELENS_MOVIES = pd.DataFrame(
    {
        "movieId": [1, 2, 3, 4, 5],
        "title": [
            "Heat (1995)",
            "Heat (1995)",
            "Office Space (1999)",
            "No Link (2001)",
            "Shifted (2010)",
        ],
        "genres": ["Crime"] * 5,
    }
)
LINKS = pd.DataFrame(
    {
        "movieId": [1, 2, 3, 4, 5],
        "imdbId": ["0113277", "0113277", "0151804", "0000001", "0000002"],
        "tmdbId": pd.array([949, 949, 1542, None, 777], dtype="Int64"),
    }
)
# movieId 2 is a duplicate of 1 with more ratings, so it should win.
RATING_COUNTS = pd.Series({1: 10, 2: 50, 3: 7, 4: 3, 5: 4})


def build(rows: list[tuple]):
    return build_catalog_mapping(
        cinematch_rows(rows), LINKS, MOVIELENS_MOVIES, RATING_COUNTS
    )


def test_tv_row_with_a_colliding_tmdb_id_is_not_mapped():
    catalog = build(
        [
            ("cm-heat", 949, "movie", "Heat", 1995),
            ("cm-show", 1542, "tv", "A Show", 2015),
        ]
    )
    assert catalog.mapping["cinematch_id"].tolist() == ["cm-heat"]
    assert catalog.overlap["tv_rows_skipped"] == 1
    assert catalog.overlap["tv_rows_sharing_a_movielens_tmdb_id"] == 1


def test_duplicate_tmdb_ids_keep_the_most_rated_movielens_title():
    catalog = build([("cm-heat", 949, "movie", "Heat", 1995)])
    assert catalog.mapping["movie_id"].tolist() == [2]
    assert catalog.mapping["movielens_rating_count"].tolist() == [50]
    assert catalog.overlap["duplicate_tmdb_ids"] == 1
    assert catalog.overlap["movielens_ids_dropped_as_duplicates"] == 1


def test_missing_ids_on_either_side_leave_titles_unmapped():
    catalog = build(
        [
            ("cm-office", 1542, "movie", "Office Space", 1999),
            ("cm-new", 999999, "movie", "Unreleased", 2025),
            ("cm-blank", None, "movie", "No TMDB id", 2001),
        ]
    )
    assert catalog.mapping["movie_id"].tolist() == [3]
    assert catalog.overlap["movielens_links_missing_tmdb_id"] == 1
    assert catalog.overlap["cinematch_movies_missing_tmdb_id"] == 1
    assert catalog.overlap["unmapped_titles"] == 1
    assert catalog.overlap["titles_by_release_year"]["2024 and later"] == {
        "mapped": 0,
        "unmapped": 1,
    }


def test_year_gap_over_one_year_is_flagged():
    # Listed out of movieId order so the flag must follow the sorted rows.
    catalog = build(
        [
            ("cm-shifted", 777, "movie", "Shifted", 2013),
            ("cm-office", 1542, "movie", "Office Space", 2000),
        ]
    )
    flags = dict(zip(catalog.mapping["movie_id"], catalog.mapping["year_gap"]))
    assert flags == {3: False, 5: True}
    assert catalog.overlap["year_gaps"]["count"] == 1
    assert catalog.overlap["year_gaps"]["examples"][0]["movie_id"] == 5


def test_release_year_prefers_movielens_and_falls_back_to_cinematch():
    titles = MOVIELENS_MOVIES.assign(
        title=MOVIELENS_MOVIES["title"].str.replace(" (1999)", "", regex=False)
    )
    catalog = build_catalog_mapping(
        cinematch_rows([("cm-office", 1542, "movie", "Office Space", 1998)]),
        LINKS,
        titles,
        RATING_COUNTS,
    )
    assert catalog.mapping["release_year"].tolist() == [1998]
    assert not catalog.mapping["year_gap"].any()


@pytest.mark.parametrize(
    ("title", "year"),
    [
        ("Heat (1995)", 1995),
        ("City of Lost Children, The (Cité des enfants perdus, La) (1995)", 1995),
        ("Planet Earth (2006–2007)", 2006),
        ("Show (2019-)", 2019),
        ("Untitled", None),
        ("Year In Name 1984", None),
    ],
)
def test_movielens_title_year(title: str, year: int | None):
    assert movielens_title_year(title) == year


def test_fetch_pages_until_a_short_page():
    catalog_rows = [
        {
            "id": f"cm-{index}",
            "tmdb_id": index,
            "media_type": "movie",
            "title": f"Title {index}",
            "release_year": 2000,
            "genres": ["Drama"],
            "original_language": "en",
            "runtime": None if index == 3 else 100 + index,
        }
        for index in range(5)
    ]
    offsets = []

    def serve_page(request: httpx.Request) -> httpx.Response:
        # A read of named columns only: no wildcard, no write.
        assert request.method == "GET"
        assert request.url.params["select"].split(",") == [
            "id",
            "tmdb_id",
            "media_type",
            "title",
            "release_year",
            "genres",
            "original_language",
            "runtime",
        ]
        assert request.headers["apikey"] == "test-key"
        assert request.url.path == "/rest/v1/movies"
        offset = int(request.url.params["offset"])
        limit = int(request.url.params["limit"])
        offsets.append(offset)
        return httpx.Response(200, json=catalog_rows[offset : offset + limit])

    movies = fetch_cinematch_movies(
        "https://example.supabase.co",
        "test-key",
        page_size=2,
        transport=httpx.MockTransport(serve_page),
    )
    assert offsets == [0, 2, 4]
    assert movies["id"].tolist() == [f"cm-{index}" for index in range(5)]
    assert str(movies["tmdb_id"].dtype) == "Int64"
    assert str(movies["runtime"].dtype) == "Int64"
    assert movies["runtime"].isna().tolist() == [False, False, False, True, False]
    assert movies["original_language"].tolist() == ["en"] * 5


def test_fetch_error_does_not_echo_the_key():
    def reject(request: httpx.Request) -> httpx.Response:
        return httpx.Response(401, json={"message": "bad key secret-value"})

    with pytest.raises(RuntimeError) as error:
        fetch_cinematch_movies(
            "https://example.supabase.co",
            "secret-value",
            transport=httpx.MockTransport(reject),
        )
    assert "secret-value" not in str(error.value)


def test_credentials_fall_back_to_the_env_file(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
):
    monkeypatch.delenv("SUPABASE_URL", raising=False)
    monkeypatch.setenv("SUPABASE_SECRET_KEY", "from-environment")
    env_file = tmp_path / ".env"
    env_file.write_text(
        "# comment\nSUPABASE_URL=https://example.supabase.co/\n"
        'SUPABASE_SECRET_KEY="from-file"\n'
    )
    assert load_supabase_credentials(env_file) == (
        "https://example.supabase.co",
        "from-environment",
    )


def test_missing_credentials_name_the_variable_only(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
):
    monkeypatch.delenv("SUPABASE_URL", raising=False)
    monkeypatch.setenv("SUPABASE_SECRET_KEY", "hidden-value")
    with pytest.raises(RuntimeError) as error:
        load_supabase_credentials(tmp_path / "absent.env")
    assert "SUPABASE_URL" in str(error.value)
    assert "hidden-value" not in str(error.value)
