"""A replica's deploy stage and a model name's availability: the rules, in one place.

A replica moves through stages with different expectations. Each stage groups the
replica phases the inference node reports that share three properties: whether the
replica holds its GPUs, how long the stage may take, and how its time is bounded.

- ``PREPARING``: ``PENDING``, ``DEPENDENCIES_LOADING``, ``IMAGE_PULLING``. The
  weights and images download; the GPUs are not held. Minutes to hours.
- ``BLOCKED``: ``DEPENDENCIES_BLOCKED``. Every unready download failed and nothing
  moves on its own; an operator action resolves it.
- ``STARTING``: ``WAITING_FOR_GPUS`` through ``MODEL_STARTING``, then the API
  gateway route and the first passing test request. The GPUs are held; every wait is
  bounded.
- ``SERVING``: ``READY``, the route ``ROUTABLE``, the node's connection to the API
  gateway up, and the newest test request of the replica's service passed.
- ``UNAVAILABLE``: the replica should serve and something between a client and the
  engine is broken.
- ``FAILED``: ``FAILED``. ``STOPPING``: ``STOPPING``, ``STOPPED``.
- ``HELD``: ``STOPPED`` on an inference node that is entering or in maintenance: the
  node stopped it on purpose, it stays deployed and starts when maintenance ends. Not
  counted for the model's availability, like a stopping replica.

Every stage carries one reason sentence in operator words, built here and nowhere
else: the frontend renders it. The model availability is derived from the stages of
the replicas that share a model name (``RoutingModelAvailability``).

This module holds only the rules: bounded, in-memory work over facts the inventory
already read. ``control_plane.inference_service_inventory`` reads the facts and
applies them.
"""

from datetime import datetime, timedelta
from enum import StrEnum

from pydantic import BaseModel, ConfigDict

_STRICT = ConfigDict(extra="forbid", strict=True)

_PHASE_PREFIX = "INFERENCE_SERVICE_REPLICA_PHASE_"
_ROUTE_PHASE_PREFIX = "INFERENCE_GATEWAY_ROUTE_PHASE_"
_CONNECTION_PHASE_PREFIX = "CONNECTION_PHASE_"

PENDING = "INFERENCE_SERVICE_REPLICA_PHASE_PENDING"
DEPENDENCIES_LOADING = "INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING"
DEPENDENCIES_BLOCKED = "INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_BLOCKED"
IMAGE_PULLING = "INFERENCE_SERVICE_REPLICA_PHASE_IMAGE_PULLING"
WAITING_FOR_GPUS = "INFERENCE_SERVICE_REPLICA_PHASE_WAITING_FOR_GPUS"
STOPPING_PREDECESSOR = "INFERENCE_SERVICE_REPLICA_PHASE_STOPPING_PREDECESSOR"
DRAINING_VRAM = "INFERENCE_SERVICE_REPLICA_PHASE_DRAINING_VRAM"
CONTAINER_STARTING = "INFERENCE_SERVICE_REPLICA_PHASE_CONTAINER_STARTING"
MODEL_LOADING = "INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING"
MODEL_STARTING = "INFERENCE_SERVICE_REPLICA_PHASE_MODEL_STARTING"
READY = "INFERENCE_SERVICE_REPLICA_PHASE_READY"
STOPPING = "INFERENCE_SERVICE_REPLICA_PHASE_STOPPING"
STOPPED = "INFERENCE_SERVICE_REPLICA_PHASE_STOPPED"
FAILED = "INFERENCE_SERVICE_REPLICA_PHASE_FAILED"

ROUTE_ROUTABLE = "INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE"
#: The route phases of a registration still in flight: not refused, just not done.
_ROUTE_PHASES_IN_FLIGHT = frozenset(
    {
        "INFERENCE_GATEWAY_ROUTE_PHASE_UNSPECIFIED",
        "INFERENCE_GATEWAY_ROUTE_PHASE_NOT_ADVERTISED",
        "INFERENCE_GATEWAY_ROUTE_PHASE_REGISTERING",
    }
)
GATEWAY_CONNECTION_CONNECTED = "CONNECTION_PHASE_CONNECTED"

#: How long a READY replica may wait for the API gateway to accept its route before
#: the wait is a problem, not a step.
ROUTE_REGISTRATION_LIMIT = timedelta(minutes=5)
#: How long a READY replica may wait for its first passing test request: ten test
#: cycles at the runner's one-minute cadence.
FIRST_TEST_REQUEST_LIMIT = timedelta(minutes=10)

