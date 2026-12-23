"""Metrics the API gateway generates about itself, pushed to VictoriaMetrics.

Only what this process observes directly. Engine saturation still belongs to the
inference node, which scrapes its own loopback ports and pushes it itself. Token counts
are here now, by an explicit decision: the responses this gateway forwards already
carry the engine's own exact usage, so the counts come from reading what is forwarded
anyway -- never from an estimate, and never by reading request bodies beyond the model
name routing needs. Every streaming request on the `/v1` paths is sent with usage
reporting asked for, so the engine has a place to put the numbers.

Two rules keep this safe to operate:

**Labels come from bounded sets.** Both the model name and the path arrive from the
client, so neither may be used raw. A name is recorded only when it matched an
advertised route, which bounds it by what operators deployed rather than by what a
client typed; an unmatched name is recorded as empty and reported in the log line
instead. Paths collapse to a known operation, with ``other`` for everything else.
Without this, one hostile client inventing model names would create a new time series
per request and turn the metrics backend into the outage tool.

**Rejection codes and metric labels are one definition.** ``RejectionReason`` yields
both the client-facing ``error.code`` and the ``reason`` label, because the old gateway
carried a rejection whose metric label existed only in a design document and the
increment was simply never written. Nothing here may spell either string elsewhere.
"""

from __future__ import annotations

import asyncio
import gzip
import logging
import time
from collections.abc import Iterable
from dataclasses import dataclass
from enum import Enum

import httpx
from prometheus_client import CollectorRegistry, Counter, Gauge, Histogram, Metric
from prometheus_client.core import CounterMetricFamily, GaugeMetricFamily
from prometheus_client.registry import Collector

from api_gateway.error_reports import FailureStreak
from api_gateway.outbound_http import AsyncHttpClient, internal_service_http_client
from api_gateway.sparklines import SparklineRecorder

logger = logging.getLogger("uvicorn.error")

#: Seconds between pushes when the deployment does not say otherwise.
DEFAULT_PUSH_INTERVAL_SECONDS = 15.0

_KNOWN_OPERATIONS = {
    "/v1/chat/completions": "chat_completions",
    "/v1/completions": "completions",
    "/v1/embeddings": "embeddings",
    "/v1/messages": "messages",
    "/v1/models": "models",
    "/v1/rerank": "rerank",
    "/v1/tokenize": "tokenize",
}


class ResponseLimitExceeded(RuntimeError):
    """An answer passed the API gateway's byte limit and was cut off.

    Its own type so the request's accounting, which knows the model and the API gateway
    key, counts it. Defined here because the tunnel, which raises it, imports this module.
    """


#: The buckets of the request histograms: the client library's own, which end at 10
#: seconds, and four above them. A model with a full queue answers after 30 to 60 seconds,
#: and without them every percentile of an overload reads "10".
_REQUEST_SECONDS_BUCKETS = (*Histogram.DEFAULT_BUCKETS[:-1], 30.0, 60.0, 120.0, 300.0)


class RejectionReason(Enum):
    """Every way this gateway refuses work, spelled once.

    ``error_type`` and ``error_code`` are what a client parses -- OpenAI's error body carries
    both, and the old gateway used ``code`` for exactly this, so a dashboard and a client can
    be built from the same word. ``metrics_label`` is what an operator queries. They are
    derived from one member because the old gateway had a rejection whose metric label existed
    only in a design document, and the increment was simply never written.

    Not a ``str`` subclass: a member carries several strings, and letting a bare spelling
    escape into code as a string is the drift this enum exists to prevent.
    """

    MODEL_NOT_AVAILABLE = ("model_not_available", "model_not_available", "model_not_available")
    # The request named something this API gateway has no route for: a path, a model
    # name nobody deployed, a container port a replica does not answer requests on.
    # The client's to correct (404); the answer says the gateway refused, not an engine.
    NO_SUCH_ROUTE = ("invalid_request_error", "no_such_route", "no_such_route")
    INVALID_REQUEST = ("invalid_request_error", "invalid_request_error", "invalid_request")
    UPSTREAM_FAILURE = ("api_error", "api_error", "upstream_failure")
    REQUEST_TOO_LARGE = ("invalid_request_error", "request_too_large", "request_too_large")
    CONCURRENCY_BUDGET = ("rate_limit_error", "concurrency_budget_exceeded", "concurrency_budget")
    TTFT_DEADLINE = ("api_error", "ttft_deadline_exceeded", "ttft_deadline")
    KV_CACHE_UTILIZATION = ("rate_limit_error", "kv_cache_utilization_exceeded", "kv_cache_utilization")
    MISSING_API_KEY = ("invalid_request_error", "missing_api_key", "missing_api_key")
    INVALID_API_KEY = ("invalid_request_error", "invalid_api_key", "invalid_api_key")
    REVOKED_API_KEY = ("invalid_request_error", "revoked_api_key", "revoked_api_key")
    AUTH_UNAVAILABLE = ("api_error", "auth_unavailable", "auth_unavailable")
    # The client closed its connection before the response started; nothing reached it,
    # and the request was cancelled on the inference node. Counted so an operator can
    # tell clients giving up (a timeout set too short on their side) from gateway refusals.
    CLIENT_DISCONNECTED = ("api_error", "client_disconnected", "client_disconnected")

    def __init__(self, error_type: str, error_code: str, metrics_label: str) -> None:
        self.error_type = error_type
        self.error_code = error_code
        self.metrics_label = metrics_label

    @property
    def anthropic_error_type(self) -> str:
        """The closest Anthropic error type for each way this gateway refuses work.

        Anthropic's set is ``invalid_request_error``, ``request_too_large``,
        ``rate_limit_error``, ``api_error``, ``overloaded_error``, ``authentication_error``,
        and it has no word for either of this gateway's overload conditions: "nothing
        routable answers that name right now" and "no first token within the deadline"
        both leave the client with the same correct action -- back off and retry -- which
        is exactly what ``overloaded_error`` tells an Anthropic client to do. The three
        key refusals carry OpenAI's ``invalid_request_error`` type (OpenAI's own 401
        shape) and Anthropic's ``authentication_error``; everything else already carries
        an Anthropic spelling.
        """
        if self in (RejectionReason.MODEL_NOT_AVAILABLE, RejectionReason.TTFT_DEADLINE):
            return "overloaded_error"
        if self is RejectionReason.NO_SUCH_ROUTE:
            return "not_found_error"
        if self in (
            RejectionReason.MISSING_API_KEY,
            RejectionReason.INVALID_API_KEY,
            RejectionReason.REVOKED_API_KEY,
        ):
            return "authentication_error"
        return self.error_type


