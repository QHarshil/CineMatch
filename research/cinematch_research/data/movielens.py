"""Download, verify and ingest the MovieLens 32M dataset.

The archive is untrusted input. It is downloaded into a directory that holds
nothing else, checked against the published md5, and unpacked only after every
member path is confirmed to stay inside that directory. Nothing from the
archive is executed; only three CSVs are parsed into typed parquet files.

Run ``python -m cinematch_research.data.movielens`` to fetch and ingest.
"""

import argparse
import hashlib
import re
import stat
import zipfile
from pathlib import Path, PurePosixPath

import httpx
import pyarrow as pa
import pyarrow.csv as pacsv
import pyarrow.parquet as pq

from cinematch_research import paths

ARCHIVE_URL = "https://files.grouplens.org/datasets/movielens/ml-32m.zip"
CHECKSUM_URL = ARCHIVE_URL + ".md5"
ARCHIVE_NAME = "ml-32m.zip"
CHECKSUM_NAME = "ml-32m.zip.md5"
ARCHIVE_ROOT = "ml-32m"

# Explicit types keep memory predictable: 32M ratings fit in about 640 MB.
CSV_SCHEMAS: dict[str, dict[str, pa.DataType]] = {
    "ratings": {
        "userId": pa.int32(),
        "movieId": pa.int32(),
        "rating": pa.float32(),
        "timestamp": pa.int64(),
    },
    "movies": {"movieId": pa.int32(), "title": pa.string(), "genres": pa.string()},
    # imdbId keeps its leading zeros; tmdbId is empty for a few titles.
    "links": {"movieId": pa.int32(), "imdbId": pa.string(), "tmdbId": pa.int64()},
}

_MD5_PATTERN = re.compile(r"\b([0-9a-fA-F]{32})\b")
_OWN_FILES = {ARCHIVE_NAME, CHECKSUM_NAME, ARCHIVE_ROOT}


def parse_md5_file(checksum_text: str) -> str:
    """Return the lowercase md5 digest from the contents of a ``.md5`` file."""
    match = _MD5_PATTERN.search(checksum_text)
    if match is None:
        raise ValueError("no md5 digest found in checksum file")
    return match.group(1).lower()


def file_md5(path: Path) -> str:
    """Return the md5 hex digest of a file, read in 1 MiB chunks."""
    digest = hashlib.md5()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def _stream_to_file(client: httpx.Client, url: str, destination: Path) -> None:
    partial = destination.with_suffix(destination.suffix + ".part")
    with client.stream("GET", url) as response:
        response.raise_for_status()
        with partial.open("wb") as handle:
            for chunk in response.iter_bytes(1 << 20):
                handle.write(chunk)
    partial.replace(destination)


def _assert_download_dir_is_ours(raw_dir: Path) -> None:
    unexpected = sorted(
        entry.name for entry in raw_dir.iterdir() if entry.name not in _OWN_FILES
    )
    if unexpected:
        raise RuntimeError(
            f"{raw_dir} must hold only the MovieLens download; found {unexpected}"
        )


def download_archive(raw_dir: Path) -> Path:
    """Download ml-32m.zip and its md5 into ``raw_dir`` and verify the digest.

    A previously downloaded archive is reused when its digest still matches.
    """
    raw_dir.mkdir(parents=True, exist_ok=True)
    _assert_download_dir_is_ours(raw_dir)
    archive_path = raw_dir / ARCHIVE_NAME
    checksum_path = raw_dir / CHECKSUM_NAME
    with httpx.Client(timeout=httpx.Timeout(60.0), follow_redirects=True) as client:
        if not checksum_path.exists():
            _stream_to_file(client, CHECKSUM_URL, checksum_path)
        expected = parse_md5_file(checksum_path.read_text(encoding="utf-8"))
        if archive_path.exists() and file_md5(archive_path) == expected:
            return archive_path
        _stream_to_file(client, ARCHIVE_URL, archive_path)
    actual = file_md5(archive_path)
    if actual != expected:
        archive_path.unlink()
        raise RuntimeError(f"md5 mismatch for {ARCHIVE_NAME}: {actual} != {expected}")
    return archive_path


def safe_member_names(archive: zipfile.ZipFile) -> list[str]:
    """Return the archive's regular-file members, rejecting unsafe entries.

    Absolute paths, ``..`` components, symlinks and anything outside the
    ``ml-32m/`` folder raise ``ValueError`` so extraction cannot write
    elsewhere on disk.
    """
    names = []
    for member in archive.infolist():
        member_path = PurePosixPath(member.filename)
        if member_path.is_absolute() or ".." in member_path.parts:
            raise ValueError(f"unsafe path in archive: {member.filename}")
        if not member_path.parts or member_path.parts[0] != ARCHIVE_ROOT:
            raise ValueError(f"unexpected path in archive: {member.filename}")
        mode = member.external_attr >> 16
        if stat.S_ISLNK(mode):
            raise ValueError(f"symlink in archive: {member.filename}")
        if not member.is_dir():
            names.append(member.filename)
    return names


def extract_archive(archive_path: Path) -> Path:
    """Extract the verified archive next to itself and return the CSV folder."""
    destination = archive_path.parent
    with zipfile.ZipFile(archive_path) as archive:
        archive.extractall(destination, members=safe_member_names(archive))
    return destination / ARCHIVE_ROOT


def csv_to_parquet(csv_path: Path, parquet_path: Path, schema: dict) -> int:
    """Parse one MovieLens CSV with fixed column types and write it as parquet.

    Returns the number of rows written.
    """
    table = pacsv.read_csv(
        csv_path,
        convert_options=pacsv.ConvertOptions(
            column_types=schema, include_columns=list(schema)
        ),
    )
    parquet_path.parent.mkdir(parents=True, exist_ok=True)
    pq.write_table(table, parquet_path, compression="zstd")
    return table.num_rows


def ingest(csv_dir: Path, parquet_dir: Path) -> dict[str, int]:
    """Convert ratings, movies and links CSVs to parquet; return row counts."""
    return {
        name: csv_to_parquet(
            csv_dir / f"{name}.csv", parquet_dir / f"{name}.parquet", schema
        )
        for name, schema in CSV_SCHEMAS.items()
    }


def main() -> None:
    """Download, verify, extract and ingest ml-32m into the data directory."""
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument(
        "--skip-download",
        action="store_true",
        help="ingest an archive that is already extracted in the raw directory",
    )
    args = parser.parse_args()
    raw_dir = paths.movielens_raw_dir()
    if args.skip_download:
        csv_dir = raw_dir / ARCHIVE_ROOT
    else:
        csv_dir = extract_archive(download_archive(raw_dir))
    row_counts = ingest(csv_dir, paths.movielens_parquet_dir())
    for name, row_count in row_counts.items():
        print(f"{name}: {row_count:,} rows -> {paths.movielens_parquet_dir()}")


if __name__ == "__main__":
    main()
