"""Archive checks and CSV typing for the MovieLens ingest, without a network."""

import stat
import zipfile
from pathlib import Path

import pyarrow.parquet as pq
import pytest

from cinematch_research.data.movielens import (
    CSV_SCHEMAS,
    extract_archive,
    file_md5,
    ingest,
    parse_md5_file,
    safe_member_names,
)


def test_parse_md5_file_accepts_both_common_layouts():
    digest = "d472be332d4daa821edc399621853b57"
    assert parse_md5_file(f"{digest}  ml-32m.zip\n") == digest
    assert parse_md5_file(f"MD5 (ml-32m.zip) = {digest.upper()}") == digest
    with pytest.raises(ValueError):
        parse_md5_file("not a checksum")


def test_file_md5_matches_a_known_digest(tmp_path: Path):
    sample = tmp_path / "sample.txt"
    sample.write_bytes(b"movielens")
    assert file_md5(sample) == "4db59ff53379a25b1415a9989655fe35"


def write_zip(path: Path, members: dict[str, bytes]) -> Path:
    with zipfile.ZipFile(path, "w") as archive:
        for name, payload in members.items():
            archive.writestr(name, payload)
    return path


@pytest.mark.parametrize(
    "member", ["../escape.csv", "/abs/ratings.csv", "other/ratings.csv"]
)
def test_unsafe_member_paths_are_rejected(tmp_path: Path, member: str):
    archive_path = write_zip(tmp_path / "bad.zip", {member: b"x"})
    with zipfile.ZipFile(archive_path) as archive, pytest.raises(ValueError):
        safe_member_names(archive)


def test_symlink_members_are_rejected(tmp_path: Path):
    archive_path = tmp_path / "link.zip"
    with zipfile.ZipFile(archive_path, "w") as archive:
        link = zipfile.ZipInfo("ml-32m/ratings.csv")
        link.external_attr = (stat.S_IFLNK | 0o777) << 16
        archive.writestr(link, "/etc/passwd")
    with zipfile.ZipFile(archive_path) as archive, pytest.raises(ValueError):
        safe_member_names(archive)


def test_ingest_writes_typed_parquet(tmp_path: Path):
    archive_path = write_zip(
        tmp_path / "ml-32m.zip",
        {
            "ml-32m/ratings.csv": b"userId,movieId,rating,timestamp\n"
            b"1,10,4.5,1640995200\n2,11,3.0,1672531200\n",
            "ml-32m/movies.csv": b"movieId,title,genres\n"
            b'10,"American President, The (1995)",Comedy|Drama\n11,Heat (1995),Crime\n',
            "ml-32m/links.csv": b"movieId,imdbId,tmdbId\n10,0112346,9087\n11,0113277,\n",
        },
    )
    parquet_dir = tmp_path / "parquet"
    row_counts = ingest(extract_archive(archive_path), parquet_dir)
    assert row_counts == {"ratings": 2, "movies": 2, "links": 2}
    for name, schema in CSV_SCHEMAS.items():
        table = pq.read_table(parquet_dir / f"{name}.parquet")
        assert {field.name: field.type for field in table.schema} == schema
    links = pq.read_table(parquet_dir / "links.parquet").to_pydict()
    assert links["imdbId"] == ["0112346", "0113277"]
    assert links["tmdbId"] == [9087, None]
    movies = pq.read_table(parquet_dir / "movies.parquet").to_pydict()
    assert movies["title"][0] == "American President, The (1995)"
