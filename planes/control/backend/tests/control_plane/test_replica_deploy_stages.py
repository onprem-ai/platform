"""The deploy stage rules, without a database: every reason is operator language.

The inventory tests (``test_inference_service_inventory.py``) pin the stages through
the whole payload; these pin the rules the payload cannot reach cheaply: a node not
heard from while a replica prepares, a replica ready since before the test window, a
phase a newer inference node reports, the reason order of a model's availability, and
that no reason names an internal component.
"""

from datetime import UTC, datetime, timedelta

import pytest

from control_plane.replica_deploy_stages import (
    FIRST_TEST_REQUEST_LIMIT,
    ModelReplicaStage,
    ModelTraffic,
    ReplicaTraffic,
    model_is_saturated_by_clients,
    NodeFacts,
    ReasonRank,
    ReplicaDeployStage,
    ReplicaFacts,
    ReplicaStageVerdict,
    ServiceTestRequestResult,
    model_availability,
    replica_stage,
)

NOW = datetime(2026, 10, 24, 12, 0, tzinfo=UTC)
FRESHNESS_BOUND_SECONDS = 90.0

#: Engineering vocabulary that must never reach an operator.
INTERNAL_WORDS = (
    "lifecycle manager",
    "management stream",
    "reconciler",
    "compute device",
    "smoke",
    "verdict",
    "INFERENCE_SERVICE_REPLICA_PHASE_",
    "INFERENCE_GATEWAY_ROUTE_PHASE_",
    "CONNECTION_PHASE_",
)


def _connected() -> NodeFacts:
    return NodeFacts(
        connection_status="connected",
        last_contact_at=NOW,
        gateway_connection_phase="CONNECTION_PHASE_CONNECTED",
    )


def _replica(**overrides) -> ReplicaFacts:
    fields: dict = {
        "phase": "INFERENCE_SERVICE_REPLICA_PHASE_READY",
        "status_message": "",
        "progress_percent": None,
        "route_phase": "INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE",
        "observed_at": NOW,
        "ready_since": None,
        "error_message": None,
        "transfer_completed_bytes": None,
        "transfer_total_bytes": None,
    }
    fields.update(overrides)
    return ReplicaFacts(**fields)


def _tests(**overrides) -> ServiceTestRequestResult:
    fields: dict = {
        "newest_passed": True,
        "newest_status_code": None,
        "last_pass_at": NOW,
        "window_start": NOW - FIRST_TEST_REQUEST_LIMIT - timedelta(minutes=5),
    }
    fields.update(overrides)
    return ServiceTestRequestResult(**fields)


def _stage(replica: ReplicaFacts, node: NodeFacts | None = None, tests=None):
    return replica_stage(replica, node or _connected(), tests, FRESHNESS_BOUND_SECONDS, NOW)


def test_a_preparing_replica_on_a_node_not_heard_from_keeps_its_stage_and_says_so() -> None:
    verdict = _stage(
        _replica(
            phase="INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING",
            status_message="Downloading model weights",
            route_phase=None,
        ),
        NodeFacts(
            connection_status="lost",
            last_contact_at=NOW - timedelta(hours=3),
            gateway_connection_phase=None,
        ),
    )
    assert verdict.stage == "PREPARING"
    assert verdict.reason == (
        "Downloading model weights, as last reported; the inference node has not been "
        "heard from since 2026-10-24 09:00 UTC"
    )
    assert verdict.reason_rank is ReasonRank.NODE


def test_a_replica_ready_since_before_the_test_window_is_judged_by_its_newest_check() -> None:
    # It served before the window began; no pass inside the window is not a first
    # start, so it is not held back as Starting.
    verdict = _stage(
        _replica(ready_since=NOW - timedelta(days=2)),
        tests=_tests(last_pass_at=None, newest_passed=True),
    )
    assert verdict.stage == "SERVING"


def test_a_service_with_no_test_record_never_holds_a_ready_replica_back() -> None:
    # No metrics store, or a service the runner has not reached yet: unknown is
    # never a failure by absence.
    verdict = _stage(_replica(ready_since=NOW - timedelta(minutes=1)), tests=None)
    assert verdict.stage == "SERVING"


