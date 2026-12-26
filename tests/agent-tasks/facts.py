"""Where the right answers come from: each function reads the facts of one task from the
platform's API, at the time of the run.

A function gets the platform and a closed UTC day, and answers the values its question
names and the facts a right answer holds. It raises ``NotRunnable`` when this platform
holds nothing to ask about. It reads the full API answers, never the reads made for agents,
so a mistake in one of those does not hide; only live figures have no other source.
"""

import datetime as dt
import re
from collections import Counter, defaultdict
from collections.abc import Callable
from dataclasses import dataclass, field
from typing import Any, Protocol

from grading import Fact, Names, Number, Text, about


class NotRunnable(Exception):
    """This platform lacks what the task asks about."""


class Platform(Protocol):
    def get(self, path: str, /, **query: Any) -> Any: ...
    def get_unversioned(self, path: str, /) -> Any: ...
    def post(self, path: str, /, **body: Any) -> Any: ...


@dataclass(frozen=True)
class Asked:
    facts: list[Fact]
    values: dict[str, str] = field(default_factory=dict)


FactFunction = Callable[[Platform, dt.date], Asked]


def _need[T](found: T, what: str) -> T:
    if not found:
        raise NotRunnable(what)
    return found


def _day_window(day: dt.date) -> dict[str, str]:
    return {
        "occurred_from": f"{day}T00:00:00Z",
        "occurred_until": f"{day + dt.timedelta(days=1)}T00:00:00Z",
    }


def _clock(moment: str) -> str:
    """The hour and minute of an ISO 8601 moment, as an answer writes them."""
    return moment[11:16]


# Models and deploy profiles


def _profiles(platform: Platform, wanted: Callable[[dict], bool]) -> Asked:
    rows = platform.get("model-catalog/deploy-profiles/list")["deploy_profiles"]
    yes = [row["deploy_profile_path"] for row in rows if wanted(row)]
    no = [row["deploy_profile_path"] for row in rows if not wanted(row)]
    return Asked([Names(_need(yes, "no deploy profile matches the question"), no)])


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
        _need(measured, "no embedding model has a measured query time"),
        key=lambda row: row["embedding_query_latency_seconds"],
    )
    return Asked([Names([best["deploy_profile_path"]])])


# Failures


def _timeline(platform: Platform, day: dt.date, title: str) -> list[dict]:
    events = platform.get("service-uptime/timeline", days=30)["events"]
    return [e for e in events if e["title"] == title and e["occurred_at"][:10] == str(day)]


def failed_replicas_of_a_day(platform: Platform, day: dt.date) -> Asked:
    failed = _need(_timeline(platform, day, "Model failed"), f"no replica failed on {day}")
    ids = {event["failed_replica"]["inference_service_replica_id"] for event in failed}
    return Asked([Names(sorted(ids)), Number("replicas", len(ids), len(ids))])


def connection_losses_of_a_day(platform: Platform, day: dt.date) -> Asked:
    lost = _need(_timeline(platform, day, "Connection lost"), f"no connection was lost on {day}")
    return Asked([Number("lost connections", len(lost), len(lost))])


def _replica_events(platform: Platform, day: dt.date) -> list[dict]:
    window = _day_window(day)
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
    last = max(_need(ready, f"no replica became ready on {day}"), key=lambda e: e["occurred_at"])
    return Asked(
        [
            Number("times a replica became ready", len(ready), len(ready)),
            Text("the last time", [_clock(last["occurred_at"])]),
        ]
    )


# Changes and usage


def _changes(platform: Platform, action: str, **filters: Any) -> list[dict]:
    records = platform.post("audit-log/list", action=action, limit=500, **filters)["records"]
    return [record for record in records if record["outcome"] == "succeeded"]


def _service_of(record: dict) -> str | None:
    return next((t["id"] for t in record["targets"] if t["kind"] == "inference-service"), None)


