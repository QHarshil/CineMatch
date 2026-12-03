"""Puts eval/taurec on the import path and provides the shared fixtures."""

from __future__ import annotations

import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from fakes import ScriptedBridge, movie  # noqa: E402
from tau_rec.data_model.catalog import Catalog  # noqa: E402


@pytest.fixture
def catalog() -> Catalog:
    return Catalog(
        movies=[
            movie("m1", runtime=88, genres=["Comedy", "Family"]),
            movie("m2", runtime=135, genres=["Drama"], content_rating="R"),
            movie("m3", runtime=0, streaming_services=[], content_rating=""),
            movie("m4", runtime=170, genres=["Science Fiction", "Adventure"]),
        ]
    )


@pytest.fixture
def scripted_bridge(tmp_path: Path) -> ScriptedBridge:
    return ScriptedBridge(tmp_path)