@pytest.mark.parametrize(
    "phase",
    [
        "INFERENCE_SERVICE_REPLICA_PHASE_PENDING",
        "INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING",
        "INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_BLOCKED",
        "INFERENCE_SERVICE_REPLICA_PHASE_IMAGE_PULLING",
        "INFERENCE_SERVICE_REPLICA_PHASE_WAITING_FOR_GPUS",
    ],
)
def test_a_restart_that_prepares_behind_a_routable_route_is_serving(phase: str) -> None:
    """A restart keeps the replica id; the old engine serves until the new run stops
    it, and the route says so. Clients get answers: never shown as an outage."""
    verdict = _stage(
        _replica(phase=phase, status_message="Downloading model weights"),
        tests=_tests(),
    )
    assert verdict.stage == "SERVING"
    assert verdict.reason is None


def test_a_restart_that_prepares_after_its_route_went_is_preparing() -> None:
    verdict = _stage(
        _replica(
            phase="INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING",
            route_phase="INFERENCE_GATEWAY_ROUTE_PHASE_NOT_ADVERTISED",
        )
    )
    assert verdict.stage == "PREPARING"


def test_waiting_for_gpus_says_which_gpu_and_who_holds_it() -> None:
    message = (
        "Waiting for GPU GPU-1729481e: inference service replica ___probe___-r2 is "
        "starting on it"
    )
    verdict = _stage(
        _replica(
            phase="INFERENCE_SERVICE_REPLICA_PHASE_WAITING_FOR_GPUS",
            status_message=message,
            progress_percent=28,
            route_phase=None,
        )
    )
    assert verdict.stage == "STARTING"
    assert verdict.reason == f"{message} (28%)"


def test_a_phase_a_newer_inference_node_reports_is_starting_in_its_own_words() -> None:
    verdict = _stage(
        _replica(phase="INFERENCE_SERVICE_REPLICA_PHASE_QUIESCING", route_phase=None)
    )
    assert verdict.stage == "STARTING"
    assert verdict.reason == "Quiescing"


def test_waiting_for_gpus_is_starting_never_blocked() -> None:
    verdict = _stage(
        _replica(phase="INFERENCE_SERVICE_REPLICA_PHASE_WAITING_FOR_GPUS", route_phase=None)
    )
    assert verdict.stage == "STARTING"
    assert verdict.reason == "Waiting for GPUs"


def test_a_blocked_replica_without_a_message_names_the_next_step_and_where() -> None:
    verdict = _stage(
        _replica(phase="INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_BLOCKED", route_phase=None)
    )
    assert verdict.stage == "BLOCKED"
    assert verdict.reason is not None
    assert "Retry the failed download" in verdict.reason
    assert "Downloads" in verdict.reason


def _model_replica(node: str, stage: str, reason: str | None, rank: ReasonRank) -> ModelReplicaStage:
    return ModelReplicaStage(
        inference_node_display_name=node,
        verdict=ReplicaStageVerdict(
            stage=ReplicaDeployStage(stage), reason=reason, reason_rank=rank
        ),
        inference_node_lost=False,
    )


def test_a_models_reason_is_the_one_an_operator_checks_first() -> None:
    verdict = model_availability(
        [
            _model_replica("gpu-1", "UNAVAILABLE", "The API gateway has not accepted this replica's route (failed)", ReasonRank.ROUTE),
            _model_replica("gpu-2", "UNAVAILABLE", "The inference node has never been heard from", ReasonRank.NODE),
        ]
    )
    assert verdict.availability == "NOT_SERVING"
    assert verdict.reason == "On gpu-2: The inference node has never been heard from"


def test_one_serving_and_two_deploying_is_serving() -> None:
    verdict = model_availability(
        [
            _model_replica("gpu-1", "SERVING", None, ReasonRank.PHASE),
            _model_replica("gpu-2", "PREPARING", "Downloading model weights", ReasonRank.PHASE),
            _model_replica("gpu-3", "STARTING", "Loading the model", ReasonRank.PHASE),
        ]
    )
    assert verdict.availability == "SERVING"
    assert verdict.reason is None
    assert (verdict.serving_replica_count, verdict.counted_replica_count, verdict.replica_count) == (1, 1, 3)


