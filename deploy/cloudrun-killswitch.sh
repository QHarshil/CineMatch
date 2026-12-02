#!/usr/bin/env bash
# Arm the billing kill switch: a Cloud Billing budget publishes to a Pub/Sub
# topic, and a Cloud Function disables billing on the project once month-to-date
# spend passes COST_CEILING. Billing data can lag by hours, so treat it as a
# backstop behind the Cloudflare edge and max-instances 1. Run from the repo
# root:  bash deploy/cloudrun-killswitch.sh
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
REGION="${REGION:-us-central1}"
TOPIC="${TOPIC:-cinematch-billing-alerts}"
# Budget notifications report fractions of a cent; one cent keeps sub-cent
# rounding from taking the site offline while still stopping any real charge.
COST_CEILING="${COST_CEILING:-0.01}"

PROJECT_ID="$(gcloud config get-value project 2>/dev/null)"
BILLING_ACCT="$(gcloud billing projects describe "$PROJECT_ID" \
  --format='value(billingAccountName)' 2>/dev/null | sed 's#billingAccounts/##')"
# Budgets must use the billing account's currency, or the API rejects them.
CURRENCY="$(gcloud billing accounts describe "$BILLING_ACCT" --format='value(currencyCode)')"
BUDGET_AMOUNT="${BUDGET_AMOUNT:-1$CURRENCY}"
echo "Project: $PROJECT_ID    Billing account: $BILLING_ACCT ($CURRENCY)"

gcloud services enable billingbudgets.googleapis.com >/dev/null 2>&1 || true

# 1. Pub/Sub topic the budget publishes to (idempotent)
gcloud pubsub topics create "$TOPIC" 2>/dev/null && echo "created topic $TOPIC" \
  || echo "topic $TOPIC already exists"

# 2. A dedicated identity that may detach billing. The default compute account
# is shared with Cloud Run, so it must not hold this role.
RUNTIME_SA="cinematch-killswitch@$PROJECT_ID.iam.gserviceaccount.com"
gcloud iam service-accounts describe "$RUNTIME_SA" >/dev/null 2>&1 \
  || gcloud iam service-accounts create cinematch-killswitch \
    --display-name "CineMatch billing kill switch"
gcloud projects add-iam-policy-binding "$PROJECT_ID" \
  --member "serviceAccount:$RUNTIME_SA" \
  --role roles/billing.projectManager --condition=None >/dev/null
echo "granted roles/billing.projectManager to $RUNTIME_SA"

# 3. Deploy the kill-switch function, triggered by that topic
gcloud functions deploy cinematch-billing-killswitch \
  --gen2 --runtime python312 --region "$REGION" \
  --source "$REPO_ROOT/deploy/billing-killswitch" \
  --entry-point stop_billing \
  --trigger-topic "$TOPIC" \
  --trigger-service-account "$RUNTIME_SA" \
  --service-account "$RUNTIME_SA" \
  --set-env-vars "GCP_PROJECT_ID=$PROJECT_ID,COST_CEILING=$COST_CEILING" \
  --no-allow-unauthenticated

# The trigger is set to deliver events as RUNTIME_SA; left unset it may use the
# default compute account. Without invoker on the function, every alert is
# rejected with 403 and billing is never detached.
gcloud run services add-iam-policy-binding cinematch-billing-killswitch \
  --region "$REGION" \
  --member "serviceAccount:$RUNTIME_SA" \
  --role roles/run.invoker >/dev/null
echo "granted roles/run.invoker on the function to $RUNTIME_SA"

# 4. Budget wired to the topic (Console fallback if the CLI form is unavailable)
if gcloud billing budgets create \
  --billing-account "$BILLING_ACCT" \
  --display-name cinematch \
  --budget-amount "$BUDGET_AMOUNT" \
  --filter-projects "projects/$PROJECT_ID" \
  --threshold-rule=percent=0.01 \
  --threshold-rule=percent=1.0 \
  --notifications-rule-pubsub-topic "projects/$PROJECT_ID/topics/$TOPIC" 2>/tmp/cinematch_budget_err; then
  echo "budget created (cap $BUDGET_AMOUNT)"
else
  echo "WARN: budget creation via CLI failed. Create it in the Console:"
  echo "  Billing > Budgets & alerts > Create budget > amount $BUDGET_AMOUNT,"
  echo "  scope project $PROJECT_ID, then Manage notifications > connect topic '$TOPIC'."
  echo "  CLI error:"; sed 's/^/    /' /tmp/cinematch_budget_err
fi

echo ""
echo "Test it WITHOUT spending money (then relink billing in the Console afterward):"
echo "  gcloud pubsub topics publish $TOPIC --message '{\"costAmount\":999,\"budgetAmount\":1}'"
echo "A safe check that must NOT detach billing:"
echo "  gcloud pubsub topics publish $TOPIC --message '{\"costAmount\":0,\"budgetAmount\":1}'"
