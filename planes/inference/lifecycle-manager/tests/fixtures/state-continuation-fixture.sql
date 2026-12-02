BEGIN TRANSACTION;
CREATE TABLE accepted_control_plane_topology (
                    singleton_key INTEGER PRIMARY KEY CHECK (singleton_key = 1),
                    topology_revision INTEGER NOT NULL
                );
INSERT INTO "accepted_control_plane_topology" VALUES(1,4);
CREATE TABLE accepted_desired_state (
                    singleton_key INTEGER PRIMARY KEY CHECK (singleton_key = 1),
                    desired_state_revision INTEGER NOT NULL,
                    desired_state_protobuf BLOB NOT NULL,
                    desired_state_fingerprint TEXT,
                    accepted_at TEXT NOT NULL
                );
INSERT INTO "accepted_desired_state" VALUES(1,9,X'0A2437613364356331652D396232662D346538612D623663372D32663165306433613462356310091A0B088BF584D50610A0DF9D0B52400A1B6F6E7072656D2D61692D2D666978747572652D2D76617269616E7420012A1F0A1D0A1B6F6E7072656D2D61692D2D666978747572652D2D76617269616E74','dc66f9849ed776f7d6639d41fa5b6ec012c400d031d5d7172e71a6a422a44b9c','2026-09-09 10:52:59');
CREATE TABLE compute_device_identities (
                    evidence_hash TEXT PRIMARY KEY,
                    compute_device_id TEXT NOT NULL UNIQUE,
                    provider TEXT NOT NULL,
                    evidence_kind TEXT NOT NULL CHECK (
                        evidence_kind IN ('provider-device-id', 'pci-address', 'fingerprint')
                    ),
                    first_observed_at TEXT NOT NULL,
                    last_observed_at TEXT NOT NULL
                );
CREATE TABLE control_plane_endpoints (
                    control_plane_address TEXT PRIMARY KEY,
                    control_plane_node_id TEXT,
                    endpoint_source TEXT NOT NULL CHECK (
                        endpoint_source IN ('bootstrap', 'discovered')
                    ),
                    topology_revision INTEGER,
                    enabled INTEGER NOT NULL CHECK (enabled IN (0, 1)),
                    last_successful_connection_at TEXT,
                    last_connection_error TEXT
                );
INSERT INTO "control_plane_endpoints" VALUES('127.0.0.1:8451',NULL,'bootstrap',NULL,1,NULL,NULL);
INSERT INTO "control_plane_endpoints" VALUES('10.0.0.5:8451','11111111-1111-1111-1111-111111111111','discovered',4,1,NULL,NULL);
CREATE TABLE error_reports (
                    error_report_id TEXT PRIMARY KEY,
                    occurred_at TEXT NOT NULL,
                    last_occurred_at TEXT NOT NULL,
                    occurrence_count INTEGER NOT NULL,
                    domain TEXT NOT NULL,
                    operation TEXT NOT NULL,
                    error_code TEXT NOT NULL,
                    error_message TEXT NOT NULL,
                    error_retryable INTEGER NOT NULL CHECK (error_retryable IN (0, 1)),
                    error_context TEXT NOT NULL,
                    exception_class_name TEXT NOT NULL,
                    source_file TEXT NOT NULL,
                    source_function TEXT NOT NULL,
                    source_line INTEGER NOT NULL,
                    involved_object_ids TEXT NOT NULL,
                    correlation_id TEXT NOT NULL,
                    coalescing_key TEXT NOT NULL,
                    package_state TEXT NOT NULL CHECK (
                        package_state IN ('PENDING', 'AVAILABLE', 'PARTIAL', 'EVICTED')
                    ),
                    package_state_reason TEXT NOT NULL,
                    package_path TEXT NOT NULL,
                    package_size_bytes INTEGER NOT NULL,
                    package_files TEXT NOT NULL,
                    event_sequence INTEGER NOT NULL
                );
CREATE TABLE hardware_inventory (
                    singleton_key INTEGER PRIMARY KEY CHECK (singleton_key = 1),
                    schema_version INTEGER NOT NULL,
                    inventory_json TEXT NOT NULL,
                    observed_at TEXT NOT NULL
                );
CREATE TABLE inference_node_audit_log (
		delivery_sequence INTEGER PRIMARY KEY AUTOINCREMENT,
		audit_log_id TEXT NOT NULL UNIQUE,
		occurred_at TEXT NOT NULL,
		action TEXT NOT NULL,
		trigger_kind TEXT NOT NULL CHECK (
			trigger_kind IN ('desired-state-revision', 'internal')
		),
		trigger TEXT NOT NULL,
		parameters TEXT,
		outcome TEXT NOT NULL CHECK (outcome IN ('succeeded', 'refused', 'failed')),
		outcome_reason TEXT,
		targets TEXT NOT NULL DEFAULT '[]',
		acknowledged INTEGER NOT NULL CHECK (acknowledged IN (0, 1)) DEFAULT 0
	, set_aside_at TEXT, set_aside_reason TEXT);
CREATE TABLE inference_node_identity (
                    singleton_key INTEGER PRIMARY KEY CHECK (singleton_key = 1),
                    inference_node_id TEXT NOT NULL UNIQUE
                );