class ReplicaSelectionMethod(Enum):
    """How the replica that answered a request was chosen: the ``replica_selection``
    label of ``onprem_ai_api_gateway_requests_total``.

    ``LLM_D_ROUTER``: the llm-d router's endpoint picker chose it, by the prompt's prefix
    and the replicas' load. ``RANDOM``: a random pick among the candidates, the rule for a
    request the endpoint picker cannot read (a path other than Chat Completions or
    Completions, a body it cannot parse). ``RANDOM_FALLBACK``: a random pick because the
    endpoint picker should have chosen and could not (it did not answer in time, answered
    with an error, or answered with a replica that was not a candidate); each streak of
    these writes an error report, and a sustained rate fires an alert. ``DIRECT``: the
    request named the replica itself (``/_debug/replicas/``), so nothing was chosen.
    """

    LLM_D_ROUTER = "llm_d_router"
    RANDOM = "random"
    RANDOM_FALLBACK = "random_fallback"
    DIRECT = "direct"


class TunnelSessionEndReason(Enum):
    """Why an inference API tunnel session ended, as the gateway can tell.

    The gateway cannot see a transport's own reason (a ping policy violation, a reset,
    an edge proxy that closed its upstream stream all surface as the same broken stream
    here), so ``CONNECTION_LOST`` covers them and the log line carries the transport's
    words. A node that stayed silent for ``tunnel.HEARTBEAT_MISSES_BEFORE_DEAD``
    heartbeat intervals is ended by the gateway and counted the same way, its silence
    in the log line.
    """

    INFERENCE_NODE_CLOSED = "inference_node_closed"
    CONNECTION_LOST = "connection_lost"
    REPLACED_BY_NEW_SESSION = "replaced_by_new_session"
    GATEWAY_SHUTDOWN = "gateway_shutdown"
    #: The gateway ended the session: a refresh found the node's certificate revoked or
    #: expired, or the node removed.
    NO_LONGER_AUTHENTICATED = "no_longer_authenticated"


def operation_label(path: str) -> str:
    """The operation a request asked for, from a fixed set.

    The gateway routes ``/v1/<anything>``, so this is the boundary that stops a client
    from minting a label per URL. Unrecognised paths share ``other``, which is the
    answer to "are people calling something we do not model?" without being a
    per-string series.
    """
    return _KNOWN_OPERATIONS.get(path.split("?", 1)[0], "other")


def routed_model_label(routing_model_id: str | None, matched_a_route: bool) -> str:
    """The model name, recorded only when an advertised route actually matched it.

    A name that matched is one a node published, so the set of such names is bounded by
    the deployments. A name that matched nothing is client input of arbitrary size and
    variety, and is left empty here; it goes to the log line, where an operator reads it
    and nothing indexes it.
    """
    if not matched_a_route or routing_model_id is None:
        return ""
    return routing_model_id


@dataclass(frozen=True)
class EngineReading:
    """What one replica's engine stated about its requests in the last poll that answered.

    ``None`` is a figure the engine does not state, never a zero. The three ``_total``
    figures are the engine's own counters: they start again at zero when the engine
    restarts, as any counter's process does.
    """

    inference_node_id: str
    routing_model_id: str
    inference_service_id: str
    inference_service_replica_id: str
    requests_running: float | None
    requests_waiting: float | None
    preemptions_total: float | None
    draft_tokens_total: float | None
    accepted_draft_tokens_total: float | None

    def states_a_figure(self) -> bool:
        return any(
            figure is not None
            for figure in (
                self.requests_running,
                self.requests_waiting,
                self.preemptions_total,
                self.draft_tokens_total,
                self.accepted_draft_tokens_total,
            )
        )


