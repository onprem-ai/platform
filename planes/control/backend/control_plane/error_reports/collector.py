"""Stage 2: the collector, in its own short-lived process (docs/architecture/error-reports.md, "Capture in two stages").

It reads the scratch directory and adds everything that needs I/O or another system: the
database-sourced entries of the timeline, the state snapshot, and -- for a report that
involves an inference node -- that node's last fifteen minutes from VictoriaMetrics, which
lives on this plane. Then it completes the manifest, stores every package file in object
storage, marks the row AVAILABLE and evicts old packages until the plane is under its cap.

It is a separate process, so it builds its own package store from the environment it was
started with rather than inheriting one (docs/architecture/error-reports.md, "Storage on the control plane").

It runs where its crash cannot reach anything else, so it is allowed to be the code that
talks to systems that may be broken. It still keeps every reason: a step that fails means
its file is absent from the package and the manifest carries a zero-byte entry whose
description says why, never a silent gap. Code that unpacks a package therefore treats a
zero-byte entry as "this is why it is not here", not as a file to open.

Blocking work is allowed here -- this process exists to be expendable -- but it is still
offloaded, because the one event loop in it also drives the database and HTTP clients.
"""

import asyncio
import json
import logging
import uuid
from datetime import UTC, datetime, timedelta
from pathlib import Path

from google.protobuf.json_format import MessageToJson
from sqlalchemy import or_, select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker, create_async_engine

from control_plane.config import settings
from control_plane.error_reports.domain import (
    API_GATEWAY_PLANE,
    CONTROL_PLANE_PLANE,
    ErrorReportPackageFileView,
    ErrorReportRecord,
    PackageState,
    TimelineEntry,
    error_report_to_protobuf,
)
from control_plane.error_reports.scratch import (
    create_scratch_directory,
    remove_scratch_directory,
    write_scratch_file,
)
from control_plane.error_reports.store import (
    get_error_report_record,
    mark_available,
    mark_evicted,
    mark_partial,
    packages_over_cap,
    read_control_plane_package_cap_bytes,
    record_package_files,
)
from control_plane.models import (
    ControlPlaneAuditLogRow,
    DesiredInferenceServiceRow,
    InferenceNodeRow,
    InferenceNodeSessionRow,
    ObservedInferenceServiceReplicaEventRow,
    ObservedInferenceServiceReplicaStatusRow,
)
from control_plane.log_expectations import log_expected_exception
from control_plane.outbound_http import internal_service_http_client
from control_plane.package_store import PackageStore, PackageStoreError, build_package_store
from control_plane.redaction import redact_text, redact_value
from control_plane.stored_moments import as_utc

logger = logging.getLogger("uvicorn.error")

RING_WINDOW_SECONDS = 900
PACKAGE_MAXIMUM_BYTES = 200 * (1 << 20)
METRICS_EXPORT_TIMEOUT_SECONDS = 10.0
METRICS_ERROR_DETAIL_MAXIMUM_CHARACTERS = 500

MANIFEST_FILENAME = "manifest.json"
TIMELINE_FILENAME = "timeline.json"

PACKAGE_FILE_DESCRIPTIONS = {
    MANIFEST_FILENAME: "The error report itself: what failed, where, and what this package holds",
    "stack_trace.txt": "The full stack trace with the values of every local variable, redacted",
    "log_tail.txt": "The control plane's log lines from the fifteen minutes before the failure",
    TIMELINE_FILENAME: (
        "Everything that happened in the fifteen minutes before the failure, in order: "
        "API calls, audited actions, inference node connections and disconnections, "
        "inference service replica events, and -- for a report of the API gateway -- the "
        "replicas that entered or left its routable set"
    ),
    "state_snapshot.json": (
        "The state of the control plane at the moment of the failure: its inference "
        "nodes, the replicas they were running, and -- for the inference node the "
        "failure involved -- the desired state revision it was given and the one it had "
        "applied"
    ),
    "metrics_history.prom": (
        "Fifteen minutes of the control plane's own measurements, in the Prometheus text "
        "format (import with /api/v1/import/prometheus)"
    ),
    "request.json": "The API request the failure happened in, without credentials",
}
# The files a package can lose the oldest part of and still answer the question it was
# written for, in the order they are cut. The stack trace, the manifest, the captured
# request and the state snapshot are never cut: they are the failure itself.
TRIMMABLE_PACKAGE_FILES = (TIMELINE_FILENAME, "log_tail.txt", "metrics_history.prom")
# No file is cut below this: a few kilobytes of the most recent lines is still evidence,
# and nothing is gained by cutting past it.
PACKAGE_TRIM_FLOOR_BYTES = 4096
PACKAGE_TRIM_MARKER = (
    "[the oldest {dropped_bytes} bytes of this file were dropped to keep this error "
    "report package under {maximum_bytes} bytes]\n"
)
PACKAGE_TRIM_DESCRIPTION = (
    " This file was trimmed to keep the package under the {maximum_bytes} byte limit "
    "for one error report package: its oldest {dropped_bytes} bytes are not here, and "
    "what it does hold is the part closest to the failure."
)
#: What an operator is told when the package could not be stored. It carries the object
#: storage error, which is the only thing that separates "the cluster is full" from "the
#: credentials are wrong".
PACKAGE_NOT_STORED_REASON = (
    "{stored} of the {total} files of this error report package reached object "
    "storage and the rest did not, so the package is incomplete. Missing: {missing}. "
    "{reason}"
)
#: How many names of missing package files an operator is given before the rest are only
#: counted. A package has seven files in the ordinary case, so this names all of them and
#: then some; the bound is there because `package_state_reason` is one column and one
#: sentence in the UI, and a package of two hundred files must not push the object storage
#: error off the end of it.
NOT_STORED_NAMES_LIMIT = 20

