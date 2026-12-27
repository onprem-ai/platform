"""The checks of the tasks in deployments.yaml."""

import datetime as dt
import re

from checks import Asked, NotRunnable, Platform, changes, clock, day_window, says
from grading import Fact, Names, Text, about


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
