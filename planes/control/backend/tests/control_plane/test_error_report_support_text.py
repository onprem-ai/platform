"""The support text answers support's first question from one copied report.

The case that started docs/architecture/error-reports.md: an operator copied
an error report whose text held only vLLM's generic last line, "EngineCore failed to start.",
while the cause was a few lines above it, on the operator's machine. These tests pin that a
copied report of an engine failure holds the engine's own error line, its last log lines, the
GPUs at the failure and the deployed deploy profile, pinned to its revision.
"""

import re
import uuid
from datetime import UTC, datetime

import pytest
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from control_plane.error_reports.domain import (
    INFERENCE_NODE_PLANE,
    ErrorDetailView,
    ErrorReportPackageFileView,
    ErrorReportView,
    PackageLocation,
    PackageState,
)
from control_plane.error_reports.store import (
    get_error_report,
    record_error_report_from_inference_node,
)
from control_plane.error_reports.domain import crop_log_text, crop_text
from control_plane.error_reports.support_text import (
    _SECTION_KEYS,
    CONTEXT_VALUE_MAX_CHARACTERS,
    DEPLOYED_PROFILE,
    LOG_OUTPUT,
    LOG_OUTPUT_MAX_CHARACTERS,
    SUPPORT_TEXT_MAX_CHARACTERS,
    build_support_text,
    context_labels,
    deployed_profile_reference,
)

