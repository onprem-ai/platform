import uuid
from datetime import UTC, datetime

import pytest

from control_plane.config import settings
from control_plane.desired_state import (
    DesiredStateBuilder,
    UnknownInferenceNodeError,
    desired_state_fingerprint,
)
from control_plane.deployment_plans import BASE_DEPLOYMENT_PLAN_FORMAT_VERSION
from control_plane.models import (
    ControlPlaneNodeRow,
    ControlPlaneSettingsRow,
    DesiredInferenceServiceReplicaRow,
    InferenceNodeRow,
    ModelCatalogRow,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from tests.control_plane.model_weight_test_support import (
    TEST_DEPLOYMENT_PLAN_COMPOSE_SHA256,
    TEST_DEPLOYMENT_PLAN_DIGEST,
    add_desired_inference_service,
    add_model_catalog,
    set_signing_policy,
    desired_model_image_row,
    desired_model_weight_row,
    inference_node_row,
)
from tests.control_plane.machine_address_support import this_machine_row
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions


@pytest.mark.asyncio
async def test_revision_advances_only_on_fingerprint_change_or_force(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "builder.sqlite")
    inference_node_id = uuid.uuid4()
    async with sessions() as session:
        session.add(inference_node_row(inference_node_id, applied_desired_state_revision=4))
        # The control-plane machine's address for inference nodes the operator stated
        # (manual mode on the Configuration page) switches the node's connections on.
        session.add(this_machine_row(mode="manual", address="cp.example"))
        await session.commit()
        # The migration initializes desired_state_revision from the applied revision;
        # mirror that here so the node never receives a lower revision.
        node = await session.get(InferenceNodeRow, inference_node_id)
        node.desired_state_revision = 4
        await session.commit()
    builder = DesiredStateBuilder(sessions)

    first = await builder.build(inference_node_id)
    assert first.desired_state_revision == 5
    assert first.inference_node_id == str(inference_node_id)
    assert first.created_at.seconds > 0
    # The node dials the machine its management stream is connected to; the desired
    # state only switches the other connections on.
    assert first.connections.inference_api_tunnel_enabled is True
    assert first.connections.metrics_forwarding_enabled is True
    # The admin address on the same host and the control plane port, the default
    # address of `onprem-ai-ctl login`; the node never dials it.
    assert first.connections.control_plane_api_url == "https://cp.example:3443"
    assert await builder.current_revision(inference_node_id) == 5

    unchanged = await builder.build(inference_node_id)
    assert unchanged.desired_state_revision == 5  # identical configuration, no bump

    forced = await builder.build(inference_node_id, force_new_revision=True)
    assert forced.desired_state_revision == 6

    # An address the operator clears switches the connections off, not stale.
    async with sessions() as session:
        machine = await session.get(ControlPlaneNodeRow, settings.control_plane_node_id)
        assert machine is not None
        machine.control_plane_address = None
        await session.commit()
    cleared = await builder.build(inference_node_id)
    assert cleared.desired_state_revision == 7
    assert cleared.connections.inference_api_tunnel_enabled is False
    assert cleared.connections.metrics_forwarding_enabled is False
    assert cleared.connections.control_plane_api_url == ""

    async with sessions() as session:
        await add_model_catalog(session)
        session.add(
            desired_model_weight_row(inference_node_id, "org--apertus-8b--model")
        )
        await session.commit()

    with_weights = await builder.build(inference_node_id)
    assert with_weights.desired_state_revision == 8
    assert len(with_weights.model_weights) == 1
    spec = with_weights.model_weights[0]
    # A whole OnPrem AI repository's id is the repository name, the node's directory name.
    assert spec.model_weights_cache_key == "org--apertus-8b--model"
    assert spec.source.WhichOneof("provider") == "onprem_ai"
    assert spec.source.onprem_ai.repository == "org--apertus-8b--model"
    # No selection is sent for a whole repository.
    assert not spec.source.onprem_ai.HasField("selection")
    assert spec.retention == pb.RETENTION_POLICY_RETAIN

    async with sessions() as session:
        node = await session.get(InferenceNodeRow, inference_node_id)
        assert node.desired_state_revision == 8
        assert node.desired_state_fingerprint == desired_state_fingerprint(with_weights)

    image_digest = "sha256:" + "2c" * 32
    async with sessions() as session:
        session.add(
            desired_model_image_row(
                inference_node_id, "vllm/vllm-openai:v0.19.1-cu130", image_digest
            )
        )
        await session.commit()
    with_images = await builder.build(inference_node_id)
    assert with_images.desired_state_revision == 9
    assert len(with_images.model_weights) == 1
    (image_spec,) = with_images.model_images
    assert image_spec.model_image_id == "vllm/vllm-openai:v0.19.1-cu130"
    assert image_spec.image_reference == "vllm/vllm-openai:v0.19.1-cu130"
    assert image_spec.expected_digest == image_digest
    assert image_spec.retention == pb.RETENTION_POLICY_RETAIN
    await engine.dispose()


@pytest.mark.asyncio
async def test_model_storage_signing_policy_change_bumps_every_revision(tmp_path) -> None:
    """The signing policy is the OnPrem AI provider's (Configuration → Providers), the
    same for every node whatever catalogs its weights came from, and a change to it is
    a desired-state change like any other."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "signing-policy.sqlite")
    inference_node_id = uuid.uuid4()
    async with sessions() as session:
        session.add(inference_node_row(inference_node_id, applied_desired_state_revision=0))
        await session.commit()
    builder = DesiredStateBuilder(sessions)
    # No provider row: the baseline the node itself applies, verification on with no
    # identity, which the node reports instead of downloading.
    baseline = await builder.build(inference_node_id)
    assert baseline.HasField("model_storage")
    assert baseline.model_storage.verify_signatures is True
    assert baseline.model_storage.sigstore_identity == ""
    revision_before = baseline.desired_state_revision

    async with sessions() as session:
        await set_signing_policy(
            session, sigstore_identity="release@onprem.ai", sigstore_issuer="https://accounts.google.com"
        )
        await session.commit()
    configured = await builder.build(inference_node_id)
    assert configured.desired_state_revision == revision_before + 1
    assert configured.model_storage.sigstore_identity == "release@onprem.ai"
    assert configured.model_storage.sigstore_issuer == "https://accounts.google.com"
    assert (await builder.build(inference_node_id)).desired_state_revision == revision_before + 1

    # An identity without an issuer is a complete policy: the node pins the identity
    # alone, as for a certificate from our own certificate authority.
    async with sessions() as session:
        await set_signing_policy(session, sigstore_identity="https://onprem.ai/signing/model-weights")
        await session.commit()
    identity_only = await builder.build(inference_node_id)
    assert identity_only.desired_state_revision == revision_before + 2
    assert identity_only.model_storage.sigstore_identity == "https://onprem.ai/signing/model-weights"
    assert identity_only.model_storage.sigstore_issuer == ""

    async with sessions() as session:
        await set_signing_policy(session, verify_signatures=False)
        await session.commit()
    disabled = await builder.build(inference_node_id)
    assert disabled.desired_state_revision == revision_before + 3
    assert disabled.model_storage.verify_signatures is False
    await engine.dispose()


@pytest.mark.asyncio
async def test_the_hugging_face_access_token_reaches_every_node_and_a_change_is_a_new_revision(
    tmp_path, monkeypatch
) -> None:
    """The token an administrator stored (Configuration → Providers) is sent to the node
    as it is, so the node can download gated repositories; setting, replacing and
    clearing it are desired-state changes like any other, and with none stored the field
    is absent, never an empty token."""
    from control_plane.model_weight_provider_access_tokens import (
        clear_huggingface_access_token,
        store_huggingface_access_token,
    )

    encryption_secret_path = tmp_path / "config-encryption-key"
    encryption_secret_path.write_text("___probe___-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(encryption_secret_path))
    engine, sessions = await create_sqlite_sessions(tmp_path / "access-token.sqlite")
    inference_node_id = uuid.uuid4()
    async with sessions() as session:
        session.add(inference_node_row(inference_node_id, applied_desired_state_revision=0))
        await session.commit()
    builder = DesiredStateBuilder(sessions)
    access_token = "hf_" + "probe0" * 6

    without = await builder.build(inference_node_id)
    assert not without.HasField("huggingface_access_token")
    revision_before = without.desired_state_revision

    async with sessions() as session:
        await store_huggingface_access_token(session, access_token)
        await session.commit()
    configured = await builder.build(inference_node_id)
    assert configured.huggingface_access_token == access_token
    assert configured.desired_state_revision == revision_before + 1
    assert (await builder.build(inference_node_id)).desired_state_revision == revision_before + 1

    async with sessions() as session:
        await store_huggingface_access_token(session, access_token + "replaced")
        await session.commit()
    replaced = await builder.build(inference_node_id)
    assert replaced.huggingface_access_token == access_token + "replaced"
    assert replaced.desired_state_revision == revision_before + 2

    async with sessions() as session:
        assert await clear_huggingface_access_token(session) is True
        await session.commit()
    cleared = await builder.build(inference_node_id)
    assert not cleared.HasField("huggingface_access_token")
    assert cleared.desired_state_revision == revision_before + 3
    await engine.dispose()


@pytest.mark.asyncio
async def test_weights_from_two_catalogs_share_the_one_signing_policy(tmp_path) -> None:
    """Weights from several catalogs on one node are no conflict: the policy belongs to
    the provider, not to the catalog."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "two-catalogs.sqlite")
    inference_node_id = uuid.uuid4()
    async with sessions() as session:
        session.add(inference_node_row(inference_node_id))
        await session.flush()
        await add_model_catalog(session, "onprem-ai")
        await add_model_catalog(session, "acme")
        await set_signing_policy(session, sigstore_identity="https://onprem.ai/signing/model-weights")
        session.add(desired_model_weight_row(inference_node_id, "org--Model-A--model"))
        session.add(desired_model_weight_row(inference_node_id, "acme--Model-B--model", model_catalog_id="acme"))
        await session.commit()

    state = await DesiredStateBuilder(sessions).build(inference_node_id)
    assert len(state.model_weights) == 2
    assert state.model_storage.sigstore_identity == "https://onprem.ai/signing/model-weights"
    await engine.dispose()


def test_fingerprint_ignores_created_at_and_revision() -> None:
    state_a = pb.DesiredState(inference_node_id="n", desired_state_revision=1)
    state_a.created_at.GetCurrentTime()
    state_b = pb.DesiredState(inference_node_id="n", desired_state_revision=2)
    assert desired_state_fingerprint(state_a) == desired_state_fingerprint(state_b)
    state_c = pb.DesiredState(
        inference_node_id="n", model_weights=[pb.ModelWeightSpec(model_weights_cache_key="org--x")]
    )
    assert desired_state_fingerprint(state_c) != desired_state_fingerprint(state_a)


@pytest.mark.asyncio
async def test_desired_state_carries_the_nodes_replicas_with_their_artifacts(tmp_path) -> None:
    """A replica reaches the node in the same revision as the artifacts it references.

    The inference node refuses a replica whose model weight directory or image the
    revision does not list, so the builder's job is to put all three in one revision.
    """
    engine, sessions = await create_sqlite_sessions(tmp_path / "replicas.sqlite")
    inference_node_id = uuid.uuid4()
    async with sessions() as session:
        session.add(inference_node_row(inference_node_id))
        await session.commit()
    builder = DesiredStateBuilder(sessions)
    first = await builder.build(inference_node_id)
    assert list(first.inference_service_replicas) == []

    async with sessions() as session:
        await add_model_catalog(session)
        session.add(
            desired_model_weight_row(inference_node_id, "org--Model-A--model")
        )
        session.add(
            desired_model_image_row(
                inference_node_id,
                "vllm/vllm-openai:v0.19.1-cu130",
                "sha256:" + "2c" * 32,
            )
        )
        _service, replica = await add_desired_inference_service(
            session, inference_node_id, requested_at=datetime(2026, 9, 6, 9, tzinfo=UTC)
        )
        _older_service, older_replica = await add_desired_inference_service(
            session,
            inference_node_id,
            deploy_profile_path="rtx6k/model-z",
            gpu_uuid="GPU-2b7e1516",
            requested_at=datetime(2026, 9, 6, 8, tzinfo=UTC),
        )
        await session.commit()

    desired_state = await builder.build(inference_node_id)
    assert desired_state.desired_state_revision == 2
    # Ordered by requested_at, so the revision is stable across builds.
    assert [
        replica_spec.inference_service_replica_id
        for replica_spec in desired_state.inference_service_replicas
    ] == [older_replica.inference_service_replica_id, replica.inference_service_replica_id]
    replica_spec = desired_state.inference_service_replicas[1]
    assert list(replica_spec.model_weight_directories) == ["onprem-ai/org--Model-A--model"]
    assert replica_spec.gpu.device_ids == ["GPU-1729481e"]
    assert replica_spec.transition.gpu_drain.timeout.seconds == 120
    assert replica_spec.routing_model_id == "model-a"
    assert replica_spec.WhichOneof("execution") == "deployment_plan"
    assert replica_spec.deployment_plan.deployment_plan_digest == TEST_DEPLOYMENT_PLAN_DIGEST
    assert replica_spec.deployment_plan.deployment_plan_format_version == (
        BASE_DEPLOYMENT_PLAN_FORMAT_VERSION
    )
    assert [
        (plan_file.relative_path, plan_file.size_bytes, plan_file.sha256)
        for plan_file in replica_spec.deployment_plan.files
    ] == [("compose.yaml", 128, TEST_DEPLOYMENT_PLAN_COMPOSE_SHA256)]
    assert not replica_spec.HasField("restarted_at")
    # Weights and images of the replica are desired in the very same revision.
    assert [weight.model_weights_cache_key for weight in desired_state.model_weights] == [
        "org--Model-A--model"
    ]
    # The same set twice: model_weights for a node of an earlier release, and the complete
    # cached_file_sets list a node of this release acts on alone.
    assert desired_state.HasField("cached_file_sets")
    assert [
        (spec.cache_key, spec.content_kind) for spec in desired_state.cached_file_sets.specs
    ] == [("org--Model-A--model", pb.CONTENT_KIND_MODEL_WEIGHTS)]
    assert list(replica_spec.cached_file_set_mounts) == list(replica_spec.model_weight_directories)
    assert [image.model_image_id for image in desired_state.model_images] == [
        "vllm/vllm-openai:v0.19.1-cu130"
    ]

    unchanged = await builder.build(inference_node_id)
    assert unchanged.desired_state_revision == 2
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_restart_stamp_reaches_the_replica_spec_and_changes_the_revision(
    tmp_path,
) -> None:
    """``restart`` stamps ``restarted_at`` on the replica row; the new stamp is the spec
    change that makes the node replace the replica with itself."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "restart.sqlite")
    inference_node_id = uuid.uuid4()
    async with sessions() as session:
        session.add(inference_node_row(inference_node_id))
        await session.flush()
        await add_model_catalog(session)
        session.add(desired_model_weight_row(inference_node_id, "org--Model-A--model"))
        _service, replica = await add_desired_inference_service(session, inference_node_id)
        await session.commit()
    builder = DesiredStateBuilder(sessions)
    before = await builder.build(inference_node_id)

    async with sessions() as session:
        stored = await session.get(
            DesiredInferenceServiceReplicaRow, replica.inference_service_replica_id
        )
        assert stored is not None
        stored.restarted_at = datetime(2026, 9, 6, 11, 30, tzinfo=UTC)
        await session.commit()
    after = await builder.build(inference_node_id)

    assert after.desired_state_revision == before.desired_state_revision + 1
    (replica_spec,) = after.inference_service_replicas
    assert replica_spec.restarted_at.ToDatetime(tzinfo=UTC) == datetime(
        2026, 9, 6, 11, 30, tzinfo=UTC
    )
    await engine.dispose()


@pytest.mark.asyncio
async def test_unknown_inference_node_is_reported_with_its_id(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "unknown.sqlite")
    inference_node_id = uuid.uuid4()
    with pytest.raises(UnknownInferenceNodeError, match=str(inference_node_id)):
        await DesiredStateBuilder(sessions).build(inference_node_id)
    with pytest.raises(UnknownInferenceNodeError, match=str(inference_node_id)):
        await DesiredStateBuilder(sessions).current_revision(inference_node_id)
    await engine.dispose()


@pytest.mark.asyncio
async def test_desired_state_carries_the_inference_node_error_report_settings(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "error-report-settings.sqlite")
    inference_node_id = uuid.uuid4()
    async with sessions() as session:
        session.add(inference_node_row(inference_node_id))
        await session.flush()
        session.add(
            ControlPlaneSettingsRow(
                singleton_key=1,
                timezone="UTC",
                api_gateway_public_base_url=None,
                # Both halves are set, and only the inference node's may travel.
                error_report_package_cap_bytes=5 * (1 << 30),
                inference_node_error_report_package_directory="/srv/error-reports",
                inference_node_error_report_package_cap_bytes=1 << 30,
            )
        )
        await session.commit()

    desired_state = await DesiredStateBuilder(sessions).build(inference_node_id)
    assert desired_state.error_reports.package_directory == "/srv/error-reports"
    assert desired_state.error_reports.package_cap_bytes == 1 << 30
    # The control plane's own cap is its own business: a node that received it would keep
    # a different number of bytes than the operator set for it.
    assert desired_state.error_reports.package_cap_bytes != 5 * (1 << 30)
    await engine.dispose()


@pytest.mark.asyncio
async def test_desired_state_leaves_the_error_report_settings_empty_when_unset(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "unset.sqlite")
    inference_node_id = uuid.uuid4()
    async with sessions() as session:
        session.add(inference_node_row(inference_node_id))
        await session.commit()
    desired_state = await DesiredStateBuilder(sessions).build(inference_node_id)
    # Empty and zero mean "the inference node's own defaults" (contract comment).
    assert desired_state.error_reports.package_directory == ""
    assert desired_state.error_reports.package_cap_bytes == 0
    # No grace set: the field is absent, and the node uses its own default.
    assert not desired_state.HasField("replica_removal_request_grace")
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_changed_replica_removal_grace_is_a_new_revision_with_the_same_replicas(
    tmp_path,
) -> None:
    """The grace travels node-wide, outside every replica's spec: a change gives every
    node a new revision, and no replica's spec (whose fingerprint restarts it) changes."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "removal-grace.sqlite")
    inference_node_id = uuid.uuid4()
    async with sessions() as session:
        session.add(inference_node_row(inference_node_id))
        await session.flush()
        session.add(ControlPlaneSettingsRow(singleton_key=1, timezone="UTC", api_gateway_public_base_url=None))
        await session.commit()
    builder = DesiredStateBuilder(sessions)
    before = await builder.build(inference_node_id)

    async with sessions() as session:
        row = await session.get(ControlPlaneSettingsRow, 1)
        row.replica_removal_request_grace_seconds = 0
        await session.commit()
    after = await builder.build(inference_node_id)

    assert after.HasField("replica_removal_request_grace")
    assert after.replica_removal_request_grace.seconds == 0
    assert after.desired_state_revision == before.desired_state_revision + 1
    assert list(after.inference_service_replicas) == list(before.inference_service_replicas)
    await engine.dispose()


async def _desired_state_with_pin(
    tmp_path, monkeypatch, request_id: uuid.UUID | None
) -> pb.DesiredState:
    from control_plane.models import (
        DesiredInferenceNodeLifecycleManagerReleaseRow,
        InferenceNodeSoftwareUpdateRequestRow,
    )
    from tests.control_plane.release_server_fake import control_plane_runs

    # The pin names this control plane's own release; any other pin is stale and unsent.
    control_plane_runs(monkeypatch, tmp_path, "5.10.4")

    engine, sessions = await create_sqlite_sessions(tmp_path / "pin.sqlite")
    inference_node_id = uuid.uuid4()
    async with sessions() as session:
        session.add(inference_node_row(inference_node_id))
        session.add(this_machine_row(mode="manual", address="cp.example"))
        await session.flush()
        if request_id is not None:
            session.add(
                InferenceNodeSoftwareUpdateRequestRow(
                    inference_node_software_update_request_id=request_id,
                    inference_node_id=inference_node_id,
                    version="5.10.4",
                    manifest_sha256="a" * 64,
                    requested_at=datetime.now(UTC),
                )
            )
            await session.flush()
        session.add(
            DesiredInferenceNodeLifecycleManagerReleaseRow(
                inference_node_id=inference_node_id,
                version="5.10.4",
                manifest_sha256="a" * 64,
                requested_at=datetime.now(UTC),
                inference_node_software_update_request_id=request_id,
            )
        )
        await session.commit()
    try:
        return await DesiredStateBuilder(sessions).build(inference_node_id)
    finally:
        await engine.dispose()


@pytest.mark.asyncio
async def test_pin_spec_carries_the_request_id(tmp_path, monkeypatch) -> None:
    request_id = uuid.uuid4()
    desired_state = await _desired_state_with_pin(tmp_path, monkeypatch, request_id)
    assert desired_state.lifecycle_manager_release.version == "5.10.4"
    assert desired_state.lifecycle_manager_release.software_update_request_id == str(request_id)


@pytest.mark.asyncio
async def test_pin_written_before_the_change_carries_an_empty_request_id(
    tmp_path, monkeypatch
) -> None:
    desired_state = await _desired_state_with_pin(tmp_path, monkeypatch, None)
    assert desired_state.lifecycle_manager_release.version == "5.10.4"
    assert desired_state.lifecycle_manager_release.software_update_request_id == ""


def test_both_lists_come_from_the_same_rows_and_benchmark_files_only_reach_this_release() -> None:
    """model_weights carries exactly the sets of content kind model weights, for an
    inference node of an earlier release; cached_file_sets carries every set."""
    from control_plane.desired_state import cached_file_set_lists
    from control_plane.models import DesiredInferenceNodeCachedFileSetRow

    def row(cache_key: str, content_kind: str) -> DesiredInferenceNodeCachedFileSetRow:
        return DesiredInferenceNodeCachedFileSetRow(
            inference_node_id=uuid.uuid4(),
            provider="onprem-ai",
            cache_key=cache_key,
            content_kind=content_kind,
            repository=cache_key,
            retention_policy="RETENTION_POLICY_RETAIN",
            requested_at=datetime.now(UTC),
        )

    model_weights, cached_file_sets, unreadable = cached_file_set_lists(
        [row("org--model-a", "model-weights"), row("___probe___-pages", "benchmarks")]
    )
    assert unreadable == []
    assert [spec.model_weights_cache_key for spec in model_weights] == ["org--model-a"]
    assert [(spec.cache_key, spec.content_kind) for spec in cached_file_sets.specs] == [
        ("org--model-a", pb.CONTENT_KIND_MODEL_WEIGHTS),
        ("___probe___-pages", pb.CONTENT_KIND_BENCHMARKS),
    ]
    # The model weights in both lists name the same source.
    assert cached_file_sets.specs[0].source == model_weights[0].source
    # No set at all is still a complete list: a node of this release keeps nothing it
    # holds that no replica or job names.
    empty_weights, empty_sets, _ = cached_file_set_lists([])
    desired = pb.DesiredState(model_weights=empty_weights, cached_file_sets=empty_sets)
    assert desired.HasField("cached_file_sets") and not desired.cached_file_sets.specs


@pytest.mark.asyncio
async def test_an_entry_the_control_plane_cannot_read_is_left_out_and_reported(
    tmp_path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A stored entry that no longer reads (here the OCR page set under the
    org/model name an earlier release stored, which the flat-name rule refuses, and
    a model image with a retention the contract does not know) is left out of the
    node's desired state and reported with the reason; everything else is built and
    sent, so one entry never keeps the node from connecting."""
    from control_plane import desired_state as desired_state_module
    from control_plane.models import DesiredInferenceNodeCachedFileSetRow

    reports: list[dict] = []

    async def record(**report: object) -> str:
        reports.append(report)
        return f"___probe___-report-{len(reports)}"

    monkeypatch.setattr(desired_state_module, "record_error_report", record)
    engine, sessions = await create_sqlite_sessions(tmp_path / "unreadable.sqlite")
    inference_node_id = uuid.uuid4()
    async with sessions() as session:
        session.add(inference_node_row(inference_node_id))
        await session.flush()
        await add_model_catalog(session, "onprem-ai")
        session.add(desired_model_weight_row(inference_node_id, "org--Model-A--model"))
        session.add(
            DesiredInferenceNodeCachedFileSetRow(
                inference_node_id=inference_node_id,
                provider="onprem-ai",
                cache_key="olmOCR-bench--pages-200dpi",
                content_kind="benchmarks",
                repository="onprem-ai/olmOCR-bench--pages-200dpi",
                retention_policy="RETENTION_POLICY_RETAIN",
                requested_at=datetime.now(UTC),
            )
        )
        image = desired_model_image_row(inference_node_id, "___probe___/engine:1", "sha256:" + "0" * 64)
        image.retention_policy = "___probe___-retention"
        session.add(image)
        await session.commit()

    state = await DesiredStateBuilder(sessions).build(inference_node_id)

    assert state.desired_state_revision >= 1
    assert [spec.model_weights_cache_key for spec in state.model_weights] == ["org--Model-A--model"]
    assert [spec.cache_key for spec in state.cached_file_sets.specs] == ["org--Model-A--model"]
    assert list(state.model_images) == []
    assert len(reports) == 2
    by_entry = {report["error"].context["entry"]: report for report in reports}
    page_set = by_entry["cached file set onprem-ai/olmOCR-bench--pages-200dpi"]
    assert page_set["error"].code == "desired-entry-unreadable"
    assert page_set["error"].retryable is False
    message = page_set["error"].message
    assert "does not receive its cached file set onprem-ai/olmOCR-bench--pages-200dpi" in message
    assert "\nCause:" in message and "single path component" in message
    assert "\nFix:     1. Remove it under Servers," in message and "Downloads" in message
    assert len(message) <= 1000
    assert page_set["involved_object_ids"] == {
        "inference_node_id": str(inference_node_id),
        "provider": "onprem-ai",
        "cache_key": "olmOCR-bench--pages-200dpi",
    }
    assert page_set["domain"] == "inference-nodes" and page_set["operation"] == "desired state: build"
    assert "model image ___probe___/engine:1" in by_entry

    # The next build is the same desired state: no new revision for the same rows.
    again = await DesiredStateBuilder(sessions).build(inference_node_id)
    assert again.desired_state_revision == state.desired_state_revision
    await engine.dispose()
