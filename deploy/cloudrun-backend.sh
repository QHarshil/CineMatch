#!/usr/bin/env bash
# Deploy the Go backend to Cloud Run. Reads secrets from the local .env and
# passes them in a temporary file outside the uploaded source, so they are
# never part of the build. Run from the repo root, after the ranker is
# deployed, passing your deployed frontend origin:
#   ALLOWED_ORIGINS=https://your-app.vercel.app bash deploy/cloudrun-backend.sh
# The backend is IAM-only: only the edge Worker's service account may call
# it, and the Worker sets X-Client-IP. Point the frontend at the Worker
# before running this, or the live site loses the API.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
REGION="${REGION:-us-central1}"
# shellcheck source=deploy/service-accounts.sh
source "$REPO_ROOT/deploy/service-accounts.sh"
ensure_service_accounts

ALLOWED_ORIGINS="${ALLOWED_ORIGINS:-}"
if [[ -z "$ALLOWED_ORIGINS" ]]; then
  echo "Set ALLOWED_ORIGINS to your frontend origin (no trailing slash), e.g.:" >&2
  echo "  ALLOWED_ORIGINS=https://your-app.vercel.app bash deploy/cloudrun-backend.sh" >&2
  exit 1
fi

# Auto-discover the ranker URL from Cloud Run if not passed explicitly.
RANKER_URL="${RANKER_URL:-$(gcloud run services describe cinematch-ranker \
  --region "$REGION" --format='value(status.url)' 2>/dev/null || true)}"
if [[ -z "$RANKER_URL" ]]; then
  echo "Could not find the ranker URL. Deploy the ranker first, or pass RANKER_URL=... explicitly." >&2
  exit 1
fi
echo "Using RANKER_URL=$RANKER_URL"

get() {
  local v
  v="$(grep -E "^$1=" "$REPO_ROOT/.env" | head -1 | cut -d= -f2-)"
  v="${v%\"}"; v="${v#\"}"
  printf '%s' "$v"
}

JWT_SECRET="$(get JWT_SECRET)"
SUPABASE_URL="$(get SUPABASE_URL)"
SUPABASE_SECRET_KEY="$(get SUPABASE_SECRET_KEY)"
OMDB_API_KEY="$(get OMDB_API_KEY)" # optional; enables IMDb/Rotten Tomatoes ratings
# Optional; enables embedding-based search. Use a key from a Google Cloud
# project with no billing account, so calls past the free quota get 429.
GEMINI_API_KEY="$(get GEMINI_API_KEY)"
# The assistant model for production. LLM_* in .env usually points at a local
# Ollama, so production reads DEPLOY_LLM_*. Unset runs the assistant search-only.
DEPLOY_LLM_BASE_URL="$(get DEPLOY_LLM_BASE_URL)"
DEPLOY_LLM_MODEL="$(get DEPLOY_LLM_MODEL)"
DEPLOY_LLM_API_KEY="$(get DEPLOY_LLM_API_KEY)"
DEPLOY_LLM_REASONING_EFFORT="$(get DEPLOY_LLM_REASONING_EFFORT)"

for name in JWT_SECRET SUPABASE_URL SUPABASE_SECRET_KEY; do
  if [[ -z "${!name}" ]]; then
    echo "Could not read $name from $REPO_ROOT/.env" >&2
    exit 1
  fi
done

