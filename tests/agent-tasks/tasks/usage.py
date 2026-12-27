"""The checks of the tasks in usage.yaml."""

import datetime as dt
from collections import Counter, defaultdict

from checks import Asked, NotRunnable, Platform, changes, clock, day_window, need
from grading import Names, Number, Text, about


def _service_of(record: dict) -> str | None:
    return next((t["id"] for t in record["targets"] if t["kind"] == "inference-service"), None)


def deploys_of_a_day(platform: Platform, day: dt.date) -> Asked:
    counts = {
        action: len({_service_of(r) for r in changes(platform, action, **day_window(day))})
        for action in ("inference-service.deploy", "inference-service.undeploy")
    }
    need(sum(counts.values()), f"nothing was deployed or undeployed on {day}")
    return Asked([Number(f"services, {action}", n, n) for action, n in counts.items()])


def history_of_an_undeployed_model(platform: Platform, day: dt.date) -> Asked:
    deploys = {_service_of(r): r for r in changes(platform, "inference-service.deploy")}
    times_deployed = Counter(r["routing_model_id"] for r in deploys.values())
    for undeploy in changes(platform, "inference-service.undeploy", **day_window(day)):
        deploy = deploys.get(_service_of(undeploy))
        # A model deployed several times has several histories: the question would be open.
        if deploy and times_deployed[deploy["routing_model_id"]] == 1:
            return Asked(
                [
                    Names([deploy["parameters"]["deploy_profile_path"]]),
                    Text("deployed at", [clock(deploy["occurred_at"])]),
                    Text("undeployed at", [clock(undeploy["occurred_at"])]),
                ],
                {"model": deploy["routing_model_id"]},
            )
    raise NotRunnable(f"no model that was deployed only once was undeployed on {day}")


def _tokens_of_a_day(platform: Platform, day: dt.date, group: str, name: str) -> dict[str, float]:
    totals: dict[str, float] = defaultdict(float)
    for row in platform.get("usage/gateway/token-usage", days=30)[group]:
        for one in row["days"]:
            if one["date"] == str(day):
                totals[row[name]] += sum(s["output_tokens"] or 0 for s in one["segments"])
    return {key: total for key, total in totals.items() if total}


def output_tokens_of_a_model(platform: Platform, day: dt.date) -> Asked:
    totals = _tokens_of_a_day(platform, day, "by_model", "routing_model_id")
    model = max(need(totals, f"no model generated tokens on {day}"), key=lambda m: totals[m])
    return Asked([about("output tokens", totals[model])], {"model": model})


def busiest_api_gateway_key(platform: Platform, day: dt.date) -> Asked:
    totals = _tokens_of_a_day(platform, day, "by_api_gateway_key_name", "api_gateway_key_name")
    key = max(need(totals, f"no API gateway key was used on {day}"), key=lambda k: totals[k])
    return Asked([Names([key]), about("output tokens", totals[key])])


def gpu_energy_of_a_day(platform: Platform, day: dt.date) -> Asked:
    segments = [
        segment
        for one in platform.get("usage/gpu/power-usage", days=30)["days"]
        if one["date"] == str(day)
        for segment in one["segments"]
    ]
    used = sum(segment["watt_hours"] or 0 for segment in segments)
    need(used, f"no GPU energy was measured on {day}")
    highest = max(s["maximum_watts"] for s in segments if s["maximum_watts"] is not None)
    return Asked([about("watt hours", used), about("highest watts", highest)])


def lowest_uptime(platform: Platform, _day: dt.date) -> Asked:
    models = platform.get("service-uptime/daily-uptime", days=3)["models"]
    measured = [m for m in models if m["uptime_percent"] is not None]
    lowest = min(
        need(measured, "no model has an uptime in the last 3 days"),
        key=lambda m: m["uptime_percent"],
    )
    # The window moves while the agent works.
    percent = lowest["uptime_percent"]
    return Asked(
        [Names([lowest["routing_model_id"]]), Number("percent", percent - 0.5, percent + 0.5)]
    )