#: The operator words for each phase, the same words the phase pill shows.
PHASE_WORDS: dict[str, str] = {
    PENDING: "queued",
    DEPENDENCIES_LOADING: "preparing",
    DEPENDENCIES_BLOCKED: "blocked",
    IMAGE_PULLING: "pulling the image",
    WAITING_FOR_GPUS: "waiting for GPUs",
    STOPPING_PREDECESSOR: "stopping the previous replica",
    DRAINING_VRAM: "freeing GPU memory",
    CONTAINER_STARTING: "starting containers",
    MODEL_LOADING: "loading the model",
    MODEL_STARTING: "starting the inference engine",
    READY: "running",
    STOPPING: "stopping",
    STOPPED: "stopped",
    FAILED: "failed",
}

_PREPARING_PHASES = frozenset({PENDING, DEPENDENCIES_LOADING, IMAGE_PULLING})
_STARTING_PHASES = frozenset(
    {
        WAITING_FOR_GPUS,
        STOPPING_PREDECESSOR,
        DRAINING_VRAM,
        CONTAINER_STARTING,
        MODEL_LOADING,
        MODEL_STARTING,
    }
)
_STOPPING_PHASES = frozenset({STOPPING, STOPPED})
#: The phases a replica that replaces itself (a restart: same id, new spec) reports
#: while its old engine still runs and the API gateway still routes to it. Such a
#: replica serves until it stops its predecessor; its route says so.
_PHASES_SERVING_WHILE_REPLACED = frozenset(
    {PENDING, DEPENDENCIES_LOADING, DEPENDENCIES_BLOCKED, IMAGE_PULLING, WAITING_FOR_GPUS}
)


class ReplicaDeployStage(StrEnum):
    """Where one replica is on its way to serving, and whether that is expected.

    SATURATED serves clients at its capacity: its newest test request was turned away
    or timed out for load while clients got answers from it. Evidence of load, not of
    a fault."""

    PREPARING = "PREPARING"
    BLOCKED = "BLOCKED"
    STARTING = "STARTING"
    SERVING = "SERVING"
    SATURATED = "SATURATED"
    UNAVAILABLE = "UNAVAILABLE"
    FAILED = "FAILED"
    STOPPING = "STOPPING"
    HELD = "HELD"


class RoutingModelAvailability(StrEnum):
    """Whether a client sending one model name gets an answer."""

    SERVING = "SERVING"
    SATURATED = "SATURATED"
    DEGRADED = "DEGRADED"
    DEPLOYING = "DEPLOYING"
    NOT_SERVING = "NOT_SERVING"


class ServiceTestRequestResult(BaseModel):
    """The test requests of one inference service, as the stage reads them.

    Present only for a service the test requests are recorded for: a service the
    runner checks, or reports as deploying, in the window read. A service with no
    record there is unknown, and unknown never holds a replica back.

    ``newest_passed`` is the verdict of the service's newest fresh checks (the worst
    of its surfaces), None when no fresh check was sent: a ``deploying`` sample is a
    check not sent. ``newest_status_code`` is the failed check's HTTP status, None when
    it got no answer. ``last_pass_at`` is the newest passing check in the window, None
    when it has none there. ``window_start`` is where the window read begins: a
    replica ready since before it cannot be judged by "no pass since ready"."""

    model_config = _STRICT

    newest_passed: bool | None
    newest_status_code: int | None
    last_pass_at: datetime | None
    window_start: datetime
    # The newest failed check's reason (the ``reason`` label); None when the newest
    # check passed or none was sent.
    newest_failure_reason: str | None = None
    # How many sent checks in a row failed since the newest pass; 0 when the newest
    # sent check passed. Three checks at the runner's one-minute cadence fall inside
    # the 5-minute client traffic window, so "no client answer in that time" is read
    # from that window.
    consecutive_failures: int = 0


#: How many failed test requests in a row, with no client answer from the replica in
#: that time, make a READY replica Unavailable: the same count the Status page timeline
#: calls an outage. Fewer are a failure to show, not an outage.
OUTAGE_CONSECUTIVE_FAILURES = 3

#: The test request failure reasons that say "busy": the API gateway's admission gate
#: and first-token deadline, and the smoke test's own timeout.
LOAD_FAILURE_REASONS = frozenset({"concurrency_budget", "ttft_deadline", "timeout"})

#: Model saturation from client traffic: at least this many load refusals in the
#: window, and at least this share of the model's requests.
SATURATION_MINIMUM_LOAD_REJECTIONS = 3
SATURATION_MINIMUM_LOAD_REJECTION_SHARE = 0.05


class ReplicaTraffic(BaseModel):
    """The client traffic of one replica in the recent window; None facts are unknown."""

    model_config = _STRICT

    # 2xx answers to clients (the smoke test's own key left out); None when the
    # traffic could not be read.
    successful_responses: float | None


