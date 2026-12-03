"""LangGraph model loop for the CineMatch assistant, run beside the Go API."""

import os

# LangSmith tracing would send every prompt and reply to LangSmith, and prompts
# are never stored anywhere in CineMatch. The package runs before any of its
# modules imports langgraph, so this is in place before LangSmith reads it.
os.environ.setdefault("LANGSMITH_TRACING", "false")
os.environ.setdefault("LANGCHAIN_TRACING_V2", "false")
