"""The VRAM ledger: bookings, measurements, and what is free, per GPU.

Free VRAM subtracts, per replica, the larger of what it booked and what it is measured
using, and all memory used by other programs. These tests pin that arithmetic and the
reading of an engine's own memory flag, which is what holds an engine to its booking.
"""

import uuid

import pytest
import yaml

from control_plane.ai_deploy_compose import parse_compose_profile
from control_plane.gpu_memory_allocation import (
    GIB,
    deploy_writes_engine_memory_share,
    engine_gpu_memory_fraction,
    engine_memory_share,
    write_engine_memory_share,
    gib_words,
    gpu_services_without_memory_limit,
    gpu_vram_ledger,
    unlimited_gpu_memory_subject,
)
from control_plane.gpu_memory_allocation import _GpuAssignment, _service_memory_fraction
from control_plane.observed_progress import (
    InferenceServiceReplicaProgressSnapshot,
    ReplicaGpuMeasurement,
)
from tests.control_plane.catalog_test_support import DEPLOY_PROFILE_FIXTURES

NODE_ID = uuid.UUID(int=1)
TOTAL = 96 * GIB


def _assignment(replica_id: str, gpu_uuid: str, allocated_gib: int) -> _GpuAssignment:
    return _GpuAssignment(
        inference_service_replica_id=replica_id,
        inference_service_id=f"service-of-{replica_id}",
        inference_node_id=NODE_ID,
        gpu_uuid=gpu_uuid,
        vram_allocated_bytes=allocated_gib * GIB,
    )


def _progress(
    replica_id: str, gpu_uuid: str, used_gib: float, other_gib: float = 0
) -> InferenceServiceReplicaProgressSnapshot:
    return InferenceServiceReplicaProgressSnapshot(
        inference_service_replica_id=replica_id,
        progress_percent=100,
        status_message="",
        gpu_measurements_by_uuid={
            gpu_uuid: ReplicaGpuMeasurement(
                vram_used_bytes=int(used_gib * GIB),
                vram_used_by_other_processes_bytes=int(other_gib * GIB),
                sm_utilization_percent=0.0,
                memory_bandwidth_utilization_percent=0.0,
                encoder_utilization_percent=0.0,
                decoder_utilization_percent=0.0,
            )
        },
        observed_at="2026-09-28T00:00:00Z",
    )


def test_free_vram_takes_the_larger_of_booking_and_use_per_replica() -> None:
    """The proposal's example: A booked 40 and uses 10, B booked 40 and uses 60 on a
    96 GiB GPU. By bookings 16 GiB would look free and by use 26 GiB, but A grows back
    to 40 under load while B holds 60: nothing is free."""
    (entry,) = gpu_vram_ledger(
        gpu_uuids=["GPU-0"],
        total_vram_bytes_by_gpu_uuid={"GPU-0": TOTAL},
        assignments=[_assignment("a", "GPU-0", 40), _assignment("b", "GPU-0", 40)],
        replica_progress_by_id={
            "a": _progress("a", "GPU-0", 10),
            "b": _progress("b", "GPU-0", 60),
        },
        telemetry_used_vram_bytes_by_gpu_uuid={},
    ).values()
    assert entry.vram_allocated_bytes == 80 * GIB
    assert entry.vram_used_by_replicas_bytes == 70 * GIB
    assert entry.free_vram_bytes == -4 * GIB


def test_memory_other_programs_hold_is_subtracted() -> None:
    (entry,) = gpu_vram_ledger(
        gpu_uuids=["GPU-0"],
        total_vram_bytes_by_gpu_uuid={"GPU-0": TOTAL},
        assignments=[_assignment("a", "GPU-0", 40)],
        replica_progress_by_id={"a": _progress("a", "GPU-0", 10, other_gib=12)},
        telemetry_used_vram_bytes_by_gpu_uuid={},
    ).values()
    assert entry.vram_used_by_other_programs_bytes == 12 * GIB
    assert entry.free_vram_bytes == (96 - 40 - 12) * GIB


def test_an_unbooked_gpu_takes_its_whole_measured_use_as_other_programs() -> None:
    """Nothing on a GPU without bookings is the platform's, so whatever telemetry
    measures there is another program's."""
    ledger = gpu_vram_ledger(
        gpu_uuids=["GPU-0", "GPU-1"],
        total_vram_bytes_by_gpu_uuid={"GPU-0": TOTAL, "GPU-1": TOTAL},
        assignments=[_assignment("a", "GPU-1", 40)],
        replica_progress_by_id={},
        telemetry_used_vram_bytes_by_gpu_uuid={"GPU-0": 5 * GIB, "GPU-1": 30 * GIB},
    )
    assert ledger["GPU-0"].vram_used_by_other_programs_bytes == 5 * GIB
    assert ledger["GPU-0"].free_vram_bytes == 91 * GIB
    # A booked GPU's telemetry counts its replicas' own use too; it is not counted twice.
    assert ledger["GPU-1"].vram_used_by_other_programs_bytes is None
    assert ledger["GPU-1"].free_vram_bytes == 56 * GIB