class NodeFacts(BaseModel):
    """What the control plane knows about the replica's inference node."""

    model_config = _STRICT

    # "connected", "disconnected" or "lost", from the node's session lease.
    connection_status: str
    last_contact_at: datetime | None
    # The node's stored connection to the API gateway, a ``ConnectionPhase`` name;
    # None when the node never reported one.
    gateway_connection_phase: str | None
    # The node reports it is entering or in maintenance: its stopped replicas are
    # held on purpose and start again when maintenance ends.
    in_maintenance: bool = False


class ReplicaFacts(BaseModel):
    """What the stage reads about one replica."""

    model_config = _STRICT

    phase: str
    status_message: str
    progress_percent: int | None
    route_phase: str | None
    observed_at: datetime | None
    # The newest moment the replica entered READY, from its phase-changed events;
    # None when no such event is held (a replica adopted after a restart of the node,
    # or events not yet delivered).
    ready_since: datetime | None
    # The replica's own failure message, when the node reported one.
    error_message: str | None
    # Bytes of the replica's downloads in flight, summed: what the Preparing reason
    # shows beside the node's status message. None when no transfer is running.
    transfer_completed_bytes: int | None
    transfer_total_bytes: int | None
    # When an operator removed the replica (undeploy, or set-replicas without it);
    # None while it is wanted.
    removal_requested_at: datetime | None = None
    # Whether the replica failed while it was being stopped, from its phase-changed
    # events. A removed replica that failed before keeps that phase until its node
    # begins to stop it: an old failure, not a failed stop.
    stop_failed: bool = False


#: How long a removed replica may wait for its connected inference node to confirm the
#: stop before the wait is a problem: the stop grace period is 30 seconds.
STOP_CONFIRMATION_LIMIT = timedelta(minutes=10)


class ReasonRank(StrEnum):
    """Which fact a reason names, in the order an operator checks them: a model's
    reason is the reason of its replica whose fact comes first here."""

    NODE = "NODE"
    TEST_REQUEST = "TEST_REQUEST"
    LOAD = "LOAD"
    REPORT_AGE = "REPORT_AGE"
    GATEWAY_CONNECTION = "GATEWAY_CONNECTION"
    ROUTE = "ROUTE"
    PHASE = "PHASE"


_REASON_RANK_ORDER = {rank: index for index, rank in enumerate(ReasonRank)}


class ReplicaStageVerdict(BaseModel):
    model_config = _STRICT

    stage: ReplicaDeployStage
    reason: str | None
    reason_rank: ReasonRank
    # A SERVING replica whose newest test request failed, fewer times in a row than
    # an outage takes: the model shows Degraded until it is sure either way.
    recent_test_request_failure: bool = False
    # An operator removed the replica; it waits for its node to confirm the stop.
    removed: bool = False


#: The short line the Servers page shows under a replica's pills, one per phase: what
#: the inference node is doing, without its own detail (which the stage reason, behind
#: the info icon, carries whole). The pill already names the phase; this says what it
#: means for the model.
_STATUS_SUMMARIES: dict[str, str] = {
    PENDING: "Queued on the inference node",
    DEPENDENCIES_LOADING: "Downloading the model's weights and images",
    DEPENDENCIES_BLOCKED: "Waiting for a download that failed",
    IMAGE_PULLING: "Pulling the container image",
    WAITING_FOR_GPUS: "Waiting for its GPUs to be free",
    STOPPING_PREDECESSOR: "Stopping the replica it replaces",
    DRAINING_VRAM: "Waiting for GPU memory to be freed",
    CONTAINER_STARTING: "Starting its containers",
    MODEL_LOADING: "Loading the model",
    MODEL_STARTING: "Engine starting: waiting for its health check",
    READY: "Running",
    STOPPING: "Stopping",
    STOPPED: "Stopped",
    FAILED: "Failed",
}


#: The reason and status line of a replica its inference node holds stopped for its
#: maintenance: it stays deployed and starts when maintenance ends.
HELD_FOR_MAINTENANCE_REASON = (
    "Stopped for its inference node's maintenance; it stays deployed and starts again "
    "when maintenance ends"
)
HELD_FOR_MAINTENANCE_SUMMARY = "Stopped for maintenance"


def status_summary(phase: str, progress_percent: int | None, *, node_in_maintenance: bool = False) -> str:
    """The short status line of a replica in one phase, with its progress when the
    inference node reports one; a phase this control plane does not name is said in
    its own words."""
    if phase == STOPPED and node_in_maintenance:
        return HELD_FOR_MAINTENANCE_SUMMARY
    words = _STATUS_SUMMARIES.get(phase) or _sentence(phase_words(phase))
    if progress_percent is not None:
        words += f" ({progress_percent}%)"
    return words


