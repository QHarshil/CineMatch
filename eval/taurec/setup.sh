#!/usr/bin/env bash
# Installs τ-Rec at the pinned commit into eval/taurec/.venv.
set -euo pipefail

TAUREC_REPO="https://github.com/nbharaths/tau-rec"
TAUREC_COMMIT="d3344e6270c6a6ec9ca7dd67c817adaea36f51f0"

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
vendor="$here/vendor/tau-rec"
venv="$here/.venv"

if [ ! -d "$vendor/.git" ]; then
  mkdir -p "$here/vendor"
  git clone --quiet "$TAUREC_REPO" "$vendor"
fi
if ! git -C "$vendor" cat-file -e "$TAUREC_COMMIT^{commit}" 2>/dev/null; then
  git -C "$vendor" fetch --quiet origin
fi
git -C "$vendor" -c advice.detachedHead=false checkout --quiet --force "$TAUREC_COMMIT"
# A checkout of a tag or branch name could land elsewhere; only the hash counts.
if [ "$(git -C "$vendor" rev-parse HEAD)" != "$TAUREC_COMMIT" ]; then
  echo "vendor/tau-rec is not at $TAUREC_COMMIT" >&2
  exit 1
fi

uv venv --quiet --allow-existing --python 3.13 "$venv"

# τ-Rec's lockfile pins its other dependencies (numpy and scipy feed the
# bootstrap), so installs match the versions its release was tested with.
constraints="$venv/taurec-constraints.txt"
uv export --quiet --frozen --project "$vendor" --all-extras --no-hashes \
  --no-emit-project --output-file "$constraints"

uv pip install --quiet --python "$venv/bin/python" \
  --constraint "$constraints" \
  "$vendor" -r "$here/requirements.txt"

# Without the local cost map, importing litellm fetches one from GitHub, and
# outside PRODUCTION mode it loads the nearest .env above site-packages.
LITELLM_LOCAL_MODEL_COST_MAP=True LITELLM_MODE=PRODUCTION "$venv/bin/python" -I -c \
  "import tau_rec, litellm; print('tau_rec', tau_rec.__version__)"
