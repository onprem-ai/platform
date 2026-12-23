# Metrics contract

The lifecycle manager serves `GET /metrics` on its health and status Unix socket (`diagnostics.sock` in the inference node's data directory) for lifecycle-manager-owned `vmagent`, which dials it through the scrape target's `__unix_socket__` label. This is an internal process boundary, not an inference-node network API. It must never be served on a network address or be published through a container, firewall, load balancer, or control-plane route.

After the management handshake, the control plane switches metrics forwarding on in `DesiredState.connections.metrics_forwarding_enabled`, once a control-plane address for inference nodes is in effect. The desired state names no address: the writes go to the control-plane machine the management stream is connected to, on its inference port, through the node's metrics relay (the inference node transport's metrics connection). The lifecycle manager validates and persists that desired state, generates the local `vmagent` configuration, and starts or reloads `vmagent`. `vmagent` scrapes the socket and pushes samples to the relay on loopback. Neither the control plane nor VictoriaMetrics initiates a connection to the inference node.

The lifecycle manager owns the complete `vmagent` lifecycle: configuration, startup, health, restart, endpoint changes, and actionable sanitized error reporting. `vmagent` keeps a bounded persistent retry queue so temporary control-plane or network outages do not immediately discard samples. An endpoint must not be supplied independently through a development script or inference-node environment variable because desired state is authoritative.

`vmagent` scrapes the socket every 2 seconds and waits at most those 2 seconds for the answer; an answer that takes longer is a failed scrape, and `vmagent` then writes none of the node's metric families for it. So the exposition never waits for work in progress: its per-replica reads (GPU attribution, health check durations, container processes) answer the current state when the replica reconciler is free, and the values of its last status observation while it is busy. A status observation waits for every running replica's health check, so with slow health checks these values are one observation old; they are never missing. When an answer still takes longer than 2 seconds, the lifecycle manager logs it and writes one error report for the streak of late answers (domain `inference-nodes`, operation `metrics exposition`), and logs when the answers are in time again. `vmagent`'s own `up` and `scrape_duration_seconds` series for the job `onprem_ai_inference_node` show the same from the metrics store.

This historical-metrics path is separate from gRPC management and live UI telemetry. Switching metrics forwarding off stops `vmagent`. Current telemetry also continues over the outbound management stream for live UI updates.

