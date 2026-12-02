"""Deploy profile file replacements: the operator's edit of a catalog profile at deploy.

A catalog's deploy profile is the template a deploy starts from. The deploy request may
replace whole files of it (``deploy_profile_file_replacements``); the edited directory
is what the inference service runs, stored as its deployed profile snapshot
(control_plane.deployed_profile_snapshots), and every replica's deployment plan is
rendered from it. The catalog is never written.

Two kinds of edit are told apart, because they need different rights:

- A change of the two GPU memory bookings in the marker
  (``hardware.gpu.memory_bytes_per_device`` and
  ``runtime.engine_memory_booking_bytes_per_device``) and nothing else is the operator
  choosing how much of a GPU the service takes: the deploy's own permission covers it.
- Any other change authors what runs (an image, a command, a weight source), which is
  what editing a catalog allows: it needs ``model-catalog:write`` as well.

``edit_gpu_memory_bookings`` makes the first kind of edit for a chosen amount without
rewriting the file: it replaces the two values' characters where the YAML parser found
them, so comments, key order and layout stay byte for byte.
"""

from typing import Any

import yaml
from pydantic import BaseModel, ConfigDict, Field

#: The longest relative path a replacement may name: the deploy profile file index's own.
MAX_REPLACEMENT_PATH_LENGTH = 512

#: The marker keys of the two GPU memory bookings, as (mapping path, key).
GPU_MEMORY_BOOKING_KEYS: tuple[tuple[tuple[str, ...], str], ...] = (
    (("hardware", "gpu"), "memory_bytes_per_device"),
    (("runtime",), "engine_memory_booking_bytes_per_device"),
)


class DeployProfileFileReplacementError(Exception):
    """A replacement cannot be applied; the message is the complete reason and the fix."""


class DeployProfileFileReplacement(BaseModel):
    """One whole file of a deploy profile, replaced for one inference service."""

    model_config = ConfigDict(extra="forbid", strict=True)

    relative_path: str = Field(
        min_length=1,
        max_length=MAX_REPLACEMENT_PATH_LENGTH,
        description=(
            "The file's path inside the deploy profile's directory, such as ai-deploy.yaml, "
            "compose.yaml or container-files/start.sh. It must name a file the profile "
            "already holds: a replacement never adds a file."
        ),
    )
    content: str = Field(
        description=(
            "The file's complete new text, UTF-8. It replaces the whole file; it is not a "
            "patch. A profile file holds no secret: secrets belong in env files."
        ),
    )


def apply_deploy_profile_file_replacements(
    profile_files: dict[str, bytes],
    replacements: list[DeployProfileFileReplacement],
    *,
    where: str,
) -> dict[str, bytes]:
    """The profile's files with the replacements applied, by profile-relative path.

    Refused with the reason when a path is named twice, names no file of the profile, or
    names a file that is not UTF-8 text (a replacement is text).
    """
    replaced: dict[str, bytes] = dict(profile_files)
    seen: set[str] = set()
    for replacement in replacements:
        path = replacement.relative_path
        if path in seen:
            raise DeployProfileFileReplacementError(
                f"{where}: the file replacements name {path!r} twice. Send each file once."
            )
        seen.add(path)
        original = profile_files.get(path)
        if original is None:
            known = ", ".join(sorted(profile_files)[:20])
            raise DeployProfileFileReplacementError(
                f"{where} holds no file {path!r}, so it cannot be replaced: a replacement "
                f"never adds a file. Name one of the profile's files: {known}."
            )
        try:
            original.decode("utf-8")
        except UnicodeDecodeError as exc:
            raise DeployProfileFileReplacementError(
                f"{where}: the file {path!r} is not UTF-8 text ({exc}), so it cannot be "
                "replaced with text. Change it in a catalog instead."
            ) from exc
        replaced[path] = replacement.content.encode("utf-8")
    return replaced


def _without_gpu_memory_bookings(document: Any) -> Any:
    """The parsed marker with the two GPU memory bookings removed, for comparing."""
    if not isinstance(document, dict):
        return document
    stripped: dict[Any, Any] = dict(document)
    for mapping_path, key in GPU_MEMORY_BOOKING_KEYS:
        parent: Any = stripped
        for name in mapping_path:
            child = parent.get(name) if isinstance(parent, dict) else None
            if not isinstance(child, dict):
                parent = None
                break
            child_copy = dict(child)
            parent[name] = child_copy
            parent = child_copy
        if isinstance(parent, dict):
            parent.pop(key, None)
    return stripped


