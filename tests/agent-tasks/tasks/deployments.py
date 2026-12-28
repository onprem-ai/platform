"""The checks of the tasks in deployments.yaml."""

import datetime as dt
import re
import time
from typing import Any

from checks import Asked, NotRunnable, Platform, changes, clock, day_window, nodes, says
from grading import Fact, Names, Text, about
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