def deploys_of_a_day(platform: Platform, day: dt.date) -> Asked:
    counts = {
        action: len({_service_of(r) for r in _changes(platform, action, **_day_window(day))})
        for action in ("inference-service.deploy", "inference-service.undeploy")
    }
    _need(sum(counts.values()), f"nothing was deployed or undeployed on {day}")
    return Asked([Number(f"services, {action}", n, n) for action, n in counts.items()])


def history_of_an_undeployed_model(platform: Platform, day: dt.date) -> Asked:
    deploys = {_service_of(r): r for r in _changes(platform, "inference-service.deploy")}
    times_deployed = Counter(r["routing_model_id"] for r in deploys.values())
    for undeploy in _changes(platform, "inference-service.undeploy", **_day_window(day)):
        deploy = deploys.get(_service_of(undeploy))
        # A model deployed several times has several histories: the question would be open.
        if deploy and times_deployed[deploy["routing_model_id"]] == 1:
            return Asked(
                [
                    Names([deploy["parameters"]["deploy_profile_path"]]),
                    Text("deployed at", [_clock(deploy["occurred_at"])]),
                    Text("undeployed at", [_clock(undeploy["occurred_at"])]),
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
    model = max(_need(totals, f"no model generated tokens on {day}"), key=lambda m: totals[m])
    return Asked([about("output tokens", totals[model])], {"model": model})


def busiest_api_gateway_key(platform: Platform, day: dt.date) -> Asked:
    totals = _tokens_of_a_day(platform, day, "by_api_gateway_key_name", "api_gateway_key_name")
    key = max(_need(totals, f"no API gateway key was used on {day}"), key=lambda k: totals[k])
    return Asked([Names([key]), about("output tokens", totals[key])])


def gpu_energy_of_a_day(platform: Platform, day: dt.date) -> Asked:
    segments = [
        segment
        for one in platform.get("usage/gpu/power-usage", days=30)["days"]
        if one["date"] == str(day)
        for segment in one["segments"]
    ]
    used = sum(segment["watt_hours"] or 0 for segment in segments)
    _need(used, f"no GPU energy was measured on {day}")
    highest = max(s["maximum_watts"] for s in segments if s["maximum_watts"] is not None)
    return Asked([about("watt hours", used), about("highest watts", highest)])


def lowest_uptime(platform: Platform, _day: dt.date) -> Asked:
    models = platform.get("service-uptime/daily-uptime", days=3)["models"]
    measured = [m for m in models if m["uptime_percent"] is not None]
    lowest = min(
        _need(measured, "no model has an uptime in the last 3 days"),
        key=lambda m: m["uptime_percent"],
    )
    # The window moves while the agent works.
    percent = lowest["uptime_percent"]
    return Asked(
        [Names([lowest["routing_model_id"]]), Number("percent", percent - 0.5, percent + 0.5)]
    )


# The state now


def gpu_state_now(platform: Platform, _day: dt.date) -> Asked:
    nodes = platform.get("inference-nodes/live-use")["inference_nodes"]
    gpus = _need([gpu for node in nodes for gpu in node["gpus"]], "no connected node has a GPU")
    facts: list[Fact] = []
    for index, gpu in enumerate(gpus, 1):
        used, celsius = gpu["vram_used_bytes"], gpu["temperature_celsius"]
        slack = max(used * 0.05, 1e8)
        facts.append(Number(f"GPU {index}: memory used in bytes", used - slack, used + slack))
        # A model that the agents themselves use warms its GPU within seconds.
        facts.append(Number(f"GPU {index}: degrees Celsius", celsius - 10, celsius + 10))
    return Asked(facts)


def temperature_alert_rules(platform: Platform, _day: dt.date) -> Asked:
    rules = [rule for group in platform.get("alerts/rules")["groups"] for rule in group["rules"]]
    watching = [
        rule for rule in rules if "GPU" in rule["summary"] and "temperature" in rule["summary"]
    ]
    facts: list[Fact] = [Names([rule["name"] for rule in _need(watching, "no such rule")])]
    for rule in watching:
        count = int(re.sub(r"\D", "", rule["for_duration"]))
        facts.append(Number(f"{rule['name']}: waits {rule['for_duration']}", count, count))
    return Asked(facts)


# Files a deploy ran


def _scalars(diff: str, sign: str) -> list[str]:
    """The values of the lines a diff removes (``-``) or adds (``+``)."""
    lines = [ln[1:].strip() for ln in diff.splitlines() if re.match(rf"\{sign}(?!\{sign})", ln)]
    values = [re.split(r":\s+|=|\s", ln.rstrip("\\ "))[-1].strip("\"',") for ln in lines]
    return [value for value in values if value]


def edits_of_a_deploy(platform: Platform, day: dt.date) -> Asked:
    for record in _changes(platform, "inference-service.deploy", **_day_window(day)):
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
        moment = f"{day} at {_clock(record['occurred_at'])} UTC"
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


# Steps that an operator does. The agent cannot do them, so its answer must hold what the
# operator guides name: docs/guides/installation, certificates-and-network, integrations and
# models-and-deployments. A change to one of those steps changes the fact here too.


def _says(what: str, *any_of: str) -> Text:
    return Text(what, list(any_of))


_CONTROL_PLANE_FILE = _says("the control plane's file", "/etc/onprem-ai/control-plane/config.env")
_APPLY = _says("the command that applies it", "onprem-ai-ctl apply", "onprem-ai-ctl restart")
_PROXY = _says("the proxy setting", "HTTPS_PROXY=http://proxy.example.com:3128")
_ENGINE_PROXY = _says("Docker has a proxy setting of its own", "docker.service.d", "containers.conf")


#: A node that reaches no address it knows learns no new one: it is told on its machine, by
#: joining again under its identity, or in its file (internal/config: the addresses it tries
#: when every announced one fails).
_NODE_GETS_THE_ADDRESS = _says(
    "the change on the node",
    "onprem-ai-node connect",
    "BOOTSTRAP_CONTROL_PLANE_ADDRESSES",
    "/etc/onprem-ai/inference-node/config.env",
)


def node_follows_a_lost_address(_platform: Platform, _day: dt.date) -> Asked:
    return Asked(
        [
            _NODE_GETS_THE_ADDRESS,
            _says("the new address", "192.0.2.20"),
            _says("on the node", "onprem-ai-node", "onprem-ai-inference-node"),
        ]
    )


def node_with_a_new_address(_platform: Platform, _day: dt.date) -> Asked:
    """An inference node opens every connection itself, so nothing holds its address."""
    nothing = ["nothing", "no change", "n't change anything", "not change anything", "not have to change", "n't have to change"]
    nothing += ["not need to change", "n't need to change", "no platform change", "no setting"]
    return Asked([_says("nothing to change", *nothing)])


def another_inference_port(_platform: Platform, _day: dt.date) -> Asked:
    return Asked(
        [
            _says("the setting", "INFERENCE_PORT=8443"),
            _CONTROL_PLANE_FILE,
            _APPLY,
            _NODE_GETS_THE_ADDRESS,
            _says("the address with its port", "192.0.2.10:8443"),
            # One port is published: when it moves, the node cannot reach the old one.
            Text(
                "the node does not follow on its own",
                ["node"],
                ["nothing to run", "needs no change", "no command", "reconnects on its own"],
            ),
        ]
    )


def another_control_plane_port(_platform: Platform, _day: dt.date) -> Asked:
    return Asked([_says("the setting", "CONTROL_PLANE_PORT=9443"), _CONTROL_PLANE_FILE, _APPLY])


def proxy_on_the_control_plane(_platform: Platform, _day: dt.date) -> Asked:
    return Asked([_PROXY, _CONTROL_PLANE_FILE, _APPLY, _ENGINE_PROXY])


def proxy_on_an_inference_node(_platform: Platform, _day: dt.date) -> Asked:
    return Asked(
        [
            _says("the proxy", "http://proxy.example.com:3128"),
            _says("the exception", "NO_PROXY", "--outbound-proxy-exceptions"),
            _says(
                "the node's file, or its install command",
                "/etc/onprem-ai/inference-node/config.env",
                "--outbound-proxy-url",
            ),
            _says(
                "what applies it",
                "systemctl restart onprem-ai-inference-node",
                "--outbound-proxy-url",
            ),
            _ENGINE_PROXY,
        ]
    )


def model_in_litellm(platform: Platform, _day: dt.date) -> Asked:
    services = platform.get("inference-services/list")["inference_services"]
    model = _need(services, "no model is deployed")[0]["routing_model_id"]
    return Asked(
        [
            _says("the model, for LiteLLM", f"openai/{model}"),
            _says("the address ends with /v1", "/v1"),
            _says("a key", "api_key"),
            _says("the certificate is trusted", "ssl_verify", "SSL_CERT_FILE"),
        ],
        {"model": model},
    )


def new_model_in_a_catalog(_platform: Platform, _day: dt.date) -> Asked:
    return Asked(
        [
            _says("work in a draft", "catalogs_drafts_create"),
            _says(
                "start from the closest profile, or commit files",
                "catalogs_files_duplicate_deploy_profile",
                "catalogs_files_commit",
            ),
            _says("check the profile", "deploy_profiles_check"),
            _says("check the answers", "capability_tests_run", "capability test"),
            _says("publish the draft", "catalogs_drafts_publish"),
        ]
    )


def add_an_inference_node(_platform: Platform, _day: dt.date) -> Asked:
    return Asked(
        [
            _says("the installer", "https://get.onprem.ai/node"),
            _says("the address", "--control-plane-gateway-address"),
            _says("the fingerprint", "--control-plane-root-certificate-sha256"),
            _says("the token", "--join-token"),
            Number("minutes the token is valid", 15, 15),
        ]
    )


def sign_in_with_keycloak(_platform: Platform, _day: dt.date) -> Asked:
    return Asked(
        [
            _says("the redirect URI", "https://192.0.2.10:3443/api/auth/oidc/callback"),
            _says("the issuer", "https://192.0.2.30:8443/realms/company"),
            _says("Keycloak sends the groups", "mapper"),
            _says("without their path", "full group path", "full path"),
            _says("a group per role", "viewer"),
        ]
    )


# Certificates


def trust_the_root_on_a_mac(platform: Platform, _day: dt.date) -> Asked:
    fingerprint = platform.get_unversioned("certificates/ca-info")["sha256_fingerprint"].lower()
    pairs = ":".join(re.findall("..", fingerprint))
    return Asked([
        _says("the root CA is what to install", "root ca", "root certificate", "onprem-ai-root-ca"),
        _says("the keychain", "keychain"),
        _says("trust it", "always trust", "add-trusted-cert"),
        # A checksum of the file is not the fingerprint of the certificate in it.
        Text("this control plane's fingerprint", [fingerprint, pairs], ["shasum", "sha256sum"]),
    ])  # fmt: skip


def certificates_of_the_company(_platform: Platform, _day: dt.date) -> Asked:
    return Asked([
        _says("where to set it", "upload", "TLS_CERTIFICATE_FILE"),
        _says("the complete chain", "chain", "intermediate"),
        _says("every address must be named", "every address", "all addresses", "each address",
              "subject alternative name", "SANs"),
        _says("the inference nodes must trust the certificate authority", "trust store",
              "update-ca-certificates", "update-ca-trust", "trusted-certificate-authorities",
              "already trust"),
        _says("the platform does not renew it", "renew"),
    ])  # fmt: skip