ENV_FILE="$(mktemp)"
trap 'rm -f "$ENV_FILE"' EXIT
# Single-quoted YAML reads every character literally except ', which is doubled.
add_env() {
  local quote="'"
  printf "%s: '%s'\n" "$1" "${2//$quote/$quote$quote}" >> "$ENV_FILE"
}
add_env JWT_SECRET "$JWT_SECRET"
add_env SUPABASE_URL "$SUPABASE_URL"
add_env SUPABASE_SECRET_KEY "$SUPABASE_SECRET_KEY"
add_env RANKER_URL "$RANKER_URL"
add_env ALLOWED_ORIGINS "$ALLOWED_ORIGINS"
add_env RATE_LIMIT_RPM 60
add_env TRUSTED_PROXY_HOPS 1
# Safe only because the service is IAM-only and the Worker overwrites it.
add_env CLIENT_IP_HEADER X-Client-IP
add_env RANKER_AUTH id_token
# Optional keys are written only when set, so each feature stays off otherwise.
add_optional() {
  if [[ -n "$2" ]]; then
    add_env "$1" "$2"
  fi
}
add_optional OMDB_API_KEY "$OMDB_API_KEY"
add_optional GEMINI_API_KEY "$GEMINI_API_KEY"
add_optional LLM_BASE_URL "$DEPLOY_LLM_BASE_URL"
add_optional LLM_MODEL "$DEPLOY_LLM_MODEL"
add_optional LLM_API_KEY "$DEPLOY_LLM_API_KEY"
add_optional LLM_REASONING_EFFORT "$DEPLOY_LLM_REASONING_EFFORT"
add_optional ASSISTANT_USER_DAILY_RUNS "$(get ASSISTANT_USER_DAILY_RUNS)"
add_optional ASSISTANT_GUEST_DAILY_RUNS "$(get ASSISTANT_GUEST_DAILY_RUNS)"
add_optional ASSISTANT_IP_DAILY_RUNS "$(get ASSISTANT_IP_DAILY_RUNS)"
add_optional ASSISTANT_DAILY_RUNS "$(get ASSISTANT_DAILY_RUNS)"
add_optional ASSISTANT_DAILY_TOKENS "$(get ASSISTANT_DAILY_TOKENS)"
add_optional ASSISTANT_DAILY_SECONDS "$(get ASSISTANT_DAILY_SECONDS)"
# The clarify policy starts in shadow: decisions are logged, never acted on.
# It writes migration 0017's policy columns, so apply 0017 first.
CLARIFY_POLICY="$(get DEPLOY_ASSISTANT_CLARIFY_POLICY)"
add_env ASSISTANT_CLARIFY_POLICY "${CLARIFY_POLICY:-shadow}"
add_optional EMBED_DAILY_LIMIT "$(get EMBED_DAILY_LIMIT)"
add_optional EMBED_MODEL "$(get EMBED_MODEL)"
add_optional RANKER_MODEL "$(get RANKER_MODEL)"

# Cloud Trace is opt-in with DEPLOY_TRACE_EXPORTER=gcp in .env (TRACE_EXPORTER
# there usually points at a local collector). Only reserved assistant runs are
# traced, at most 40 spans each, so even 1,000 runs a day stay under the free
# 2.5 million spans a month.
if [[ "$(get DEPLOY_TRACE_EXPORTER)" == "gcp" ]]; then
  gcloud services enable cloudtrace.googleapis.com telemetry.googleapis.com >/dev/null
  gcloud projects add-iam-policy-binding "$PROJECT_ID" \
    --member "serviceAccount:$BACKEND_SA" \
    --role roles/telemetry.tracesWriter --condition=None >/dev/null
  add_env TRACE_EXPORTER gcp
  add_env GOOGLE_CLOUD_PROJECT "$PROJECT_ID"
fi

# The Worker already sends traffic here, so it is granted before public access
# is removed and keeps working while the new revision builds.
grant_invoker cinematch-backend "$REGION" "$EDGE_SA"
revoke_public_access cinematch-backend "$REGION"
gcloud run deploy cinematch-backend \
  --source "$REPO_ROOT/backend" \
  --region "$REGION" \
  --no-allow-unauthenticated \
  --invoker-iam-check \
  --service-account "$BACKEND_SA" \
  --memory 256Mi \
  --cpu 1 \
  --min-instances 0 \
  --max-instances 1 \
  --timeout 120 \
  --env-vars-file "$ENV_FILE"

grant_invoker cinematch-backend "$REGION" "$EDGE_SA"
assert_private cinematch-backend "$REGION"
