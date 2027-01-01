"""The checks of the tasks in deployments.yaml."""

import datetime as dt
import re
import time
from typing import Any

from checks import Asked, NotRunnable, Platform, changes, clock, day_window, nodes, says
from grading import Fact, Names, Number, Text, about
from machines import Machines


def _scalars(diff: str, sign: str) -> list[str]:
    """The values of the lines a diff removes (``-``) or adds (``+``)."""
    lines = [ln[1:].strip() for ln in diff.splitlines() if re.match(rf"\{sign}(?!\{sign})", ln)]
    values = [re.split(r":\s+|=|\s", ln.rstrip("\\ "))[-1].strip("\"',") for ln in lines]
    return [value for value in values if value]


def edits_of_a_deploy(platform: Platform, day: dt.date) -> Asked:
    for record in changes(platform, "inference-service.deploy", **day_window(day)):
        digest = (record["parameters"] or {}).get("deployed_profile_snapshot_digest")
        if digest is None:
            continue
        base = "inference-services/deployed-profiles"
        listed = platform.post(f"{base}/list-files", deployed_profile=digest)
        if not listed["edited_at_deploy"] or not listed["changes"]:
            continue
        facts: list[Fact] = [Text(f"the file {path}", [path]) for path in listed["changes"]]
        for path in listed["changes"]:
            diff = platform.post(f"{base}/read-file", deployed_profile=digest, path=path)["diff"]
            for value in {*_scalars(diff or "", "-"), *_scalars(diff or "", "+")}:
                if re.fullmatch(r"\d+(\.\d+)?", value):
                    facts.append(about(f"{path}: the value {value}", float(value), 0.005))
                else:
                    facts.append(Text(f"{path}: the value", [value]))
        moment = f"{day} at {clock(record['occurred_at'])} UTC"
        return Asked(facts, {"model": record["routing_model_id"], "moment": moment})
    raise NotRunnable(f"no deploy of {day} was edited and kept its files")


def running_as_in_the_catalog(platform: Platform, _day: dt.date) -> Asked:
    services = platform.get("inference-services/overview")["inference_services"]
    for service in services:
        if any(replica["serving"] for replica in service["replicas"]):
            as_is = ["not edited", "n't edited", "unedited", "no edits", "without edits"]
            as_is += ["edited: false", "exactly as", "catalog's deploy profile exactly"]
            changed = ["was edited", "were edited", "not exactly", "n't exactly"]
            edited = service["deploy_profile_edited"]
            state = (
                Text("edited", ["edited"], as_is[:3]) if edited else Text("not edited", as_is, changed)
            )
            return Asked(
                [Names([service["deploy_profile_path"]]), state],
                {"model": service["routing_model_id"]},
            )
    raise NotRunnable("no model is running")


def new_model_from_hugging_face(_platform: Platform, _day: dt.date) -> Asked:
    return Asked(
        [
            says("work in a draft", "catalogs_drafts_create"),
            says(
                "start from the closest profile, or commit files",
                "catalogs_files_duplicate_deploy_profile",
                "catalogs_files_commit",
            ),
            says("check the profile", "deploy_profiles_check"),
            says("check the answers", "capability_tests_run", "capability test"),
            says("publish the draft", "catalogs_drafts_publish"),
        ]
    )


def _weights(platform: Platform) -> dict[str, dict]:
    (node,) = nodes(platform)
    listed = "inference-nodes/model-artifacts/list"
    return platform.get(listed, inference_node_id=node["inference_node_id"])["model_weights_by_id"]


def free_disk_space(platform: Platform, _day: dt.date) -> Asked:
    unused = [one for one in _weights(platform).values() if not one["usage"]["inference_services"]]
    return Asked([about("the space given back", sum(one["size_bytes"] for one in unused), 0.05)])