def phase_words(phase: str) -> str:
    """The operator words for a phase; an unknown name becomes its own lower-case words."""
    known = PHASE_WORDS.get(phase)
    if known is not None:
        return known
    return _enum_words(phase, _PHASE_PREFIX)


def _enum_words(name: str, prefix: str) -> str:
    tail = name[len(prefix):] if name.startswith(prefix) else name
    return tail.lower().replace("_", " ")


def _moment_words(moment: datetime) -> str:
    return moment.strftime("%Y-%m-%d %H:%M UTC")


def _age_words(age_seconds: float) -> str:
    """One age in operator words: '40 seconds', '3 minutes', '2 hours'."""
    if age_seconds < 90:
        return f"{round(age_seconds)} seconds"
    minutes = age_seconds / 60
    if minutes < 90:
        return f"{round(minutes)} minutes"
    return f"{round(minutes / 60)} hours"


def _size_words(size_bytes: int) -> str:
    gib = size_bytes / (1 << 30)
    if gib >= 1:
        return f"{gib:.1f} GiB"
    return f"{size_bytes / (1 << 20):.0f} MiB"


def node_not_heard_from_words(node: NodeFacts) -> str | None:
    """Why the node cannot be serving, from its session lease; None when it is connected."""
    if node.connection_status == "connected":
        return None
    if node.connection_status == "disconnected":
        if node.last_contact_at is None:
            return "the inference node's connection to the control plane is down"
        return (
            "the inference node's connection to the control plane is down "
            f"(last heard from {_moment_words(node.last_contact_at)})"
        )
    if node.last_contact_at is None:
        return "the inference node has never been heard from"
    return f"the inference node has not been heard from since {_moment_words(node.last_contact_at)}"


def _sentence(text: str) -> str:
    return text[:1].upper() + text[1:]


def _preparing_reason(replica: ReplicaFacts) -> str:
    """What a preparing replica is doing, with the bytes of its downloads in flight."""
    words = replica.status_message.strip() or _sentence(phase_words(replica.phase))
    if replica.phase == PENDING and not replica.status_message.strip():
        words = "Queued: the inference node has not started this replica yet"
    if replica.transfer_total_bytes:
        completed = replica.transfer_completed_bytes or 0
        words += (
            f" ({_size_words(completed)} of {_size_words(replica.transfer_total_bytes)} "
            "downloaded)"
        )
    return words


def replica_stage(
    replica: ReplicaFacts,
    node: NodeFacts,
    test_requests: ServiceTestRequestResult | None,
    report_freshness_bound_seconds: float,
    now: datetime,
    traffic: ReplicaTraffic | None = None,
) -> ReplicaStageVerdict:
    """One replica's stage and its reason, in the order an operator checks.

    1. Stopping and Failed come from the phase, before everything else.
    2. A node not heard from makes a READY replica Unavailable and keeps any other
       replica's stage, with the node's words in the reason.
    3. Preparing, Blocked and Starting come from the phase.
    4. A READY replica is still Starting until its route is accepted and its service
       passed a test request since it became READY, each wait with its limit.
    5. A READY replica that passed is Serving unless its report is stale, the node's
       connection to the API gateway is down, or its route is refused.
    6. A failed newest test request: for a load reason while clients get 2xx answers
       from the replica, Saturated; Unavailable only after
       ``OUTAGE_CONSECUTIVE_FAILURES`` failed checks in a row with no 2xx answer from
       the replica in that time; before that, Serving with the failure in its reason.

    A replica that restarts reports a preparing phase while its old engine still
    serves behind a ROUTABLE route; it is judged as a READY replica, so a restart is
    not shown as an outage before the old engine stops.

    A removed replica (``removal_requested_at``) is judged before all of this: it is
    Stopping until its node confirms the stop (``_removed_replica_stage``).
    """
    phase = replica.phase
    if replica.removal_requested_at is not None:
        return _removed_replica_stage(replica, node, now)
    if phase == STOPPED and node.in_maintenance:
        # Held by the node's maintenance, not undeployed: it stays deployed.
        return ReplicaStageVerdict(
            stage=ReplicaDeployStage.HELD,
            reason=HELD_FOR_MAINTENANCE_REASON,
            reason_rank=ReasonRank.PHASE,
        )
    if phase in _STOPPING_PHASES:
        return ReplicaStageVerdict(
            stage=ReplicaDeployStage.STOPPING,
            reason=_sentence(phase_words(phase)),
            reason_rank=ReasonRank.PHASE,
        )
    if phase == FAILED:
        return ReplicaStageVerdict(
            stage=ReplicaDeployStage.FAILED,
            reason=replica.error_message
            or "The inference node reported the replica as failed without an error message",
            reason_rank=ReasonRank.PHASE,
        )
    node_words = node_not_heard_from_words(node)
    # A restart prepares the new run while the old engine still serves: its route is
    # ROUTABLE, and it is judged as a READY replica is. Its phase pill still says what
    # the new run does.
    serves_while_replaced = (
        phase in _PHASES_SERVING_WHILE_REPLACED and replica.route_phase == ROUTE_ROUTABLE
    )
    from_phase = None if serves_while_replaced else _stage_from_phase(replica, phase)
    if node_words is not None:
        if from_phase is None:
            return ReplicaStageVerdict(
                stage=ReplicaDeployStage.UNAVAILABLE,
                reason=_sentence(node_words),
                reason_rank=ReasonRank.NODE,
            )
        stage, reason = from_phase
        return ReplicaStageVerdict(
            stage=stage,
            reason=f"{reason}, as last reported; {node_words}",
            reason_rank=ReasonRank.NODE,
        )
    if from_phase is not None:
        stage, reason = from_phase
        return ReplicaStageVerdict(stage=stage, reason=reason, reason_rank=ReasonRank.PHASE)
    return _ready_stage(
        replica, node, test_requests, report_freshness_bound_seconds, now, traffic
    )