class EngineReadings(Collector):
    """The engines' own request figures, written as the engines stated them.

    A collector and not ``Counter`` children: the counts are the engine's, and a
    ``Counter`` can only be added to, so it could carry neither the engine's value nor
    its restart at zero. ``replace`` takes the whole of one poll, so a replica that left
    or did not answer has no series: absent never means zero.
    """

    _LABELS = (
        "inference_node_id",
        "routing_model_id",
        "inference_service_id",
        "inference_service_replica_id",
    )

    def __init__(self) -> None:
        self._readings: tuple[EngineReading, ...] = ()

    def replace(self, readings: Iterable[EngineReading]) -> None:
        self._readings = tuple(readings)

    def describe(self) -> Iterable[Metric]:
        return self._families(())

    def collect(self) -> Iterable[Metric]:
        return self._families(self._readings)

    def _families(self, readings: tuple[EngineReading, ...]) -> list[Metric]:
        running = GaugeMetricFamily(
            "onprem_ai_api_gateway_backend_requests_running",
            "Requests one replica's engine is computing, as the engine states it.",
            labels=self._LABELS,
        )
        waiting = GaugeMetricFamily(
            "onprem_ai_api_gateway_backend_requests_waiting",
            "Requests in one replica's engine queue, not computed yet, as the engine states it.",
            labels=self._LABELS,
        )
        preemptions = CounterMetricFamily(
            "onprem_ai_api_gateway_backend_preemptions_total",
            "Requests one replica's engine stopped and put back into its queue because its KV "
            "cache was full, since the engine started.",
            labels=self._LABELS,
        )
        drafted = CounterMetricFamily(
            "onprem_ai_api_gateway_backend_draft_tokens_total",
            "Tokens one replica's speculative decoding proposed, since the engine started.",
            labels=self._LABELS,
        )
        accepted = CounterMetricFamily(
            "onprem_ai_api_gateway_backend_accepted_draft_tokens_total",
            "Tokens one replica's speculative decoding proposed and the model accepted, since "
            "the engine started.",
            labels=self._LABELS,
        )
        for reading in readings:
            labels = [
                reading.inference_node_id,
                reading.routing_model_id,
                reading.inference_service_id,
                reading.inference_service_replica_id,
            ]
            for family, figure in (
                (running, reading.requests_running),
                (waiting, reading.requests_waiting),
                (preemptions, reading.preemptions_total),
                (drafted, reading.draft_tokens_total),
                (accepted, reading.accepted_draft_tokens_total),
            ):
                if figure is not None:
                    family.add_metric(labels, figure)
        return [running, waiting, preemptions, drafted, accepted]


@dataclass(frozen=True)
class LlmDRouterReading:
    """What the llm-d router's metrics stated in the last read, since the router started.

    ``None`` is a figure the router does not state, never a zero.
    """

    prompt_tokens_total: float | None
    predicted_cached_tokens_total: float | None
    best_available_cached_tokens_total: float | None
    #: By the affinity filter's outcome, in the router's own words.
    prefix_affinity_decisions_total: dict[str, float]


class LlmDRouterReadings(Collector):
    """The llm-d router's prefix cache figures, written as the router stated them.

    A collector for the same reason as ``EngineReadings``: the counts are the router's
    and start again at zero with it. The router states them for all models together, so
    they carry no model and no replica.
    """

    def __init__(self) -> None:
        self._reading: LlmDRouterReading | None = None

    def replace(self, reading: LlmDRouterReading | None) -> None:
        self._reading = reading

    def describe(self) -> Iterable[Metric]:
        return self._families(None)

    def collect(self) -> Iterable[Metric]:
        return self._families(self._reading)

    def _families(self, reading: LlmDRouterReading | None) -> list[Metric]:
        prompt = CounterMetricFamily(
            "onprem_ai_api_gateway_llm_d_router_prompt_tokens_total",
            "Prompt tokens of the requests the llm-d router chose a replica for, as it "
            "estimated them, since it started.",
        )
        predicted = CounterMetricFamily(
            "onprem_ai_api_gateway_llm_d_router_predicted_cached_tokens_total",
            "Prompt tokens the llm-d router expected in the prefix cache of the replica it "
            "chose, since it started. A prediction: what the engine found is in its own "
            "counters.",
        )
        best_available = CounterMetricFamily(
            "onprem_ai_api_gateway_llm_d_router_best_available_cached_tokens_total",
            "Prompt tokens the llm-d router expected in the prefix cache of the candidate "
            "replica that held the most of the prompt, since it started. Above the predicted "
            "ones where it chose another replica.",
        )
        decisions = CounterMetricFamily(
            "onprem_ai_api_gateway_llm_d_router_prefix_affinity_decisions_total",
            "Decisions of the llm-d router whether to keep a request on the replicas that "
            "hold its prompt's prefix, by its own outcome names, since it started.",
            labels=("outcome",),
        )
        if reading is not None:
            for family, figure in (
                (prompt, reading.prompt_tokens_total),
                (predicted, reading.predicted_cached_tokens_total),
                (best_available, reading.best_available_cached_tokens_total),
            ):
                if figure is not None:
                    family.add_metric([], figure)
            for outcome, count in reading.prefix_affinity_decisions_total.items():
                decisions.add_metric([outcome], count)
        return [prompt, predicted, best_available, decisions]