INFERENCE_NODE_METRICS_PREFIX = "metrics_history_"
INFERENCE_NODE_METRICS_DESCRIPTION = (
    "Fifteen minutes of that inference node's own measurements, in the Prometheus text "
    "format (import with /api/v1/import/prometheus)"
)


def _metrics_history_file_name(inference_node_id: str) -> str:
    return f"{INFERENCE_NODE_METRICS_PREFIX}{inference_node_id}.prom"


def _description_of(relative_path: str) -> str:
    if relative_path.startswith(INFERENCE_NODE_METRICS_PREFIX):
        return INFERENCE_NODE_METRICS_DESCRIPTION
    return PACKAGE_FILE_DESCRIPTIONS.get(
        relative_path, f"Collected by the error report collector ({relative_path})"
    )


def _named_and_counted(names: list[str]) -> str:
    """``a.txt, b.txt and 3 more``: every name an operator can act on, bounded."""
    if not names:
        return "none"
    ordered = sorted(names)
    if len(ordered) <= NOT_STORED_NAMES_LIMIT:
        return ", ".join(ordered)
    return (
        f"{', '.join(ordered[:NOT_STORED_NAMES_LIMIT])} "
        f"and {len(ordered) - NOT_STORED_NAMES_LIMIT} more"
    )


def _size_of(path: Path) -> int:
    """One ``stat`` off the event loop; the scratch path may resolve to a network mount."""
    return path.stat().st_size


def _describe(path: Path, scratch_directory: Path) -> ErrorReportPackageFileView:
    relative_path = str(path.relative_to(scratch_directory))
    return ErrorReportPackageFileView(
        path=relative_path,
        byte_size=path.stat().st_size,
        description=_description_of(relative_path),
    )


#: What the writer's half of the timeline holds, by the plane that wrote the report: the
#: words an operator reads when that half is missing.
_WRITER_TIMELINE_CONTENT = {
    CONTROL_PLANE_PLANE: (
        "The API calls and connection messages this control-plane backend instance held "
        "in memory"
    ),
    API_GATEWAY_PLANE: (
        "The route sets the API gateway accepted and the replicas that entered or left its "
        "routable set"
    ),
}


def _read_writer_timeline(
    scratch_directory: Path, plane: str
) -> tuple[list[dict], str | None]:
    """The ``timeline.json`` the report's writer left; ``(entries, the reason there are
    none)``.

    The control plane's own reports always carry one (its API calls and connection
    messages from memory); the API gateway's carry its route changes. A writer whose
    timeline could not be read is not a reason to abandon the package: the
    database-sourced half of the timeline is still worth having, and the manifest says
    what is missing from it. A plane whose reports carry no timeline of their own (a
    browser's, the command line's) misses nothing, and neither does a submitted report
    that arrived without one: an API gateway with no route changes to tell, or one of a
    release that did not send them yet.
    """
    content = _WRITER_TIMELINE_CONTENT.get(plane)
    if content is None:
        return [], None
    path = scratch_directory / TIMELINE_FILENAME
    if plane != CONTROL_PLANE_PLANE and not path.exists():
        return [], None
    try:
        entries = json.loads(path.read_text(encoding="utf-8"))
    except Exception as exc:
        return [], (
            f"{content} are missing from the timeline because {path.name} could not be "
            f"read ({type(exc).__name__}): {redact_text(str(exc))}"
        )
    if not isinstance(entries, list):
        return [], (
            f"{content} are missing from the timeline because {path.name} did not hold "
            "a list of entries"
        )
    return entries, None


def _involved_inference_node_id(record: ErrorReportRecord) -> uuid.UUID | None:
    """The inference node the failure names, as the id type the tables are keyed by."""
    named = record.involved_object_ids.get("inference_node_id")
    if not named:
        return None
    try:
        return uuid.UUID(named)
    except ValueError as exc:
        logger.warning(
            "Error report %s names inference node %r, which is not a UUID (%s): %s; its "
            "timeline is not narrowed to that node",
            record.error_report_id,
            named,
            type(exc).__name__,
            exc,
        )
        return None


def _event_summary(event: ObservedInferenceServiceReplicaEventRow) -> str:
    """One replica event in one line, with the reason it carried."""
    summary = (
        f"{event.inference_service_replica_id}: {event.kind} "
        f"{event.phase_from} -> {event.phase_to}"
    )
    message = (event.error or {}).get("message")
    if message:
        summary = f"{summary}: {message}"
    if event.error_report_id:
        summary = f"{summary} (error report {event.error_report_id})"
    return redact_text(summary)


