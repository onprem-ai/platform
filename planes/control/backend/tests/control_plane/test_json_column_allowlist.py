"""Every JSON column in the schema, named with its class and the reason it may be JSON.

Documents stay documents and records stay records (``docs/architecture/data-architecture.md``):
PostgreSQL never holds a copy of a document's structure. JSON is accepted only where no
later code acts on the value as a structured record the control plane owns, because the
migration framework cannot see inside it. The boundary test for a column is "does later
code re-read this and act on it?".

A new JSON column fails this test until it is listed here with its class and reason, and
a removed one fails it until its entry goes, so the list is always the schema's.
"""

from typing import Literal

from sqlalchemy import JSON

from control_plane.models import Base

JsonColumnClass = Literal[
    # Who did what, written once and never acted on again.
    "audit",
    # A failure's reason and context, written with the failure and shown as written.
    "error context",
    # The inference node's latest report of a fact it owns, replaced wholesale by every
    # report and parsed by a strict model on read: a stale shape is overwritten by the
    # node's next report, never migrated.
    "report echo",
    # A projection of a catalog document, rebuilt from the document at every import;
    # the document in object storage is the source.
    "derived index",
    # Re-read and acted on as a structured record the control plane owns: the class
    # this rule exists to end. Each one is still to be typed into columns.
    "to be typed",
]

JSON_COLUMN_ALLOWLIST: dict[tuple[str, str], tuple[JsonColumnClass, str]] = {
    ("control_plane_audit_log", "trigger"): ("audit", "what started the audited action"),
    ("control_plane_audit_log", "targets"): ("audit", "the objects the action touched"),
    ("control_plane_audit_log", "parameters"): ("audit", "the action's parameters"),
    ("error_reports", "error_context"): ("error context", "the failure being reported"),
    ("error_reports", "involved_object_ids"): (
        "error context",
        "the ids the report names, for search",
    ),
    ("error_reports", "package_files"): (
        "error context",
        "the files of the report package, as collected",
    ),
    ("inference_node_hardware_identity", "signals"): (
        "audit",
        "the hardware signals one identification decision was made on",
    ),
    ("inference_node_hardware_identity", "candidate_inference_node_ids"): (
        "audit",
        "the registrations one identification decision chose between",
    ),
    ("inference_nodes", "hardware_inventory"): ("report echo", "the node's hardware"),
    ("inference_nodes", "provider_detections"): (
        "report echo",
        "the compute device providers the node detected",
    ),
    ("inference_nodes", "inference_engine_detections"): (
        "report echo",
        "the inference engines the node detected",
    ),
    ("inference_nodes", "container_runtime_probe"): (
        "report echo",
        "the node's container runtime probe",
    ),
    ("inference_nodes", "victoria_metrics_connection"): (
        "report echo",
        "the node's metrics connection status",
    ),
    ("inference_nodes", "inference_gateway_connection"): (
        "report echo",
        "the node's API gateway connection status",
    ),
    ("inference_nodes", "management_connection"): (
        "report echo",
        "the node's control plane connection status",
    ),
    ("inference_nodes", "file_transfers_connection"): (
        "report echo",
        "the node's file transfer connection status",
    ),
    ("inference_nodes", "storage_inventory"): ("report echo", "the node's storage"),
    ("inference_nodes", "data_directories"): (
        "report echo",
        "the node's data directory and cached file set directory, as it last reported them",
    ),
    ("inference_nodes", "desired_state_error"): (
        "error context",
        "why the node's desired state could not be built",
    ),
    ("model_catalog_deploy_profiles", "summary"): (
        "derived index",
        "the catalog listing's summary of the deploy profile",
    ),
    ("observed_inference_node_model_images", "error"): (
        "error context",
        "why the node could not acquire the image",
    ),
    ("observed_inference_node_cached_file_sets", "error"): (
        "error context",
        "why the node could not acquire the weights",
    ),
    ("observed_inference_service_replica_events", "error"): (
        "error context",
        "the failure the event records",
    ),
    ("observed_inference_service_replica_events", "context"): (
        "error context",
        "the event's context, as the node reported it",
    ),
    ("observed_inference_service_replica_statuses", "gpu_allocations"): (
        "report echo",
        "the GPUs the node reports the replica holds",
    ),
    ("observed_inference_service_replica_statuses", "port_allocations"): (
        "report echo",
        "the ports the replica holds",
    ),
    ("observed_inference_service_replica_statuses", "containers"): (
        "report echo",
        "the replica's containers",
    ),
    ("observed_inference_service_replica_statuses", "error"): (
        "error context",
        "why the replica failed",
    ),
    ("observed_inference_service_replica_statuses", "inference_gateway_route_error"): (
        "error context",
        "why the replica's route is not routable through any API gateway",
    ),
    ("observed_inference_gateway_routes", "error"): (
        "error context",
        "why one API gateway cannot route to the replica",
    ),
}


def _json_columns() -> set[tuple[str, str]]:
    return {
        (table.name, column.name)
        for table in Base.metadata.tables.values()
        for column in table.columns
        if isinstance(column.type, JSON)
    }


def test_every_json_column_is_allowlisted_with_its_class_and_reason() -> None:
    unlisted = sorted(_json_columns() - JSON_COLUMN_ALLOWLIST.keys())
    assert not unlisted, (
        "JSON columns not on the allowlist; store their structure as typed columns, or "
        f"list them with their class and reason: {unlisted}"
    )


def test_the_allowlist_names_only_json_columns_that_exist() -> None:
    stale = sorted(JSON_COLUMN_ALLOWLIST.keys() - _json_columns())
    assert not stale, f"allowlist entries for columns that are not JSON columns: {stale}"


def test_no_desired_replica_holds_json() -> None:
    """What a replica runs is its deployment plan in object storage, never a JSON spec."""
    replica_tables = {
        table
        for table, _column in _json_columns()
        if table.startswith("desired_inference_service_replica")
    }
    assert not replica_tables