def test_a_blocked_replica_and_nothing_else_is_not_serving() -> None:
    verdict = model_availability(
        [_model_replica("gpu-1", "BLOCKED", "The download failed: disk full", ReasonRank.PHASE)]
    )
    assert verdict.availability == "NOT_SERVING"


def test_only_stopping_replicas_is_not_serving_with_their_reason() -> None:
    verdict = model_availability([_model_replica("gpu-1", "STOPPING", "Stopping", ReasonRank.PHASE)])
    assert verdict.availability == "NOT_SERVING"
    assert verdict.reason == "On gpu-1: Stopping"


_SCENARIOS = [
    _replica(phase="INFERENCE_SERVICE_REPLICA_PHASE_PENDING"),
    _replica(phase="INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING", transfer_completed_bytes=1, transfer_total_bytes=1 << 31),
    _replica(phase="INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_BLOCKED"),
    _replica(phase="INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING", progress_percent=40),
    _replica(phase="INFERENCE_SERVICE_REPLICA_PHASE_STOPPED"),
    _replica(phase="INFERENCE_SERVICE_REPLICA_PHASE_FAILED"),
    _replica(route_phase="INFERENCE_GATEWAY_ROUTE_PHASE_REGISTERING", ready_since=NOW),
    _replica(route_phase="INFERENCE_GATEWAY_ROUTE_PHASE_REGISTERING", ready_since=NOW - timedelta(minutes=9)),
    _replica(route_phase="INFERENCE_GATEWAY_ROUTE_PHASE_DRAINING"),
    _replica(observed_at=NOW - timedelta(hours=1)),
]


@pytest.mark.parametrize("replica", _SCENARIOS)
def test_no_reason_names_an_internal_component(replica: ReplicaFacts) -> None:
    for node in (
        _connected(),
        NodeFacts(connection_status="disconnected", last_contact_at=NOW, gateway_connection_phase=None),
        NodeFacts(connection_status="connected", last_contact_at=NOW, gateway_connection_phase="CONNECTION_PHASE_FAILED"),
    ):
        for tests in (None, _tests(newest_passed=False, newest_status_code=503, last_pass_at=None)):
            verdict = _stage(replica, node, tests)
            assert verdict.reason is None or verdict.reason.strip()
            for word in INTERNAL_WORDS:
                assert word not in (verdict.reason or ""), (verdict, word)


# --- saturation and "degraded until sure" (issue #238) ------------------------------


def _traffic(successful_responses: float | None) -> ReplicaTraffic:
    return ReplicaTraffic(successful_responses=successful_responses)


def _failed(reason: str, streak: int, status_code: int | None = 503) -> ServiceTestRequestResult:
    return _tests(
        newest_passed=False,
        newest_status_code=status_code,
        newest_failure_reason=reason,
        consecutive_failures=streak,
        last_pass_at=NOW - timedelta(hours=1),
    )


@pytest.mark.parametrize("reason", ["concurrency_budget", "ttft_deadline", "timeout"])
def test_a_load_failure_while_clients_are_answered_is_saturated(reason: str) -> None:
    verdict = replica_stage(
        _replica(), _connected(), _failed(reason, 1), FRESHNESS_BOUND_SECONDS, NOW, _traffic(12)
    )
    assert verdict.stage == "SATURATED"
    assert verdict.reason is not None
    assert "Add replicas" in verdict.reason


def test_a_load_failure_with_no_client_answers_is_no_saturation() -> None:
    verdict = replica_stage(
        _replica(),
        _connected(),
        _failed("concurrency_budget", 1),
        FRESHNESS_BOUND_SECONDS,
        NOW,
        _traffic(0),
    )
    assert verdict.stage == "SERVING"
    assert verdict.recent_test_request_failure is True


def test_two_failures_then_a_client_answer_stays_serving() -> None:
    for streak in (2, 3, 5):
        verdict = replica_stage(
            _replica(),
            _connected(),
            _failed("model_not_available", streak),
            FRESHNESS_BOUND_SECONDS,
            NOW,
            _traffic(1),
        )
        assert verdict.stage == "SERVING", streak


