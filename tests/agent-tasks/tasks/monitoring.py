"""The checks of the tasks in monitoring.yaml."""

import datetime as dt
import re

from checks import Asked, Platform, need
from grading import Fact, Names, Number


def temperature_alert_rules(platform: Platform, _day: dt.date) -> Asked:
    rules = [rule for group in platform.get("alerts/rules")["groups"] for rule in group["rules"]]
    watching = [
        rule for rule in rules if "GPU" in rule["summary"] and "temperature" in rule["summary"]
    ]
    facts: list[Fact] = [Names([rule["name"] for rule in need(watching, "no such rule")])]
    for rule in watching:
        count = int(re.sub(r"\D", "", rule["for_duration"]))
        facts.append(Number(f"{rule['name']}: waits {rule['for_duration']}", count, count))
    return Asked(facts)