class GatewayMetrics:
    """The gateway's own series, in its own registry, renderable for VictoriaMetrics."""

    def __init__(self, *, registry: CollectorRegistry | None = None) -> None:
        # Not the default global registry: tests create these repeatedly, and a module
        # singleton would make the second import in a process fail on duplicate series.
        self._registry = registry or CollectorRegistry()
        self.requests_total = Counter(
            "onprem_ai_api_gateway_requests_total",
            "Inference API requests this gateway handled, by what it did with them. "
            "`outcome` says how the request ended: served (the response completed), "
            "failed (the upstream stream broke mid-response), or aborted (the client "
            "stopped reading). `replica_selection` says how the replica was chosen: "
            "llm_d_router (the llm-d router's endpoint picker chose it, also when only one "
            "replica was a candidate); random (by rule: an engine path the picker does not "
            "score, anything but /v1/chat/completions and /v1/completions -- normal, not a "
            "failure); or random_fallback (a failure: the picker should have chosen and "
            "could not, and an error report of domain replica-selection says why). Empty "
            "when the request was refused before a replica was chosen.",
            (
                "operation",
                "api",
                "routing_model_id",
                "inference_service_id",
                "inference_service_replica_id",
                "api_gateway_key_name",
                "status_class",
                "outcome",
                "replica_selection",
            ),
            registry=self._registry,
        )
        self.tokens_total = Counter(
            "onprem_ai_api_gateway_tokens_total",
            "Tokens the engines reported for requests this gateway forwarded, input and "
            "output separately. The engine's own counts, never an estimate: a response "
            "that reported no usage counts none.",
            ("operation", "api", "routing_model_id", "api_gateway_key_name", "token_type"),
            registry=self._registry,
        )
        # Two counters and no label on tokens_total: cached tokens are part of its input
        # tokens, so a third token_type would count them twice in every sum over it.
        self.cached_input_tokens_total = Counter(
            "onprem_ai_api_gateway_cached_input_tokens_total",
            "Input tokens the engine's prefix cache answered, as the engines reported them. "
            "Part of the input tokens of onprem_ai_api_gateway_tokens_total. Divide by "
            "onprem_ai_api_gateway_cache_reported_input_tokens_total for the hit rate.",
            ("operation", "api", "routing_model_id", "api_gateway_key_name"),
            registry=self._registry,
        )
        self.cache_reported_input_tokens_total = Counter(
            "onprem_ai_api_gateway_cache_reported_input_tokens_total",
            "Input tokens of the responses whose engine stated how many of them were cached: "
            "the hit rate's denominator. A response whose engine does not state it counts in "
            "neither, so an unknown hit rate never reads as zero.",
            ("operation", "api", "routing_model_id", "api_gateway_key_name"),
            registry=self._registry,
        )
        self.request_bytes_total = Counter(
            "onprem_ai_api_gateway_request_bytes_total",
            "Bytes of request bodies received.",
            ("operation", "routing_model_id", "api_gateway_key_name"),
            registry=self._registry,
        )
        self.response_bytes_total = Counter(
            "onprem_ai_api_gateway_response_bytes_total",
            "Bytes of response bodies forwarded to clients.",
            ("operation", "routing_model_id", "api_gateway_key_name"),
            registry=self._registry,
        )
        self.request_duration_seconds = Histogram(
            "onprem_ai_api_gateway_request_duration_seconds",
            "Whole request duration, including the time a client spent streaming a response. "
            "`outcome` is that of onprem_ai_api_gateway_requests_total, or client_disconnected: "
            "how long a client waited that left before the response started.",
            ("operation", "routing_model_id", "api_gateway_key_name", "outcome"),
            # 330 and 660 stand just above the common client timeouts of 5 and 10 minutes,
            # so many clients leaving at one of those stand out.
            buckets=(*_REQUEST_SECONDS_BUCKETS, 330.0, 600.0, 660.0),
            registry=self._registry,
        )
        self.time_to_first_token_seconds = Histogram(
            "onprem_ai_api_gateway_time_to_first_token_seconds",
            "Time from a fully received request to the first response byte from a replica.",
            ("operation", "routing_model_id", "api_gateway_key_name"),
            buckets=_REQUEST_SECONDS_BUCKETS,
            registry=self._registry,
        )
        self.rejections_total = Counter(
            "onprem_ai_api_gateway_rejections_total",
            "Requests refused or failed before a client got a usable answer, with the reason. "
            "``routing_model_id`` is the deployed model the request asked for and "
            "``api_gateway_key_name`` the key it authenticated with; each is empty when it was "
            "not known. A name nobody deployed is client input and never a label.",
            ("reason", "operation", "routing_model_id", "api_gateway_key_name"),
            registry=self._registry,
        )
        self.backend_kv_cache_utilization = Gauge(
            "onprem_ai_api_gateway_backend_kv_cache_utilization",
            "KV cache utilization (0..1) of one inference service replica's engine, as this "
            "gateway's own poll of the engine's metrics exposition read it. Absent for a "
            "replica whose engine states no such family or whose poll failed: absent never "
            "means zero here, the way the engine's own exposition behaves.",
            (
                "inference_node_id",
                "routing_model_id",
                "inference_service_id",
                "inference_service_replica_id",
            ),
            registry=self._registry,
        )
        self.backend_kv_cache_capacity_tokens = Gauge(
            "onprem_ai_api_gateway_backend_kv_cache_capacity_tokens",
            "KV cache capacity in tokens (the size of the engine's KV cache pool) of one "
            "inference service replica's engine, as this gateway's own poll of the engine's "
            "metrics exposition read it. Absent for a replica whose engine states no capacity "
            "(for example before it sized its cache) or whose poll failed: absent never means "
            "zero here, the way the engine's own exposition behaves.",
            (
                "inference_node_id",
                "routing_model_id",
                "inference_service_id",
                "inference_service_replica_id",
            ),
            registry=self._registry,
        )
        self.backend_engine_readings = EngineReadings()
        self._registry.register(self.backend_engine_readings)
        self.llm_d_router_readings = LlmDRouterReadings()
        self._registry.register(self.llm_d_router_readings)
        self.backend_kv_cache_poll_failures_total = Counter(
            "onprem_ai_api_gateway_backend_kv_cache_poll_failures_total",
            "Failed polls of an engine's metrics exposition for KV cache utilization: the "
            "engine answered, but not with a usable reading (for example HTTP 404 from an "
            "engine started without metrics). The replica's utilization series is absent "
            "until a poll succeeds again; this counter is why.",
            (
                "inference_node_id",
                "routing_model_id",
                "inference_service_id",
                "inference_service_replica_id",
            ),
            registry=self._registry,
        )
        self.backend_kv_cache_poll_timeouts_total = Counter(
            "onprem_ai_api_gateway_backend_kv_cache_poll_timeouts_total",
            "Polls of an engine's metrics exposition that got no answer within the poll "
            "deadline. An engine answers this read in milliseconds, so a timeout means the "
            "path to the engine -- the inference API tunnel, the node, the engine -- stalled.",
            (
                "inference_node_id",
                "routing_model_id",
                "inference_service_id",
                "inference_service_replica_id",
            ),
            registry=self._registry,
        )
        self.in_flight_requests = Gauge(
            "onprem_ai_api_gateway_in_flight_requests",
            "Requests being handled right now.",
            ("operation",),
            registry=self._registry,
        )
        self.inference_api_tunnel_sessions_open = Gauge(
            "onprem_ai_api_gateway_inference_api_tunnel_sessions_open",
            "Inference API tunnel sessions open to this process: one per inference node "
            "holding a session.",
            registry=self._registry,
        )
        # The open-sessions gauge above is sampled once per push interval, so a session
        # that drops and reconnects between two samples never shows in it. These count every
        # session end at the moment it happens: a disruption cannot fall between samples.
        self.inference_api_tunnel_sessions_started_total = Counter(
            "onprem_ai_api_gateway_inference_api_tunnel_sessions_started_total",
            "Inference API tunnel sessions an inference node opened to this process.",
            ("inference_node_id",),
            registry=self._registry,
        )
        self.inference_api_tunnel_sessions_ended_total = Counter(
            "onprem_ai_api_gateway_inference_api_tunnel_sessions_ended_total",
            "Inference API tunnel sessions that ended, by why. `reason` is one of "
            "TunnelSessionEndReason's labels; every end except gateway_shutdown is a "
            "disruption the inference node has to reconnect from. The inference node counts "
            "the same ends in its own family of the same name, and each side records its own "
            "reason values: this side cannot see the transport's own reason.",
            ("inference_node_id", "reason"),
            registry=self._registry,
        )
        self.inference_api_tunnel_session_duration_seconds = Histogram(
            "onprem_ai_api_gateway_inference_api_tunnel_session_duration_seconds",
            "How long an inference API tunnel session lasted before it ended. A healthy "
            "session lives until a restart; a cluster of short sessions is a connection "
            "that keeps being cut.",
            ("inference_node_id",),
            buckets=(10, 30, 60, 180, 300, 600, 900, 1800, 3600, 21600, 86400),
            registry=self._registry,
        )
        self.inference_api_tunnel_requests_interrupted_total = Counter(
            "onprem_ai_api_gateway_inference_api_tunnel_requests_interrupted_total",
            "Client requests that were in flight on an inference API tunnel session when it "
            "ended; each one failed for its client. The gateway's own reads are not counted.",
            ("inference_node_id", "routing_model_id"),
            registry=self._registry,
        )
        self.inference_api_tunnel_requests_in_flight = Gauge(
            "onprem_ai_api_gateway_inference_api_tunnel_requests_in_flight",
            "Requests holding one of an inference API tunnel session's request slots, "
            "client requests and the gateway's own reads alike.",
            ("inference_node_id",),
            registry=self._registry,
        )
        self.inference_api_tunnel_request_slots = Gauge(
            "onprem_ai_api_gateway_inference_api_tunnel_request_slots",
            "The request slots one inference API tunnel session has. A session with every "
            "slot held makes every further request wait. Absent while sessions are "
            "unlimited.",
            ("inference_node_id",),
            registry=self._registry,
        )
        self.routable_replicas = Gauge(
            "onprem_ai_api_gateway_routable_replicas",
            "Replicas this process can route to, summed across inference services.",
            registry=self._registry,
        )
        self.routable_routing_models = Gauge(
            "onprem_ai_api_gateway_routable_routing_models",
            "Distinct routing model ids this process can route by.",
            registry=self._registry,
        )
        self.route_sets_accepted_total = Counter(
            "onprem_ai_api_gateway_route_sets_accepted_total",
            "Route sets accepted from inference nodes.",
            registry=self._registry,
        )
        self.route_sets_refused_total = Counter(
            "onprem_ai_api_gateway_route_sets_refused_total",
            "Route sets refused, with the reason the registry gave.",
            ("reason",),
            registry=self._registry,
        )
        self.replica_retries_total = Counter(
            "onprem_ai_api_gateway_replica_retries_total",
            "Requests sent again to another replica because the first one provably never "
            "took them, by the inference node's reason.",
            ("reason",),
            registry=self._registry,
        )
        self.response_limit_trips_total = Counter(
            "onprem_ai_api_gateway_response_limit_trips_total",
            "Responses cut off by the per-response byte limit. Each is also a request with "
            "outcome=failed in onprem_ai_api_gateway_requests_total.",
            ("routing_model_id", "api_gateway_key_name"),
            registry=self._registry,
        )
        self.push_failures_total = Counter(
            "onprem_ai_api_gateway_metrics_push_failures_total",
            "Failed pushes to VictoriaMetrics; the samples were counted locally anyway.",
            registry=self._registry,
        )
        self.last_successful_push_timestamp_seconds = Gauge(
            "onprem_ai_api_gateway_metrics_last_successful_push_timestamp_seconds",
            "When a push last succeeded, so a stale gateway is visible from the dashboard.",
            registry=self._registry,
        )

        # The live traffic window's 2-second buckets, which the sparkline publisher
        # appends to Redis. Not a series: VictoriaMetrics already holds the durable
        # record these same counters produce.
        self.sparklines = SparklineRecorder()

    def rejection(
        self,
        *,
        reason: RejectionReason,
        operation: str,
        routing_model_id: str = "",
        api_gateway_key_name: str = "",
    ) -> None:
        """Count one refusal, with the attribution the caller could honestly make.

        Both attribution labels default to empty, which is the honest value for a refusal
        that happened before a route matched or a key authenticated: the accounting object
        calls this with what it knows, and a caller with no accounting at all (an
        authentication refusal, read before any body) passes nothing.
        """
        self.rejections_total.labels(
            reason.metrics_label, operation, routing_model_id, api_gateway_key_name
        ).inc()

    def render(self) -> str:
        """The whole registry in Prometheus exposition format, as VictoriaMetrics imports it."""
        from prometheus_client import generate_latest

        return generate_latest(self._registry).decode("utf-8")