def _removed_replica_stage(
    replica: ReplicaFacts, node: NodeFacts, now: datetime
) -> ReplicaStageVerdict:
    """A replica an operator removed, until its node confirms the stop.

    - The node failed the stop: Failed, with the node's reason (the card carries the
      error report the node wrote for it). The node tries again with every revision.
    - The node is not heard from: Stopping, and the reason says it cannot confirm the
      stop and when the replica leaves the list.
    - The node is connected and has not confirmed the stop within
      ``STOP_CONFIRMATION_LIMIT``: Unavailable, so a stuck stop is seen.
    - Otherwise: Stopping.
    """
    removed_at = replica.removal_requested_at
    assert removed_at is not None
    undeployed = f"Undeployed at {removed_at.strftime('%H:%M')}"
    if replica.phase == FAILED and replica.stop_failed:
        return ReplicaStageVerdict(
            stage=ReplicaDeployStage.FAILED,
            reason=(
                f"{undeployed}, but the inference node could not stop it: "
                + (
                    replica.error_message
                    or "the inference node reported the stop as failed without an error message"
                )
            ),
            reason_rank=ReasonRank.PHASE,
            removed=True,
        )
    if node.connection_status != "connected":
        since = (
            f"since {_moment_words(node.last_contact_at)}"
            if node.last_contact_at is not None
            else "since it was added"
        )
        return ReplicaStageVerdict(
            stage=ReplicaDeployStage.STOPPING,
            reason=(
                f"{undeployed}. The inference node has not been heard from {since}, so it "
                "cannot confirm the stop. The replica is removed from this list when the "
                "node reconnects, or when you remove the node on the Servers page"
            ),
            reason_rank=ReasonRank.NODE,
            removed=True,
        )
    waited = now - removed_at
    if waited > STOP_CONFIRMATION_LIMIT:
        return ReplicaStageVerdict(
            stage=ReplicaDeployStage.UNAVAILABLE,
            reason=(
                f"{undeployed}. The inference node has not confirmed the stop for "
                f"{_age_words(waited.total_seconds())}. Check the replica's console log "
                "and the inference node's error reports; restarting the inference node "
                "from the Servers page stops what it no longer runs"
            ),
            reason_rank=ReasonRank.PHASE,
            removed=True,
        )
    return ReplicaStageVerdict(
        stage=ReplicaDeployStage.STOPPING,
        reason=f"{undeployed}; the inference node is stopping it",
        reason_rank=ReasonRank.PHASE,
        removed=True,
    )


def _stage_from_phase(
    replica: ReplicaFacts, phase: str
) -> tuple[ReplicaDeployStage, str] | None:
    """Preparing, Blocked or Starting with its reason; None for READY, judged further."""
    if phase in _PREPARING_PHASES:
        return ReplicaDeployStage.PREPARING, _preparing_reason(replica)
    if phase == DEPENDENCIES_BLOCKED:
        return ReplicaDeployStage.BLOCKED, (
            replica.status_message.strip()
            or "Every download this replica waits for failed. Retry the failed download "
            "from the inference node's Downloads on the Servers page"
        )
    if phase in _STARTING_PHASES:
        # The node's own line says what it waits for ("Waiting for GPU ...: inference
        # service replica ... is starting on it"); the phase words when it sent none.
        words = replica.status_message.strip() or _sentence(phase_words(phase))
        if replica.progress_percent is not None:
            words += f" ({replica.progress_percent}%)"
        return ReplicaDeployStage.STARTING, words
    if phase == READY:
        return None
    # A phase this control plane does not name (a newer inference node): shown in its
    # own words as work in progress. Failed would invent a failure, and the node's own
    # time limits bound every phase it runs.
    return ReplicaDeployStage.STARTING, _sentence(phase_words(phase))