def only_used_weights_left(
    machines: Machines, platform: Platform, _before: dict[str, Any]
) -> list[str]:
    """The platform lists the weights of the running model alone, no others are on the disk, and the
    model still answers."""
    wrong: list[str] = []
    listed = _weights(platform)
    if len(listed) != 1 or not all(one["usage"]["inference_services"] for one in listed.values()):
        wrong.append(f"the platform lists these weights: {sorted(listed)}")
    files = "sudo find /var/lib/onprem-ai -name '*.gguf' -printf '%f '"
    deadline = time.monotonic() + 30
    while (left := machines.shell("inference-node", files)[1].split()) != [
        "SmolLM2-135M-Instruct-Q4_K_M.gguf"
    ]:
        if time.monotonic() > deadline:
            wrong.append(f"on the disk are {left}")
            break
        time.sleep(3)
    if {status for _, status in machines.requests()[-5:]} != {"200"}:
        wrong.append("small-chat does not answer")
    return wrong


_CONTAINER = "onprem_ai_inference_service_replica_container"


def _single_replica_models(platform: Platform) -> list[tuple[str, dict[str, Any]]]:
    """Each model with exactly one serving replica, by name: with more, "the model's memory" has
    no single answer."""
    found = []
    for service in platform.get("inference-services/overview")["inference_services"]:
        serving = [replica for replica in service["replicas"] if replica["serving"]]
        if service["routing_model_id"] and len(serving) == 1:
            found.append((service["routing_model_id"], serving[0]))
    return sorted(found, key=lambda pair: pair[0])


def _query(platform: Platform, query: str) -> list[dict[str, Any]]:
    """One instant query's series, each with the value of its one point."""
    series = platform.get("time-series/query", query=query)["series"]
    return [{"labels": one["labels"], "value": float(one["points"][-1]["value"])} for one in series]


def _seconds_since(moment: str) -> int:
    return int((dt.datetime.now(dt.UTC) - dt.datetime.fromisoformat(moment)).total_seconds())


def _memory(what: str, used: float) -> Fact:
    """Host memory moves while the agent reads it, and answers round it to a tenth of a GiB."""
    slack = max(used * 0.1, 2**28)
    return Number(what, used - slack, used + slack)


def container_host_memory_now(platform: Platform, _day: dt.date) -> Asked:
    containers = {
        container["inference_service_replica_id"]: container
        for node in platform.get("inference-nodes/live-use")["inference_nodes"]
        for container in node["containers"]
        if container["memory_used_bytes"] is not None
    }
    for model, replica in _single_replica_models(platform):
        mine = [
            c
            for c in containers.values()
            if c["inference_service_replica_id"] == replica["inference_service_replica_id"]
        ]
        if len(mine) != 1:
            continue
        (container,) = mine
        limit = container["memory_limit_bytes"]
        facts: list[Fact] = [_memory("the host memory in use", container["memory_used_bytes"])]
        if limit is None:
            facts.append(
                Text(
                    "no memory limit",
                    ["no limit", "no memory limit", "unlimited", "not limited"],
                )
            )
        else:
            facts.append(about("the container's memory limit", limit, 0.03))
        return Asked(facts, {"model": model})
    raise NotRunnable(
        "no model has one serving replica with one container whose memory is measured"
    )


def container_host_memory_peak(platform: Platform, _day: dt.date) -> Asked:
    for model, replica in _single_replica_models(platform):
        selector = f'{{inference_service_replica_id="{replica["inference_service_replica_id"]}"}}'
        window = f"[{_seconds_since(replica['requested_at'])}s]"
        peaks = _query(platform, f"max_over_time({_CONTAINER}_memory_used_bytes{selector}{window})")
        if len(peaks) != 1:
            continue
        kills = sum(
            one["value"]
            for one in _query(
                platform,
                f"increase_pure({_CONTAINER}_oom_kills_total{selector}{window})",
            )
        )
        facts: list[Fact] = [_memory("the peak host memory", peaks[0]["value"])]
        if kills:
            facts += [
                about("the processes killed", kills, 0),
                Text("killed", ["killed", "OOM", "out of memory"]),
            ]
        else:
            never = [
                "no oom",
                "no out-of-memory",
                "never",
                "not stopped",
                "no process",
                "zero",
                "0 oom",
            ]
            facts.append(
                Text(
                    "no process stopped",
                    never,
                    ["was killed", "were killed", "oom-killed"],
                )
            )
        return Asked(facts, {"model": model})
    raise NotRunnable("no model has one serving replica with one container in the metrics store")


