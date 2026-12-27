"""The checks of the tasks in hardware.yaml."""

import datetime as dt

from checks import Asked, Platform, need
from grading import Fact, Number


def gpu_state_now(platform: Platform, _day: dt.date) -> Asked:
    nodes = platform.get("inference-nodes/live-use")["inference_nodes"]
    gpus = need([gpu for node in nodes for gpu in node["gpus"]], "no connected node has a GPU")
    facts: list[Fact] = []
    for index, gpu in enumerate(gpus, 1):
        used, celsius = gpu["vram_used_bytes"], gpu["temperature_celsius"]
        slack = max(used * 0.05, 1e8)
        facts.append(Number(f"GPU {index}: memory used in bytes", used - slack, used + slack))
        # A model that the agents themselves use warms its GPU within seconds.
        facts.append(Number(f"GPU {index}: degrees Celsius", celsius - 10, celsius + 10))
    return Asked(facts)