def test_three_failures_with_no_client_answer_is_unavailable() -> None:
    assert replica_stage(
        _replica(),
        _connected(),
        _failed("model_not_available", 2),
        FRESHNESS_BOUND_SECONDS,
        NOW,
        _traffic(0),
    ).stage == "SERVING"
    verdict = replica_stage(
        _replica(),
        _connected(),
        _failed("model_not_available", 3),
        FRESHNESS_BOUND_SECONDS,
        NOW,
        _traffic(0),
    )
    assert verdict.stage == "UNAVAILABLE"
    assert verdict.reason is not None
    assert verdict.reason.startswith("The last 3 test requests through the API gateway failed")


def test_unknown_traffic_leaves_the_streak_to_decide() -> None:
    assert replica_stage(
        _replica(), _connected(), _failed("timeout", 1, None), FRESHNESS_BOUND_SECONDS, NOW, None
    ).stage == "SERVING"
    assert replica_stage(
        _replica(),
        _connected(),
        _failed("timeout", 3, None),
        FRESHNESS_BOUND_SECONDS,
        NOW,
        _traffic(None),
    ).stage == "UNAVAILABLE"


def _model_traffic(answered: float, rejected: float) -> ModelTraffic:
    return ModelTraffic(
        successful_responses=answered, load_rejections=rejected, answered_requests=answered
    )


def _serving(node: str = "gpu-1") -> ModelReplicaStage:
    return _model_replica(node, "SERVING", None, ReasonRank.PHASE)


def test_one_refusal_does_not_saturate_the_model() -> None:
    assert model_availability([_serving()], _model_traffic(10, 1)).availability == "SERVING"


def test_refusals_below_the_share_do_not_saturate_the_model() -> None:
    # 3 refusals, but 3 of 1003 is below 5%.
    assert model_availability([_serving()], _model_traffic(1000, 3)).availability == "SERVING"


def test_refusals_with_no_client_answer_are_no_saturation() -> None:
    assert not model_is_saturated_by_clients(_model_traffic(0, 50))
    assert model_availability([_serving()], _model_traffic(0, 50)).availability == "SERVING"


def test_three_refusals_at_five_percent_with_answers_saturate_the_model() -> None:
    verdict = model_availability([_serving()], _model_traffic(57, 3))
    assert verdict.availability == "SATURATED"
    assert verdict.serving_replica_count == 1


def test_a_broken_replica_never_hides_behind_a_saturated_one() -> None:
    verdict = model_availability(
        [
            _model_replica("gpu-1", "SATURATED", "Serving clients at its capacity", ReasonRank.LOAD),
            _model_replica("gpu-2", "UNAVAILABLE", "The inference node's connection to the API gateway is failed", ReasonRank.GATEWAY_CONNECTION),
        ],
        _model_traffic(100, 50),
    )
    assert verdict.availability == "DEGRADED"
    # The saturated replica serves.
    assert verdict.serving_replica_count == 1
    assert verdict.reason is not None
    assert "gpu-2" in verdict.reason


def test_a_failed_replica_beside_a_saturated_one_is_degraded() -> None:
    verdict = model_availability(
        [
            _model_replica("gpu-1", "SATURATED", "Serving clients at its capacity", ReasonRank.LOAD),
            _model_replica("gpu-2", "FAILED", "CUDA out of memory", ReasonRank.PHASE),
        ]
    )
    assert verdict.availability == "DEGRADED"


def test_a_recent_test_request_failure_makes_the_model_degraded_not_saturated() -> None:
    unsure = ModelReplicaStage(
        inference_node_display_name="gpu-2",
        verdict=ReplicaStageVerdict(
            stage=ReplicaDeployStage.SERVING,
            reason="Serving, but the newest test request through the API gateway failed",
            reason_rank=ReasonRank.TEST_REQUEST,
            recent_test_request_failure=True,
        ),
        inference_node_lost=False,
    )
    verdict = model_availability([_serving(), unsure], _model_traffic(100, 50))
    assert verdict.availability == "DEGRADED"
    assert verdict.serving_replica_count == 2