Every sample carries `inference_node_id`, so a read of one node's families selects on it. Current metrics include host CPU and memory plus one label set for each physical GPU. GPU labels are `inference_node_id`, `gpu_uuid`, `pci_bus_id`, `vendor`, and `model_name` (the GPU's hardware model, not a served model); `onprem_ai_gpu_vram_used_other_bytes`, the memory processes other than this node's replicas hold on a GPU, carries the same set. Metric names and required labels form the compatibility contract: a rename ships in a major release, and its release notes name every renamed family. That contract binds the platform's own readers (the control plane, its alert rules, its pages) across the version window an inference node may lag behind. For every reader outside the platform (a Grafana dashboard on the control plane's Prometheus HTTP API, a script), the names and labels are experimental: no release promises them to outside readers, and a release may rename, remove or relabel a family without a deprecation period. Outside readers adapt their queries.

Beside the NVML families, the exposition carries the DCGM health families the node's exporter scrape derives (same wire, `gpu_uuid`/`inference_node_id`/`model_name` labels): `onprem_ai_gpu_dcgm_reachable`, `onprem_ai_gpu_xid_error_code`, `onprem_ai_gpu_pcie_replay_total`, `onprem_ai_gpu_memory_temperature_celsius`, and the NVLink early-warning counters `onprem_ai_gpu_nvlink_crc_flit_errors_total`, `onprem_ai_gpu_nvlink_crc_data_errors_total`, `onprem_ai_gpu_nvlink_replay_errors_total`, `onprem_ai_gpu_nvlink_recovery_errors_total` (present only on cards with NVLink — absent means the capability is not there, never zero). The node's own NVML read adds the live NVLink state on the NVML label set: `onprem_ai_gpu_nvlink_active_links` (the links active now; a drop is a link that went down) and `onprem_ai_gpu_nvlink_fabric_state` (value 1, the NVSwitch fabric's `state` `not-started`/`in-progress`/`completed` and `health` `healthy`/`unhealthy`/`limited-capacity` or empty as labels). Both are present only on GPUs that have NVLink, or an NVLink fabric. The data each GPU moves, for debugging and benchmarks, comes from the same DCGM scrape and reaches only the metrics store, never the live telemetry: `onprem_ai_gpu_pcie_transmit_bytes_per_second` and `onprem_ai_gpu_pcie_receive_bytes_per_second` (DCGM's profiling fields, headers included; absent where profiling is not available) and `onprem_ai_gpu_nvlink_bytes_per_second` (sent and received over all links together, converted from DCGM's KiB/s / 1000 unit; absent on a GPU without NVLink). The exposition reads the scrape's cached values, so writing them never waits on the GPU monitor.

Per local filesystem, measured by the node from the operating system (never through the container runtime), labelled `inference_node_id` and `device`: `onprem_ai_inference_node_filesystem_total_bytes`, `onprem_ai_inference_node_filesystem_available_bytes`, `onprem_ai_inference_node_filesystem_used_bytes`, and the file counts `onprem_ai_inference_node_filesystem_inodes_total` and `onprem_ai_inference_node_filesystem_inodes_free` (absent for a filesystem that does not count them). A filesystem the node could not measure emits nothing.

Per running inference service replica's container, read from the kernel's own counters (its cgroup v2 files and its network namespace), labelled `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `container_name`: the counters `onprem_ai_inference_service_replica_container_cpu_usage_seconds_total`, `…_cpu_throttled_seconds_total`, `…_memory_limit_hits_total`, `…_oom_kills_total`, `…_network_receive_bytes_total`, `…_network_transmit_bytes_total`, `…_network_errors_total`, `…_network_drops_total`, `…_disk_read_bytes_total`, `…_disk_written_bytes_total`, and the gauges `…_memory_used_bytes`, `…_memory_limit_bytes` (absent when no limit is set), `…_tasks`. A value the kernel does not offer emits nothing for that container. The same sample rides `NodeTelemetry.containers` for the live window.

Per running inference service replica's share of each GPU it holds, attributed to its own processes by the per-process GPU table, labelled `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `gpu_uuid`, `process_id` (the process the share was attributed through; a replica with several processes on a GPU has one sample per process, and its share is their sum, at most 100 percent), and the MIG instance ids `gpu_instance_id` and `compute_instance_id` (empty until MIG partitions exist): `onprem_ai_inference_service_replica_gpu_vram_used_bytes`, `…_sm_utilization_percent`, `…_memory_bandwidth_utilization_percent`, `…_encoder_utilization_percent`, `…_decoder_utilization_percent`. A replica whose processes the table did not name emits nothing. The same shares, summed per replica and GPU, ride `NodeTelemetry.replica_gpu_usage` for the live window.

Per ready inference service replica, what the engine states about itself (`onprem_ai_inference_service_replica_engine_...`), read from its `/metrics` every 10 seconds on a timer of its own, so a slow engine never delays the exposition: the share of its KV cache in use (0 to 1) and the cache's size in tokens, the requests it runs and queues, its preemptions, the tokens its speculative decoding proposed and had accepted (vLLM only), and its token counts, `onprem_ai_inference_service_replica_engine_prompt_tokens_total` with `prompt_token_source` `computed` (the prefill computed them) or `cached` (the prefix cache answered them), and `onprem_ai_inference_service_replica_engine_generated_tokens_total`. The two sources add up to the prompt tokens the engine took in. The counts are the engine's own and start again at zero with the engine, which `rate()` and `increase()` handle. A figure the engine does not state, and every figure of an engine that did not answer the last read, emits nothing: absent is unknown, never zero. `onprem_ai_inference_service_replica_engine_metrics_read_failures_total` counts the reads that failed, and is 0 for an engine whose reads never did. No other component stores engine figures; the llm-d router in the API gateway reads the engines itself, once a second, only to choose a replica.

## Every metric family

This is the complete list of the metric families the platform writes. Every family starts with `onprem_ai_`, followed by its writer: `onprem_ai_gpu_`, `onprem_ai_inference_node_` and `onprem_ai_inference_service_replica_` for the inference node, `onprem_ai_api_gateway_` for the API gateway, `onprem_ai_control_plane_` for the control plane. A test (`planes/control/backend/tests/control_plane/test_metrics_contract.py`) compares this list with the names each writer's source spells, so a family is added, renamed or removed here in the same change.

A histogram family is written as its `_bucket`, `_sum` and `_count` series; the API gateway's counters and histograms also carry `prometheus_client`'s `_created` series.

### Inference node

Written by the lifecycle manager's exposition (`internal/telemetry/prometheus.go`, `internal/telemetry/container_series.go`), scraped by vmagent and remote-written as described above.

| Family | Type | Labels |
|---|---|---|
| `onprem_ai_inference_node_cpu_utilization_percent` | gauge | `inference_node_id` |
| `onprem_ai_inference_node_memory_total_bytes` | gauge | `inference_node_id` |
| `onprem_ai_inference_node_memory_used_bytes` | gauge | `inference_node_id` |
| `onprem_ai_inference_node_filesystem_total_bytes` | gauge | `inference_node_id`, `device` |
| `onprem_ai_inference_node_filesystem_available_bytes` | gauge | `inference_node_id`, `device` |
| `onprem_ai_inference_node_filesystem_used_bytes` | gauge | `inference_node_id`, `device` |
| `onprem_ai_inference_node_filesystem_inodes_total` | gauge | `inference_node_id`, `device` |
| `onprem_ai_inference_node_filesystem_inodes_free` | gauge | `inference_node_id`, `device` |
| `onprem_ai_inference_node_inference_api_tunnel_sessions_ended_total` | counter | `inference_node_id`, `reason` (the lowercased gRPC status code the session ended with, or `gateway_closed`) |
| `onprem_ai_inference_node_event_stream_undelivered_events` | gauge | `inference_node_id`, `payload_kind` |
| `onprem_ai_inference_node_event_stream_oldest_undelivered_age_seconds` | gauge | `inference_node_id`, `payload_kind` |
| `onprem_ai_inference_node_event_stream_set_aside_events` | gauge | `inference_node_id`, `payload_kind` |
| `onprem_ai_inference_node_event_stream_delivery_failing` | gauge | `inference_node_id`, `payload_kind` |
| `onprem_ai_inference_node_log_records_total` | counter | `inference_node_id`, `level` |
| `onprem_ai_inference_node_process_start_time_seconds` | gauge | `inference_node_id` |
| `onprem_ai_gpu_vram_total_bytes` | gauge | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_vram_used_bytes` | gauge | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_vram_used_other_bytes` | gauge | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_utilization_percent` | gauge | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_temperature_celsius` | gauge | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_power_usage_watts` | gauge | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_ecc_corrected_volatile_errors_total` | counter | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_ecc_uncorrected_volatile_errors_total` | counter | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_ecc_corrected_aggregate_errors_total` | counter | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_ecc_uncorrected_aggregate_errors_total` | counter | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_row_remapping_corrected_rows_total` | counter | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_row_remapping_uncorrectable_rows_total` | counter | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_row_remapping_pending` | gauge | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_row_remapping_failure` | gauge | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_energy_consumed_millijoules_total` | counter | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_sm_clock_megahertz` | gauge | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_memory_clock_megahertz` | gauge | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_throttle_reasons_bitmask` | gauge | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_nvlink_active_links` | gauge | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor` |
| `onprem_ai_gpu_nvlink_fabric_state` | gauge | `gpu_uuid`, `inference_node_id`, `model_name`, `pci_bus_id`, `vendor`, `state`, `health` |
| `onprem_ai_gpu_dcgm_reachable` | gauge | `gpu_uuid`, `inference_node_id`, `model_name` |
| `onprem_ai_gpu_xid_error_code` | gauge | `gpu_uuid`, `inference_node_id`, `model_name` |
| `onprem_ai_gpu_pcie_replay_total` | counter | `gpu_uuid`, `inference_node_id`, `model_name` |
| `onprem_ai_gpu_nvlink_crc_flit_errors_total` | counter | `gpu_uuid`, `inference_node_id`, `model_name` |
| `onprem_ai_gpu_nvlink_crc_data_errors_total` | counter | `gpu_uuid`, `inference_node_id`, `model_name` |
| `onprem_ai_gpu_nvlink_replay_errors_total` | counter | `gpu_uuid`, `inference_node_id`, `model_name` |
| `onprem_ai_gpu_nvlink_recovery_errors_total` | counter | `gpu_uuid`, `inference_node_id`, `model_name` |
| `onprem_ai_gpu_memory_temperature_celsius` | gauge | `gpu_uuid`, `inference_node_id`, `model_name` |
| `onprem_ai_gpu_pcie_transmit_bytes_per_second` | gauge | `gpu_uuid`, `inference_node_id`, `model_name` |
| `onprem_ai_gpu_pcie_receive_bytes_per_second` | gauge | `gpu_uuid`, `inference_node_id`, `model_name` |
| `onprem_ai_gpu_nvlink_bytes_per_second` | gauge | `gpu_uuid`, `inference_node_id`, `model_name` |
| `onprem_ai_inference_service_replica_gpu_vram_used_bytes` | gauge | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `gpu_uuid`, `process_id`, `gpu_instance_id`, `compute_instance_id` |
| `onprem_ai_inference_service_replica_gpu_sm_utilization_percent` | gauge | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `gpu_uuid`, `process_id`, `gpu_instance_id`, `compute_instance_id` |
| `onprem_ai_inference_service_replica_gpu_memory_bandwidth_utilization_percent` | gauge | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `gpu_uuid`, `process_id`, `gpu_instance_id`, `compute_instance_id` |
| `onprem_ai_inference_service_replica_gpu_encoder_utilization_percent` | gauge | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `gpu_uuid`, `process_id`, `gpu_instance_id`, `compute_instance_id` |
| `onprem_ai_inference_service_replica_gpu_decoder_utilization_percent` | gauge | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `gpu_uuid`, `process_id`, `gpu_instance_id`, `compute_instance_id` |
| `onprem_ai_inference_service_replica_health_check_duration_seconds` | gauge | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `container_name` |
| `onprem_ai_inference_service_replica_engine_prompt_tokens_total` | counter | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `prompt_token_source` (`computed`, `cached`) |
| `onprem_ai_inference_service_replica_engine_generated_tokens_total` | counter | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id` |
| `onprem_ai_inference_service_replica_engine_kv_cache_utilization` | gauge | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id` |
| `onprem_ai_inference_service_replica_engine_kv_cache_capacity_tokens` | gauge | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id` |
| `onprem_ai_inference_service_replica_engine_requests_running` | gauge | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id` |
| `onprem_ai_inference_service_replica_engine_requests_waiting` | gauge | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id` |
| `onprem_ai_inference_service_replica_engine_preemptions_total` | counter | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id` |
| `onprem_ai_inference_service_replica_engine_draft_tokens_total` | counter | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id` |
| `onprem_ai_inference_service_replica_engine_accepted_draft_tokens_total` | counter | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id` |
| `onprem_ai_inference_service_replica_engine_metrics_read_failures_total` | counter | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id` |
| `onprem_ai_inference_service_replica_container_cpu_usage_seconds_total` | counter | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `container_name` |
| `onprem_ai_inference_service_replica_container_cpu_throttled_seconds_total` | counter | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `container_name` |
| `onprem_ai_inference_service_replica_container_memory_used_bytes` | gauge | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `container_name` |
| `onprem_ai_inference_service_replica_container_memory_limit_bytes` | gauge | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `container_name` |
| `onprem_ai_inference_service_replica_container_memory_limit_hits_total` | counter | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `container_name` |
| `onprem_ai_inference_service_replica_container_oom_kills_total` | counter | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `container_name` |
| `onprem_ai_inference_service_replica_container_network_receive_bytes_total` | counter | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `container_name` |
| `onprem_ai_inference_service_replica_container_network_transmit_bytes_total` | counter | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `container_name` |
| `onprem_ai_inference_service_replica_container_network_errors_total` | counter | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `container_name` |
| `onprem_ai_inference_service_replica_container_network_drops_total` | counter | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `container_name` |
| `onprem_ai_inference_service_replica_container_disk_read_bytes_total` | counter | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `container_name` |
| `onprem_ai_inference_service_replica_container_disk_written_bytes_total` | counter | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `container_name` |
| `onprem_ai_inference_service_replica_container_tasks` | gauge | `inference_node_id`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `container_name` |

### API gateway

Written by the API gateway (`api_gateway/gateway_metrics.py`), which pushes its whole registry to VictoriaMetrics' Prometheus import endpoint every 15 seconds.

The inference API tunnel's session ends are counted on both sides, in families of the same name after the writer: the inference node's `onprem_ai_inference_node_inference_api_tunnel_sessions_ended_total` and the API gateway's `onprem_ai_api_gateway_inference_api_tunnel_sessions_ended_total`. Both label the cause `reason`, and each side records its own reason values: the node sees the transport's status, the gateway sees who ended the session.

A request is counted in one of two families, never in both, so all requests are their sum: `onprem_ai_api_gateway_requests_total` when a replica answered, `onprem_ai_api_gateway_rejections_total` when none did. `status_class` is the status the engine answered with. The client of a stream can have read a `200` before that: the API gateway starts a stream that waits long for its first token.

| Family | Type | Labels |
|---|---|---|
| `onprem_ai_api_gateway_requests_total` | counter | `operation`, `api`, `routing_model_id`, `inference_service_id`, `inference_service_replica_id`, `api_gateway_key_name`, `status_class`, `outcome`, `replica_selection` |
| `onprem_ai_api_gateway_tokens_total` | counter | `operation`, `api`, `routing_model_id`, `api_gateway_key_name`, `token_type` |
| `onprem_ai_api_gateway_cached_input_tokens_total` | counter | `operation`, `api`, `routing_model_id`, `api_gateway_key_name` |
| `onprem_ai_api_gateway_cache_reported_input_tokens_total` | counter | `operation`, `api`, `routing_model_id`, `api_gateway_key_name` |
| `onprem_ai_api_gateway_request_bytes_total` | counter | `operation`, `routing_model_id`, `api_gateway_key_name` |
| `onprem_ai_api_gateway_response_bytes_total` | counter | `operation`, `routing_model_id`, `api_gateway_key_name` |
| `onprem_ai_api_gateway_request_duration_seconds` | histogram | `operation`, `routing_model_id`, `api_gateway_key_name`, `outcome` (that of `onprem_ai_api_gateway_requests_total`, or `client_disconnected`: how long a client waited that left before the response started) |
| `onprem_ai_api_gateway_time_to_first_token_seconds` | histogram | `operation`, `routing_model_id`, `api_gateway_key_name` |
| `onprem_ai_api_gateway_rejections_total` | counter | `reason`, `operation`, `routing_model_id`, `api_gateway_key_name` |
| `onprem_ai_api_gateway_llm_d_router_prompt_tokens_total` | counter | none |
| `onprem_ai_api_gateway_llm_d_router_predicted_cached_tokens_total` | counter | none |
| `onprem_ai_api_gateway_llm_d_router_best_available_cached_tokens_total` | counter | none |
| `onprem_ai_api_gateway_llm_d_router_prefix_affinity_decisions_total` | counter | `outcome` (the router's own names) |
| `onprem_ai_api_gateway_in_flight_requests` | gauge | `operation` |
| `onprem_ai_api_gateway_inference_api_tunnel_sessions_open` | gauge | none |
| `onprem_ai_api_gateway_inference_api_tunnel_sessions_started_total` | counter | `inference_node_id` |
| `onprem_ai_api_gateway_inference_api_tunnel_sessions_ended_total` | counter | `inference_node_id`, `reason` (`inference_node_closed`, `connection_lost`, `replaced_by_new_session`, `gateway_shutdown`, `no_longer_authenticated`) |
| `onprem_ai_api_gateway_inference_api_tunnel_session_duration_seconds` | histogram | `inference_node_id` |
| `onprem_ai_api_gateway_inference_api_tunnel_requests_interrupted_total` | counter | `inference_node_id`, `routing_model_id` |
| `onprem_ai_api_gateway_inference_api_tunnel_requests_in_flight` | gauge | `inference_node_id` |
| `onprem_ai_api_gateway_inference_api_tunnel_request_slots` | gauge | `inference_node_id` |
| `onprem_ai_api_gateway_routable_replicas` | gauge | none |
| `onprem_ai_api_gateway_routable_routing_models` | gauge | none |
| `onprem_ai_api_gateway_route_sets_accepted_total` | counter | none |
| `onprem_ai_api_gateway_route_sets_refused_total` | counter | `reason` |
| `onprem_ai_api_gateway_replica_retries_total` | counter | `reason` (the inference node's refusal: `inference-service-replica-not-routable`, `inference-service-request-not-delivered`) |
| `onprem_ai_api_gateway_response_limit_trips_total` | counter | `routing_model_id`, `api_gateway_key_name` |
| `onprem_ai_api_gateway_metrics_push_failures_total` | counter | none |
| `onprem_ai_api_gateway_metrics_last_successful_push_timestamp_seconds` | gauge | none |

#### The prefix cache on both levels

Each layer writes what it sees itself, as counts, so every rate is computed from sums (`sum(increase(cached)) / sum(increase(all))`) and never averaged:

- **The engine**, per replica, written by the inference node. It counts every request, also those whose client gave up, and those that did not come through the API gateway.
- **The API gateway**, per model and API gateway key: `onprem_ai_api_gateway_cached_input_tokens_total` over `onprem_ai_api_gateway_cache_reported_input_tokens_total`, from the usage each answer states. An answer without a cached count is in neither, so a model whose engine does not state it has no hit rate. A request whose client gave up before the usage arrived is in neither. SGLang 0.5.17 leaves a cached count of 0 out of its answers, so an answer without any hit is missing there and the rate is too high; the engine's own rate is exact.
- **The llm-d router**, one figure for all models: how much of the prompts it expected in the cache of the replica it chose (`predicted`), and in that of the candidate holding the most (`best_available`). These are its predictions, not what the engine found. The counts are the router's own and start again at zero with it.

### Control plane

Written by every control-plane backend instance to VictoriaMetrics' Prometheus import endpoint. The liveness push runs once a minute and carries the inference node, replica, certificate and refused-request families together.

| Family | Type | Labels | Written by |
|---|---|---|---|
| `onprem_ai_control_plane_inference_node_connected` | gauge | `inference_node_id`, `display_name` | liveness push (`control_plane/node_liveness_series.py`) |
| `onprem_ai_control_plane_inference_node_gateway_connected` | gauge | `inference_node_id`, `display_name` | liveness push |
| `onprem_ai_control_plane_inference_node_gpu_health_monitoring_running` | gauge | `inference_node_id`, `display_name` | liveness push |
| `onprem_ai_control_plane_inference_node_machine_restart_streak` | gauge | `inference_node_id`, `display_name` | liveness push, every registered node: the machine restarts of its open streak, from the streak's error report (`control_plane/machine_restarts.py`); 0 without one |
| `onprem_ai_control_plane_inference_service_replica_running` | gauge | `inference_node_id`, `display_name`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id` | liveness push |
| `onprem_ai_control_plane_inference_service_replica_routable` | gauge | `inference_node_id`, `display_name`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id` | liveness push |
| `onprem_ai_control_plane_inference_service_replica_report_age_seconds` | gauge | `inference_node_id`, `display_name`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id` | liveness push |
| `onprem_ai_control_plane_inference_service_replica_gpu_vram_allocated_bytes` | gauge | `inference_node_id`, `display_name`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id`, `gpu_uuid` | liveness push |
| `onprem_ai_control_plane_inference_service_replica_stopped_after_machine_restarts` | gauge | `inference_node_id`, `display_name`, `inference_service_id`, `inference_service_replica_id`, `routing_model_id` | liveness push, every desired replica: 1 while it is FAILED with `inference-service-replica-stopped-after-machine-restarts`, 0 otherwise |
| `onprem_ai_control_plane_certificate_not_valid_after_seconds` | gauge | `certificate`, `endpoint`, `source`, `sha256_fingerprint` | liveness push (`control_plane/certificate_expiry_series.py`) |
| `onprem_ai_control_plane_requests_refused_total` | counter | `caller`, `authentication`, `status_class`, `route`, `cp_backend_instance_id` | liveness push (`control_plane/refused_request_series.py`) |
| `onprem_ai_control_plane_operator_action` | gauge | `action`, `routing_model_id` | one sample per deploy, restart or undeploy (`control_plane/operator_actions.py`) |
| `onprem_ai_control_plane_smoke_test_ok` | gauge | `inference_service_id`, `routing_model_id`, `request_target`, `reason` (failed checks only) | smoke test, one sample per check (`control_plane/smoke_tests.py`) |
| `onprem_ai_control_plane_smoke_test_latency_seconds` | gauge | `inference_service_id`, `routing_model_id`, `request_target`, `reason` (failed checks only) | smoke test, only when the API gateway answered |
| `onprem_ai_control_plane_smoke_test_status_code` | gauge | `inference_service_id`, `routing_model_id`, `request_target`, `reason` (failed checks only) | smoke test, only when the API gateway answered |

The control plane's own process measurements are not pushed. They are written every 5 seconds into the `metrics_history.prom` file of an error report package (`control_plane/error_reports/rings.py`), in the Prometheus text format, so a package imports into VictoriaMetrics with `/api/v1/import/prometheus`. Each is a gauge without labels:

| Family | Type | Labels |
|---|---|---|
| `onprem_ai_control_plane_resident_memory_bytes` | gauge | none |
| `onprem_ai_control_plane_cpu_seconds_total` | gauge | none |
| `onprem_ai_control_plane_open_file_descriptors` | gauge | none |
| `onprem_ai_control_plane_event_loop_lag_seconds` | gauge | none |
| `onprem_ai_control_plane_database_pool_size` | gauge | none |
| `onprem_ai_control_plane_database_pool_checked_out` | gauge | none |
| `onprem_ai_control_plane_redis_round_trip_seconds` | gauge | none |
| `onprem_ai_control_plane_connected_inference_nodes` | gauge | none |
| `onprem_ai_control_plane_socketio_clients` | gauge | none |
| `onprem_ai_control_plane_uptime_seconds` | gauge | none |

This contract covers the transport only. The division of work — the inference node produces signals; the control plane judges, records, and notifies — is defined in [`docs/architecture/metrics-and-observability.md`](../docs/architecture/metrics-and-observability.md).
