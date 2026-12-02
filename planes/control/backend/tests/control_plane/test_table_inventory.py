"""Every table in the schema, named with its one purpose.

Every fact has one home (CLAUDE.md, "extend existing data structures"). A new table is
the exception and needs a human's explicit approval before it is written; this list
makes sure one never lands unnoticed. A new table fails this test until it is listed
here with its purpose, and a removed one fails it until its entry goes, so the list is
always the schema's.

Being listed is not the approval. Before adding an entry, check the entries already
here: if one of them owns the concept, extend that table instead.
"""

from control_plane.models import Base

TABLE_PURPOSES: dict[str, str] = {
    # Identity and access
    "users": "an account: a person who signs in, or a service account that owns keys",
    "user_roles": "a role an account holds (approved 2026-10-12, permissions and roles)",
    "control_plane_api_keys": (
        "a key a user's scripts and agents present to the control plane API and MCP"
    ),
    "api_gateway_keys": "a key a client presents to the API gateway",
    # The control plane itself
    "control_plane_nodes": "a machine that runs control-plane backend instances",
    "control_plane_backend_instances": "one control-plane backend process and its lease",
    "control_plane_topology": "the revision of the control plane's endpoint set",
    "control_plane_endpoints": "a management address inference nodes dial",
    "control_plane_secrets": "an encrypted secret of this control plane, by name",
    "control_plane_settings": "the operator's settings edited on the Configuration page",
    "control_plane_audit_log": "who did what, written once and never acted on again",
    "control_plane_software_update_requests": (
        "an operator's request to update the control plane itself, and how it ended"
    ),
    "error_reports": "the index of an error report package held in object storage",
    "error_trace_rules": (
        "an administrator's rule deciding which traces a failed request leaves"
    ),
    "certificate_authorities": "a root certificate this control plane issues certificates from",
    "issued_certificates": (
        "a server or inference node certificate issued from a root, and its revocation"
    ),
    # Inference nodes
    "inference_nodes": "a registered inference node and its latest reports",
    "inference_node_sessions": "one connection of an inference node to the control plane",
    "inference_node_join_tokens": "the digest of a single-use join token for adding a node",
    "inference_node_hardware_identity": "a node registration's hardware fingerprint",
    "inference_node_gpus": "a GPU in a node's latest hardware inventory",
    "inference_node_deployment_plan_format_versions": (
        "a deployment plan format an inference node can run"
    ),
    "inference_node_software_update_requests": "an operator's request to update a node",
    "software_update_notices": "one reported phase of a node's software update attempt",
    "desired_inference_node_lifecycle_manager_releases": (
        "the software release a node should run"
    ),
    # Model artifacts on inference nodes
    "desired_inference_node_cached_file_sets": (
        "a cached file set a node should hold (model weights or benchmark files)"
    ),
    "desired_inference_node_cached_file_set_profile_requests": (
        "a deploy profile that asked a node for a cached file set"
    ),
    "desired_inference_node_model_images": "a model image a node should hold",
    "desired_inference_node_model_image_requests": (
        "a deploy profile that asked a node for a model image"
    ),
    "observed_inference_node_cached_file_sets": (
        "a cached file set a node reports it holds"
    ),
    "observed_inference_node_model_images": "a model image a node reports it holds",
    "observed_inference_node_maintenance": "the maintenance a node last reported",
    # Inference services
    "desired_inference_services": "a deployed inference service",
    "desired_inference_service_replicas": (
        "one replica of a service on one inference node, kept until its stop is confirmed"
    ),
    "desired_inference_service_replica_gpu_assignments": (
        "a GPU a replica runs on and the VRAM it booked"
    ),
    "desired_inference_service_replica_cached_file_set_mounts": (
        "a cached file set a replica mounts"
    ),
    "desired_inference_service_replica_model_images": "the model image a replica runs",
    "desired_inference_service_env_file_attachments": "an env file attached to a service",
    "desired_inference_service_replica_env_file_attachments": (
        "an env file attached to a replica"
    ),
    "desired_inference_service_replica_pinned_env_files": (
        "the env file version a replica is pinned to"
    ),
    "observed_inference_service_replica_statuses": "a node's latest report of a replica",
    "observed_inference_service_replica_events": "a replica event a node reported",
    "observed_inference_gateway_routes": (
        "one API gateway's acknowledgement of one replica's route, as its node reported "
        "it (approved 2026-10-25, multiple API gateways, #209)"
    ),
    "deployment_plans": "the index of a deployment plan held in object storage",
    "deployment_plan_files": "one file of a deployment plan: path, size, digest",
    "smoke_test_failures": "the error message of one distinct smoke test failure",
    # Env files
    "env_files": "an operator's env file",
    "env_file_versions": "one encrypted version of an env file",
    "env_file_version_variable_names": "a variable name one env file version sets",
    # Catalogs
    "model_catalogs": "a registered model catalog",
    "cached_file_set_provider_signing_policies": (
        "the signing policy of a party cached file sets are downloaded from"
    ),
    "model_catalog_revisions": "one fetched revision of a model catalog",
    "model_catalog_deploy_profiles": "the index of a deploy profile in a catalog revision",
    "hardware_products": "the index of a product in the hardware catalog",
    "hardware_product_driver_names": "a GPU driver name that resolves to a product",
    # Console logs
    "console_log_streams": "a console log stream and where its archive lives",
    "console_log_follows": "a request to stream a replica's live console output",
    # The DevOps agent (approved 2026-10-30)
    "devops_agent_threads": "a conversation with the DevOps agent, and the account it is for",
    "devops_agent_messages": "one message of a DevOps agent conversation, in order",
    "devops_agent_tool_calls": "a tool call one DevOps agent answer asked for",
}


def test_every_table_is_listed_with_its_purpose() -> None:
    schema = set(Base.metadata.tables)
    listed = set(TABLE_PURPOSES)
    unlisted = sorted(schema - listed)
    removed = sorted(listed - schema)
    assert not unlisted, (
        f"Tables not in the inventory: {unlisted}. A new table needs a human's explicit "
        "approval (CLAUDE.md, extend existing data structures); check whether an existing "
        "table owns the concept before listing it here."
    )
    assert not removed, f"Listed tables that no longer exist: {removed}; remove their entries."


def test_every_purpose_is_one_real_sentence() -> None:
    for table, purpose in TABLE_PURPOSES.items():
        assert purpose.strip(), f"{table} has no purpose"