def test_saturation_and_streak_reasons_name_no_internal_component() -> None:
    reasons = [
        replica_stage(
            _replica(), _connected(), _failed(reason, streak), FRESHNESS_BOUND_SECONDS, NOW, traffic
        ).reason
        for reason in ("concurrency_budget", "model_not_available", "timeout")
        for streak in (1, 3)
        for traffic in (_traffic(0), _traffic(5), None)
    ]
    reasons.append(model_availability([_serving()], _model_traffic(57, 3)).reason)
    for reason in reasons:
        assert reason
        for word in (*INTERNAL_WORDS, "concurrency_budget", "ttft_deadline", "2xx"):
            assert word not in reason, (reason, word)


# --- a removed replica, until its inference node confirms the stop (#240) ------------


REMOVED_AT = datetime(2026, 10, 24, 11, 58, tzinfo=UTC)


@pytest.mark.parametrize(
    "phase",
    [
        "INFERENCE_SERVICE_REPLICA_PHASE_READY",
        "INFERENCE_SERVICE_REPLICA_PHASE_STOPPING",
        "INFERENCE_SERVICE_REPLICA_PHASE_STOPPED",
    ],
)
def test_a_removed_replica_is_stopping_with_the_undeploy_moment(phase: str) -> None:
    verdict = _stage(_replica(phase=phase, removal_requested_at=REMOVED_AT))
    assert verdict.stage == "STOPPING"
    assert verdict.reason == "Undeployed at 2026-10-24 11:58 UTC; the inference node is stopping it"
    assert verdict.removed is True


def test_a_removed_replica_whose_stop_failed_is_failed_with_the_reason() -> None:
    verdict = _stage(
        _replica(
            phase="INFERENCE_SERVICE_REPLICA_PHASE_FAILED",
            removal_requested_at=REMOVED_AT,
            stop_failed=True,
            error_message="The container runtime refused to stop the container: permission denied",
        )
    )
    assert verdict.stage == "FAILED"
    assert verdict.reason == (
        "Undeployed at 2026-10-24 11:58 UTC, but the inference node could not stop it: The container "
        "runtime refused to stop the container: permission denied"
    )


def test_a_replica_that_failed_before_it_was_removed_is_stopping() -> None:
    failed = _replica(
        phase="INFERENCE_SERVICE_REPLICA_PHASE_FAILED",
        removal_requested_at=REMOVED_AT,
        error_message='The engine\'s container "inference" exited with code 137 while starting.',
    )
    verdict = _stage(failed)
    assert verdict.stage == "STOPPING"
    assert verdict.reason == "Undeployed at 2026-10-24 11:58 UTC; the inference node is stopping it"
    offline = NodeFacts(connection_status="lost", last_contact_at=NOW, gateway_connection_phase=None)
    assert _stage(failed, offline).stage == "STOPPING"


def test_a_stop_unconfirmed_for_ten_minutes_on_a_connected_node_is_unavailable() -> None:
    within = replica_stage(
        _replica(removal_requested_at=NOW - timedelta(minutes=9)),
        _connected(),
        None,
        FRESHNESS_BOUND_SECONDS,
        NOW,
    )
    assert within.stage == "STOPPING"
    late = replica_stage(
        _replica(removal_requested_at=NOW - timedelta(minutes=11)),
        _connected(),
        None,
        FRESHNESS_BOUND_SECONDS,
        NOW,
    )
    assert late.stage == "UNAVAILABLE"
    assert late.reason is not None
    assert "has not confirmed the stop since then" in late.reason


def test_a_removed_replica_on_a_node_not_heard_from_says_what_happens_next() -> None:
    verdict = _stage(
        _replica(removal_requested_at=NOW - timedelta(hours=2)),
        NodeFacts(
            connection_status="lost",
            last_contact_at=NOW - timedelta(hours=3),
            gateway_connection_phase=None,
        ),
    )
    # Never Unavailable for a node that cannot answer: the reason names the way out.
    assert verdict.stage == "STOPPING"
    assert verdict.reason == (
        "Undeployed at 2026-10-24 10:00 UTC. The inference node has not been heard from since "
        "2026-10-24 09:00 UTC, so it cannot confirm the stop. The replica is removed "
        "from this list when the node reconnects, or when you remove the node on the "
        "Servers page"
    )


