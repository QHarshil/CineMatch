"""Fakes for the runner's tests: catalog titles, a scripted bridge, a toolkit
that returns canned results, and a scripted user."""

from __future__ import annotations

import json
import sys
from pathlib import Path
from typing import Any

from bridge_agent import BridgeProcess
from tau_rec.data_model.catalog import Movie
from tau_rec.data_model.conversation import Message, Role
from tau_rec.environment.tools import TOOL_DEFINITIONS

FAKE_BRIDGE = Path(__file__).with_name("fake_bridge.py")


def movie(item_id: str, **fields: Any) -> Movie:
    """A catalog title with plausible defaults for the fields a test ignores."""
    defaults: dict[str, Any] = {
        "id": item_id,
        "title": f"Title {item_id}",
        "release_date": "2020-01-01",
        "runtime": 100,
        "genres": ["Comedy"],
        "overview": "An overview.",
        "cast": ["Someone"],
        "director": "A Director",
        "rating": 7.0,
        "vote_count": 100,
        "streaming_services": ["Netflix"],
        "content_rating": "PG",
    }
    return Movie(**{**defaults, **fields})


def search_result(*item_ids: str) -> str:
    """A search_catalog result naming these titles, as ToolKit formats it."""
    return json.dumps(
        [
            {"id": i, "title": f"Title {i}", "genres": [], "rating": 7.0}
            for i in item_ids
        ]
    )


class FakeToolKit:
    """Stands in for τ-Rec's ToolKit with one canned result per tool name."""

    def __init__(self, results: dict[str, str]) -> None:
        self.results = results
        self.calls: list[tuple[str, dict]] = []

    def tool_definitions(self) -> list[dict]:
        return TOOL_DEFINITIONS

    def call(self, name: str, arguments: dict) -> str:
        self.calls.append((name, arguments))
        return self.results[name]


class ScriptedUser:
    """Stands in for τ-Rec's UserSimulator with fixed replies."""

    def __init__(self, replies: list[str]) -> None:
        self.replies = list(replies)

    async def respond(self, conversation: list[Message]) -> Message:
        return Message(role=Role.USER, content=self.replies.pop(0))


class ScriptedBridge:
    """Builds BridgeProcess instances that run fake_bridge.py."""

    def __init__(self, tmp_path: Path) -> None:
        self.tmp_path = tmp_path
        self.log_path = tmp_path / "received.jsonl"

    def command(self, script: dict[str, list[dict]]) -> list[str]:
        script_path = self.tmp_path / "script.json"
        script_path.write_text(json.dumps(script))
        return [sys.executable, str(FAKE_BRIDGE), str(script_path), str(self.log_path)]

    def process(
        self, script: dict[str, list[dict]], read_timeout_s: float = 10.0
    ) -> BridgeProcess:
        return BridgeProcess(
            self.command(script), self.tmp_path, read_timeout_s=read_timeout_s
        )

    def received(self) -> list[dict[str, Any]]:
        """Every message the fake bridge read, oldest first, with its pid."""
        if not self.log_path.exists():
            return []
        return [json.loads(line) for line in self.log_path.read_text().splitlines()]