from tests.control_plane.model_weight_test_support import (
    add_connected_inference_node,
    add_desired_inference_service,
    add_model_catalog,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

ENGINE_ERROR = (
    "ValueError: Free memory on device (12.4/139.8 GiB) on startup is less than desired GPU "
    "memory utilization (0.92, 128.6 GiB)."
)
GPU = "GPU-0059af8f-73bc-4115-1112-e8fd5caf4639"


def _report(context: dict[str, str], *, message: str | None = None) -> ErrorReportView:
    moment = datetime(2026, 11, 29, 22, 18, 45, tzinfo=UTC)
    return ErrorReportView(
        error_report_id="01a22963-a36b-732b-a352-4c4801aa1c95",
        occurred_at=moment,
        last_occurred_at=moment,
        occurrence_count=1,
        plane=INFERENCE_NODE_PLANE,
        inference_node_id=uuid.UUID("87d9cb39-46c3-4155-a6cd-6d4763088d71"),
        domain="inference-services",
        operation="reconcile inference service replica",
        error=ErrorDetailView(
            code="inference-service-replica-gpu-out-of-memory",
            message=message
            or (
                "Inference service replica \"b7441e42\"'s engine reported in its own log that it "
                f"failed while the model was loading: \"{ENGINE_ERROR}\"."
            ),
            retryable=True,
            context=context,
        ),
        exception_class_name="",
        source_file="",
        source_function="",
        source_line=0,
        involved_object_ids={
            "inference_service_id": "69161abb-bd29-4390-a15f-acfb1c37ee10",
            "inference_service_replica_id": "b7441e42-01d7-4c29-beba-bfcc4b2107e9",
        },
        correlation_id=None,
        username=None,
        client_ip=None,
        package_location=PackageLocation.CONTROL_PLANE,
        package_state=PackageState.RETRIEVED,
        package_state_reason=None,
        package_size_bytes=1_400_000,
        package_files=[
            ErrorReportPackageFileView(
                path="containers/onprem-ai-replica-b7441e42-inference.log",
                byte_size=31_000,
                description="The last 5000 log lines of the engine container, redacted",
            )
        ],
        retrieved_at=moment,
        event_sequence=7,
    )


def _engine_failure_context() -> dict[str, str]:
    return {
        "inference_service_replica_id": "b7441e42-01d7-4c29-beba-bfcc4b2107e9",
        "container_name": "inference",
        "matched_line": "(EngineCore pid=124) ERROR 11-29 22:18:43 [core.py:1795] EngineCore failed to start.",
        "engine_error_line": ENGINE_ERROR,
        "log_output": "Traceback (most recent call last):\n"
        + ENGINE_ERROR
        + "\n(EngineCore pid=124) ERROR 11-29 22:18:43 [core.py:1795] EngineCore failed to start.",
        "gpu_memory_at_failure": f"{GPU}: 127.40 of 139.80 GiB used",
        "other_replicas_on_gpus_at_failure": f"25311acc-2b65-42ce-91a4-ffce01a98f13 (INFERENCE_SERVICE_REPLICA_PHASE_READY) on {GPU}",
        "image_reference": "inference: vllm/vllm-openai@sha256:" + "a" * 64,
        "engine_command": "inference: vllm serve /models/model --gpu-memory-utilization 0.92",
        "inference_node_release": "5.9.0",
        "control_plane_release": "5.9.0",
        DEPLOYED_PROFILE: "official catalog (https://github.com/onprem-ai/deployment-catalog), "
        "revision 40ce364046fd960ed2b35c5f6c3d6631ea817cec, nvidia-h200/inkling-2-mini-nvfp4, "
        "deployed with the catalog's files unchanged",
    }


def test_a_copied_engine_failure_holds_its_cause_what_ran_and_where() -> None:
    text, cropped = build_support_text(_report(_engine_failure_context()), "frames", None)

    assert not cropped
    assert text.startswith("# Error report 01a22963-a36b-732b-a352-4c4801aa1c95")
    assert "**Not enough VRAM** (expected" in text
    # The cause, not only the generic last line.
    assert ENGINE_ERROR in text
    assert "EngineCore failed to start." in text
    # Where it ran, at the failure, with full ids.
    assert f"{GPU}: 127.40 of 139.80 GiB used" in text
    assert "25311acc-2b65-42ce-91a4-ffce01a98f13 (INFERENCE_SERVICE_REPLICA_PHASE_READY)" in text
    # What ran, pinned.
    assert "revision 40ce364046fd960ed2b35c5f6c3d6631ea817cec" in text
    assert "vllm/vllm-openai@sha256:" in text
    assert "Inference node release (at the failure): 5.9.0" in text
    # Every other context entry is still there.
    assert "Line in the log of container" in text
    assert "containers/onprem-ai-replica-b7441e42-inference.log" in text


def test_every_engine_value_names_the_container_it_came_from() -> None:
    context = _engine_failure_context()
    labels = context_labels(context)
    container = context["container_name"]

    assert labels["log_output"] == (
        f'Log of container "{container}" (stdout and stderr), the last lines before the failure'
    )
    assert labels["engine_error_line"] == f'Error line from the log of container "{container}"'
    text, _ = build_support_text(_report(context), "frames", None)
    assert labels["log_output"] + ":" in text
    # A key this plane does not know keeps its own name.
    assert "some_new_key" not in context_labels({"some_new_key": "x"})


def test_the_text_states_facts_without_fix_steps() -> None:
    message = "Docker could not pull the image.\nCause: 401 from the registry\nFix:  1. Log in\n      2. Deploy again"
    text, _ = build_support_text(_report({}, message=message), None, "No stack trace.")
    assert "Cause: 401 from the registry" in text
    assert "Fix:" not in text
    assert "Log in" not in text


def test_a_code_this_release_does_not_know_still_gets_its_report() -> None:
    report = _report({})
    report = report.model_copy(
        update={"error": report.error.model_copy(update={"code": "___probe___-a-newer-code"})}
    )
    text, _ = build_support_text(report, None, None)
    assert "Code: `___probe___-a-newer-code`" in text


def test_a_long_log_keeps_its_end_and_the_whole_text_stays_bounded() -> None:
    context = _engine_failure_context()
    context["log_output"] = "chatter\n" * 5000 + "ValueError: the cause"
    text, cropped = build_support_text(_report(context), "x" * 20_000, None)
    assert cropped
    assert "ValueError: the cause" in text
    assert "[shortened: the last" in text
    assert len(text) <= SUPPORT_TEXT_MAX_CHARACTERS


def test_crops_keep_the_right_end_and_say_so() -> None:
    kept, cropped = crop_text("a" * 200 + "END", 100)
    assert cropped and kept.startswith("aaaa") and "of 203 characters" in kept
    assert "END" not in kept and len(kept) <= 100
    tail, cropped = crop_log_text("old\n" * 100 + "newest", 100)
    assert cropped and tail.endswith("newest") and tail.startswith("[shortened: the last")
    assert len(tail) <= 100
    assert crop_text("short", 40) == ("short", False)
    assert crop_log_text("short", LOG_OUTPUT_MAX_CHARACTERS) == ("short", False)


@pytest.mark.asyncio
async def test_the_deployed_profile_is_pinned_to_its_revision_with_a_link(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "support.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        catalog = await add_model_catalog(session, "official")
        catalog.source_location = "https://github.com/onprem-ai/deployment-catalog"
        service, _ = await add_desired_inference_service(
            session,
            inference_node_id,
            model_catalog_id="official",
            deploy_profile_path="nvidia-h200/inkling-2-mini-nvfp4",
        )
        service.model_catalog_revision_id = "40ce364046fd960ed2b35c5f6c3d6631ea817cec"
        await session.flush()
        reference = await deployed_profile_reference(session, service.inference_service_id)
        service.deployed_profile_snapshot_digest = "tree-" + "1" * 64
        edited = await deployed_profile_reference(session, service.inference_service_id)
        missing = await deployed_profile_reference(session, str(uuid.uuid4()))
    await engine.dispose()

    assert reference is not None
    assert reference.startswith(
        "official catalog (https://github.com/onprem-ai/deployment-catalog), revision "
        "40ce364046fd960ed2b35c5f6c3d6631ea817cec, nvidia-h200/inkling-2-mini-nvfp4, "
        "deployed with the catalog's files unchanged"
    )
    assert reference.endswith(
        "https://github.com/onprem-ai/deployment-catalog/tree/"
        "40ce364046fd960ed2b35c5f6c3d6631ea817cec/nvidia-h200/inkling-2-mini-nvfp4"
    )
    assert edited is not None and "deployed with files replaced at deploy" in edited
    assert missing is None


@pytest.mark.asyncio
async def test_a_node_report_gets_the_pinned_profile_and_the_release_when_it_arrives(
    tmp_path,
) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "ingest.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        await add_model_catalog(session, "official")
        service, _ = await add_desired_inference_service(
            session, inference_node_id, model_catalog_id="official"
        )
        service.model_catalog_revision_id = "40ce364046fd960ed2b35c5f6c3d6631ea817cec"
        await session.commit()
        error_report = pb.ErrorReport(
            error_report_id="0198c2f4-1c2d-7abc-8def-0123456789ac",
            plane=pb.ERROR_REPORT_PLANE_INFERENCE_NODE,
            domain="inference-services",
            operation="reconcile inference service replica",
            error=pb.ErrorDetail(
                code="inference-service-replica-gpu-out-of-memory",
                message="Not enough VRAM",
                retryable=True,
                context={"inference_node_release": "5.9.0"},
            ),
            involved_object_ids={"inference_service_id": service.inference_service_id},
            event_sequence=1,
            occurrence_count=1,
            package_state=pb.ERROR_REPORT_PACKAGE_STATE_AVAILABLE,
        )
        error_report.occurred_at.FromDatetime(datetime(2026, 11, 29, 22, 18, tzinfo=UTC))
        await record_error_report_from_inference_node(session, error_report, inference_node_id)
        await session.commit()
        stored = await get_error_report(session, error_report.error_report_id)
    await engine.dispose()

    context = stored.error.context
    assert context["control_plane_release"]
    assert context["inference_node_release"] == "5.9.0"
    assert "revision 40ce364046fd960ed2b35c5f6c3d6631ea817cec" in context[DEPLOYED_PROFILE]


def test_a_download_failure_holds_where_it_went_what_came_back_and_the_disk() -> None:
    """A weights download that fails: the copied text names the request's host and path, the
    response, the progress, the proxy and the disk, and the replicas that wait for it."""
    context = {
        "waiting_replicas": "b7441e42-01d7-4c29-beba-bfcc4b2107e9 (inference service 5f1c0b7e-3a4d-4c55-9d1e-2f7a8b9c0d11)",
        "download_source": "https://storage.example.invalid/weights/model-00001-of-00004.safetensors",
        "download_http_response": "HTTP 403: <Error><Code>AccessDenied</Code><Message>Request has expired</Message></Error>",
        "download_progress": "41.2 of 65.0 GiB, 2 of 4 files",
        "proxy_in_use": "no proxy is configured",
        "disk_space": "/var/lib/onprem-ai/model-weights: 512.0 GiB free, 23.8 GiB needed",
    }
    text, cropped = build_support_text(_report(context), None, "no stack trace")

    assert not cropped
    assert "## Download" in text
    assert (
        "- Where the failing request went: "
        "https://storage.example.invalid/weights/model-00001-of-00004.safetensors"
    ) in text
    assert "- Download progress at the failure: 41.2 of 65.0 GiB, 2 of 4 files" in text
    assert "- Proxy in use: no proxy is configured" in text
    assert "512.0 GiB free, 23.8 GiB needed" in text
    assert "- Replicas waiting for this download: b7441e42-01d7-4c29-beba-bfcc4b2107e9" in text
    # Each key is shown once, in its own section, never again under More context.
    assert text.count("Request has expired") == 1


def test_a_machine_that_ran_out_of_memory_says_so_with_its_figures() -> None:
    """An engine the kernel killed for lack of host RAM: the copied text shows what the cause
    was concluded from, the machine's RAM and swap and each replica's share, and the kernel's
    lines of a panic, near the top."""
    context = {
        "concluded_from": "exit code 137\nDocker reports no memory kill (it misses some)",
        "container_state": "exited, exit code 137, Docker reports no memory kill (it misses some)",
        "host_memory_at_failure": (
            "machine: 0.4 of 61.6 GiB available, swap 0.0 of 10.0 GiB free\n"
            "replica 25311acc-2b65-42ce-91a4-ffce01a98f13: resident 31.6 GiB"
        ),
        "previous_boot_kernel_lines": "Kernel panic - not syncing: Out of memory: system-wide panic_on_oom is enabled",
    }
    text, _ = build_support_text(_report(context), None, "no stack trace")

    assert text.index("What the cause was concluded from:") < text.index("## Engine error")
    assert "Host RAM and swap at the failure, and each replica's share:" in text
    assert "0.4 of 61.6 GiB available, swap 0.0 of 10.0 GiB free" in text
    assert "The kernel's out-of-memory lines of the boot that ended:" in text
    # Both come before the deployment details: they are the cause.
    assert text.index("0.4 of 61.6 GiB available") < text.index("## When and where")
    assert text.count("0.4 of 61.6 GiB available") == 1


def _fence_lines(text: str) -> list[str]:
    return [line for line in text.splitlines() if re.fullmatch(r"`{3,}", line)]


def test_every_value_at_its_maximum_keeps_every_section_and_closes_every_fence() -> None:
    """A report whose every evidence value is as long as a stored value may be: the short
    sections that say when, where, which versions and where the package is are never
    cropped away, the log gets what is left, and no fence is left open."""
    stored_value = 5000
    context = {
        key: f"{key} " + ("x" * 40 + "; ") * (stored_value // 42)
        for key in _SECTION_KEYS
    }
    context[LOG_OUTPUT] = "chatter line\n" * 3000 + "ValueError: the cause"
    context.update({f"extra_key_{index}": "y" * stored_value for index in range(3)})
    report = _report(context)
    report = report.model_copy(
        update={
            "package_state_reason": "z" * stored_value,
            "package_files": [
                ErrorReportPackageFileView(
                    path=f"containers/file-{index}.log",
                    byte_size=index,
                    description="d" * 200,
                )
                for index in range(60)
            ],
        }
    )

    text, cropped = build_support_text(report, "frame\n" * 5000, None)

    assert cropped
    assert len(text) <= SUPPORT_TEXT_MAX_CHARACTERS
    for heading in (
        "## What failed",
        "## When and where",
        "## Versions",
        "## Error report package",
        "## Stack trace",
    ):
        assert heading in text
    assert len(_fence_lines(text)) % 2 == 0
    # The log's newest line survives whatever the log had to give up.
    assert "ValueError: the cause" in text


def test_an_engine_error_line_is_cropped_like_every_other_value() -> None:
    context = _engine_failure_context()
    context["engine_error_line"] = "E" * 20_000
    context["image_reference"] = "I" * 20_000
    text, cropped = build_support_text(_report(context), None, None)
    assert cropped
    assert "E" * (CONTEXT_VALUE_MAX_CHARACTERS + 1) not in text
    assert "I" * (CONTEXT_VALUE_MAX_CHARACTERS + 1) not in text
    assert "## Error report package" in text