INSERT INTO "inference_node_identity" VALUES(1,'00000000-0000-4000-8000-0000000000f2');
CREATE TABLE inference_service_replica_containers (
                    inference_service_replica_id TEXT NOT NULL
                        REFERENCES inference_service_replicas(inference_service_replica_id)
                        ON DELETE CASCADE,
                    container_name TEXT NOT NULL,
                    container_id TEXT NOT NULL,
                    start_order INTEGER NOT NULL DEFAULT 0,
                    PRIMARY KEY (inference_service_replica_id, container_name)
                );
CREATE TABLE inference_service_replicas (
                    inference_service_replica_id TEXT PRIMARY KEY,
                    inference_service_id TEXT NOT NULL,
                    spec_fingerprint TEXT NOT NULL,
                    desired_state_revision INTEGER NOT NULL,
                    gpu_uuids TEXT NOT NULL,
                    port_allocations TEXT NOT NULL,
                    network_id TEXT,
                    phase TEXT NOT NULL,
                    created_at TEXT NOT NULL,
                    updated_at TEXT NOT NULL
                , engine_start_ticks INTEGER NOT NULL DEFAULT 0);
CREATE TABLE model_images (
                    model_image_id TEXT PRIMARY KEY,
                    image_reference TEXT NOT NULL,
                    expected_digest TEXT NOT NULL,
                    desired_state_revision INTEGER NOT NULL,
                    created_at TEXT NOT NULL,
                    updated_at TEXT NOT NULL
                );
CREATE TABLE model_weight_directories (
                    provider TEXT NOT NULL,
                    model_weight_id TEXT NOT NULL,
                    download_job_id TEXT,
                    desired_state_revision INTEGER NOT NULL,
                    created_at TEXT NOT NULL,
                    updated_at TEXT NOT NULL,
                    PRIMARY KEY (provider, model_weight_id)
                );
CREATE TABLE model_weights_directory_setting (
		singleton_key INTEGER PRIMARY KEY CHECK (singleton_key = 1),
		model_weights_directory TEXT NOT NULL,
		changed_at TEXT NOT NULL
	);
CREATE TABLE node_event_streams (
		payload_kind TEXT PRIMARY KEY CHECK (
			payload_kind IN ('inference-service-replica-event', 'error-report', 'software-update')
		),
		highest_appended_event_sequence INTEGER NOT NULL DEFAULT 0,
		highest_discarded_event_sequence INTEGER NOT NULL DEFAULT 0
	);
INSERT INTO "node_event_streams" VALUES('inference-service-replica-event',3,0);
INSERT INTO "node_event_streams" VALUES('error-report',3,0);
INSERT INTO "node_event_streams" VALUES('software-update',3,0);
CREATE TABLE "node_events" (
				payload_kind TEXT NOT NULL CHECK (
					payload_kind IN ('inference-service-replica-event', 'error-report', 'software-update')
				),
				event_sequence INTEGER NOT NULL CHECK (event_sequence > 0),
				event_id TEXT NOT NULL UNIQUE,
				node_event_protobuf BLOB NOT NULL,
				occurred_at TEXT NOT NULL,
				appended_at TEXT NOT NULL,
				acknowledged INTEGER NOT NULL CHECK (acknowledged IN (0, 1)) DEFAULT 0,
				set_aside_at TEXT,
				set_aside_reason TEXT,
				PRIMARY KEY (payload_kind, event_sequence)
			);
INSERT INTO "node_events" VALUES('inference-service-replica-event',1,'00000000-0000-4000-8000-0000000000e3',X'0A2430303030303030302D303030302D343030302D383030302D30303030303030303030653310091A0B088BF584D50610C890A20C6A490A167068617365322D666978747572652D6576656E742D311211666978747572652D7265706C6963612D311809320B088BF584D50610C890A20C4A0D70686173652D6368616E676564','2026-09-09T10:52:59.025725+00:00','2026-09-09T10:52:59.025725+00:00',0,NULL,NULL);
INSERT INTO "node_events" VALUES('inference-service-replica-event',2,'00000000-0000-4000-8000-0000000000e2',X'0A2430303030303030302D303030302D343030302D383030302D30303030303030303030653210091A0B088BF584D5061080F4D90D6A490A167068617365322D666978747572652D6576656E742D321211666978747572652D7265706C6963612D311809320B088BF584D5061080F4D90D4A0D70686173652D6368616E676564','2026-09-09T10:52:59.028736+00:00','2026-09-09T10:52:59.028736+00:00',0,NULL,NULL);
INSERT INTO "node_events" VALUES('inference-service-replica-event',3,'00000000-0000-4000-8000-0000000000e1',X'0A2430303030303030302D303030302D343030302D383030302D30303030303030303030653110091A0B088BF584D5061080CAE40E6A490A167068617365322D666978747572652D6576656E742D331211666978747572652D7265706C6963612D311809320B088BF584D5061080CAE40E4A0D70686173652D6368616E676564','2026-09-09T10:52:59.031008+00:00','2026-09-09T10:52:59.031008+00:00',0,NULL,NULL);
CREATE INDEX error_reports_coalescing_key_idx
                    ON error_reports (coalescing_key, last_occurred_at);
CREATE INDEX inference_node_audit_log_occurred_at_idx
		ON inference_node_audit_log (occurred_at);
CREATE INDEX inference_node_audit_log_action_idx
		ON inference_node_audit_log (action, occurred_at);
CREATE INDEX inference_node_audit_log_acknowledged_idx
		ON inference_node_audit_log (acknowledged, delivery_sequence);
CREATE INDEX node_events_delivery_idx
				ON node_events (payload_kind, acknowledged, event_sequence);
DELETE FROM "sqlite_sequence";
PRAGMA user_version = 3;
COMMIT;