async def _inference_service_ids_of_model(
    database_session: AsyncSession, routing_model_id: str
) -> list[str]:
    """Every deployed inference service that answers to this model name. A service
    undeployed since is not found by its name any more; its events are found by the
    service or the replica a report names."""
    return list(
        (
            await database_session.scalars(
                select(DesiredInferenceServiceRow.inference_service_id).where(
                    DesiredInferenceServiceRow.routing_model_id == routing_model_id
                )
            )
        ).all()
    )


async def _replica_events_in_window(
    database_session: AsyncSession,
    record: ErrorReportRecord,
    window_start: datetime,
    window_end: datetime,
) -> list[TimelineEntry]:
    """The replica events of the window, narrowed to what the report names.

    Narrowing is by the most specific thing the report names, never by every involved
    object id at once, which would drop an event whose replica is not itself an
    involved object:

    - the inference service, when it names one: every replica of the service, so a
      request that failed on one replica shows what its siblings did at that moment (one
      was removed, another started);
    - else the replica it names;
    - else the model it names (``routing_model_id``): every replica of every inference
      service that answers to the name, as an API gateway report of a request that never
      reached a replica names it;
    - else the inference node it names.

    A failure that names none of them keeps every replica's events in the window: it has
    no one replica to blame, and what else was moving at that moment is exactly what an
    operator reads this file for.
    """
    query = select(ObservedInferenceServiceReplicaEventRow).where(
        ObservedInferenceServiceReplicaEventRow.occurred_at >= window_start,
        ObservedInferenceServiceReplicaEventRow.occurred_at <= window_end,
    )
    involved_service_id = record.involved_object_ids.get("inference_service_id")
    involved_replica_id = record.involved_object_ids.get("inference_service_replica_id")
    involved_routing_model_id = record.involved_object_ids.get("routing_model_id")
    involved_inference_node_id = _involved_inference_node_id(record)
    if involved_service_id:
        query = query.where(
            or_(
                ObservedInferenceServiceReplicaEventRow.inference_service_id
                == involved_service_id,
                ObservedInferenceServiceReplicaEventRow.inference_service_replica_id
                == involved_replica_id,
            )
            if involved_replica_id
            else ObservedInferenceServiceReplicaEventRow.inference_service_id
            == involved_service_id
        )
    elif involved_replica_id:
        query = query.where(
            ObservedInferenceServiceReplicaEventRow.inference_service_replica_id
            == involved_replica_id
        )
    elif involved_routing_model_id:
        query = query.where(
            ObservedInferenceServiceReplicaEventRow.inference_service_id.in_(
                await _inference_service_ids_of_model(
                    database_session, involved_routing_model_id
                )
            )
        )
    elif involved_inference_node_id is not None:
        query = query.where(
            ObservedInferenceServiceReplicaEventRow.inference_node_id
            == involved_inference_node_id
        )
    events = (
        await database_session.scalars(
            query.order_by(ObservedInferenceServiceReplicaEventRow.occurred_at)
        )
    ).all()
    return [
        TimelineEntry(
            occurred_at=as_utc(event.occurred_at) or window_end,
            source="inference-service-replica",
            summary=_event_summary(event),
        )
        for event in events
    ]


async def _connections_in_window(
    database_session: AsyncSession, window_start: datetime, window_end: datetime
) -> list[TimelineEntry]:
    """Every inference node connection and disconnection whose moment is in the window.

    Two queries rather than one over overlapping sessions, because what belongs on a
    timeline is a moment, not an interval: a session that began hours earlier and ended
    ninety seconds before the failure contributes its disconnection and nothing else, and
    one that was already open and stayed open contributes neither.
    """
    connected = (
        await database_session.scalars(
            select(InferenceNodeSessionRow)
            .where(
                InferenceNodeSessionRow.connected_at >= window_start,
                InferenceNodeSessionRow.connected_at <= window_end,
            )
            .order_by(InferenceNodeSessionRow.connected_at)
        )
    ).all()
    disconnected = (
        await database_session.scalars(
            select(InferenceNodeSessionRow)
            .where(
                InferenceNodeSessionRow.ended_at.is_not(None),
                InferenceNodeSessionRow.ended_at >= window_start,
                InferenceNodeSessionRow.ended_at <= window_end,
            )
            .order_by(InferenceNodeSessionRow.ended_at)
        )
    ).all()
    return [
        TimelineEntry(
            occurred_at=as_utc(inference_node_session.connected_at) or window_end,
            source="inference-node-connection",
            summary=f"inference node {inference_node_session.inference_node_id} connected",
        )
        for inference_node_session in connected
    ] + [
        TimelineEntry(
            occurred_at=as_utc(inference_node_session.ended_at) or window_end,
            source="inference-node-connection",
            summary=redact_text(
                f"inference node {inference_node_session.inference_node_id} disconnected: "
                f"{inference_node_session.end_reason or 'no reason given'}"
            ),
        )
        for inference_node_session in disconnected
    ]