def changes_only_gpu_memory_bookings(
    template_files: dict[str, bytes], edited_files: dict[str, bytes], marker_file_name: str
) -> bool:
    """Whether the edited profile differs from its template in the marker's two GPU
    memory bookings at most: every other file byte for byte the same, and the marker the
    same once both bookings are left out of both sides."""
    if template_files.keys() != edited_files.keys():
        return False
    for path, content in edited_files.items():
        if path != marker_file_name and content != template_files[path]:
            return False
    template_marker = template_files[marker_file_name]
    edited_marker = edited_files[marker_file_name]
    if template_marker == edited_marker:
        return True
    try:
        template_document = yaml.safe_load(template_marker)
        edited_document = yaml.safe_load(edited_marker)
    except yaml.YAMLError:
        # An edited marker that does not parse is not a booking change; the profile
        # check refuses it with the parser's reason.
        return False
    return _without_gpu_memory_bookings(template_document) == _without_gpu_memory_bookings(
        edited_document
    )


def _scalar_node(root: yaml.Node, mapping_path: tuple[str, ...], key: str) -> yaml.ScalarNode | None:
    """The scalar node under ``mapping_path`` / ``key``, or None when it is absent."""
    node: yaml.Node | None = root
    for name in (*mapping_path, key):
        if not isinstance(node, yaml.MappingNode):
            return None
        node = next(
            (
                value
                for key_node, value in node.value
                if isinstance(key_node, yaml.ScalarNode) and key_node.value == name
            ),
            None,
        )
        if node is None:
            return None
    return node if isinstance(node, yaml.ScalarNode) else None


def _integer_of(node: yaml.ScalarNode, name: str, where: str) -> int:
    try:
        return int(node.value)
    except ValueError as exc:
        raise DeployProfileFileReplacementError(
            f"{where}: {name} is {node.value!r}, not a number of bytes, so the amount "
            "cannot be changed here. Change it in the YAML instead."
        ) from exc


class GpuMemoryBookingEdit(BaseModel):
    """A marker with its GPU memory bookings set for a chosen amount."""

    model_config = ConfigDict(extra="forbid", strict=True)

    marker_bytes: bytes
    memory_bytes_per_device: int
    # None when the marker states no engine booking: the engine is then held to the
    # hardware booking.
    engine_memory_booking_bytes_per_device: int | None


def edit_gpu_memory_bookings(
    marker_bytes: bytes, memory_bytes_per_device: int, *, where: str
) -> GpuMemoryBookingEdit:
    """The marker with ``hardware.gpu.memory_bytes_per_device`` set to the chosen amount,
    and ``runtime.engine_memory_booking_bytes_per_device`` (when the marker states one)
    moved by the same difference, so the margin the profile keeps between what the engine
    is told and what the replica holds stays as its author measured it.

    Only the two values' characters change. Refused with the reason when the marker does
    not parse, states no hardware booking, or the engine booking would not stay above
    zero.
    """
    try:
        text = marker_bytes.decode("utf-8")
        root = yaml.compose(text)
    except (UnicodeDecodeError, yaml.YAMLError) as exc:
        raise DeployProfileFileReplacementError(
            f"{where}: the marker cannot be read ({exc}). Fix it in the YAML first."
        ) from exc
    if root is None:
        raise DeployProfileFileReplacementError(f"{where}: the marker is empty.")
    (hardware_path, hardware_key), (engine_path, engine_key) = GPU_MEMORY_BOOKING_KEYS
    hardware_node = _scalar_node(root, hardware_path, hardware_key)
    if hardware_node is None:
        raise DeployProfileFileReplacementError(
            f"{where}: the marker states no hardware.gpu.memory_bytes_per_device, so there "
            "is no GPU memory booking to change. Add one in the YAML."
        )
    engine_node = _scalar_node(root, engine_path, engine_key)
    difference = memory_bytes_per_device - _integer_of(hardware_node, hardware_key, where)
    engine_bytes: int | None = None
    edits: list[tuple[yaml.ScalarNode, int]] = [(hardware_node, memory_bytes_per_device)]
    if engine_node is not None:
        engine_bytes = _integer_of(engine_node, engine_key, where) + difference
        if engine_bytes <= 0:
            raise DeployProfileFileReplacementError(
                f"{where}: {memory_bytes_per_device} bytes leaves the engine nothing once "
                "the margin the profile keeps for the engine's own buffers is taken. "
                "Choose a larger amount."
            )
        edits.append((engine_node, engine_bytes))
    # Splice from the end of the text, so an earlier edit does not move a later offset.
    for node, value in sorted(edits, key=lambda edit: edit[0].start_mark.index, reverse=True):
        text = text[: node.start_mark.index] + str(value) + text[node.end_mark.index :]
    return GpuMemoryBookingEdit(
        marker_bytes=text.encode("utf-8"),
        memory_bytes_per_device=memory_bytes_per_device,
        engine_memory_booking_bytes_per_device=engine_bytes,
    )
