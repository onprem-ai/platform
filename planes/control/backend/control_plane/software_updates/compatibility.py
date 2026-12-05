"""Whether an inference node and this control plane work together: compared by major
version, the rule in docs/architecture/inference-mesh-connectivity.md (Version
compatibility).

- Same major: compatible, whatever the minor and patch.
- The node's major is older: it connects in the ``update_required`` state. Its models
  keep running and serving; the control plane sends it no desired state but the
  software update pin, and only once an operator requested the update.
- The node's major is newer: the control plane refuses the connection with the reason
  and the next step (update the control plane). An operator action resolves it, so it
  is an expected error and writes no error report.

Both versions are parsed through the release vocabulary (``ReleaseVersion``), never
compared as strings. A development build reports the stamp ``dev/build-version.sh``
makes (``X.Y.Z-dirty`` or ``X.Y.Z-<commit>``), whose ``X.Y.Z`` is the release it was
built from; its major is that release's. A version that is neither cannot be judged and
is treated as compatible, with the reason logged: refusing it would lock out every
development checkout, and nothing an operator does would change the verdict.
"""

import logging
import re
from enum import StrEnum

from control_plane.software_updates.release_version import ReleaseVersion
from control_plane.software_updates.update_api import GetNextUpdateAnswer

logger = logging.getLogger("uvicorn.error")

#: The development stamp dev/build-version.sh puts on a working tree's build.
_DEVELOPMENT_BUILD_STAMP = re.compile(r"^(\d+\.\d+\.\d+)-(?:dirty|[0-9a-f]{7,40})$")

#: The refusal a node of a newer major version gets: its lowercase code (the session
#: row's end_error_code, logs) and, derived from it, the refusal reason the node reads
#: (CONTROL_PLANE_UPDATE_REQUIRED, contracts/management.md "Refusals").
CONTROL_PLANE_UPDATE_REQUIRED_CODE = "control-plane-update-required"

#: Why the session of a refused newer node ended (inference_node_sessions.end_reason).
CONTROL_PLANE_UPDATE_REQUIRED_END_REASON = "control_plane_update_required"


class VersionCompatibility(StrEnum):
    """The verdict of comparing an inference node's major version with this control
    plane's."""

    COMPATIBLE = "compatible"
    UPDATE_REQUIRED = "update_required"
    CONTROL_PLANE_UPDATE_REQUIRED = "control_plane_update_required"


def release_of_build(version: str) -> ReleaseVersion | None:
    """The release a reported version names: the version itself in the release
    vocabulary, or the release a development build stamp was built from; None when it
    is neither."""
    try:
        return ReleaseVersion(exact=version)
    except ValueError:
        pass
    stamp = _DEVELOPMENT_BUILD_STAMP.fullmatch(version.strip())
    if stamp is None:
        return None
    return ReleaseVersion(exact=stamp.group(1))


def runs_release(reported_version: str, release: str) -> bool:
    """Whether an inference node that reports ``reported_version`` runs ``release``, the
    exact spelling a software update pin names: the reported version names that release
    exactly, or is a development build of it. A release candidate is its own release
    (3.1.0-rc.2 is not 3.1.0), and a version that names no release runs none."""
    running = release_of_build(reported_version)
    return running is not None and running.exact == release


def judge_version_compatibility(
    inference_node_version: str, control_plane_version: str
) -> VersionCompatibility:
    """Compare the two majors; a version that names no release is not judged."""
    inference_node_release = release_of_build(inference_node_version)
    control_plane_release = release_of_build(control_plane_version)
    if inference_node_release is None or control_plane_release is None:
        logger.warning(
            "The versions of an inference node (%r) and this control plane (%r) cannot "
            "be compared, because %s is not a release version (X.Y.Z or X.Y.Z-rc.N) or a "
            "development build stamp; the node is treated as compatible",
            inference_node_version,
            control_plane_version,
            "the node's" if inference_node_release is None else "the control plane's",
        )
        return VersionCompatibility.COMPATIBLE
    node_major = inference_node_release.base_tuple[0]
    control_plane_major = control_plane_release.base_tuple[0]
    if node_major < control_plane_major:
        return VersionCompatibility.UPDATE_REQUIRED
    if node_major > control_plane_major:
        return VersionCompatibility.CONTROL_PLANE_UPDATE_REQUIRED
    return VersionCompatibility.COMPATIBLE


#: Where an operator starts an inference node's software update.
SOFTWARE_UPDATE_NEXT_STEP = (
    "Update it from Servers: open the node's menu and choose Software update"
)


def update_required_reason(
    display_name: str,
    inference_node_version: str,
    control_plane_version: str,
    update_target: ReleaseVersion | None,
    refusal: str | None,
) -> str:
    """What an operator reads about an inference node in the ``update_required``
    state: what happened, why, and the next step.

    ``refusal`` is the release server's reason when it says the node is reinstalled:
    its sentence replaces the software update step. The decision is the release
    server's; this function only words it.
    """
    situation = (
        f"Update required: inference node {display_name} runs {inference_node_version}, "
        f"which is too old for this control plane ({control_plane_version}). Its models "
        "keep running and serving, but the control plane changes nothing on it until it "
        "is updated."
    )
    if refusal is not None:
        return f"{situation} {refusal}"
    target = f" to {update_target.exact}" if update_target is not None else ""
    return f"{situation} {SOFTWARE_UPDATE_NEXT_STEP}{target}."


def update_required_refusal(
    inference_node_id: str,
    control_plane_version: str,
    answer: GetNextUpdateAnswer | None,
) -> tuple[ReleaseVersion | None, str | None]:
    """The update target of a node in the update_required state and, when the release
    server says it is reinstalled, its reason, for the Servers card.

    The target is this control plane's own release. The answer is the one this instance
    read last (``latest_next_update_answer``); before any read there is no reason. The
    Updates page and the update request always ask the release server, so they act on
    its current answer.
    """
    target = release_of_build(control_plane_version)
    if target is None or answer is None:
        return target, None
    entry = answer.inference_node(inference_node_id)
    if entry is None or entry.known_update_method != "reinstall":
        return target, None
    if entry.reason is not None:
        return target, entry.reason.message
    # A reinstall without the release server's reason still names the way.
    return target, (
        "It is reinstalled, not updated from here: run the install command from Servers, "
        "Add Inference Node on that machine."
    )


def control_plane_update_required_message(
    display_name: str, inference_node_version: str, control_plane_version: str
) -> str:
    """What the operator reads, on the Servers page and in the node's log, when an
    inference node of a newer major version tried to connect."""
    return (
        f"Inference node {display_name} runs {inference_node_version}, which is newer than "
        f"this control plane ({control_plane_version}), so the control plane cannot work "
        "with it and refused its connection. Update the control plane under Updates; the "
        "node keeps trying and connects on its own once the control plane is updated. "
        "Its models keep running meanwhile."
    )