#: At most this many audit records go into one timeline, the newest kept: the actions
#: closest to the failure are the ones that explain it.
AUDIT_ENTRIES_MAXIMUM = 200


def _audit_summary(audit_record: ControlPlaneAuditLogRow) -> str:
    """One audit record in one line: what was done, by whom, to what, how it ended."""
    actor = audit_record.actor_username or (
        "the control plane" if audit_record.actor_kind == "system" else "an account"
    )
    targets = ", ".join(
        f"{target.get('kind')} {target.get('id')}"
        for target in (audit_record.targets or [])
        if isinstance(target, dict)
    )
    summary = f"{audit_record.action} by {actor}: {audit_record.outcome}"
    if targets:
        summary = f"{summary} ({targets})"
    if audit_record.outcome_reason:
        summary = f"{summary}: {audit_record.outcome_reason}"
    return redact_text(summary)


async def _audit_records_in_window(
    database_session: AsyncSession, window_start: datetime, window_end: datetime
) -> list[TimelineEntry]:
    """The audited actions of the window: what an operator or the control plane changed
    in the minutes before the failure (a set-replicas that removed the replica a request
    failed on). Every action, not narrowed: an action rarely names the object that
    failed because of it."""
    audit_records = (
        await database_session.scalars(
            select(ControlPlaneAuditLogRow)
            .where(
                ControlPlaneAuditLogRow.occurred_at >= window_start,
                ControlPlaneAuditLogRow.occurred_at <= window_end,
            )
            .order_by(ControlPlaneAuditLogRow.occurred_at.desc())
            .limit(AUDIT_ENTRIES_MAXIMUM)
        )
    ).all()
    return [
        TimelineEntry(
            occurred_at=as_utc(audit_record.occurred_at) or window_end,
            source="audit-log",
            summary=_audit_summary(audit_record),
        )
        for audit_record in audit_records
    ]


async def _database_timeline(
    database_session: AsyncSession,
    record: ErrorReportRecord,
    window_start: datetime,
    window_end: datetime,
) -> list[TimelineEntry]:
    """The half of the timeline that outlived the process the failure happened in."""
    return [
        *await _replica_events_in_window(
            database_session, record, window_start, window_end
        ),
        *await _connections_in_window(database_session, window_start, window_end),
        *await _audit_records_in_window(database_session, window_start, window_end),
    ]


async def _state_snapshot(
    database_session: AsyncSession, record: ErrorReportRecord
) -> dict:
    """The world at the moment of failure, as far as this plane knows it (error-reports.md, "The package")."""
    inference_nodes = (await database_session.scalars(select(InferenceNodeRow))).all()
    replicas = (
        await database_session.scalars(select(ObservedInferenceServiceReplicaStatusRow))
    ).all()
    open_sessions = (
        await database_session.scalars(
            select(InferenceNodeSessionRow.inference_node_id).where(
                InferenceNodeSessionRow.ended_at.is_(None)
            )
        )
    ).all()
    involved_inference_node_id = record.involved_object_ids.get("inference_node_id")
    # Node display names, end reasons and status text are operator-supplied or
    # vendor-supplied strings like any other, so the snapshot is redacted like any other.
    return redact_value({
        "captured_at": datetime.now(UTC).isoformat(),
        "inference_nodes_total": len(inference_nodes),
        "inference_nodes_connected": len(set(open_sessions)),
        "involved_inference_node": next(
            (
                {
                    "inference_node_id": str(inference_node.inference_node_id),
                    "display_name": inference_node.display_name,
                    "administrative_state": inference_node.administrative_state,
                    "applied_desired_state_revision": (
                        inference_node.applied_desired_state_revision
                    ),
                    "desired_state_revision": inference_node.desired_state_revision,
                    "latest_snapshot_at": (
                        inference_node.latest_snapshot_at.isoformat()
                        if inference_node.latest_snapshot_at
                        else None
                    ),
                }
                for inference_node in inference_nodes
                if str(inference_node.inference_node_id) == involved_inference_node_id
            ),
            None,
        ),
        "inference_service_replicas": [
            {
                "inference_service_replica_id": replica.inference_service_replica_id,
                "inference_node_id": str(replica.inference_node_id),
                "phase": replica.phase,
                "resource_phase": replica.resource_phase,
                "gpu_allocations": replica.gpu_allocations,
            }
            for replica in replicas
        ],
    })


