"""LangGraph model loop for the CineMatch assistant, run beside the Go API."""

import os

# LangSmith tracing would send every prompt and reply to LangSmith, and prompts
# are never stored anywhere in CineMatch. These override any value already in
# the environment. The package runs before any of its modules imports
# langgraph, so they are in place before LangSmith reads them.
# LangSmith reads the _V2 names first, under both prefixes.
for _name in (
    "LANGSMITH_TRACING_V2",
    "LANGCHAIN_TRACING_V2",
    "LANGSMITH_TRACING",
    "LANGCHAIN_TRACING",
):
    os.environ[_name] = "false"
