"""The checks of the tasks in failures.yaml."""

import datetime as dt

from checks import Asked, Platform, clock, day_window, need
from grading import Names, Number, Text


def _timeline(platform: Platform, day: dt.date, title: str) -> list[dict]:
    events = platform.get("service-uptime/timeline", days=30)["events"]
    return [e for e in events if e["title"] == title and e["occurred_at"][:10] == str(day)]


def failed_replicas_of_a_day(platform: Platform, day: dt.date) -> Asked:
    failed = need(_timeline(platform, day, "Model failed"), f"no replica failed on {day}")
    ids = {event["failed_replica"]["inference_service_replica_id"] for event in failed}
    return Asked([Names(sorted(ids)), Number("replicas", len(ids), len(ids))])


def connection_losses_of_a_day(platform: Platform, day: dt.date) -> Asked:
    lost = need(_timeline(platform, day, "Connection lost"), f"no connection was lost on {day}")
    return Asked([Number("lost connections", len(lost), len(lost))])


def _replica_events(platform: Platform, day: dt.date) -> list[dict]:
    window = day_window(day)
    return platform.post(
        "inference-services/replica-events/list",
        occurred_after=window["occurred_from"],
        occurred_before=window["occurred_until"],
        page_size=1000,
    )["inference_service_replica_events"]


def replicas_ready_of_a_day(platform: Platform, day: dt.date) -> Asked:
    ready = [
        event
        for event in _replica_events(platform, day)
        if (event["phase_to"] or "").endswith("_READY") and event["phase_from"] != event["phase_to"]
    ]
    last = max(need(ready, f"no replica became ready on {day}"), key=lambda e: e["occurred_at"])
    return Asked(
        [
            Number("times a replica became ready", len(ready), len(ready)),
            Text("the last time", [clock(last["occurred_at"])]),
        ]
    )