async def _inference_node_metrics_history(
    inference_node_id: str, window_start: datetime, window_end: datetime
) -> tuple[str | None, str | None]:
    """That node's fifteen minutes from VictoriaMetrics; ``(content, reason it is absent)``.

    The export endpoint is the query URL this control plane already uses to read
    its metrics store, because the collector runs inside this control plane's
    container and needs the address that reaches the store from the container
    network -- the remote-write URL points the other way (outward, at whatever
    address inference nodes push from), and deriving from it produced an
    origin this container cannot reach, so every error report package was
    silently missing the node's own measurements.
    """
    if settings.victoria_metrics_query_url is None:
        return None, (
            "The inference node's own measurements are not in this package because this "
            "control plane has no metrics store configured"
        )
    origin = settings.victoria_metrics_query_url.rstrip("/")
    export_url = f"{origin}/api/v1/export"
    try:
        # The export endpoint is VictoriaMetrics', one of the control plane's own
        # services: the client never goes through the operator's proxy.
        async with await internal_service_http_client(
            timeout=METRICS_EXPORT_TIMEOUT_SECONDS
        ) as client:
            response = await client.get(
                export_url,
                params={
                    "match[]": '{inference_node_id="' + inference_node_id + '"}',
                    "start": str(int(window_start.timestamp())),
                    "end": str(int(window_end.timestamp())),
                },
            )
    except Exception as exc:
        return None, (
            "The inference node's own measurements are not in this package because "
            f"{export_url} could not be reached ({type(exc).__name__}): {redact_text(str(exc))}"
        )
    if response.status_code != 200:
        detail = redact_text(response.text[:METRICS_ERROR_DETAIL_MAXIMUM_CHARACTERS])
        return None, (
            "The inference node's own measurements are not in this package because "
            f"{export_url} answered HTTP {response.status_code}: {detail}"
        )
    return response.text, None


async def evict_packages_over_cap(
    database_session: AsyncSession, package_store: PackageStore, *, cap_bytes: int
) -> None:
    """Delete the oldest packages until this plane is under its cap (error-reports.md, "Storage on the control plane").

    The package files go first and the row is marked only once they are gone, so a row
    never says a package was deleted while its bytes are still charged for. Rows are never
    evicted: the operator keeps the history and is told why the files are gone. A package
    whose files cannot be deleted keeps its row untouched and the sweep carries on with
    the next-oldest; the next sweep tries it again.
    """
    held_packages = await packages_over_cap(database_session, cap_bytes=cap_bytes)
    total_bytes = sum(held_package.package_size_bytes for held_package in held_packages)
    for held_package in held_packages:
        if total_bytes <= cap_bytes:
            return
        try:
            await package_store.delete_package(held_package.error_report_id)
        except PackageStoreError as exc:
            log_expected_exception(
                "Could not delete the package files of error report %s from object "
                "storage: %s; they still count against the cap of %d bytes and the "
                "next sweep tries again",
                held_package.error_report_id,
                exc,
                cap_bytes,
            )
            continue
        await mark_evicted(
            database_session,
            held_package.error_report_id,
            reason=(
                f"The files were deleted on {datetime.now(UTC).date().isoformat()} to "
                f"keep error report packages under the configured cap of {cap_bytes} "
                "bytes. The report itself is kept."
            ),
        )
        total_bytes -= held_package.package_size_bytes


def _describe_package_files(
    scratch_directory: Path, timeline_absent_reason: str | None
) -> list[ErrorReportPackageFileView]:
    """Every file in the scratch directory, described for an operator; runs off the loop.

    One walk, one ``stat`` per file, all of it on a path that may resolve to a network
    mount, so none of it happens on the event loop.
    """
    package_files = sorted(
        (
            _describe(path, scratch_directory)
            for path in scratch_directory.rglob("*")
            if path.is_file()
        ),
        key=lambda package_file: package_file.path,
    )
    if timeline_absent_reason is None:
        return package_files
    return [
        package_file.model_copy(
            update={
                "description": (
                    f"{PACKAGE_FILE_DESCRIPTIONS['timeline.json']}. "
                    f"{timeline_absent_reason}"
                )
            }
        )
        if package_file.path == "timeline.json"
        else package_file
        for package_file in package_files
    ]


def _trimming_order(package_files: list[ErrorReportPackageFileView]) -> list[str]:
    """The trimmable files, in the order the cap takes them."""
    present = {package_file.path for package_file in package_files}
    ordered = [name for name in TRIMMABLE_PACKAGE_FILES if name in present]
    ordered.extend(
        sorted(
            path
            for path in present
            if path.startswith(INFERENCE_NODE_METRICS_PREFIX) and path not in ordered
        )
    )
    return ordered


