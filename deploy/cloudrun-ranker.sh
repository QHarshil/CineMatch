#!/usr/bin/env bash
# Deploy the Python ranker to Cloud Run. Run from the repo root:
#   bash deploy/cloudrun-ranker.sh
# The ranker is IAM-only: only the backend's service account may call it, so
# a direct request is rejected before a container starts.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
REGION="${REGION:-us-central1}"
# shellcheck source=deploy/service-accounts.sh
source "$REPO_ROOT/deploy/service-accounts.sh"
ensure_service_accounts

revoke_public_access cinematch-ranker "$REGION"
gcloud run deploy cinematch-ranker \
  --source "$REPO_ROOT/ranker" \
  --region "$REGION" \
  --no-allow-unauthenticated \
  --invoker-iam-check \
  --service-account "$RANKER_SA" \
  --memory 512Mi \
  --cpu 1 \
  --min-instances 0 \
  --max-instances 1 \
  --timeout 30 \
  --set-env-vars APP_ENV=production

gcloud run services add-iam-policy-binding cinematch-ranker --region "$REGION" \
  --member "serviceAccount:$BACKEND_SA" --role roles/run.invoker >/dev/null
assert_private cinematch-ranker "$REGION"