def _ready_stage(
    replica: ReplicaFacts,
    node: NodeFacts,
    test_requests: ServiceTestRequestResult | None,
    report_freshness_bound_seconds: float,
    now: datetime,
    traffic: ReplicaTraffic | None,
) -> ReplicaStageVerdict:
    if replica.observed_at is not None:
        age_seconds = (now - replica.observed_at).total_seconds()
        if age_seconds > report_freshness_bound_seconds:
            return ReplicaStageVerdict(
                stage=ReplicaDeployStage.UNAVAILABLE,
                reason=(
                    "The inference node is connected but has not reported this replica "
                    f"for {_age_words(age_seconds)}"
                ),
                reason_rank=ReasonRank.REPORT_AGE,
            )
    if node.gateway_connection_phase != GATEWAY_CONNECTION_CONNECTED:
        phase_name = node.gateway_connection_phase or "CONNECTION_PHASE_UNSPECIFIED"
        return ReplicaStageVerdict(
            stage=ReplicaDeployStage.UNAVAILABLE,
            reason=(
                "The inference node's connection to the API gateway is "
                + _enum_words(phase_name, _CONNECTION_PHASE_PREFIX)
            ),
            reason_rank=ReasonRank.GATEWAY_CONNECTION,
        )
    ready_since = replica.ready_since
    waited = (now - ready_since) if ready_since is not None else None
    route_phase = replica.route_phase or "INFERENCE_GATEWAY_ROUTE_PHASE_UNSPECIFIED"
    if route_phase != ROUTE_ROUTABLE:
        route_words = _enum_words(route_phase, _ROUTE_PHASE_PREFIX)
        if route_phase not in _ROUTE_PHASES_IN_FLIGHT:
            return ReplicaStageVerdict(
                stage=ReplicaDeployStage.UNAVAILABLE,
                reason=f"The API gateway has not accepted this replica's route ({route_words})",
                reason_rank=ReasonRank.ROUTE,
            )
        if waited is not None and waited > ROUTE_REGISTRATION_LIMIT:
            return ReplicaStageVerdict(
                stage=ReplicaDeployStage.UNAVAILABLE,
                reason=(
                    "The API gateway has not accepted this replica's route "
                    f"{_age_words(waited.total_seconds())} after it became ready "
                    f"({route_words}). Check the inference node's connection to the API "
                    "gateway on its Servers card; restarting the model registers the "
                    "route again"
                ),
                reason_rank=ReasonRank.ROUTE,
            )
        return ReplicaStageVerdict(
            stage=ReplicaDeployStage.STARTING,
            reason="Registering with the API gateway",
            reason_rank=ReasonRank.ROUTE,
        )
    if test_requests is not None and _waits_for_first_pass(test_requests, ready_since):
        if waited is not None and waited > FIRST_TEST_REQUEST_LIMIT:
            return ReplicaStageVerdict(
                stage=ReplicaDeployStage.UNAVAILABLE,
                reason=(
                    "No test request through the API gateway has passed in the "
                    f"{_age_words(waited.total_seconds())} since this replica became ready"
                    + _failed_answer_words(test_requests)
                    + ". The model's card on the Status page shows the reason of each "
                    "failed test request"
                ),
                reason_rank=ReasonRank.TEST_REQUEST,
            )
        return ReplicaStageVerdict(
            stage=ReplicaDeployStage.STARTING,
            reason="Waiting for the first test request through the API gateway to pass",
            reason_rank=ReasonRank.TEST_REQUEST,
        )
    if test_requests is not None and test_requests.newest_passed is False:
        return _failed_test_request_stage(test_requests, traffic)
    return ReplicaStageVerdict(
        stage=ReplicaDeployStage.SERVING, reason=None, reason_rank=ReasonRank.PHASE
    )


