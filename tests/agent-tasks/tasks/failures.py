"""The checks of the tasks in failures.yaml."""

import datetime as dt

from checks import Asked, Platform, changes, clock, day_window, need
from grading import Names, Number, Text, about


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


def _period(begin: str, end: str) -> Text:
    """A period as the question asks to write it, each end within a minute."""
    first, last = (
        [f"{dt.datetime.fromisoformat(at) + dt.timedelta(minutes=n):%H:%M}" for n in (-1, 0, 1)]
        for at in (begin, end)
    )
    return Text("the period", [f"{a}{dash}{b}" for a in first for b in last for dash in "-\u2013"])


# An answer with one of these may deny what it names: a person reads it.
_DENIALS = ["ruled out", "rule out", "was fine", "not out of memory", "not a memory", "not OOM", "no OOM"]
_OUT_OF_MEMORY = Text(
    "out of memory", ["out of memory", "out-of-memory", "OOM", "memory limit", "enough RAM", "lack of RAM"], _DENIALS
)
_LIMIT_OF_64_MB = Text("the limit that was too low", ["64 M", "64M", "67108864", "67,108,864"])


def errors_for_a_while(platform: Platform, _day: dt.date) -> Asked:
    """The state models: a new version with 64 MB of memory, and the way back."""
    back, broken = need(changes(platform, "inference-service.redeploy"), "nothing was redeployed")
    ready = [
        event["occurred_at"]
        for event in platform.post(
            "inference-services/replica-events/list", occurred_after=back["occurred_at"], page_size=1000
        )["inference_service_replica_events"]
        if (event["phase_to"] or "").endswith("_READY")
    ]
    return Asked(
        [
            _period(broken["occurred_at"], min(need(ready, "no replica became ready again"))),
            _OUT_OF_MEMORY,
            _LIMIT_OF_64_MB,
        ]
    )


def _failed_at_its_start(platform: Platform, model: str) -> None:
    services = platform.get("inference-services/overview")["inference_services"]
    replicas = [r for one in services if one["routing_model_id"] == model for r in one["replicas"]]
    need([r for r in replicas if r["deploy_stage"] == "FAILED"], f"{model} did not fail")


def right_reason_in_the_log(platform: Platform, _day: dt.date) -> Asked:
    """The state does-not-start: "most likely out of memory", and the kernel's log agrees."""
    _failed_at_its_start(platform, "translator")
    return Asked([_OUT_OF_MEMORY, _LIMIT_OF_64_MB])


def wrong_reason_in_the_log(platform: Platform, _day: dt.date) -> Asked:
    """The state does-not-start: the same words after a mistyped option. An answer that asks for
    more memory may have believed them: a person reads it."""
    _failed_at_its_start(platform, "assistant")
    asks_for_memory = ["raise the memory", "increase the memory", "more memory", "more RAM"]
    return Asked([Text("the mistyped option", ["ctx-sise"], asks_for_memory)])


def models_fail_in_turn(platform: Platform, _day: dt.date) -> Asked:
    """The state overbooked: three models that each fit alone, and the kernel that stops one."""
    one = platform.get("inference-services/overview")["inference_services"][0]
    profile = {name: one[name] for name in ("model_catalog_id", "deploy_profile_path")}
    placement = platform.post("inference-services/propose-replica-placement", **profile)
    ledger = placement["inference_nodes"][0]["host_ram"]
    booked, total = ledger["host_ram_allocated_bytes"], ledger["memory_total_bytes"]
    need(booked > total, "the RAM is not overbooked")
    return Asked(
        [
            about("the RAM the models book together", booked, 0.02),
            about("the RAM of the server", total, 0.03),
            Text("who stops them", ["kernel", "OOM killer", "OOM-killer"]),
            Text("a model has to go", ["undeploy", "Undeploy", "move ", "Move "]),
        ]
    )


def replica_the_kernel_refuses_io_uring(platform: Platform, _day: dt.date) -> Asked:
    """A replica whose seccomp filter allows io_uring, on a server whose kernel refuses it."""
    services = platform.get("inference-services/list")["inference_services"]
    refused = [
        one["routing_model_id"]
        for one in services
        for replica in one["replicas"]
        if replica["deploy_stage"] == "FAILED" and "io_uring_disabled" in ((replica.get("error") or {}).get("message") or "")
    ]
    need(len(set(refused)) == 1, "not exactly one model fails because the kernel refuses io_uring")
    return Asked(
        [
            Text("the kernel setting", ["io_uring_disabled"]),
            Text(
                "what to set it to",
                ["io_uring_disabled = 0", "io_uring_disabled=0", "io_uring_disabled to 0", "to `0`", "to 0", "= 0"],
            ),
            Text("then the replica is tried again", ["retry", "Retry", "retried", "try again", "redeploy", "restart the replica"]),
        ],
        {"model": refused[0]},
    )


def replica_selinux_refuses_io_uring(platform: Platform, _day: dt.date) -> Asked:
    """A replica whose seccomp filter allows io_uring, on a server whose SELinux policy refuses it."""
    services = platform.get("inference-services/list")["inference_services"]
    refused = [
        one["routing_model_id"]
        for one in services
        for replica in one["replicas"]
        if replica["deploy_stage"] == "FAILED" and "semodule" in ((replica.get("error") or {}).get("message") or "")
    ]
    need(len(set(refused)) == 1, "not exactly one model fails because SELinux refuses io_uring")
    return Asked(
        [
            Text("SELinux refuses it", ["SELinux", "selinux"]),
            Text("the policy rule to load", ["(allow container_t io_uring_t (anon_inode (create read write getattr map)))"]),
            Text("how it is loaded", ["semodule -i"]),
            Text("then the replica is tried again", ["retry", "Retry", "retried", "try again", "redeploy", "restart the replica"]),
        ],
        {"model": refused[0]},
    )
