"""Deploy profile file replacements: applying them, telling a GPU memory booking change
from authoring, and setting the bookings for a chosen amount without rewriting the file."""

import pytest
import yaml

from control_plane.deploy_profile_file_replacements import (
    DeployProfileFileReplacement,
    DeployProfileFileReplacementError,
    apply_deploy_profile_file_replacements,
    changes_only_gpu_memory_bookings,
    edit_gpu_memory_bookings,
)

GIB = 1 << 30
WHERE = "Deploy profile '___probe___/model'"

MARKER = """# ___probe___ profile: comments and layout must survive an edit
hardware:
  gpu:
    product: nvidia-rtx-pro-6000-blackwell
    memory_bytes_per_device: 94489280512   # hardware booking: 88 GiB
runtime:
  engine: vllm
  engine_memory_booking_bytes_per_device: 90194313216   # engine booking: 84 GiB
  compose: compose.yaml
"""
COMPOSE = "services:\n  inference:\n    image: ___probe___\n"
FILES = {"ai-deploy.yaml": MARKER.encode(), "compose.yaml": COMPOSE.encode()}


def _replace(path: str, content: str) -> DeployProfileFileReplacement:
    return DeployProfileFileReplacement(relative_path=path, content=content)


def test_a_replacement_swaps_the_whole_file_and_leaves_the_others() -> None:
    edited = apply_deploy_profile_file_replacements(
        FILES, [_replace("compose.yaml", "services: {}\n")], where=WHERE
    )
    assert edited == {"ai-deploy.yaml": MARKER.encode(), "compose.yaml": b"services: {}\n"}
    assert FILES["compose.yaml"] == COMPOSE.encode()  # the template is not changed


def test_a_path_the_profile_does_not_hold_is_refused_with_the_files_it_does() -> None:
    with pytest.raises(DeployProfileFileReplacementError) as raised:
        apply_deploy_profile_file_replacements(
            FILES, [_replace("container-files/new.sh", "echo")], where=WHERE
        )
    message = str(raised.value)
    assert "'container-files/new.sh'" in message
    assert "never adds a file" in message
    assert "ai-deploy.yaml, compose.yaml" in message


def test_a_path_named_twice_is_refused() -> None:
    with pytest.raises(DeployProfileFileReplacementError, match="twice"):
        apply_deploy_profile_file_replacements(
            FILES, [_replace("compose.yaml", "a"), _replace("compose.yaml", "b")], where=WHERE
        )


def test_a_file_that_is_not_text_cannot_be_replaced_with_text() -> None:
    with pytest.raises(DeployProfileFileReplacementError, match="not UTF-8 text"):
        apply_deploy_profile_file_replacements(
            {**FILES, "logo.png": b"\x89PNG\xff\xfe"}, [_replace("logo.png", "x")], where=WHERE
        )


def test_the_booking_edit_changes_only_the_two_values_and_keeps_the_margin() -> None:
    edit = edit_gpu_memory_bookings(MARKER.encode(), 40 * GIB, where=WHERE)

    # 88 GiB booked, 84 GiB told: 4 GiB of margin, kept at the new amount.
    assert edit.memory_bytes_per_device == 40 * GIB
    assert edit.engine_memory_booking_bytes_per_device == 36 * GIB
    expected = MARKER.replace("94489280512", str(40 * GIB)).replace(
        "90194313216", str(36 * GIB)
    )
    assert edit.marker_bytes.decode() == expected  # comments and layout byte for byte
    document = yaml.safe_load(edit.marker_bytes)
    assert document["hardware"]["gpu"]["memory_bytes_per_device"] == 40 * GIB


def test_a_marker_without_an_engine_booking_changes_only_the_hardware_booking() -> None:
    marker = MARKER.replace(
        "  engine_memory_booking_bytes_per_device: 90194313216   # engine booking: 84 GiB\n", ""
    )
    edit = edit_gpu_memory_bookings(marker.encode(), 40 * GIB, where=WHERE)
    assert edit.engine_memory_booking_bytes_per_device is None
    assert edit.marker_bytes.decode() == marker.replace("94489280512", str(40 * GIB))


def test_an_amount_below_the_engine_margin_is_refused_with_the_next_step() -> None:
    with pytest.raises(DeployProfileFileReplacementError, match="Choose a larger amount"):
        edit_gpu_memory_bookings(MARKER.encode(), 2 * GIB, where=WHERE)


def test_a_marker_without_a_hardware_booking_names_what_to_add() -> None:
    with pytest.raises(DeployProfileFileReplacementError, match="memory_bytes_per_device"):
        edit_gpu_memory_bookings(b"runtime:\n  engine: vllm\n", 40 * GIB, where=WHERE)


def test_a_booking_edit_is_only_a_booking_change() -> None:
    edit = edit_gpu_memory_bookings(MARKER.encode(), 40 * GIB, where=WHERE)
    edited = {**FILES, "ai-deploy.yaml": edit.marker_bytes}
    assert changes_only_gpu_memory_bookings(FILES, edited, "ai-deploy.yaml")
    assert changes_only_gpu_memory_bookings(FILES, FILES, "ai-deploy.yaml")


@pytest.mark.parametrize(
    "path, content",
    [
        ("compose.yaml", "services:\n  inference:\n    image: ___probe___-other\n"),
        ("ai-deploy.yaml", MARKER.replace("engine: vllm", "engine: sglang")),
        ("ai-deploy.yaml", "hardware: [unclosed\n"),
    ],
    ids=["another-file", "another-marker-field", "unparsable-marker"],
)
def test_any_other_change_is_authoring(path: str, content: str) -> None:
    edited = apply_deploy_profile_file_replacements(FILES, [_replace(path, content)], where=WHERE)
    assert not changes_only_gpu_memory_bookings(FILES, edited, "ai-deploy.yaml")