class RequestAccounting:
    """One request, from accepted body to finished stream.

    The awkward part of instrumenting a streaming gateway is that a handler returns long
    before the work finishes: the response body is pulled afterwards, and a client that
    hangs up mid-generation ends the request at a moment when no handler is running in. So
    the accounting object is handed the body iterator and closes its own books in a
    ``finally`` -- a completed stream, an abandoned one, and a failed upstream all produce
    exactly one counted request, and the in-flight gauge cannot leak.

    A request is counted in one of two counters, never in both, so their sum is all
    requests: ``requests_total`` when a replica answered, however that answer ended;
    ``rejections_total`` when none did. That holds after a stream was committed with a
    ``200`` too, where the status the client read no longer says how the request ended:
    ``refused_in_stream``, ``engine_refused_in_stream`` and ``answer_broke_off`` do.

    The ``finally`` is deliberately free of awaits: it also runs while the async generator
    is being closed after a client disconnect, where awaiting would raise.

    Request bytes are counted when the labels they belong to are known -- a request is
    received before anyone knows which model and key it will be attributed to, so the
    bytes ride along until the replica is recorded (or the books close without one).
    """

    def __init__(
        self,
        *,
        metrics: GatewayMetrics,
        operation: str,
        api: str,
        request_bytes: int,
        started_at: float,
        api_gateway_key_name: str = "",
    ) -> None:
        self._metrics = metrics
        self.operation = operation
        self._api = api
        self._started_at = started_at
        self._routing_model_id = ""
        self._inference_service_id = ""
        self._inference_service_replica_id = ""
        # Empty until a replica recorded itself, like the replica's own labels.
        self._replica_selection = ""
        # The key name is a bounded label: it is one an operator created, validated to
        # lowercase letters, digits and hyphens, exactly like a model name. Empty when
        # the gateway runs with authentication off.
        self._api_gateway_key_name = api_gateway_key_name or ""
        self._closed = False
        self._request_bytes_pending = request_bytes
        self._outcome = "served"
        self._refused_in_stream = False
        self._engine_status_code: int | None = None
        metrics.in_flight_requests.labels(operation).inc()

    def record_routing_model(self, routing_model_id: str) -> None:
        """The deployed model the request asked for, before a replica is chosen, so a
        request that never reaches one (no replica available, the client left, no first
        token in time) still counts against its model.

        Only a name the registry knows (``is_known_model_name``): any other name is
        client input and never a label.
        """
        self._routing_model_id = routing_model_id

    def record_replica(
        self,
        *,
        inference_service_id: str,
        inference_service_replica_id: str,
        routing_model_id: str,
        replica_selection: ReplicaSelectionMethod,
    ) -> None:
        """Which replica answered, and how it was chosen, once it is known.

        Taken as strings rather than a route object: routes are built in ``tunnel.py``,
        which imports this module, and an accounting object must not be the reason a
        package grows an import cycle.
        """
        self._inference_service_id = inference_service_id
        self._inference_service_replica_id = inference_service_replica_id
        self._routing_model_id = routing_model_id
        self._replica_selection = replica_selection.value
        self._record_request_bytes()

    @property
    def routing_model_id(self) -> str:
        """The bounded routing label this request was attributed to.

        Empty until the request is known to ask for a deployed model or a replica recorded
        itself (an unknown name is client input and never a label).
        """
        return self._routing_model_id

    @property
    def api_gateway_key_name(self) -> str:
        """The key this request authenticated with, empty when authentication is off."""
        return self._api_gateway_key_name

    def rejected(self, reason: RejectionReason) -> None:
        """Refused before or instead of reaching a replica: reason, then done.

        The attribution rides along: the key the request authenticated with, and the name
        of the deployed model it asked for (``record_routing_model`` and
        ``record_replica`` are the only writers of ``_routing_model_id``). A name nobody
        deployed keeps the empty label, because it is client input and never a label.
        """
        self._metrics.rejection(
            reason=reason,
            operation=self.operation,
            routing_model_id=self._routing_model_id,
            api_gateway_key_name=self._api_gateway_key_name,
        )
        if reason is RejectionReason.CLIENT_DISCONNECTED and not self._closed:
            # Only the time: requests_total does not count a refusal, rejections_total does.
            self._outcome = reason.metrics_label
            self._observe_duration()
        self._close()

    def refused_in_stream(self, reason: RejectionReason) -> None:
        """No replica answered, and the stream was already committed: counted as a refusal
        now, and not as an answered request when the stream ends."""
        self._refused_in_stream = True
        self._metrics.rejection(
            reason=reason,
            operation=self.operation,
            routing_model_id=self._routing_model_id,
            api_gateway_key_name=self._api_gateway_key_name,
        )

    def engine_refused_in_stream(self, status_code: int) -> None:
        """The engine answered with an error status after the stream was committed: the
        request counts under the engine's status, as it does when the client reads it."""
        self._engine_status_code = status_code

    def answer_broke_off(self, error: Exception | None = None) -> None:
        """A replica's answer ended before it was complete. ``error`` is what ended it;
        None for an engine that fell silent or said itself that it failed."""
        self._outcome = "failed"
        if isinstance(error, ResponseLimitExceeded):
            self._metrics.response_limit_trips_total.labels(
                self._routing_model_id, self._api_gateway_key_name
            ).inc()

    def wrapped(self, response_body, status_code: int, usage_scan=None):  # type: ignore[no-untyped-def]
        """The replica's body iterator, timed, counted, token-read, and outcome-classified
        as it drains."""
        return self._observed(response_body, status_code, usage_scan)

    async def _observed(self, response_body, status_code: int, usage_scan=None):  # type: ignore[no-untyped-def]
        first_chunk = True
        delivered = 0
        try:
            async for chunk in response_body:
                if first_chunk:
                    first_chunk = False
                    self._metrics.time_to_first_token_seconds.labels(
                        self.operation, self._routing_model_id, self._api_gateway_key_name
                    ).observe(time.perf_counter() - self._started_at)
                delivered += len(chunk)
                if usage_scan is not None:
                    usage_scan.feed(chunk)
                yield chunk
        except (GeneratorExit, asyncio.CancelledError):
            # The client stopped reading, or this response's task is being torn down.
            # Re-raised, as both must be; the finally records the outcome. An answer that
            # had already broken off stays that: the client closes the stream because of it.
            if self._outcome == "served":
                self._outcome = "aborted"
            raise
        except Exception as error:
            # The upstream stream broke mid-response. Re-raised so the client sees the
            # break, as before; the finally records the outcome.
            self.answer_broke_off(error)
            raise
        finally:
            if usage_scan is not None:
                self._record_reported_usage(usage_scan.finish())
            self._metrics.response_bytes_total.labels(
                self.operation, self._routing_model_id, self._api_gateway_key_name
            ).inc(delivered)
            self._metrics.sparklines.record_bytes(
                routing_model_id=self._routing_model_id, byte_count=delivered
            )
            if not self._refused_in_stream:
                self._record_answered_request(self._engine_status_code or status_code)
            self._close()

    def _record_answered_request(self, status_code: int) -> None:
        self._metrics.requests_total.labels(
            self.operation,
            self._api,
            self._routing_model_id,
            self._inference_service_id,
            self._inference_service_replica_id,
            self._api_gateway_key_name,
            f"{status_code // 100}xx",
            self._outcome,
            self._replica_selection,
        ).inc()
        self._metrics.sparklines.record_request(routing_model_id=self._routing_model_id)
        self._observe_duration()

    def _observe_duration(self) -> None:
        self._metrics.request_duration_seconds.labels(
            self.operation,
            self._routing_model_id,
            self._api_gateway_key_name,
            self._outcome,
        ).observe(time.perf_counter() - self._started_at)

    def _record_reported_usage(self, usage) -> None:  # type: ignore[no-untyped-def]
        """The engine's own token counts for this response, as it reported them."""
        if usage is None:
            return
        self._metrics.tokens_total.labels(
            self.operation,
            self._api,
            self._routing_model_id,
            self._api_gateway_key_name,
            "input",
        ).inc(usage.input_tokens)
        self._metrics.tokens_total.labels(
            self.operation,
            self._api,
            self._routing_model_id,
            self._api_gateway_key_name,
            "output",
        ).inc(usage.output_tokens)
        if usage.cached_input_tokens is not None:
            labels = (
                self.operation,
                self._api,
                self._routing_model_id,
                self._api_gateway_key_name,
            )
            self._metrics.cached_input_tokens_total.labels(*labels).inc(usage.cached_input_tokens)
            self._metrics.cache_reported_input_tokens_total.labels(*labels).inc(usage.input_tokens)
        self._metrics.sparklines.record_tokens(
            routing_model_id=self._routing_model_id,
            tokens=usage.input_tokens + usage.output_tokens,
        )

    def _record_request_bytes(self) -> None:
        if self._request_bytes_pending < 0:
            return
        self._metrics.request_bytes_total.labels(
            self.operation, self._routing_model_id, self._api_gateway_key_name
        ).inc(self._request_bytes_pending)
        self._request_bytes_pending = -1

    def _close(self) -> None:
        if self._closed:
            return
        self._closed = True
        # A request refused before a replica was chosen still counts its bytes, under
        # the labels known by then; an empty one means "unattributed".
        self._record_request_bytes()
        self._metrics.in_flight_requests.labels(self.operation).dec()