def test_an_unmeasured_replica_counts_at_its_booking_and_says_it_is_unmeasured() -> None:
    (entry,) = gpu_vram_ledger(
        gpu_uuids=["GPU-0"],
        total_vram_bytes_by_gpu_uuid={"GPU-0": TOTAL},
        assignments=[_assignment("a", "GPU-0", 40)],
        replica_progress_by_id={},
        telemetry_used_vram_bytes_by_gpu_uuid={},
    ).values()
    (booking,) = entry.replica_bookings
    assert booking.vram_used_bytes is None
    assert entry.vram_used_by_replicas_bytes is None
    assert entry.free_vram_bytes == 56 * GIB


def test_a_gpu_of_unknown_size_has_no_free_figure() -> None:
    (entry,) = gpu_vram_ledger(
        gpu_uuids=["GPU-0"],
        total_vram_bytes_by_gpu_uuid={"GPU-0": None},
        assignments=[],
        replica_progress_by_id={},
        telemetry_used_vram_bytes_by_gpu_uuid={},
    ).values()
    assert entry.total_vram_bytes is None
    assert entry.free_vram_bytes is None


def _compose(command: str = "", environment: str = "", gpus: bool = True) -> str:
    devices = (
        "    deploy:\n      resources:\n        reservations:\n          devices:\n"
        "            - driver: nvidia\n              count: 1\n              capabilities: [gpu]\n"
        if gpus
        else ""
    )
    return (
        "services:\n  inference:\n"
        '    image: "vllm/vllm-openai:v1@sha256:' + "2c" * 32 + '"\n'
        + command
        + environment
        + devices
    )


@pytest.mark.parametrize(
    ("command", "environment", "expected"),
    [
        # vLLM's list form.
        ('    command: ["serve", "--gpu-memory-utilization", "0.88"]\n', "", 0.88),
        # The = form.
        ('    command: ["serve", "--gpu-memory-utilization=0.5"]\n', "", 0.5),
        # SGLang inside a shell script item; the last flag given is the one that holds.
        (
            '    command: ["bash", "-c", "python3 -m sglang.launch_server '
            '--mem-fraction-static 0.62 --context-length 1 --mem-fraction-static 0.85"]\n',
            "",
            0.85,
        ),
        # An image that reads the fraction from its environment.
        ('    command: ["/serve.sh"]\n', '    environment:\n      GPU_MEMORY_UTILIZATION: "0.95"\n', 0.95),
        # A PyTorch engine held by its allocator (PyTorch 2.10+), beside other options,
        # under either name of the variable.
        (
            '    command: ["/serve.sh"]\n',
            '    environment:\n      PYTORCH_CUDA_ALLOC_CONF: "expandable_segments:True,per_process_memory_fraction:0.4"\n',
            0.4,
        ),
        (
            '    command: ["/serve.sh"]\n',
            '    environment:\n      PYTORCH_ALLOC_CONF: "per_process_memory_fraction:0.25"\n',
            0.25,
        ),
        # The allocator variable without the option holds nothing.
        (
            '    command: ["/serve.sh"]\n',
            '    environment:\n      PYTORCH_CUDA_ALLOC_CONF: "expandable_segments:True"\n',
            None,
        ),
        # No flag at all: nothing holds the engine to its booking.
        ('    command: ["llama-server", "-ngl", "999"]\n', "", None),
        # A value that is not a number (a shell variable) holds it to nothing either.
        ('    command: ["bash", "-c", "vllm serve --gpu-memory-utilization $$UTIL"]\n', "", None),
        # The setting as a key of a YAML config file the script writes for the engine.
        (
            '    command: ["bash", "-c", "cat > /tmp/c.yaml << EOF\\n'
            'max-num-seqs: 32\\n  gpu-memory-utilization: 0.09\\nEOF\\n'
            'exec server --backend_config /tmp/c.yaml"]\n',
            "",
            0.09,
        ),
        # A key spelled inside a line is not a config file's key: not read.
        ('    command: ["bash", "-c", "echo gpu-memory-utilization: 0.5"]\n', "", None),
    ],
)
def test_the_engine_memory_fraction_is_read_from_the_flag_that_holds(
    command: str, environment: str, expected: float | None
) -> None:
    compose = parse_compose_profile(_compose(command, environment).encode(), "test compose")
    assert engine_gpu_memory_fraction(compose) == expected