def _removed(node: str = "gpu-1") -> ModelReplicaStage:
    return ModelReplicaStage(
        inference_node_display_name=node,
        verdict=ReplicaStageVerdict(
            stage=ReplicaDeployStage.STOPPING,
            reason="Undeployed at 2026-10-24 11:58 UTC; the inference node is stopping it",
            reason_rank=ReasonRank.PHASE,
            removed=True,
        ),
        inference_node_lost=False,
    )


def test_a_model_whose_replicas_are_all_removed_is_not_serving_undeploying() -> None:
    verdict = model_availability([_removed("gpu-1"), _removed("gpu-2")])
    assert verdict.availability == "NOT_SERVING"
    assert verdict.reason == "Undeploying"
    assert verdict.replica_count == 2


def test_a_removed_replica_beside_a_serving_one_leaves_the_model_serving() -> None:
    """set-replicas moved a replica: the leaving one stops, the model serves."""
    verdict = model_availability([_serving("gpu-1"), _removed("gpu-2")])
    assert verdict.availability == "SERVING"
    assert verdict.counted_replica_count == 1
    assert verdict.replica_count == 2


def test_removed_replica_reasons_name_no_internal_component() -> None:
    reasons = [
        _stage(_replica(phase=phase, removal_requested_at=REMOVED_AT), node).reason
        for phase in (
            "INFERENCE_SERVICE_REPLICA_PHASE_READY",
            "INFERENCE_SERVICE_REPLICA_PHASE_FAILED",
        )
        for node in (
            _connected(),
            NodeFacts(connection_status="disconnected", last_contact_at=None, gateway_connection_phase=None),
        )
    ]
    reasons.append(
        replica_stage(
            _replica(removal_requested_at=NOW - timedelta(hours=1)),
            _connected(),
            None,
            FRESHNESS_BOUND_SECONDS,
            NOW,
        ).reason
    )
    for reason in reasons:
        assert reason
        for word in (*INTERNAL_WORDS, "removal_requested_at", "desired state"):
            assert word not in reason, (reason, word)


def test_the_status_summary_is_short_and_leaves_the_detail_to_the_stage_reason() -> None:
    """The line under the pills says what the phase means; the node's own detail (a
    health check error, every missing artifact) is the stage reason's, behind the info
    icon, and never repeated in the summary."""
    from control_plane.replica_deploy_stages import status_summary

    assert status_summary("INFERENCE_SERVICE_REPLICA_PHASE_MODEL_STARTING", None) == (
        "Engine starting: waiting for its health check"
    )
    assert status_summary("INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING", 40) == (
        "Loading the model (40%)"
    )
    # A phase this control plane does not name is said in its own words.
    assert status_summary("INFERENCE_SERVICE_REPLICA_PHASE_PROBE_ONLY_PHASE", None) == (
        "Probe only phase"
    )


def test_a_replica_its_node_holds_for_maintenance_says_so_and_stays_deployed() -> None:
    """A STOPPED replica on a node in maintenance is not undeployed: it is held, and its
    reason and summary say it starts again when maintenance ends."""
    from control_plane.replica_deploy_stages import status_summary

    stopped = _replica(phase="INFERENCE_SERVICE_REPLICA_PHASE_STOPPED")
    held = _stage(
        stopped,
        NodeFacts(connection_status="connected", last_contact_at=NOW, gateway_connection_phase=None, in_maintenance=True),
    )
    assert held.stage == ReplicaDeployStage.HELD
    assert "maintenance" in held.reason and "stays deployed" in held.reason
    assert status_summary("INFERENCE_SERVICE_REPLICA_PHASE_STOPPED", None, node_in_maintenance=True) == "Stopped for maintenance"
    plain = _stage(stopped)
    assert "maintenance" not in plain.reason
    assert status_summary("INFERENCE_SERVICE_REPLICA_PHASE_STOPPED", None) == "Stopped"