class VictoriaMetricsPusher:
    """Push this process's own samples outbound, on an interval.

    The inference plane pushes through ``vmagent``; this process has no reason to grow a
    child process to do the same job for a few dozen series, so it posts the exposition
    text to VictoriaMetrics' Prometheus-format import endpoint itself. Pushing rather
    than being scraped keeps the invariant the inference nodes already follow: nothing
    reaches in.
    """

    def __init__(
        self,
        *,
        metrics: GatewayMetrics,
        import_url: str,
        interval_seconds: float = DEFAULT_PUSH_INTERVAL_SECONDS,
        client: AsyncHttpClient | None = None,
    ) -> None:
        self._metrics = metrics
        self._import_url = import_url
        self._interval_seconds = interval_seconds
        self._owns_client = client is None
        self._failure_streak = FailureStreak(
            domain="metrics-push", operation="push the gateway metrics to VictoriaMetrics"
        )
        # VictoriaMetrics is one of the control plane's own services: the
        # builder's client never sends the metrics through the operator's
        # proxy.
        self._client = client or internal_service_http_client(timeout=httpx.Timeout(10.0))

    async def push_once(self) -> bool:
        """Send one snapshot. True on success; failures are counted and logged, never hidden."""
        body = gzip.compress(self._metrics.render().encode("utf-8"))
        try:
            response = await self._client.post(
                self._import_url,
                content=body,
                headers={
                    "content-type": "text/plain; version=0.0.4",
                    "content-encoding": "gzip",
                },
            )
        except httpx.HTTPError as error:
            self._metrics.push_failures_total.inc()
            message = (
                f"VictoriaMetrics metrics push failed ({type(error).__name__}): {error} -- "
                "this interval of gateway metrics is not in VictoriaMetrics; it remains "
                "counted in this process and the next push includes it"
            )
            self._failure_streak.failed(message, error)
            return False
        if not response.is_success:
            self._metrics.push_failures_total.inc()
            detail = response.text[:500]
            message = (
                f"VictoriaMetrics rejected the metrics push with HTTP {response.status_code}: "
                f"{detail or '<empty response body>'} -- gateway metrics for this interval are "
                "not in VictoriaMetrics"
            )
            self._failure_streak.failed(message, RuntimeError(message))
            return False
        self._failure_streak.succeeded()
        self._metrics.last_successful_push_timestamp_seconds.set_to_current_time()
        return True

    async def run(self, ticker=None) -> None:
        """Push every interval until cancelled, then make one final best-effort push."""
        import asyncio

        try:
            while True:
                await asyncio.sleep(self._interval_seconds)
                if ticker is not None:
                    ticker()
                await self.push_once()
        except asyncio.CancelledError:
            await self.push_once()
            raise

    async def aclose(self) -> None:
        if self._owns_client:
            await self._client.aclose()