def _keep_the_tail_of_json_entries(path: Path, target_bytes: int) -> bool:
    """Drop the oldest entries of a JSON array until it fits; ``False`` if it is not one.

    ``timeline.json`` is the one trimmable file with a shape, and an operator reading a
    package should not find a .json file that no longer parses. Its entries are in order,
    so the oldest are the ones to go.
    """
    try:
        entries = json.loads(path.read_text(encoding="utf-8"))
    except Exception:
        return False
    if not isinstance(entries, list):
        return False
    while entries:
        rendered = json.dumps(entries, indent=2)
        if len(rendered.encode("utf-8")) <= target_bytes:
            break
        del entries[: max(1, len(entries) // 10)]
    path.write_text(json.dumps(entries, indent=2), encoding="utf-8")
    return True


def _keep_the_tail(path: Path, target_bytes: int, maximum_bytes: int) -> int:
    """Cut one file to roughly ``target_bytes``, keeping its end; returns the new size."""
    if _keep_the_tail_of_json_entries(path, target_bytes):
        return path.stat().st_size
    original = path.read_bytes()
    dropped_estimate = max(0, len(original) - target_bytes)
    marker_text = PACKAGE_TRIM_MARKER.format(
        dropped_bytes=dropped_estimate, maximum_bytes=maximum_bytes
    )
    if path.suffix == ".prom":
        # The Prometheus text exposition format allows only comment lines ("# ...") and
        # metric lines; an un-prefixed marker line would be neither, and a trimmed
        # metrics file that no longer imports is worse than no marker at all.
        marker_text = f"# {marker_text}"
    marker = marker_text.encode("utf-8")
    kept = max(0, target_bytes - len(marker))
    tail = original[len(original) - kept :] if kept else b""
    # The kept part starts at a whole line: a cut at a raw byte offset can start
    # mid-line, and a partial first line is worse than lost bytes -- a .prom
    # file that no longer imports, a log line that reads as garbage. The
    # marker's count is corrected to the bytes actually dropped.
    if tail and not tail.startswith(b"\n"):
        first_line_end = tail.find(b"\n")
        tail = tail[first_line_end + 1 :] if first_line_end != -1 else b""
    path.write_bytes(marker + tail)
    return path.stat().st_size


def _trim_package_to_cap(
    scratch_directory: Path,
    package_files: list[ErrorReportPackageFileView],
    maximum_bytes: int,
) -> list[ErrorReportPackageFileView]:
    """Cut the optional files until the package fits; runs off the event loop.

    A package over the cap used to end the collection, which threw away the whole of a
    failure over a log tail nobody needed in full. What an operator needs is the evidence
    closest to the failure, so the oldest part of each optional file goes instead and the
    manifest says of each one that it was cut and by how much (error-reports.md, "The package").
    """
    sizes = {package_file.path: package_file.byte_size for package_file in package_files}
    dropped: dict[str, int] = {}
    total_bytes = sum(sizes.values())
    for relative_path in _trimming_order(package_files):
        if total_bytes <= maximum_bytes:
            break
        current_bytes = sizes[relative_path]
        if current_bytes <= PACKAGE_TRIM_FLOOR_BYTES:
            continue
        target_bytes = max(
            PACKAGE_TRIM_FLOOR_BYTES, current_bytes - (total_bytes - maximum_bytes)
        )
        new_bytes = _keep_the_tail(
            scratch_directory / relative_path, target_bytes, maximum_bytes
        )
        dropped[relative_path] = current_bytes - new_bytes
        total_bytes += new_bytes - current_bytes
        sizes[relative_path] = new_bytes
    if total_bytes > maximum_bytes:
        log_expected_exception(
            "Error report package %s is %d bytes after every trimmable file was cut to "
            "its floor of %d bytes, which is over the %d byte limit for one package; it "
            "is kept as it is, because what is left is the failure itself",
            scratch_directory,
            total_bytes,
            PACKAGE_TRIM_FLOOR_BYTES,
            maximum_bytes,
        )
    return [
        package_file.model_copy(
            update={
                "byte_size": sizes[package_file.path],
                "description": package_file.description
                + PACKAGE_TRIM_DESCRIPTION.format(
                    maximum_bytes=maximum_bytes,
                    dropped_bytes=dropped[package_file.path],
                ),
            }
        )
        if dropped.get(package_file.path)
        else package_file
        for package_file in package_files
    ]


def _order_of(entry: dict) -> str:
    """One timeline entry's moment, as the string the entries are ordered by.

    A ring entry is whatever stage 1 left on disk, so an entry without a usable moment
    ends the collection with a reason an operator can act on rather than a ``TypeError``
    from ``sorted``.
    """
    moment = entry.get("occurred_at") if isinstance(entry, dict) else None
    if not isinstance(moment, str):
        raise RuntimeError(
            "timeline.json holds an entry with no usable occurred_at, so the timeline "
            f"cannot be put in order: {redact_text(json.dumps(entry)[:200])}"
        )
    return moment


def _absent_file(name: str, reason: str) -> ErrorReportPackageFileView:
    """A zero-byte entry: the file is not in the package, and this is the reason."""
    return ErrorReportPackageFileView(path=name, byte_size=0, description=reason)


def _write_collected_files(
    scratch_directory: Path,
    timeline: list[dict],
    state_snapshot: dict,
    metrics_history: str | None,
    metrics_history_name: str | None,
) -> None:
    """The three files stage 2 owns; runs off the event loop."""
    write_scratch_file(
        scratch_directory / TIMELINE_FILENAME, json.dumps(timeline, indent=2)
    )
    write_scratch_file(
        scratch_directory / "state_snapshot.json", json.dumps(state_snapshot, indent=2)
    )
    if metrics_history is not None and metrics_history_name is not None:
        write_scratch_file(scratch_directory / metrics_history_name, metrics_history)


async def _store_package_files(
    package_store: PackageStore,
    error_report_id: str,
    scratch_directory: Path,
    package_files: list[ErrorReportPackageFileView],
) -> tuple[list[ErrorReportPackageFileView], str | None]:
    """Store every file of the package; ``(what is in object storage, why the rest is not)``.

    It stops at the first failure. The overwhelmingly likely reason one file could not be
    stored is that the store is unreachable, and trying the remaining twenty against a
    dead endpoint would cost an operator twenty timeouts before they are told why.
    """
    stored: list[ErrorReportPackageFileView] = []
    for package_file in package_files:
        try:
            await package_store.put_file(
                error_report_id, package_file.path, scratch_directory / package_file.path
            )
        except PackageStoreError as exc:
            return stored, str(exc)
        stored.append(package_file)
    return stored, None


async def collect(error_report_id: str) -> None:
    """Complete one error report package and store it. Runs in the child.

    It is a separate process, so it builds its own package store from the environment it
    was started with rather than inheriting one. Every failure it raises becomes the
    child's exit status and its last words on stderr, which the parent puts on the row as
    the PARTIAL reason, so each one carries its complete reason rather than a class name.
    """
    package_store = build_package_store()
    engine = create_async_engine(settings.database_url)
    sessions = async_sessionmaker(engine, expire_on_commit=False)
    try:
        async with sessions() as database_session:
            record = await get_error_report_record(database_session, error_report_id)
            if record is None:
                raise LookupError(f"There is no error report {error_report_id}.")
            scratch_directory = await create_scratch_directory(error_report_id)

            # The seed's files go to object storage before anything is collected. What
            # stage 1 wrote is the evidence closest to the failure -- the stack trace with
            # its locals, the log tail, the captured request -- and the steps below talk to
            # a database and a metrics store that may be exactly what is broken. Storing
            # first means a stage 2 that dies takes only what stage 2 would have added.
            #
            # Guarded, not fatal: a store that refuses now may answer at the final pass,
            # and the row is worth completing either way. Nothing is swallowed -- the whole
            # reason is logged here, and the final pass is what puts it on the row.
            seed_files = await asyncio.to_thread(
                _describe_package_files, scratch_directory, None
            )
            stored_by_path: dict[str, ErrorReportPackageFileView] = {}
            seed_stored, seed_not_stored_reason = await _store_package_files(
                package_store, error_report_id, scratch_directory, seed_files
            )
            stored_by_path.update(
                {package_file.path: package_file for package_file in seed_stored}
            )
            if seed_not_stored_reason is not None:
                log_expected_exception(
                    "%d of the %d files error report %s was seeded with reached object "
                    "storage and the rest did not: %s; the collection carries on and the "
                    "row says what is there",
                    len(seed_stored),
                    len(seed_files),
                    error_report_id,
                    seed_not_stored_reason,
                )

            window_end = record.occurred_at
            window_start = window_end - timedelta(seconds=RING_WINDOW_SECONDS)
            ring_entries, ring_absent_reason = await asyncio.to_thread(
                _read_writer_timeline, scratch_directory, record.plane
            )
            database_entries = [
                entry.model_dump(mode="json")
                for entry in await _database_timeline(
                    database_session, record, window_start, window_end
                )
            ]
            timeline = sorted([*ring_entries, *database_entries], key=_order_of)
            state_snapshot = await _state_snapshot(database_session, record)

            involved_inference_node_id = record.involved_object_ids.get("inference_node_id")
            metrics_history: str | None = None
            metrics_absent_reason: str | None = None
            metrics_history_name: str | None = None
            # The involved id reaches a package file name and an object-storage
            # key, so it is the UUID every inference node id is before it does;
            # a value that is not one is metadata a caller wrote wrong, named
            # as the metrics file's absence, never a name that carries it.
            try:
                validated_inference_node_id = (
                    str(uuid.UUID(involved_inference_node_id))
                    if involved_inference_node_id
                    else None
                )
            except (ValueError, AttributeError, TypeError):
                validated_inference_node_id = None
                metrics_absent_reason = (
                    "The involved inference node id "
                    f"{involved_inference_node_id!r} is not the id shape every "
                    "inference node has, so its metrics history cannot be collected"
                )
            if validated_inference_node_id is not None:
                metrics_history_name = _metrics_history_file_name(
                    validated_inference_node_id
                )
                metrics_history, metrics_collected_reason = (
                    await _inference_node_metrics_history(
                        validated_inference_node_id, window_start, window_end
                    )
                )
                if metrics_absent_reason is None:
                    metrics_absent_reason = metrics_collected_reason

            await asyncio.to_thread(
                _write_collected_files,
                scratch_directory,
                timeline,
                state_snapshot,
                metrics_history,
                metrics_history_name,
            )

            # Everything that is actually in scratch, and -- separately -- the zero-byte
            # entries that say why something is not. Only the first are stored.
            present_files = await asyncio.to_thread(
                _describe_package_files, scratch_directory, ring_absent_reason
            )
            # A file the writer described (a submitted report's own files) keeps the
            # writer's words; the collector names only what it wrote itself.
            described_by_writer = {
                package_file.path: package_file.description for package_file in record.package_files
            }
            present_files = [
                package_file.model_copy(
                    update={"description": described_by_writer[package_file.path]}
                )
                if package_file.path in described_by_writer
                and package_file.path not in PACKAGE_FILE_DESCRIPTIONS
                else package_file
                for package_file in present_files
            ]
            absent_files: list[ErrorReportPackageFileView] = []
            if metrics_absent_reason is not None and metrics_history_name is not None:
                absent_files.append(
                    _absent_file(metrics_history_name, metrics_absent_reason)
                )
            package_size_bytes = sum(
                package_file.byte_size for package_file in [*present_files, *absent_files]
            )
            if package_size_bytes > PACKAGE_MAXIMUM_BYTES:
                logger.warning(
                    "Error report package %s is %d bytes, over the %d byte limit for one "
                    "package; its optional files are trimmed to their most recent lines",
                    error_report_id,
                    package_size_bytes,
                    PACKAGE_MAXIMUM_BYTES,
                )
                present_files = await asyncio.to_thread(
                    _trim_package_to_cap,
                    scratch_directory,
                    present_files,
                    PACKAGE_MAXIMUM_BYTES,
                )

            # The manifest describes the package stage 2 meant to leave behind, and it is
            # written before the files are stored, because it is one of them.
            #
            # Every size in it is the one `stat` gave for the file in scratch rather than
            # the count `put_file` returns. The two agree for every file, because the bytes
            # stored are the bytes on disk -- except `manifest.json`, whose size changes
            # when this very total is written into it. It is the one number in a package
            # that cannot describe itself, so row and manifest both carry the size it had
            # before this rewrite; recording what `put_file` returned would make them
            # disagree by exactly that delta.
            #
            # For an AVAILABLE package that is the whole story: row and manifest name the
            # same files and the same total. For a PARTIAL one they deliberately differ --
            # the manifest still describes the intended package, and the row describes what
            # object storage actually holds -- and `package_state_reason` names the
            # difference file by file, so an operator comparing the two is never left to
            # work it out.
            completed = record.model_copy(
                update={
                    "package_files": [*present_files, *absent_files],
                    "package_size_bytes": sum(
                        package_file.byte_size
                        for package_file in [*present_files, *absent_files]
                    ),
                    "package_state": PackageState.AVAILABLE,
                    "package_state_reason": None,
                }
            )
            await asyncio.to_thread(
                write_scratch_file,
                scratch_directory / MANIFEST_FILENAME,
                MessageToJson(error_report_to_protobuf(completed.redacted())),
            )
            if not any(
                package_file.path == "manifest.json" for package_file in present_files
            ):
                # Stage 1 could not write one and the walk above never saw it. It is the
                # file that says what the package holds, so it is stored even though
                # nothing described it.
                present_files.append(
                    ErrorReportPackageFileView(
                        path=MANIFEST_FILENAME,
                        byte_size=await asyncio.to_thread(
                            _size_of, scratch_directory / MANIFEST_FILENAME
                        ),
                        description=PACKAGE_FILE_DESCRIPTIONS[MANIFEST_FILENAME],
                    )
                )

            stored_files, not_stored_reason = await _store_package_files(
                package_store, error_report_id, scratch_directory, present_files
            )
            # The union of the two passes, the second winning: a file this pass stored is
            # recorded with the size it was stored at -- after a trim, after the manifest
            # rewrite -- and a file only the first pass reached is still in the store and
            # still belongs in the index an operator downloads by.
            stored_by_path.update(
                {package_file.path: package_file for package_file in stored_files}
            )
            package_files = [
                *sorted(stored_by_path.values(), key=lambda held: held.path),
                *absent_files,
            ]
            package_size_bytes = sum(
                package_file.byte_size for package_file in package_files
            )
            recorded_files = [
                package_file.model_dump(mode="json") for package_file in package_files
            ]
            # The index is written exactly once, by whichever of the two calls runs:
            # ``mark_available`` records it itself, and a PARTIAL package records it here
            # because an operator can still download what did reach the store.
            if not_stored_reason is None:
                await mark_available(
                    database_session,
                    error_report_id,
                    package_size_bytes=package_size_bytes,
                    package_files=recorded_files,
                )
            else:
                await record_package_files(
                    database_session,
                    error_report_id,
                    package_size_bytes=package_size_bytes,
                    package_files=recorded_files,
                )
                await mark_partial(
                    database_session,
                    error_report_id,
                    reason=PACKAGE_NOT_STORED_REASON.format(
                        stored=len(stored_by_path),
                        total=len(present_files),
                        missing=_named_and_counted(
                            [
                                package_file.path
                                for package_file in present_files
                                if package_file.path not in stored_by_path
                            ]
                        ),
                        reason=not_stored_reason,
                    ),
                )
            await evict_packages_over_cap(
                database_session,
                package_store,
                cap_bytes=await read_control_plane_package_cap_bytes(database_session),
            )
            await database_session.commit()
    finally:
        # Scratch is not a second copy of a package: the row says what is in object
        # storage and why anything else is not.
        await remove_scratch_directory(error_report_id)
        await package_store.aclose()
        await engine.dispose()
