"""Hard cost ceiling for the CineMatch GCP project.

Cloud Run has no native spend cap: past the free tier, usage just bills at
standard rates, and budget alerts only notify. This Cloud Function is the
backstop. A Cloud Billing budget publishes to a Pub/Sub topic; this function
reads each notification and, once month-to-date spend passes COST_CEILING,
disables billing on the project, which stops every billable service. The
ceiling is independent of the budget amount, so the switch can fire on the
first cent while the budget stays at the minimum the API accepts.

Disabling billing affects the whole project, so run CineMatch in its own
dedicated GCP project. Re-enabling billing is manual, so the site stays offline
until you relink it.
"""

import base64
import json
import os

import functions_framework
from googleapiclient import discovery

PROJECT_ID = os.environ["GCP_PROJECT_ID"]
PROJECT_NAME = f"projects/{PROJECT_ID}"
COST_CEILING = float(os.environ.get("COST_CEILING", "0"))


@functions_framework.cloud_event
def stop_billing(cloud_event):
    """Disable project billing when month-to-date spend exceeds COST_CEILING."""
    message = cloud_event.data["message"]
    budget = json.loads(base64.b64decode(message["data"]).decode("utf-8"))

    cost = budget.get("costAmount", 0)
    if cost <= COST_CEILING:
        print(f"cost {cost} within ceiling {COST_CEILING}; no action")
        return

    billing = discovery.build("cloudbilling", "v1", cache_discovery=False)
    info = billing.projects().getBillingInfo(name=PROJECT_NAME).execute()
    if not info.get("billingEnabled", False):
        print("billing already disabled")
        return

    # An empty billingAccountName detaches the billing account from the project.
    billing.projects().updateBillingInfo(
        name=PROJECT_NAME, body={"billingAccountName": ""}
    ).execute()
    print(f"billing DISABLED for {PROJECT_NAME} (cost {cost} > ceiling {COST_CEILING})")