def _failed_test_request_stage(
    test_requests: ServiceTestRequestResult, traffic: ReplicaTraffic | None
) -> ReplicaStageVerdict:
    """A READY replica whose newest test request failed: saturated, not sure yet, or
    unavailable.

    Client 2xx answers from the replica are evidence that it serves: with them, a load
    failure is saturation and a streak of failures is not an outage. Unknown traffic is
    no evidence either way, so the failure streak alone decides.
    """
    clients_answered = (
        traffic is not None
        and traffic.successful_responses is not None
        and traffic.successful_responses > 0
    )
    answer = _failed_answer_words(test_requests)
    if test_requests.newest_failure_reason in LOAD_FAILURE_REASONS and clients_answered:
        return ReplicaStageVerdict(
            stage=ReplicaDeployStage.SATURATED,
            reason=(
                "Serving clients at its capacity: the newest test request through the API "
                f"gateway was turned away or timed out for load{answer}, while clients "
                "got answers from this replica. Add replicas, or send fewer requests at "
                "once"
            ),
            reason_rank=ReasonRank.LOAD,
        )
    streak = test_requests.consecutive_failures
    if streak >= OUTAGE_CONSECUTIVE_FAILURES and not clients_answered:
        return ReplicaStageVerdict(
            stage=ReplicaDeployStage.UNAVAILABLE,
            reason=(
                f"The last {streak} test requests through the API gateway failed{answer}, "
                "and no client got an answer from this replica in that time. The model's "
                "card on the Status page shows the complete reason"
            ),
            reason_rank=ReasonRank.TEST_REQUEST,
        )
    return ReplicaStageVerdict(
        stage=ReplicaDeployStage.SERVING,
        reason=(
            f"Serving, but the newest test request through the API gateway failed{answer}"
            + (
                "; clients still get answers from this replica"
                if clients_answered
                else f" ({streak} of {OUTAGE_CONSECUTIVE_FAILURES} in a row before it "
                "counts as unavailable)"
            )
            + ". The model's card on the Status page shows the complete reason"
        ),
        reason_rank=ReasonRank.TEST_REQUEST,
        recent_test_request_failure=True,
    )


def _waits_for_first_pass(
    test_requests: ServiceTestRequestResult, ready_since: datetime | None
) -> bool:
    """No test request passed since the replica became READY.

    Judged only when the READY moment is known and falls inside the window the test
    requests were read over: a replica ready since before the window, or adopted with no
    READY event held, served before and is judged by its newest check alone.
    """
    if ready_since is None or ready_since < test_requests.window_start:
        return False
    return test_requests.last_pass_at is None or test_requests.last_pass_at < ready_since


def _failed_answer_words(test_requests: ServiceTestRequestResult) -> str:
    if test_requests.newest_passed is not False:
        return ""
    if test_requests.newest_status_code is not None:
        return f" (HTTP {test_requests.newest_status_code})"
    return " (no response)"


#: The stages counted for a model's availability: the replicas that should serve now.
COUNTED_STAGES = frozenset(
    {
        ReplicaDeployStage.SERVING,
        ReplicaDeployStage.SATURATED,
        ReplicaDeployStage.UNAVAILABLE,
        ReplicaDeployStage.BLOCKED,
        ReplicaDeployStage.FAILED,
    }
)
_COMING_UP_STAGES = frozenset({ReplicaDeployStage.PREPARING, ReplicaDeployStage.STARTING})
#: The stages in which a replica answers clients: a saturated replica serves.
SERVING_STAGES = frozenset({ReplicaDeployStage.SERVING, ReplicaDeployStage.SATURATED})


class ModelTraffic(BaseModel):
    """One model name's client traffic in the recent window, the smoke test's own key
    left out. None when it could not be read: unknown, never a gate by absence."""

    model_config = _STRICT

    successful_responses: float
    load_rejections: float
    # Every answered request; a refused request is not answered, so the model's
    # requests are these plus the load refusals.
    answered_requests: float


def model_is_saturated_by_clients(traffic: ModelTraffic | None) -> bool:
    """Clients were turned away for load while others got answers: at least
    ``SATURATION_MINIMUM_LOAD_REJECTIONS`` refusals and at least
    ``SATURATION_MINIMUM_LOAD_REJECTION_SHARE`` of the model's requests, with at least
    one 2xx answer. Refusals with no answer at all are no saturation: nothing serves."""
    if traffic is None or traffic.successful_responses <= 0:
        return False
    if traffic.load_rejections < SATURATION_MINIMUM_LOAD_REJECTIONS:
        return False
    total = traffic.load_rejections + traffic.answered_requests
    return total > 0 and traffic.load_rejections / total >= SATURATION_MINIMUM_LOAD_REJECTION_SHARE


class ModelReplicaStage(BaseModel):
    """One replica of a model name, as the availability reads it."""

    model_config = _STRICT

    inference_node_display_name: str
    verdict: ReplicaStageVerdict
    # The replica's node is lost (not heard from past the lost bound), not merely
    # disconnected.
    inference_node_lost: bool


