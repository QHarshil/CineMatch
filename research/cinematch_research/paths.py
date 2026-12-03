"""Where the research package reads and writes files.

Raw downloads and derived parquet files are large and licensed separately, so
they live under a data directory that is never committed. Set
``CINEMATCH_RESEARCH_DATA`` to keep them outside the checkout (for example in
the main clone, so they survive a worktree being removed).
"""

import os
from pathlib import Path

DATA_DIR_ENV = "CINEMATCH_RESEARCH_DATA"

RESEARCH_ROOT = Path(__file__).resolve().parent.parent
REPO_ROOT = RESEARCH_ROOT.parent
CONFIGS_DIR = RESEARCH_ROOT / "configs"
RESULTS_DIR = RESEARCH_ROOT / "results"


def data_dir() -> Path:
    """Return the data directory, honouring ``CINEMATCH_RESEARCH_DATA``."""
    override = os.environ.get(DATA_DIR_ENV, "").strip()
    return Path(override).expanduser() if override else RESEARCH_ROOT / "data"


def movielens_raw_dir() -> Path:
    """Directory that holds only the ml-32m download and its extraction."""
    return data_dir() / "raw" / "ml-32m"


def movielens_parquet_dir() -> Path:
    """Directory for the typed parquet copies of the MovieLens CSVs."""
    return data_dir() / "movielens"


def catalog_mapping_path() -> Path:
    """Parquet file mapping CineMatch movies to MovieLens movieIds."""
    return data_dir() / "catalog" / "cinematch_movielens_mapping.parquet"


def cinematch_movies_path() -> Path:
    """Parquet snapshot of the CineMatch ``movies`` columns this package reads."""
    return data_dir() / "catalog" / "cinematch_movies.parquet"


def clarify_episodes_path(universe: str) -> Path:
    """JSON lines of clarify-simulator episodes for one universe."""
    return data_dir() / "clarify" / f"episodes-{universe}.jsonl"


def served_neighbors_path(universe: str) -> Path:
    """JSON neighbour lists the backend serves for one universe."""
    return data_dir() / "serving" / f"item-neighbors-{universe}.json"
