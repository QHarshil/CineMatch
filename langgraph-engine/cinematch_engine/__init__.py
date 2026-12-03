"""LangGraph model loop for the CineMatch assistant, run beside the Go API."""

import os

# LangSmith tracing would send every prompt and reply to LangSmith, and prompts
# are never stored anywhere in CineMatch. These override any value already in
# the environment. The package runs before any of its modules imports
# langgraph, so they are in place before LangSmith reads them.
os.environ["LANGSMITH_TRACING"] = "false"
os.environ["LANGCHAIN_TRACING_V2"] = "false"
