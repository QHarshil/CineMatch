#!/usr/bin/env bash
# Runtime identities for the Cloud Run services. Each holds run.invoker only
# on the service it calls. The one project-level role is
# roles/telemetry.tracesWriter on the backend, granted only when Cloud Trace
# is turned on. The services used to run as the default compute account,
# which has roles/editor on the whole project.
#
#   cinematch-backend  runs the Go API; may invoke the ranker
#   cinematch-ranker   runs the ranker; calls nothing
#   cinematch-edge     the Cloudflare Worker; may invoke the backend
#
# Sourced by the deploy scripts. Run it directly to create the accounts:
#   bash deploy/service-accounts.sh
set -euo pipefail

PROJECT_ID="${PROJECT_ID:-$(gcloud config get-value project 2>/dev/null)}"
BACKEND_SA="cinematch-backend@$PROJECT_ID.iam.gserviceaccount.com"
RANKER_SA="cinematch-ranker@$PROJECT_ID.iam.gserviceaccount.com"
EDGE_SA="cinematch-edge@$PROJECT_ID.iam.gserviceaccount.com"

ensure_sa() {
  local email="$1@$PROJECT_ID.iam.gserviceaccount.com"
  gcloud iam service-accounts describe "$email" >/dev/null 2>&1 \
    || gcloud iam service-accounts create "$1" --display-name "$2" >/dev/null
}

ensure_service_accounts() {
  ensure_sa cinematch-backend "CineMatch API runtime"
  ensure_sa cinematch-ranker "CineMatch ranker runtime"
  ensure_sa cinematch-edge "CineMatch edge Worker"
}

# Lets a service account invoke an existing service. Called before
# revoke_public_access, so the caller keeps access while the new revision
# builds, and again after deploy for a service that did not exist yet.
grant_invoker() {
  gcloud run services describe "$1" --region "$2" >/dev/null 2>&1 || return 0
  gcloud run services add-iam-policy-binding "$1" --region "$2" \
    --member "serviceAccount:$3" --role roles/run.invoker >/dev/null
}

# Removes public invoker bindings from an existing service, so the revision
# about to be deployed never serves unauthenticated callers.
revoke_public_access() {
  gcloud run services describe "$1" --region "$2" >/dev/null 2>&1 || return 0
  local member
  for member in allUsers allAuthenticatedUsers; do
    gcloud run services remove-iam-policy-binding "$1" --region "$2" \
      --member "$member" --role roles/run.invoker >/dev/null 2>&1 || true
  done
}

# Fails when a service still allows unauthenticated calls, either through a
# public binding or with the invoker IAM check turned off.
assert_private() {
  local members disabled
  members="$(gcloud run services get-iam-policy "$1" --region "$2" \
    --flatten='bindings[].members' --format='value(bindings.members)')"
  if grep -qx 'allUsers\|allAuthenticatedUsers' <<<"$members"; then
    echo "$1 is still public: $(grep -x 'allUsers\|allAuthenticatedUsers' <<<"$members" | tr '\n' ' ')" >&2
    return 1
  fi
  disabled="$(gcloud run services describe "$1" --region "$2" \
    --format='value(metadata.annotations."run.googleapis.com/invoker-iam-disabled")')"
  if [[ "$disabled" == "true" ]]; then
    echo "$1 has the invoker IAM check disabled" >&2
    return 1
  fi
  echo "$1 accepts IAM-authenticated callers only"
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  ensure_service_accounts
  echo "service accounts ready: $BACKEND_SA $RANKER_SA $EDGE_SA"
fi