class ModelAvailabilityVerdict(BaseModel):
    model_config = _STRICT

    availability: RoutingModelAvailability
    reason: str | None
    serving_replica_count: int
    counted_replica_count: int
    replica_count: int
    inference_node_lost: bool


def model_availability(
    replicas: list[ModelReplicaStage], traffic: ModelTraffic | None = None
) -> ModelAvailabilityVerdict:
    """One model name's availability from the stages of its replicas and its traffic.

    Counted replicas are those expected to serve now (Serving, Saturated, Unavailable,
    Blocked, Failed); Saturated ones serve. One serving and two deploying is SERVING:
    deploying replicas are not counted. A real fault wins over load: NOT_SERVING >
    DEGRADED > SATURATED > SERVING. A counted replica that does not serve makes the
    model Degraded or Not serving, and so does a serving replica whose newest test
    request failed (not yet often enough to be unavailable); Saturated shows only when
    every counted replica serves, and one is saturated or clients are turned away for
    load. With no replica serving and none counted, a replica coming up makes the
    model DEPLOYING. The reason is the first replica's in the order an operator checks
    (node, test request, load, report age, gateway connection, route, phase), with its
    node.

    A removed replica is not part of the model's availability: the operator took it
    away. When every replica is removed, the model is NOT_SERVING with the reason
    "Undeploying"; its replicas show their own stop on their cards.
    """
    removed = [r for r in replicas if r.verdict.removed]
    all_replicas = replicas
    replicas = [r for r in replicas if not r.verdict.removed]
    if removed and not replicas:
        return ModelAvailabilityVerdict(
            availability=RoutingModelAvailability.NOT_SERVING,
            reason="Undeploying",
            serving_replica_count=0,
            counted_replica_count=0,
            replica_count=len(all_replicas),
            inference_node_lost=any(r.inference_node_lost for r in all_replicas),
        )
    serving = [r for r in replicas if r.verdict.stage in SERVING_STAGES]
    counted = [r for r in replicas if r.verdict.stage in COUNTED_STAGES]
    not_serving_counted = [r for r in counted if r.verdict.stage not in SERVING_STAGES]
    unsure = [r for r in serving if r.verdict.recent_test_request_failure]
    saturated = [r for r in serving if r.verdict.stage is ReplicaDeployStage.SATURATED]
    coming_up = [r for r in replicas if r.verdict.stage in _COMING_UP_STAGES]

    def first_reason(candidates: list[ModelReplicaStage]) -> str | None:
        for replica in sorted(
            candidates, key=lambda r: _REASON_RANK_ORDER[r.verdict.reason_rank]
        ):
            if replica.verdict.reason is not None:
                return f"on {replica.inference_node_display_name}: {replica.verdict.reason}"
        return None

    reason: str | None
    if serving and (not_serving_counted or unsure):
        availability = RoutingModelAvailability.DEGRADED
        detail = first_reason(not_serving_counted or unsure)
        reason = f"{len(serving)} of {len(counted)} replicas serving" + (
            f"; {detail}" if detail is not None else ""
        )
    elif serving and (saturated or model_is_saturated_by_clients(traffic)):
        availability = RoutingModelAvailability.SATURATED
        reason = _sentence(
            first_reason(saturated)
            or _clients_turned_away_words(traffic)
        )
    elif serving:
        availability = RoutingModelAvailability.SERVING
        reason = None
    elif not counted and coming_up:
        availability = RoutingModelAvailability.DEPLOYING
        reason = _sentence(first_reason(coming_up) or "Deploying")
    else:
        availability = RoutingModelAvailability.NOT_SERVING
        reason = _sentence(
            first_reason(not_serving_counted or replicas)
            or "No replica of this model is running"
        )
    return ModelAvailabilityVerdict(
        availability=availability,
        reason=reason,
        serving_replica_count=len(serving),
        counted_replica_count=len(counted),
        replica_count=len(all_replicas),
        inference_node_lost=any(r.inference_node_lost for r in all_replicas),
    )


def _clients_turned_away_words(traffic: ModelTraffic | None) -> str:
    if traffic is None:
        return "Serving clients at its capacity"
    total = traffic.load_rejections + traffic.answered_requests
    share = round(100 * traffic.load_rejections / total) if total > 0 else 0
    return (
        f"Serving clients at its capacity: {round(traffic.load_rejections)} client "
        f"requests ({share}%) were turned away for load in the last 5 minutes, while "
        f"{round(traffic.successful_responses)} got answers. Add replicas, or send fewer "
        "requests at once"
    )
