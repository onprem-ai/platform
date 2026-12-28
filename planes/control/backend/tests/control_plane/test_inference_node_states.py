import uuid
from datetime import UTC, datetime, timedelta
from unittest.mock import AsyncMock

import pytest

from control_plane.inference_node_membership import MembershipRefusal
from control_plane.inference_nodes import (
    InferenceNodeAdministrativeStateRequest,
    InferenceNodeRegistry,
    read_inference_nodes,
    set_inference_node_administrative_state,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from sqlalchemy import select

from control_plane.models import (
    ControlPlaneBackendInstanceRow,
    ControlPlaneNodeRow,
    InferenceNodeDeploymentPlanFormatVersionRow,
    InferenceNodeRow,
    InferenceNodeSessionRow,
)

from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account
from control_plane.permissions import Role


def _inference_node(
    inference_node_id: uuid.UUID,
    display_name: str,
    administrative_state: str,
    observed_at: datetime,
) -> InferenceNodeRow:
    return InferenceNodeRow(
        inference_node_id=inference_node_id,
        hostname=display_name,
        latest_boot_id="boot",
        lifecycle_manager_version="test",
        execution_class="EXECUTION_CLASS_DIRECT_PROCESS",
        container_runtime="",
        container_runtime_version="",
        supports_dynamic_mig=False,
        administrative_state=administrative_state,
        administrative_state_changed_at=observed_at,
        observed_state_revision=0,
        applied_desired_state_revision=0,
        first_seen_at=observed_at,
        latest_snapshot_at=observed_at,
    )


@pytest.mark.asyncio
async def test_connection_states_and_connected_first_ordering(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "state.sqlite")

    now = datetime.now(UTC)
    control_plane_node_id = uuid.uuid4()
    cp_backend_instance_id = uuid.uuid4()
    connected_id = uuid.uuid4()
    disconnected_id = uuid.uuid4()
    lost_id = uuid.uuid4()
    removed_id = uuid.uuid4()
    async with sessions() as session:
        session.add(
            ControlPlaneNodeRow(
                control_plane_node_id=control_plane_node_id,
                hostname="control",
                first_registered_at=now,
                last_registered_at=now,
            )
        )
        # The backend instance row points at the control-plane node row; without a
        # relationship the unit of work keeps the order rows were added, so the parent
        # is flushed first.
        await session.flush()
        session.add(
            ControlPlaneBackendInstanceRow(
                cp_backend_instance_id=cp_backend_instance_id,
                control_plane_node_id=control_plane_node_id,
                process_started_at=now,
                lease_renewed_at=now,
                lease_expires_at=now + timedelta(minutes=1),
                process_ended_at=None,
            )
        )
        session.add_all(
            [
                _inference_node(connected_id, "z-connected", "active", now),
                _inference_node(disconnected_id, "a-disconnected", "active", now),
                _inference_node(lost_id, "b-lost", "active", now),
                _inference_node(removed_id, "removed", "removed", now),
            ]
        )
        await session.flush()
        for inference_node_id, renewed_at, expires_at, ended_at in (
            (connected_id, now, now + timedelta(minutes=1), None),
            (disconnected_id, now - timedelta(minutes=1), now - timedelta(seconds=1), now),
            (lost_id, now - timedelta(hours=1), now - timedelta(minutes=59), now),
        ):
            session.add(
                InferenceNodeSessionRow(
                    inference_node_session_id=uuid.uuid4(),
                    inference_node_id=inference_node_id,
                    control_plane_node_id=control_plane_node_id,
                    cp_backend_instance_id=cp_backend_instance_id,
                    inference_node_boot_id="boot",
                    connected_at=renewed_at,
                    lease_renewed_at=renewed_at,
                    lease_expires_at=expires_at,
                    ended_at=ended_at,
                    end_reason="test" if ended_at else None,
                )
            )
        await session.commit()

    async with sessions() as session:
        nodes = await read_inference_nodes(session)
        nodes_with_removed = await read_inference_nodes(session, include_removed=True)

    assert [node.inference_node_id for node in nodes] == [
        connected_id,
        disconnected_id,
        lost_id,
    ]
    assert [node.connection_status for node in nodes] == [
        "connected",
        "disconnected",
        "lost",
    ]
    assert nodes[0].lifecycle_manager_version == "test"
    assert nodes[0].scheduling_eligible is True
    assert len(nodes_with_removed) == 4
    await engine.dispose()


@pytest.mark.asyncio
async def test_lease_checkpoint_extends_active_session_by_sixty_seconds(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "lease.sqlite")

    now = datetime.now(UTC)
    inference_node_id = uuid.uuid4()
    control_plane_node_id = uuid.uuid4()
    cp_backend_instance_id = uuid.uuid4()
    inference_node_session_id = uuid.uuid4()
    async with sessions() as session:
        session.add(
            ControlPlaneNodeRow(
                control_plane_node_id=control_plane_node_id,
                hostname="control",
                first_registered_at=now,
                last_registered_at=now,
            )
        )
        # The backend instance row points at the control-plane node row; without a
        # relationship the unit of work keeps the order rows were added, so the parent
        # is flushed first.
        await session.flush()
        session.add(
            ControlPlaneBackendInstanceRow(
                cp_backend_instance_id=cp_backend_instance_id,
                control_plane_node_id=control_plane_node_id,
                process_started_at=now,
                lease_renewed_at=now,
                lease_expires_at=now + timedelta(minutes=1),
                process_ended_at=None,
            )
        )
        session.add(_inference_node(inference_node_id, "lease-node", "active", now))
        session.add(
            InferenceNodeSessionRow(
                inference_node_session_id=inference_node_session_id,
                inference_node_id=inference_node_id,
                control_plane_node_id=control_plane_node_id,
                cp_backend_instance_id=cp_backend_instance_id,
                inference_node_boot_id="boot",
                connected_at=now,
                lease_renewed_at=now,
                lease_expires_at=now + timedelta(seconds=5),
                ended_at=None,
                end_reason=None,
            )
        )
        await session.commit()

    registry = InferenceNodeRegistry(sessions)
    assert await registry.checkpoint_session_lease(inference_node_id, inference_node_session_id)
    async with sessions() as session:
        renewed = await session.get(InferenceNodeSessionRow, inference_node_session_id)
        assert renewed is not None
        assert 55 <= (renewed.lease_expires_at - renewed.lease_renewed_at).total_seconds() <= 60
    await engine.dispose()


@pytest.mark.asyncio
async def test_metrics_connection_and_desired_state_error_survive_to_api(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "metrics-state.sqlite")

    now = datetime.now(UTC)
    inference_node_id = uuid.uuid4()
    control_plane_node_id = uuid.uuid4()
    cp_backend_instance_id = uuid.uuid4()
    inference_node_session_id = uuid.uuid4()
    async with sessions() as session:
        session.add(
            ControlPlaneNodeRow(
                control_plane_node_id=control_plane_node_id,
                hostname="control",
                first_registered_at=now,
                last_registered_at=now,
            )
        )
        # The backend instance row points at the control-plane node row; without a
        # relationship the unit of work keeps the order rows were added, so the parent
        # is flushed first.
        await session.flush()
        session.add(
            ControlPlaneBackendInstanceRow(
                cp_backend_instance_id=cp_backend_instance_id,
                control_plane_node_id=control_plane_node_id,
                process_started_at=now,
                lease_renewed_at=now,
                lease_expires_at=now + timedelta(minutes=1),
                process_ended_at=None,
            )
        )
        session.add(_inference_node(inference_node_id, "metrics-node", "active", now))
        session.add(
            InferenceNodeSessionRow(
                inference_node_session_id=inference_node_session_id,
                inference_node_id=inference_node_id,
                control_plane_node_id=control_plane_node_id,
                cp_backend_instance_id=cp_backend_instance_id,
                inference_node_boot_id="boot",
                connected_at=now,
                lease_renewed_at=now,
                lease_expires_at=now + timedelta(minutes=1),
                ended_at=None,
                end_reason=None,
            )
        )
        await session.commit()

    registry = InferenceNodeRegistry(sessions)
    error = pb.ErrorDetail(
        code="vmagent-process-failed",
        message="vmagent exited with exit code 17: connection refused",
        retryable=True,
    )
    connection_status = pb.ConnectionStatus(
        kind=pb.CONNECTION_KIND_VICTORIA_METRICS,
        phase=pb.CONNECTION_PHASE_FAILED,
        endpoint="configured",
        error=error,
    )
    connection_status.changed_at.GetCurrentTime()
    await registry.record_connection_status(
        inference_node_id, inference_node_session_id, connection_status
    )
    inference_gateway_status = pb.ConnectionStatus(
        kind=pb.CONNECTION_KIND_INFERENCE_GATEWAY,
        phase=pb.CONNECTION_PHASE_CONNECTED,
        endpoint="grpcs://gateway.example:8452",
    )
    inference_gateway_status.changed_at.GetCurrentTime()
    await registry.record_connection_status(
        inference_node_id, inference_node_session_id, inference_gateway_status
    )
    management_status = pb.ConnectionStatus(
        kind=pb.CONNECTION_KIND_MANAGEMENT,
        phase=pb.CONNECTION_PHASE_CONNECTED,
        endpoint="grpcs://control-plane.example:8451",
    )
    management_status.changed_at.GetCurrentTime()
    await registry.record_connection_status(
        inference_node_id, inference_node_session_id, management_status
    )
    await registry.record_desired_state_result(
        inference_node_id,
        inference_node_session_id,
        pb.DesiredStateResult(
            desired_state_revision=9,
            state=pb.APPLY_STATE_REJECTED,
            error=error,
        ),
    )

    async with sessions() as session:
        node = (await read_inference_nodes(session))[0]
    assert node.victoria_metrics_connection["phase"] == "CONNECTION_PHASE_FAILED"
    assert node.victoria_metrics_connection["error"]["message"].endswith("connection refused")
    assert node.inference_gateway_connection["phase"] == "CONNECTION_PHASE_CONNECTED"
    assert node.inference_gateway_connection["endpoint"] == "grpcs://gateway.example:8452"
    assert node.management_connection["phase"] == "CONNECTION_PHASE_CONNECTED"
    assert node.management_connection["endpoint"] == "grpcs://control-plane.example:8451"
    assert node.desired_state_error["code"] == "vmagent-process-failed"
    assert node.desired_state_error["message"].endswith("connection refused")
    await engine.dispose()


@pytest.mark.asyncio
async def test_removed_node_cannot_reconnect(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "removed.sqlite")

    now = datetime.now(UTC)
    inference_node_id = uuid.uuid4()
    async with sessions() as session:
        session.add(_inference_node(inference_node_id, "removed", "removed", now))
        await session.commit()

    registry = InferenceNodeRegistry(sessions)
    with pytest.raises(MembershipRefusal) as refused:
        await registry.register_connection(
            inference_node_hello=pb.NodeHello(
                inference_node_id=str(inference_node_id),
                boot_id="new-boot",
            ),
            inference_node_session_id=uuid.uuid4(),
            control_plane_node_id=uuid.uuid4(),
            cp_backend_instance_id=uuid.uuid4(),
        )
    # The refusal carries its reason and the node it names; the message is the
    # operator's alone, with no code in front of it.
    assert refused.value.reason == "INFERENCE_NODE_REMOVED"
    assert refused.value.kind == "permission-denied"
    assert refused.value.metadata == {"inference_node_id": str(inference_node_id)}
    assert refused.value.message.startswith(f"This inference node ({inference_node_id}) was removed")
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_node_in_maintenance_is_not_eligible_and_its_maintenance_is_listed(tmp_path) -> None:
    """Maintenance is a hint to placement, never a refusal: the node is listed with it."""
    from control_plane.inference_node_maintenance.observed import record_observed_maintenance
    from control_plane.inference_nodes import read_inference_nodes
    from google.protobuf.timestamp_pb2 import Timestamp
    from onprem_ai.platform.v1 import inference_management_pb2 as pb

    engine, sessions = await create_sqlite_sessions(tmp_path / "maintenance.sqlite")
    now = datetime.now(UTC)
    inference_node_id = uuid.uuid4()
    async with sessions() as session:
        session.add(_inference_node(inference_node_id, "active", "active", now))
        await session.commit()
        changed = Timestamp()
        changed.FromDatetime(now)
        await record_observed_maintenance(
            session,
            inference_node_id,
            pb.NodeMaintenance(
                phase=pb.MAINTENANCE_PHASE_IN_MAINTENANCE,
                reason=pb.MAINTENANCE_REASON_OPERATOR_REQUESTED,
                note="___probe___ replacing GPU 2",
                requester=pb.MaintenanceRequester(node_command_user="___probe___-user"),
                changed_at=changed,
            ),
            now,
        )
        await session.commit()
        (listed,) = [
            node
            for node in await read_inference_nodes(session)
            if node.inference_node_id == inference_node_id
        ]
    assert listed.scheduling_eligible is False
    assert listed.maintenance is not None
    assert (listed.maintenance.phase, listed.maintenance.reason, listed.maintenance.note) == (
        "in-maintenance",
        "operator-requested",
        "___probe___ replacing GPU 2",
    )
    assert listed.maintenance.requester is not None
    assert listed.maintenance.requester.node_command_user == "___probe___-user"
    await engine.dispose()


@pytest.mark.asyncio
async def test_provider_detections_from_hello_survive_to_api(tmp_path) -> None:
    """The provider detections the node reports in NodeHello are stored
    verbatim and served to the API whole: the control plane never re-derives
    a provider's own verdicts."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "detections.sqlite")

    now = datetime.now(UTC)
    inference_node_id = uuid.uuid4()
    control_plane_node_id = uuid.uuid4()
    cp_backend_instance_id = uuid.uuid4()
    async with sessions() as session:
        session.add(
            ControlPlaneNodeRow(
                control_plane_node_id=control_plane_node_id,
                hostname="control",
                first_registered_at=now,
                last_registered_at=now,
            )
        )
        await session.flush()
        session.add(
            ControlPlaneBackendInstanceRow(
                cp_backend_instance_id=cp_backend_instance_id,
                control_plane_node_id=control_plane_node_id,
                process_started_at=now,
                lease_renewed_at=now,
                lease_expires_at=now + timedelta(minutes=1),
                process_ended_at=None,
            )
        )
        await session.commit()

    registry = InferenceNodeRegistry(sessions)
    await registry.register_connection(
        inference_node_hello=pb.NodeHello(
            inference_node_id=str(inference_node_id),
            boot_id="boot",
            capabilities=pb.NodeCapabilities(
                hostname="detections-node",
                provider_detections=[
                    pb.ProviderDetection(
                        provider_name="nvidia",
                        overall=pb.DETECTION_STATUS_PARTIALLY_CAPABLE,
                        dependency_versions=[
                            pb.ProviderDependencyVersion(name="driver", version="595.71.05"),
                            pb.ProviderDependencyVersion(name="nvml-library", version="13.0.0"),
                            pb.ProviderDependencyVersion(name="cuda", version="13.2"),
                        ],
                        devices=[
                            pb.DetectedHardware(
                                device_identifier="GPU-abc",
                                vendor="nvidia",
                                model_name="NVIDIA RTX PRO 6000 Blackwell",
                                pci_identifier="10de:2bb1",
                                gpu_core_count=40,
                                usability=pb.HARDWARE_USABILITY_USABLE,
                            )
                        ],
                        capabilities=[
                            pb.ProviderCapability(
                                name="inference_direct_process",
                                status=pb.CAPABILITY_AVAILABLE,
                            ),
                            pb.ProviderCapability(
                                name="inference_container",
                                status=pb.CAPABILITY_UNAVAILABLE,
                                reason="the NVIDIA driver works but containers "
                                "cannot use the GPU: install the NVIDIA Container "
                                "Toolkit",
                            ),
                            pb.ProviderCapability(
                                name="monitoring_device_health",
                                status=pb.CAPABILITY_NOT_CHECKED,
                                reason="not checked: the container gate failed",
                            ),
                        ],
                        probe_evidence=[
                            pb.ProbeEvidence(
                                probe="read /sys/bus/pci/devices for 10de display "
                                "controllers (the kernel's PCI device list)",
                                output="0000:01:00.0 10de:2bb1",
                            ),
                            pb.ProbeEvidence(
                                probe="initialize the NVML library (the NVIDIA "
                                "driver's monitoring interface) and count the GPUs "
                                "it sees",
                                error="NVML initialization failed: driver/library version mismatch",
                            ),
                        ],
                    ),
                    pb.ProviderDetection(
                        provider_name="apple-metal",
                        overall=pb.DETECTION_STATUS_NOT_PRESENT,
                        capabilities=[
                            pb.ProviderCapability(
                                name="inference_container",
                                status=pb.CAPABILITY_NOT_APPLICABLE,
                                reason="not applicable: macOS only",
                            )
                        ],
                    ),
                ],
            ),
        ),
        inference_node_session_id=uuid.uuid4(),
        control_plane_node_id=control_plane_node_id,
        cp_backend_instance_id=cp_backend_instance_id,
    )

    async with sessions() as session:
        nodes = await read_inference_nodes(session)
    assert len(nodes) == 1
    detections = nodes[0].provider_detections
    assert detections is not None
    assert [detection.provider_name for detection in detections] == [
        "nvidia",
        "apple-metal",
    ]
    nvidia = detections[0]
    assert nvidia.overall == "partially_capable"
    # The dependency-version record survives the storage round-trip whole —
    # the debugging pair (a behavior and the stack it happened on).
    assert [(dependency.name, dependency.version) for dependency in nvidia.dependency_versions] == [
        ("driver", "595.71.05"),
        ("nvml-library", "13.0.0"),
        ("cuda", "13.2"),
    ]
    assert nvidia.devices[0].pci_identifier == "10de:2bb1"
    assert nvidia.devices[0].usability == "usable"
    # The GPU's reported core count survives the round-trip whole — a
    # hardware fact the panel renders as its own row.
    assert nvidia.devices[0].gpu_core_count == 40
    capabilities = {capability.name: capability for capability in nvidia.capabilities}
    assert capabilities["inference_container"].status == "unavailable"
    assert "install the NVIDIA Container Toolkit" in capabilities["inference_container"].reason
    assert capabilities["monitoring_device_health"].status == "not_checked"
    assert capabilities["monitoring_device_health"].reason == (
        "not checked: the container gate failed"
    )
    # The probe evidence survives the storage round-trip whole: what the node
    # ran and what came back, verbatim — the transparency record.
    assert [
        (evidence.probe, evidence.output, evidence.error) for evidence in nvidia.probe_evidence
    ] == [
        (
            "read /sys/bus/pci/devices for 10de display controllers (the kernel's PCI device list)",
            "0000:01:00.0 10de:2bb1",
            "",
        ),
        (
            "initialize the NVML library (the NVIDIA driver's monitoring "
            "interface) and count the GPUs it sees",
            "",
            "NVML initialization failed: driver/library version mismatch",
        ),
    ]
    apple = detections[1]
    assert apple.overall == "not_present"
    assert apple.capabilities[0].status == "not_applicable"
    await engine.dispose()


@pytest.mark.asyncio
async def test_inference_engine_detections_from_hello_survive_to_api(tmp_path) -> None:
    """The engine presence detections the node reports in NodeHello are
    stored verbatim and served to the API whole: detected engines with the
    version the engine itself reports, not-detected engines with the
    node's own reason and next step, the unspecified verdict for a check
    that never completed."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "engines.sqlite")

    now = datetime.now(UTC)
    inference_node_id = uuid.uuid4()
    control_plane_node_id = uuid.uuid4()
    cp_backend_instance_id = uuid.uuid4()
    async with sessions() as session:
        session.add(
            ControlPlaneNodeRow(
                control_plane_node_id=control_plane_node_id,
                hostname="control",
                first_registered_at=now,
                last_registered_at=now,
            )
        )
        await session.flush()
        session.add(
            ControlPlaneBackendInstanceRow(
                cp_backend_instance_id=cp_backend_instance_id,
                control_plane_node_id=control_plane_node_id,
                process_started_at=now,
                lease_renewed_at=now,
                lease_expires_at=now + timedelta(minutes=1),
                process_ended_at=None,
            )
        )
        await session.commit()

    registry = InferenceNodeRegistry(sessions)
    await registry.register_connection(
        inference_node_hello=pb.NodeHello(
            inference_node_id=str(inference_node_id),
            boot_id="boot",
            capabilities=pb.NodeCapabilities(
                hostname="engines-node",
                inference_engine_detections=[
                    pb.InferenceEngineDetection(
                        engine_name="INFERENCE_ENGINE_LLAMA_SERVER",
                        status=pb.INFERENCE_ENGINE_DETECTION_STATUS_DETECTED,
                        version="b4500",
                        probe_evidence=[
                            pb.ProbeEvidence(
                                probe="locate llama-server on this machine's PATH",
                                output="/usr/local/bin/llama-server",
                            ),
                            pb.ProbeEvidence(
                                probe="/usr/local/bin/llama-server --version",
                                output="version: b4500 (commit abc)",
                            ),
                        ],
                    ),
                    pb.InferenceEngineDetection(
                        engine_name="INFERENCE_ENGINE_MLX_LM",
                        status=pb.INFERENCE_ENGINE_DETECTION_STATUS_NOT_DETECTED,
                        reason="could not find the MLX-LM engine: the mlx_lm package is "
                        "not installed for this python3 — install it on this node (for "
                        "example `python3 -m pip install mlx-lm`), then run `onprem-ai-node "
                        "doctor` to confirm",
                        probe_evidence=[
                            pb.ProbeEvidence(
                                probe="locate python3 on this machine's PATH",
                                output="/usr/bin/python3",
                            ),
                            pb.ProbeEvidence(
                                probe='/usr/bin/python3 -c "import mlx_lm; '
                                "print(getattr(mlx_lm, '__version__', ''))\"",
                                output="Traceback (most recent call last):\n"
                                "ModuleNotFoundError: No module named 'mlx_lm'",
                                error="exit status 1",
                            ),
                        ],
                    ),
                    pb.InferenceEngineDetection(
                        engine_name="INFERENCE_ENGINE_OLLAMA",
                        status=pb.INFERENCE_ENGINE_DETECTION_STATUS_UNSPECIFIED,
                        reason="the engine presence check did not complete (exceeded 5 "
                        "seconds); this is a defect in this node's software or a wedged "
                        "engine install, not an absence",
                    ),
                ],
            ),
        ),
        inference_node_session_id=uuid.uuid4(),
        control_plane_node_id=control_plane_node_id,
        cp_backend_instance_id=cp_backend_instance_id,
    )

    async with sessions() as session:
        nodes = await read_inference_nodes(session)
    assert len(nodes) == 1
    detections = nodes[0].inference_engine_detections
    assert detections is not None
    assert [detection.engine_name for detection in detections] == [
        "INFERENCE_ENGINE_LLAMA_SERVER",
        "INFERENCE_ENGINE_MLX_LM",
        "INFERENCE_ENGINE_OLLAMA",
    ]
    llama_server = detections[0]
    assert llama_server.status == "detected"
    assert llama_server.version == "b4500"
    assert llama_server.reason == ""
    # What the node ran to find the engine and what came back survives the
    # storage round-trip whole — the transparency record, every detection.
    assert [
        (evidence.probe, evidence.output, evidence.error)
        for evidence in llama_server.probe_evidence
    ] == [
        ("locate llama-server on this machine's PATH", "/usr/local/bin/llama-server", ""),
        ("/usr/local/bin/llama-server --version", "version: b4500 (commit abc)", ""),
    ]
    mlx_lm = detections[1]
    assert mlx_lm.status == "not_detected"
    assert mlx_lm.version == ""
    # The node's own reason and next step survive the storage round-trip
    # whole — never re-derived, never truncated.
    assert "pip install mlx-lm" in mlx_lm.reason
    assert mlx_lm.probe_evidence[1].error == "exit status 1"
    assert "ModuleNotFoundError" in mlx_lm.probe_evidence[1].output
    ollama = detections[2]
    assert ollama.status == "unspecified"
    assert "not an absence" in ollama.reason
    # A check that never completed carries no evidence: the probe never came
    # back with an answer to record.
    assert ollama.probe_evidence == ()
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_hello_is_stored_as_the_node_reported_it(
    tmp_path,
) -> None:
    """The engine detections and the container-runtime probe are stored exactly as the
    hello carries them: an empty engine list stays an empty list, and a probe without a
    reason keeps its evidence with ``error`` None. Provider detections the hello carries
    none of (hardware discovery failed before a provider was probed) read as None,
    never as an empty list that would say "this node checked and found no hardware"."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "hello.sqlite")

    now = datetime.now(UTC)
    inference_node_id = uuid.uuid4()
    control_plane_node_id = uuid.uuid4()
    cp_backend_instance_id = uuid.uuid4()
    async with sessions() as session:
        session.add(
            ControlPlaneNodeRow(
                control_plane_node_id=control_plane_node_id,
                hostname="control",
                first_registered_at=now,
                last_registered_at=now,
            )
        )
        await session.flush()
        session.add(
            ControlPlaneBackendInstanceRow(
                cp_backend_instance_id=cp_backend_instance_id,
                control_plane_node_id=control_plane_node_id,
                process_started_at=now,
                lease_renewed_at=now,
                lease_expires_at=now + timedelta(minutes=1),
                process_ended_at=None,
            )
        )
        await session.commit()

    registry = InferenceNodeRegistry(sessions)
    await registry.register_connection(
        inference_node_hello=pb.NodeHello(
            inference_node_id=str(inference_node_id),
            boot_id="boot",
            capabilities=pb.NodeCapabilities(
                hostname="___probe___-node",
                container_runtime_probe_evidence=[
                    pb.ProbeEvidence(probe="___probe___-check", output="___probe___-answer")
                ],
            ),
        ),
        inference_node_session_id=uuid.uuid4(),
        control_plane_node_id=control_plane_node_id,
        cp_backend_instance_id=cp_backend_instance_id,
    )

    async with sessions() as session:
        nodes = await read_inference_nodes(session)
    assert len(nodes) == 1
    assert nodes[0].inference_engine_detections == []
    assert nodes[0].provider_detections is None
    assert nodes[0].container_runtime_probe == {
        "error": None,
        "evidence": [
            {"probe": "___probe___-check", "output": "___probe___-answer", "error": ""}
        ],
    }
    await engine.dispose()


@pytest.mark.asyncio
async def test_every_hello_replaces_the_deployment_plan_format_versions(tmp_path) -> None:
    """A deploy is checked against what the node's running software said, so a software
    update that adds or drops a format version is recorded by the next hello."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "format-versions.sqlite")
    now = datetime.now(UTC)
    inference_node_id = uuid.uuid4()
    control_plane_node_id = uuid.uuid4()
    cp_backend_instance_id = uuid.uuid4()
    async with sessions() as session:
        session.add(
            ControlPlaneNodeRow(
                control_plane_node_id=control_plane_node_id,
                hostname="control",
                first_registered_at=now,
                last_registered_at=now,
            )
        )
        await session.flush()
        session.add(
            ControlPlaneBackendInstanceRow(
                cp_backend_instance_id=cp_backend_instance_id,
                control_plane_node_id=control_plane_node_id,
                process_started_at=now,
                lease_renewed_at=now,
                lease_expires_at=now + timedelta(minutes=1),
                process_ended_at=None,
            )
        )
        await session.commit()
    registry = InferenceNodeRegistry(sessions)

    async def hello(*supported_deployment_plan_format_versions: int) -> list[int]:
        await registry.register_connection(
            inference_node_hello=pb.NodeHello(
                inference_node_id=str(inference_node_id),
                boot_id="boot",
                capabilities=pb.NodeCapabilities(
                    hostname="format-versions-node",
                    supported_deployment_plan_format_versions=(
                        supported_deployment_plan_format_versions
                    ),
                ),
            ),
            inference_node_session_id=uuid.uuid4(),
            control_plane_node_id=control_plane_node_id,
            cp_backend_instance_id=cp_backend_instance_id,
        )
        async with sessions() as session:
            return list(
                await session.scalars(
                    select(
                        InferenceNodeDeploymentPlanFormatVersionRow.deployment_plan_format_version
                    )
                    .where(
                        InferenceNodeDeploymentPlanFormatVersionRow.inference_node_id
                        == inference_node_id
                    )
                    .order_by(
                        InferenceNodeDeploymentPlanFormatVersionRow.deployment_plan_format_version
                    )
                )
            )

    assert await hello() == []
    assert await hello(2, 1, 1) == [1, 2]
    assert await hello(2) == [2]
    await engine.dispose()


@pytest.mark.asyncio
async def test_every_hello_replaces_the_software_update_unavailable_reason(tmp_path) -> None:
    """The node reports at every start why a software update cannot run on it: the
    reason is stored as the node wrote it, and a later hello without one (the node
    was fixed) clears it to NULL, never to an empty or invented value."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "update-reason.sqlite")
    now = datetime.now(UTC)
    inference_node_id = uuid.uuid4()
    control_plane_node_id = uuid.uuid4()
    cp_backend_instance_id = uuid.uuid4()
    async with sessions() as session:
        session.add(
            ControlPlaneNodeRow(
                control_plane_node_id=control_plane_node_id,
                hostname="control",
                first_registered_at=now,
                last_registered_at=now,
            )
        )
        await session.flush()
        session.add(
            ControlPlaneBackendInstanceRow(
                cp_backend_instance_id=cp_backend_instance_id,
                control_plane_node_id=control_plane_node_id,
                process_started_at=now,
                lease_renewed_at=now,
                lease_expires_at=now + timedelta(minutes=1),
                process_ended_at=None,
            )
        )
        await session.commit()
    registry = InferenceNodeRegistry(sessions)
    reason = (
        "This inference node cannot write its update cache directory "
        "/var/cache/___probe___/inference-node (owner root:root, mode 0750). "
        "Run on the node: sudo chown -R onprem-ai:onprem-ai "
        "/var/cache/___probe___/inference-node, then restart the inference node."
    )

    async def hello(software_update_unavailable_reason: str) -> tuple[str | None, str | None]:
        await registry.register_connection(
            inference_node_hello=pb.NodeHello(
                inference_node_id=str(inference_node_id),
                boot_id="boot",
                capabilities=pb.NodeCapabilities(
                    hostname="update-reason-node",
                    installation="installed",
                    software_update_unavailable_reason=software_update_unavailable_reason,
                ),
            ),
            inference_node_session_id=uuid.uuid4(),
            control_plane_node_id=control_plane_node_id,
            cp_backend_instance_id=cp_backend_instance_id,
        )
        async with sessions() as session:
            row = await session.get(InferenceNodeRow, inference_node_id)
            (node,) = await read_inference_nodes(session)
        return row.software_update_unavailable_reason, node.software_update_unavailable_reason

    assert await hello(reason) == (reason, reason)
    assert await hello("") == (None, None)
    assert await hello(reason) == (reason, reason)
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_node_renamed_after_it_registered_is_shown_by_its_new_hostname(tmp_path) -> None:
    """The name is derived, never a copy: a node first seen as localhost.localdomain and
    renamed on the machine afterwards is named by its new hostname everywhere, and has
    no nickname until an operator gives it one."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "renamed.sqlite")
    now = datetime.now(UTC)
    inference_node_id = uuid.uuid4()
    control_plane_node_id = uuid.uuid4()
    cp_backend_instance_id = uuid.uuid4()
    async with sessions() as session:
        session.add(
            ControlPlaneNodeRow(
                control_plane_node_id=control_plane_node_id,
                hostname="control",
                first_registered_at=now,
                last_registered_at=now,
            )
        )
        await session.flush()
        session.add(
            ControlPlaneBackendInstanceRow(
                cp_backend_instance_id=cp_backend_instance_id,
                control_plane_node_id=control_plane_node_id,
                process_started_at=now,
                lease_renewed_at=now,
                lease_expires_at=now + timedelta(minutes=1),
                process_ended_at=None,
            )
        )
        await session.commit()

    registry = InferenceNodeRegistry(sessions)
    for hostname in ("localhost.localdomain", "host-a"):
        await registry.register_connection(
            inference_node_hello=pb.NodeHello(
                inference_node_id=str(inference_node_id),
                boot_id="boot",
                capabilities=pb.NodeCapabilities(hostname=hostname),
            ),
            inference_node_session_id=uuid.uuid4(),
            control_plane_node_id=control_plane_node_id,
            cp_backend_instance_id=cp_backend_instance_id,
        )

    async with sessions() as session:
        (node,) = await read_inference_nodes(session)
        row = await session.get(InferenceNodeRow, inference_node_id)
        by_name = await session.scalar(
            select(InferenceNodeRow.inference_node_id).where(
                InferenceNodeRow.display_name == "host-a"
            )
        )
    assert node.hostname == "host-a"
    assert node.display_name == "host-a"
    assert node.nickname is None
    assert row.nickname is None
    # The derived name works in queries too.
    assert by_name == inference_node_id
    await engine.dispose()
