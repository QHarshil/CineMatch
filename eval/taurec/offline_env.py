"""Strip credentials from the environment before LiteLLM or τ-Rec loads.

Every model in these runs is served by Ollama on loopback. LiteLLM picks
provider keys up from the environment, so with a key present a mistyped model
name would send benchmark prompts to a paid API. Importing this module scrubs
os.environ once; import it before litellm or tau_rec.
"""

from __future__ import annotations

import os
import re
from collections.abc import MutableMapping

CREDENTIAL_NAME = re.compile(
    r"KEY|TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIAL", re.IGNORECASE
)


def scrub_credentials(environ: MutableMapping[str, str]) -> list[str]:
    """Drop every credential variable from environ and pin LiteLLM to local
    files. Returns the names dropped, sorted."""
    dropped = sorted(name for name in environ if CREDENTIAL_NAME.search(name))
    for name in dropped:
        del environ[name]
    # Otherwise importing litellm fetches its model cost map from GitHub.
    environ["LITELLM_LOCAL_MODEL_COST_MAP"] = "True"
    # In its default DEV mode, importing litellm runs load_dotenv, which walks
    # up from site-packages to the repository's .env and puts the keys back.
    environ["LITELLM_MODE"] = "PRODUCTION"
    return dropped


DROPPED = scrub_credentials(os.environ)