def validate_import_url(raw: str) -> str:
    """Reject a metrics endpoint this process could not actually use, at startup.

    Checked here rather than at the first push because a bad URL means every interval
    fails silently for hours: scheme must be http or https, and credentials in the URL
    are refused -- the redaction rule says secret material must not be persisted or
    displayed, and a URL carrying a password would end up in every log line below.
    """
    try:
        parsed = httpx.URL(raw)
    except httpx.InvalidURL as error:
        raise ValueError(f"VICTORIA_METRICS_IMPORT_URL is not a valid URL: {error}") from error
    if parsed.scheme not in {"http", "https"}:
        raise ValueError(
            f"VICTORIA_METRICS_IMPORT_URL must be an http:// or https:// URL, not "
            f"{parsed.scheme!r}"
        )
    if parsed.userinfo:
        raise ValueError(
            "VICTORIA_METRICS_IMPORT_URL must not contain user information; VictoriaMetrics "
            "ingest in this deployment is reachable without inline credentials"
        )
    if not parsed.host:
        raise ValueError("VICTORIA_METRICS_IMPORT_URL must name a host")
    return str(parsed)


__all__ = [
    "DEFAULT_PUSH_INTERVAL_SECONDS",
    "GatewayMetrics",
    "RejectionReason",
    "ReplicaSelectionMethod",
    "RequestAccounting",
    "TunnelSessionEndReason",
    "VictoriaMetricsPusher",
    "operation_label",
    "routed_model_label",
    "validate_import_url",
]