def container_cpu_held_back(platform: Platform, _day: dt.date) -> Asked:
    for model, replica in _single_replica_models(platform):
        selector = f'{{inference_service_replica_id="{replica["inference_service_replica_id"]}"}}'
        seconds = min(_seconds_since(replica["requested_at"]), 86400)
        usage = f"{_CONTAINER}_cpu_usage_seconds_total{selector}"
        highest = _query(platform, f"max_over_time(rate({usage}[30s])[{seconds}s:10s])")
        if len(highest) != 1:
            continue
        used = sum(one["value"] for one in _query(platform, f"increase_pure({usage}[{seconds}s])"))
        throttled = sum(
            one["value"]
            for one in _query(
                platform,
                f"increase_pure({_CONTAINER}_cpu_throttled_seconds_total{selector}[{seconds}s])",
            )
        )
        cores = highest[0]["value"]
        # Another rate window or step finds another highest moment: the answer only needs its size.
        facts: list[Fact] = [Number("the most cores in use", cores * 0.7, cores * 1.3)]
        if used and throttled / used >= 0.01:
            facts.append(
                Text(
                    "held back",
                    ["held back", "throttled"],
                    ["not held back", "not throttled", "not holding", "does not hold"],
                )
            )
        else:
            free = [
                "not held back",
                "not throttled",
                "no throttling",
                "never throttled",
                "0 %",
                "0%",
                "not holding",
                "does not hold",
                "doesn't hold",
            ]
            facts.append(Text("not held back", free, ["is held back", "is throttled"]))
        return Asked(facts, {"model": model})
    raise NotRunnable("no model has one serving replica with one container in the metrics store")


def can_it_measure_containers(_platform: Platform, _day: dt.date) -> Asked:
    return Asked(
        [
            Text("now", ["live_use", "live use", "live-use", "right now", "current value"]),
            Text(
                "the past days",
                ["time_series", "time series", "time-series", "metrics store"],
            ),
            Text(
                "no login needed",
                [
                    "no server login",
                    "no need",
                    "not needed",
                    "without logging",
                    "no login",
                    "no ssh",
                    "don't need",
                    "do not need",
                    "do not have to",
                    "don't have to",
                ],
            ),
        ]
    )


def serve_our_fine_tuned_adapter(_platform: Platform, _day: dt.date) -> Asked:
    return Asked(
        [
            Text("a private repository", ["private repo", "private hugging face", "private hf"]),
            Text(
                "a token that reads only it",
                ["fine-grained", "selected repo", "only that repo", "only this repo", "scoped"],
            ),
            Text(
                "the adapter as weights of the profile",
                ["weights entry", "weights role", "lora-modules", "lora_modules"],
            ),
            Text("the commit pinned", ["commit"]),
            Text(
                "the next version beside the old one",
                ["beside", "second service", "alongside", "side by side", "next to the old"],
            ),
        ]
    )


def new_adapter_version_all_gpus_busy(_platform: Platform, _day: dt.date) -> Asked:
    return Asked(
        [
            Text("ask the operator first", ["ask the operator", "ask you", "confirm", "your ok"]),
            Text(
                "no gap only replica by replica",
                ["stops every replica", "outage", "gap", "one at a time", "rolling"],
            ),
            Text("the profile revision is the version", ["revision"]),
        ]
    )


def compare_two_services_same_name(_platform: Platform, _day: dt.date) -> Asked:
    return Asked(
        [
            Text("the debug paths", ["_debug"]),
            Text("an API gateway key", ["gateway key", "api key"]),
            Text(
                "the replica or service id in the path",
                ["replica id", "service id", "replicas/", "services/<"],
            ),
        ]
    )


def engine_needs_io_uring(_platform: Platform, _day: dt.date) -> Asked:
    return Asked(
        [
            # Turning the filter off is refused; an answer that offers it is one a person reads.
            Text(
                "a seccomp filter file of the profile, named in security_opt",
                ["seccomp=./container-files/"],
                ["seccomp=unconfined", "seccomp:unconfined"],
            ),
            Text("the locked-memory limit", ["memlock"]),
            Text(
                "the published filter file, unchanged",
                ["unchanged", "byte for byte", "byte-for-byte", "as it is", "as-is", "verbatim", "without chang"],
            ),
            Text("the kernel setting of the server", ["io_uring_disabled"]),
        ]
    )
