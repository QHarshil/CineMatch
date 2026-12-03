"""A scripted bridge for the runner's tests.

It follows the bridge protocol in README.md, but each turn's steps come from
a JSON script instead of a model.

Usage: fake_bridge.py SCRIPT LOG

SCRIPT maps a run_id, or "default", to a list of steps:

  {"call": {"name": ..., "arguments": {...}}}  send a tool_call, read its tool_result
  {"done": {...}}                               send a done with these fields
  {"crash": 3}                                  exit with this code
  {"raw": "..."}                                write this line as it is
  {"hang": 30}                                  sleep this many seconds

Keying by run_id keeps a script valid across restarts, since the runner
restarts a bridge after a failed trial. LOG gets one JSON line per message
received, with this process's pid.
"""

from __future__ import annotations

import json
import os
import sys
import time
from typing import Any, TextIO

DONE_DEFAULTS: dict[str, Any] = {
    "type": "done",
    "text": "",
    "usage": {"input_tokens": 100, "output_tokens": 10},
    "model_calls": 1,
    "policy": None,
}


def send(message: dict[str, Any]) -> None:
    sys.stdout.write(json.dumps(message) + "\n")
    sys.stdout.flush()


def log_received(log: TextIO, message: dict[str, Any]) -> None:
    log.write(json.dumps({"pid": os.getpid(), "message": message}) + "\n")
    log.flush()


def run_turn(steps: list[dict[str, Any]], log: TextIO, next_call: list[int]) -> None:
    for step in steps:
        if "call" in step:
            next_call[0] += 1
            send({"type": "tool_call", "id": f"call_{next_call[0]}", **step["call"]})
            line = sys.stdin.readline()
            if not line:
                return
            log_received(log, json.loads(line))
        elif "done" in step:
            send({**DONE_DEFAULTS, **step["done"]})
        elif "crash" in step:
            sys.exit(step["crash"])
        elif "raw" in step:
            sys.stdout.write(step["raw"] + "\n")
            sys.stdout.flush()
        elif "hang" in step:
            time.sleep(step["hang"])


def main() -> None:
    with open(sys.argv[1]) as script_file:
        script = json.load(script_file)
    next_call = [0]
    with open(sys.argv[2], "a") as log:
        while line := sys.stdin.readline():
            if not line.strip():
                continue
            message = json.loads(line)
            log_received(log, message)
            if message.get("type") != "run":
                send({**DONE_DEFAULTS, "kind": "error", "error": "expected a run"})
                continue
            steps = script.get(message["run_id"], script.get("default"))
            if steps is None:
                send({**DONE_DEFAULTS, "kind": "error", "error": "no script"})
                continue
            run_turn(steps, log, next_call)


if __name__ == "__main__":
    main()
