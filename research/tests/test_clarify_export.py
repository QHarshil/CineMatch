"""Clarify episode export on a hand-built split."""

import json
from datetime import date, datetime, timezone

import numpy as np
import pandas as pd
import pytest

from cinematch_research.data.split import build_phase_split, split_phases
from cinematch_research.export.clarify_episodes import (
    build_episodes,
    earliest_targets,
    title_objects,
)
from cinematch_research.harness import rank_slice
from cinematch_research.models.popularity import PopularityModel

TUNING, TEST = split_phases(date(2022, 1, 1), date(2023, 1, 1))
# The fields of episodeTitle in backend/cmd/clarifysim/episode.go, minus the
# optional similarity the export never writes.
GO_TITLE_FIELDS = {
    "id",
    "title",
    "media_type",
    "genres",
    "release_year",
    "original_language",
    "runtime",
}


def at(day: str, seconds: int = 0) -> int:
    moment = datetime.fromisoformat(day).replace(tzinfo=timezone.utc)
    return int(moment.timestamp()) + seconds


def ratings_frame(rows: list[tuple[int, int, float, int]]) -> pd.DataFrame:
    frame = pd.DataFrame(rows, columns=["userId", "movieId", "rating", "timestamp"])
    return frame.astype(
        {
            "userId": "int32",
            "movieId": "int32",
            "rating": "float32",
            "timestamp": "int64",
        }
    )


def catalog(movie_ids: np.ndarray) -> tuple[pd.DataFrame, pd.DataFrame]:
    mapping = pd.DataFrame(
        {"movie_id": movie_ids, "cinematch_id": [f"uuid-{m}" for m in movie_ids]}
    )
    movies = pd.DataFrame(
        {
            "id": [f"uuid-{m}" for m in movie_ids],
            "tmdb_id": pd.array(movie_ids * 10, dtype="Int64"),
            "media_type": "movie",
            "title": [f"Title {m}" for m in movie_ids],
            "release_year": pd.array(
                [None if m == 2 else 1990 + m for m in movie_ids], dtype="Int64"
            ),
            "genres": [["Drama", "Science Fiction"]] * len(movie_ids),
            "original_language": [None if m == 3 else "en" for m in movie_ids],
            "runtime": pd.array(
                [None if m == 4 else 90 + m for m in movie_ids], dtype="Int64"
            ),
        }
    )
    return mapping, movies


def test_title_objects_match_the_simulator_schema():
    movie_ids = np.array([1, 2, 3, 4], dtype=np.int32)
    titles = title_objects(movie_ids, *catalog(movie_ids))
    assert [set(title) for title in titles] == [GO_TITLE_FIELDS] * 4
    assert titles[0] == {
        "id": "uuid-1",
        "title": "Title 1",
        "media_type": "movie",
        "genres": ["Drama", "Science Fiction"],
        "release_year": 1991,
        "original_language": "en",
        "runtime": 91,
    }
    # Missing values are null, which the simulator reads as unknown.
    assert titles[1]["release_year"] is None
    assert titles[2]["original_language"] is None
    assert titles[3]["runtime"] is None
    json.dumps(titles)


def test_title_objects_need_a_catalog_row_for_every_title():
    movie_ids = np.array([1, 2], dtype=np.int32)
    mapping, movies = catalog(movie_ids)
    with pytest.raises(ValueError):
        title_objects(movie_ids, mapping, movies.iloc[:1])


def test_episodes_take_the_first_target_and_drop_rated_titles():
    rows = [
        # User 1 rated 1 and 2 before the cutoff, then liked 6 and 4 at the
        # same moment and 5 earlier, so 5 is the first target.
        (1, 1, 5.0, at("2022-03-01")),
        (1, 2, 2.0, at("2022-04-01")),
        (1, 6, 4.0, at("2023-02-01")),
        (1, 4, 4.0, at("2023-02-01")),
        (1, 5, 4.5, at("2023-01-15")),
        # User 2 liked 4 and 3 at the same second; the lower movieId wins.
        (2, 3, 5.0, at("2022-05-01")),
        (2, 4, 4.0, at("2023-03-01")),
        (2, 6, 4.0, at("2023-03-01")),
        # A low window rating is not a target.
        (2, 1, 2.0, at("2023-01-02")),
    ]
    filler = 100
    for movie in range(1, 7):
        for _ in range(7 - movie):
            rows.append((filler, movie, 5.0, at("2022-06-01")))
            filler += 1
    ratings = ratings_frame(rows)
    movie_ids = np.arange(1, 7, dtype=np.int32)
    years = pd.Series(2000.0, index=movie_ids, dtype="Float64")
    phase_split = build_phase_split(ratings, TEST, movie_ids, years)
    main = phase_split.slices["main"]
    assert main.user_ids.tolist() == [1, 2]

    targets = earliest_targets(main, phase_split.item_ids, ratings, TEST)
    assert phase_split.item_ids[targets].tolist() == [5, 4]

    model = PopularityModel.fit(
        phase_split.positive_items,
        phase_split.positive_timestamps,
        TEST.cutoff,
        phase_split.n_items,
    )
    ranked = rank_slice(model, main, phase_split.n_items, 3, 8)
    titles = title_objects(phase_split.item_ids, *catalog(movie_ids))
    episodes = list(build_episodes(main, ranked, targets, titles))

    assert [episode["episode"] for episode in episodes] == ["ucm-1", "ucm-2"]
    assert all(len(episode["episode"]) <= 64 for episode in episodes)
    assert [episode["target"]["id"] for episode in episodes] == ["uuid-5", "uuid-4"]
    # Popularity order is 1, 2, ..., 6. Rated titles are gone, the list is
    # cut at 3 and kept best first.
    assert [title["id"] for title in episodes[0]["candidates"]] == [
        "uuid-3",
        "uuid-4",
        "uuid-5",
    ]
    # Only ratings before the cutoff are exclusions; the low window rating
    # of title 1 leaves it in the list.
    assert [title["id"] for title in episodes[1]["candidates"]] == [
        "uuid-1",
        "uuid-2",
        "uuid-4",
    ]
    assert set(episodes[0]) == {"episode", "target", "candidates"}