def test_a_service_without_gpus_does_not_count_toward_the_share() -> None:
    compose = parse_compose_profile(
        _compose('    command: ["serve", "--gpu-memory-utilization", "0.5"]\n', gpus=False).encode(),
        "test compose",
    )
    assert engine_gpu_memory_fraction(compose) is None


_TWO_GPU_SERVICES = (
    "services:\n"
    "  pipeline:\n"
    '    image: "paddle/pipeline:v1@sha256:' + "3d" * 32 + '"\n'
    '    command: ["paddlex", "--serve"]\n'
    "    deploy:\n      resources:\n        reservations:\n          devices:\n"
    "            - driver: nvidia\n              count: 1\n              capabilities: [gpu]\n"
    "  vlm:\n"
    '    image: "vllm/vllm-openai:v1@sha256:' + "2c" * 32 + '"\n'
    '    command: ["vllm", "serve", "--gpu-memory-utilization", "0.09"]\n'
    "    deploy:\n      resources:\n        reservations:\n          devices:\n"
    "            - driver: nvidia\n              count: 1\n              capabilities: [gpu]\n"
)


def test_one_gpu_service_without_a_flag_leaves_the_replica_held_to_nothing() -> None:
    """A capped neighbour does not cap a service that sets no flag: the replica as a
    whole may take any amount, and the service that sets none is the one named."""
    compose = parse_compose_profile(_TWO_GPU_SERVICES.encode(), "test compose")
    assert engine_gpu_memory_fraction(compose) is None
    assert gpu_services_without_memory_limit(compose) == ["pipeline"]
    assert unlimited_gpu_memory_subject(compose, None) == "In this model, the pipeline container"
    assert (
        unlimited_gpu_memory_subject(compose, "replica 1 on gpu-node-1")
        == "In replica 1 on gpu-node-1, the pipeline container"
    )


def test_every_gpu_service_with_a_flag_adds_up_and_names_nobody() -> None:
    compose = parse_compose_profile(
        _TWO_GPU_SERVICES.replace(
            '["paddlex", "--serve"]', '["serve", "--mem-fraction-static", "0.05"]'
        ).encode(),
        "test compose",
    )
    assert engine_gpu_memory_fraction(compose) == pytest.approx(0.14)
    assert gpu_services_without_memory_limit(compose) == []
    assert unlimited_gpu_memory_subject(compose, None) is None


def test_a_single_gpu_service_without_a_flag_is_spoken_of_as_the_engine() -> None:
    compose = parse_compose_profile(
        _compose('    command: ["llama-server", "-ngl", "999"]\n').encode(), "test compose"
    )
    assert unlimited_gpu_memory_subject(compose, None) == "This model's engine"
    assert unlimited_gpu_memory_subject(compose, "replica 1") == "The engine of replica 1"


@pytest.mark.parametrize("deploy_profile_dir", ["paddleocr-vl", "paddleocr-vl-1p6"])
def test_the_shipped_paddleocr_profiles_name_their_unlimited_pipeline(
    deploy_profile_dir: str,
) -> None:
    """The sidecar's vLLM is held by a key of the config file its script writes; the
    pipeline container's layout models are held by nothing, and it is the one named."""
    shipped = DEPLOY_PROFILE_FIXTURES / "rtx6k" / deploy_profile_dir
    compose = parse_compose_profile((shipped / "compose.yaml").read_bytes(), deploy_profile_dir)
    assert _service_memory_fraction(compose.services["vlm"]) == 0.09
    assert gpu_services_without_memory_limit(compose) == ["pipeline"]


def test_gib_words_read_as_an_operator_reads_them() -> None:
    assert gib_words(84 * GIB) == "84 GiB"
    assert gib_words(int(81.3 * GIB)) == "81.3 GiB"


# -- the share the deploy writes (#101) ----------------------------------------------------


def _mapping(command: str = "", environment: str = "") -> dict:
    return yaml.safe_load(_compose(command, environment))


