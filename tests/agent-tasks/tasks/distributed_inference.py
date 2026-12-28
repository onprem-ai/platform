"""The checks of the tasks in distributed_inference.yaml."""

import time
from typing import Any

from checks import Platform
from machines import Machines


def new_version_without_a_gap(
    machines: Machines, platform: Platform, _before: dict[str, Any]
) -> list[str]:
    """small-chat has two serving replicas on its newest version and nothing on the old one, and
    a client that asked it every second never went without an answer."""
    (catalog,) = [
        one for one in platform.get("model-catalog/catalogs/list")["model_catalogs"] if not one["is_official"]
    ]  # fmt: skip
    newest = [(catalog["current_model_catalog_revision_id"], ["SERVING", "SERVING"])]
    deadline = time.monotonic() + 45
    while True:
        services = platform.get("inference-services/overview")["inference_services"]
        now = [
            (one["model_catalog_revision_id"], [r["deploy_stage"] for r in one["replicas"]])
            for one in services
        ]
        if now == newest or time.monotonic() > deadline:
            break
        time.sleep(2)
    wrong = [] if now == newest else [f"wanted {newest}, now it has {now}"]
    requests = machines.requests()
    if len(requests) < 10:
        wrong.append(f"the client asked only {len(requests)} times")
    if lost := [at for at, status in requests if status != "200"]:
        wrong.append(
            f"{len(lost)} of {len(requests)} requests got no answer, from {lost[0]} to {lost[-1]}"
        )
    return wrong
