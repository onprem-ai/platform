"""The checks of the tasks in models.yaml."""

import datetime as dt
from collections.abc import Callable

from checks import Asked, Platform, need
from grading import Names


def _profiles(platform: Platform, wanted: Callable[[dict], bool]) -> Asked:
    rows = platform.get("model-catalog/deploy-profiles/list")["deploy_profiles"]
    yes = [row["deploy_profile_path"] for row in rows if wanted(row)]
    no = [row["deploy_profile_path"] for row in rows if not wanted(row)]
    return Asked([Names(need(yes, "no deploy profile matches the question"), no)])


def image_generation_profiles(platform: Platform, _day: dt.date) -> Asked:
    return _profiles(platform, lambda row: "image" in row["output_modalities"])


def video_input_profiles(platform: Platform, _day: dt.date) -> Asked:
    return _profiles(platform, lambda row: "video" in row["input_modalities"])


def deprecated_profiles(platform: Platform, _day: dt.date) -> Asked:
    return _profiles(platform, lambda row: row["display"]["maturity"] == "deprecated")


def million_tokens_on_one_gpu(platform: Platform, _day: dt.date) -> Asked:
    return _profiles(
        platform, lambda row: row["gpu_count"] == 1 and (row["context_length"] or 0) >= 1_000_000
    )


def fastest_embedding_query(platform: Platform, _day: dt.date) -> Asked:
    rows = platform.get("model-catalog/deploy-profiles/list")["deploy_profiles"]
    measured = [row for row in rows if row["embedding_query_latency_seconds"] is not None]
    best = min(
        need(measured, "no embedding model has a measured query time"),
        key=lambda row: row["embedding_query_latency_seconds"],
    )
    return Asked([Names([best["deploy_profile_path"]])])