@pytest.mark.parametrize(
    ("command", "environment", "service_after"),
    [
        # vLLM's flag and its value as two list items.
        (
            '    command: ["serve", "--gpu-memory-utilization", "0.88"]\n',
            "",
            {"command": ["serve", "--gpu-memory-utilization", "0.8787"]},
        ),
        # Joined.
        (
            '    command: ["serve", "--gpu-memory-utilization=0.5"]\n',
            "",
            {"command": ["serve", "--gpu-memory-utilization=0.8787"]},
        ),
        # Repeated: every one is written, so the last one, which holds, says the same.
        (
            '    command: ["serve", "--gpu-memory-utilization", "0.5", "--gpu-memory-utilization", "0.6"]\n',
            "",
            {"command": ["serve", "--gpu-memory-utilization", "0.8787", "--gpu-memory-utilization", "0.8787"]},
        ),
        # The environment variable images wrapping vLLM read.
        (
            '    command: ["/serve.sh"]\n',
            '    environment:\n      GPU_MEMORY_UTILIZATION: "0.95"\n',
            {"environment": {"GPU_MEMORY_UTILIZATION": "0.8787"}},
        ),
        # Inside a script: only the number changes, the script around it stays.
        (
            '    command: ["bash", "-c", "python3 -m vllm.entrypoints.openai.api_server \\\\\\n'
            '  --gpu-memory-utilization 0.88 \\\\\\n  --port 8080"]\n',
            "",
            {"command": ["bash", "-c", "python3 -m vllm.entrypoints.openai.api_server \\\n"
                         "  --gpu-memory-utilization 0.8787 \\\n  --port 8080"]},
        ),
        # The = form inside a script.
        (
            '    command: ["bash", "-c", "vllm serve /m --gpu-memory-utilization=0.5 --port 8080"]\n',
            "",
            {"command": ["bash", "-c", "vllm serve /m --gpu-memory-utilization=0.8787 --port 8080"]},
        ),
        # A config file's key a script writes for the engine.
        (
            '    command: ["bash", "-c", "cat > /tmp/c.yaml << EOF\\nmax-num-seqs: 32\\n'
            '  gpu-memory-utilization: 0.09\\nEOF\\nexec server --backend_config /tmp/c.yaml"]\n',
            "",
            {"command": ["bash", "-c", "cat > /tmp/c.yaml << EOF\nmax-num-seqs: 32\n"
                         "  gpu-memory-utilization: 0.8787\nEOF\nexec server --backend_config /tmp/c.yaml"]},
        ),
        # PyTorch's share, beside the other allocator options, which stay.
        (
            '    command: ["/serve.sh"]\n',
            '    environment:\n      PYTORCH_CUDA_ALLOC_CONF: "expandable_segments:True,per_process_memory_fraction:0.5"\n',
            {"environment": {"PYTORCH_CUDA_ALLOC_CONF": "expandable_segments:True,per_process_memory_fraction:0.8787"}},
        ),
    ],
)
def test_the_deploy_writes_the_share_into_every_setting_of_the_engine(
    command: str, environment: str, service_after: dict
) -> None:
    compose = _mapping(command, environment)
    # An RTX PRO 6000 Blackwell as its driver reports it (102,641,958,912 bytes), an
    # 84 GiB engine booking.
    share = engine_memory_share(84 * GIB, 102_641_958_912)

    assert share == 0.8787
    assert write_engine_memory_share(compose, share) is True
    for field, value in service_after.items():
        assert compose["services"]["inference"][field] == value


@pytest.mark.parametrize(
    ("command", "why"),
    [
        ('    command: ["serve", "--mem-fraction-static", "0.83"]\n', "SGLang's share is of the memory free at its start"),
        (
            '    command: ["serve", "--gpu-memory-utilization", "0.5", "--mem-fraction-static", "0.8"]\n',
            "a SGLang flag beside vLLM's leaves the whole service as written",
        ),
        ('    command: ["llama-server", "-ngl", "999"]\n', "no flag to write"),
    ],
)
def test_the_deploy_leaves_a_share_it_does_not_write_as_written(command: str, why: str) -> None:
    compose = _mapping(command)
    before = yaml.safe_dump(compose)

    assert deploy_writes_engine_memory_share(compose) is False, why
    assert write_engine_memory_share(compose, 0.5) is False
    assert yaml.safe_dump(compose) == before


def test_the_deploy_leaves_the_shares_of_several_gpu_services_as_written() -> None:
    """How the booking divides between two GPU-using services is the profile author's."""
    compose = yaml.safe_load(
        _TWO_GPU_SERVICES.replace('["paddlex", "--serve"]', '["serve", "--gpu-memory-utilization", "0.05"]')
    )
    assert deploy_writes_engine_memory_share(compose) is False


def test_the_share_is_rounded_down_so_the_engine_is_never_told_more_than_its_booking() -> None:
    total = 96 * GIB
    share = engine_memory_share(40 * GIB + 1, total)
    assert share * total <= 40 * GIB + 1
    assert (40 * GIB) - share * total < total / 10_000
