import asyncio
import uuid
from collections.abc import Awaitable, Callable
from datetime import UTC, datetime
from typing import Annotated
import logging
from contextlib import asynccontextmanager

import httpx
import socketio
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker
from fastapi import Depends, FastAPI
from starlette.middleware.sessions import SessionMiddleware

from control_plane.agent_reads import shared_with_agents
from control_plane.application import ControlPlaneApplication
from control_plane.long_transactions import LongTransactionWatch
from control_plane.model_weight_providers_api import router as model_weight_providers_router
from control_plane.catalog_git_server import router as catalog_git_server_router
from control_plane.image_registry_sizes import image_registry_http_client
from control_plane.control_plane_api_keys import router as control_plane_api_keys_router
from control_plane.users import router as users_router
from control_plane.oidc import router as oidc_router
from control_plane.single_sign_on_settings import (
    MAXIMUM_SESSION_MAX_AGE_SECONDS,
    verify_deployment_single_sign_on_settings,
)
from control_plane.single_sign_on_settings_api import router as single_sign_on_settings_router
from control_plane.api_gateway_keys import router as api_gateway_keys_router
from control_plane.alert_silences import keep_acknowledgements_alive
from control_plane.alerts import AlertsRelay, router as alerts_router
from control_plane.alert_notifications_api import router as alert_notifications_router
from control_plane.audit_agent_reads import router as audit_agent_reads_router
from control_plane.audit_routes import router as audit_log_router
from control_plane.disk_usage_reads import router as disk_usage_router
from control_plane.disk_usage_prune import AutomaticDiskCleanup
from control_plane.untracked_cached_fileset_directories import UntrackedCachedFilesetDirectoryBroker
from control_plane.disk_usage_prune import router as disk_usage_prune_router
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.auth import router as auth_router
from control_plane.build_version import ControlPlaneVersionResponse, installed_build_version
from control_plane.catalog import router as catalog_router
from control_plane.deploy_profile_checks.routes import router as deploy_profile_checks_router
from control_plane.deploy_profile_reads import router as deploy_profile_reads_router
from control_plane.deploy_profile_revision_reads import router as deploy_profile_revision_reads_router
from control_plane.service_api_keys import ServiceApiKeyManager
from control_plane.service_uptime import router as service_uptime_router
from control_plane.service_uptime_agent_reads import router as service_uptime_agent_reads_router
from control_plane.service_uptime_timeline import router as service_uptime_timeline_router
from control_plane.metrics_inference_node_samples import (
    router as metrics_inference_node_samples_router,
)
from control_plane.metrics_queries import router as metrics_queries_router
from control_plane.metrics_unsuccessful_requests import router as metrics_unsuccessful_requests_router
from control_plane.metrics_usage import router as metrics_usage_router
from control_plane.inference_node_agent_reads import router as inference_node_agent_reads_router
from control_plane.usage_agent_reads import router as usage_agent_reads_router
from control_plane.log_expectations import log_expected_exception
from control_plane.outbound_http import external_http_client, internal_service_http_client
from control_plane.trusted_certificate_authorities import (
    load_trusted_certificate_authorities_at_start,
    report_unusable_trusted_certificate_authorities,
)
from control_plane.smoke_tests import (
    SmokeTestSeriesWriter,
    build_smoke_test_series_writer,
    start_smoke_test_runner,
)
from control_plane.management import start_snapshot_request_runner
from control_plane.network_settings_api import network_settings_router
from control_plane.network_settings_change import NetworkSettingsFollower
from control_plane.node_liveness_series import start_node_liveness_series_runner
from control_plane.catalog_sources import (
    router as model_catalogs_router,
)
from control_plane.catalog_files_api import router as catalog_files_router
from control_plane.catalog_drafts_api import router as catalog_drafts_router
from control_plane.agent_skills import router as agent_skills_router
from control_plane.catalog_import import prepare_model_catalogs_at_start, run_first_import_retries
from control_plane.catalog_update_checks import run_model_catalog_update_checks
from control_plane.hardware_catalog import seed_hardware_catalog
from control_plane.compute_device_processes import (
    ComputeDeviceProcessBroker,
)
from control_plane.inference_node_maintenance import InferenceNodeMaintenanceBroker
from control_plane.inference_node_restart import InferenceNodeRestartBroker
from control_plane.container_inspect import ContainerInspectBroker
from control_plane.host_log_read import HostLogReadBroker
from control_plane.replica_jobs import ReplicaJobBroker
from control_plane.replica_benchmarks import router as replica_benchmarks_router
from control_plane.capability_tests import router as capability_tests_router
from control_plane.inference_service_replica_events import (
    router as inference_service_replica_events_router,
)
from control_plane.container_inspect import (
    router as container_inspect_router,
)
from control_plane.inference_node_maintenance import (
    router as inference_node_maintenance_router,
)
from control_plane.inference_node_restart import (
    router as inference_node_restart_router,
)
from control_plane.cached_file_set_directory import CachedFileSetDirectoryBroker
from control_plane.cached_file_set_directory import (
    router as cached_file_set_directory_router,
)
from control_plane.compute_device_processes import (
    router as compute_device_processes_router,
)
from control_plane.config import settings, verify_required_secrets
from control_plane.prometheus_api import router as prometheus_api_router
from control_plane.provisioned_control_plane_api_key import (
    apply_provisioned_control_plane_api_key,
)
from control_plane.feature_flags import resolved_features
from control_plane.console_logs.buffer import create_console_log_buffer
from control_plane.console_logs.bus import ConsoleLogBus, create_console_log_bus
from control_plane.console_logs.archive import ConsoleLogArchiveCoordinator
from control_plane.console_logs.domain import ConsoleLogChunkRecord
from control_plane.console_logs.follows import (
    ConsoleLogFollow,
    forward_console_log_follow_change,
    live_console_log_follows_of_inference_node,
)
from control_plane.console_logs.ingest import ConsoleLogIngester
from control_plane.console_logs.routes import router as console_log_streams_router
from control_plane.logs import router as logs_router
from control_plane.console_logs.socket_channel import (
    emit_console_log_chunk,
    emit_console_log_stream_state,
)
from control_plane.software_updates.bus import (
    SoftwareUpdateBus,
    create_software_update_bus,
)
from control_plane.software_updates.ingest import SoftwareUpdateIngester
from control_plane.software_updates.routes import (
    build_distribution_service_client,
    router as software_updates_router,
)
from control_plane.software_updates.socket_channel import emit_software_update_notice
from control_plane.software_updates.control_plane_updates import (
    UpdateSidecarClient,
    router as control_plane_software_updates_router,
)
from control_plane.software_updates.components import router as software_components_router
from control_plane.control_plane_instances import ControlPlaneInstanceRegistry
from control_plane.database import engine, get_session, session_factory
from control_plane.schema_verification import require_matching_database_schema
from control_plane.desired_state import DesiredStateBuilder
from control_plane.docs import router as docs_router
from control_plane.llms_txt import router as llms_txt_router
from control_plane.docs_content import DOCUMENTATION_DIRECTORY, check_documentation_directory
from control_plane.env_files import router as env_files_router
from control_plane.error_trace_policy_api import router as error_trace_policy_router
from control_plane.error_reports.agent_reads import router as error_report_agent_reads_router
from control_plane.error_reports.commands import router as error_reports_router
from control_plane.error_reports.submit import router as error_report_submit_router
from control_plane.api_gateway_service_account import apply_api_gateway_service_account
from control_plane.error_reports.http import (
    RequestBodyCaptureMiddleware,
    register_exception_handlers,
)
from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampler,
    MetricsSampleRing,
)
from control_plane.error_reports.scratch import (
    ensure_scratch_writable,
    remove_orphaned_scratch_directories,
)
from control_plane.error_reports.seed import (
    COLLECTOR_TIMEOUT_SECONDS,
    configure_error_reports,
    drain_seed_tasks,
    reconcile_interrupted_collections,
    spawn_collector,
)
from control_plane.deployment_plan_transfers import DeploymentPlanTransfers
from control_plane.file_transfers.bytestream_server import ByteStreamServicer
from control_plane.file_transfers.coordinator import (
    FileTransferCoordinator,
    reconcile_interrupted_retrievals,
    remove_stale_staged_file_transfers,
)
from control_plane.hardware_fingerprint import router as hardware_fingerprint_router
from control_plane.inference_nodes import (
    InferenceNodeRegistry,
)
from control_plane.inference_nodes import (
    router as inference_nodes_router,
)
from control_plane.inference_services import ReplicaPreparationServices
from control_plane.inference_services import router as inference_services_router
from control_plane.deployed_profile_reads import router as deployed_profile_reads_router
from control_plane.model_weight_upgrade import redeploy_replicas_with_renamed_model_weights
from control_plane.host_ram_allocation import fill_host_ram_allocated_from_snapshots
from control_plane.license_keys import router as license_keys_router
from control_plane.license_validation import LicenseValidationClient
from control_plane.live_snapshots import router as live_channels_router
from control_plane.admin_ui import admin_ui
from control_plane.operator_surfaces import router as operator_surfaces_router
from control_plane.mcp_endpoint import build_mcp_application
from control_plane.devops_agent import socket_events as _devops_agent_socket_events  # noqa: F401 -- registers its Socket.IO events
from control_plane.devops_agent.api import router as devops_agent_router
from control_plane.devops_agent.service import (
    DEVOPS_AGENT_SERVICE,
    DevopsAgentService,
    configure_devops_agent,
)
from control_plane.management import InferenceManagementService, ManagementServer
from control_plane.certificate_maintenance import start_certificate_maintenance_runner
from control_plane.transport_endpoint_health import start_transport_endpoint_health_check
from control_plane.ip_locations import (
    IpLocationLookup,
    LicenseServerLocationClient,
    RequesterLocationCache,
    license_key_reader,
    start_ip_location_lookup,
)
from control_plane.locations import router as locations_router
from control_plane.inference_node_membership import InferenceNodeMembership
from control_plane.document_object_store import (
    DocumentObjectStore,
    build_document_object_store,
)
from control_plane.model_storage import ModelStorageBroker
from control_plane.model_weights import router as model_weights_router
from control_plane.operator_actions import (
    OperatorActionSeriesWriter,
    build_operator_action_series_writer,
)
from control_plane.alertmanager_delivery import (
    AlertmanagerDelivery,
    apply_announced_alert_notifications,
    configure_alertmanager_delivery,
)
from control_plane.notifications import (
    ALERT_NOTIFICATIONS_CONFIG_CHANGED,
    INFERENCE_NODE_CONSOLE_LOG_FOLLOW_CHANGED,
    INFERENCE_NODE_DESIRED_STATE_REVISION_CREATED,
    ControlPlaneNotificationBus,
    create_control_plane_notification_bus,
)
from control_plane.observed_progress import create_inference_node_observed_progress_cache
from control_plane.certificate_authority import require_active_root
from control_plane.certificates_api import certificates_router
from control_plane.package_store import PackageStore, build_package_store
from control_plane.schemas import User
from control_plane.settings_api import (
    config_router,
    ensure_control_plane_settings,
    gateway_router,
)
from control_plane.socketio_server import (
    configure_socketio,
    socketio_server,
    start_socketio_background_tasks,
    stop_socketio_background_tasks,
)
from control_plane.telemetry import create_inference_node_telemetry_cache
from control_plane.inference_node_usage_history import InferenceNodeUsageHistoryReader
from control_plane.models import InferenceNodeRow
from control_plane.victoria_metrics import (
    VictoriaMetricsQueries,
    configure_process_victoria_metrics_queries,
)

logger = logging.getLogger("uvicorn.error")

# How long shutdown waits for error report seeds that are still being written. Bounded,
# because a backend instance must not wait on a slow disk for ever to exit.
SEED_DRAIN_TIMEOUT_SECONDS = 10.0
# Everything this package logs goes through one of these. Under uvicorn's own logging
# configuration ``uvicorn`` and ``uvicorn.access`` stop propagating, so a handler on the
# root logger alone would see none of it.
LOG_RING_LOGGER_NAMES = ("", "uvicorn", "uvicorn.error", "uvicorn.access")


def _reaches(logger_to_check: logging.Logger, installed_on: list[logging.Logger]) -> bool:
    """Whether a record logged here already reaches a logger the ring is installed on."""
    current: logging.Logger | None = logger_to_check
    while current is not None:
        if current in installed_on:
            return True
        current = current.parent if current.propagate else None
    return False


def install_log_ring(log_ring_handler: LogRingHandler) -> list[logging.Logger]:
    """Put the ring on the root logger, and on any uvicorn logger that does not reach it.

    One line must reach the ring exactly once: a log_tail.txt that shows every line twice
    is harder to read than no log tail at all. So a logger whose records already propagate
    to a logger holding the handler does not get its own.
    """
    installed_on: list[logging.Logger] = []
    for logger_name in LOG_RING_LOGGER_NAMES:
        candidate = logging.getLogger(logger_name)
        if not _reaches(candidate, installed_on):
            candidate.addHandler(log_ring_handler)
            installed_on.append(candidate)
    return installed_on


async def _forward_desired_state_revisions(
    control_plane_notification_bus: ControlPlaneNotificationBus,
    inference_management_service: InferenceManagementService,
    database_sessions: async_sessionmaker[AsyncSession],
) -> None:
    """Act on the requests other control-plane backend instances hand this one.

    Three event types: a new desired-state revision (push it), a changed console log
    follow (re-read its row and send the node the follow request or the stop), and a
    stored alert notification change (rebuild the Alertmanager files, on the machine that
    runs Alertmanager). Redis is a non-authoritative hint: all three re-read PostgreSQL.
    Notifications published by this instance are skipped because the mutating request
    already acted locally.
    """
    retry_delay_seconds = 1.0
    while True:
        try:
            async for notification in (
                control_plane_notification_bus.subscribe_to_inference_node_state_changes()
            ):
                retry_delay_seconds = 1.0
                if notification.cp_backend_instance_id == settings.cp_backend_instance_id:
                    continue
                if notification.event_type == ALERT_NOTIFICATIONS_CONFIG_CHANGED:
                    await apply_announced_alert_notifications(database_sessions)
                    continue
                if notification.inference_node_id is None:
                    continue
                if (
                    notification.event_type == INFERENCE_NODE_CONSOLE_LOG_FOLLOW_CHANGED
                    and notification.console_log_stream_id is not None
                ):
                    try:
                        await forward_console_log_follow_change(
                            database_sessions,
                            inference_management_service,
                            inference_node_id=notification.inference_node_id,
                            console_log_stream_id=notification.console_log_stream_id,
                        )
                    except Exception as follow_error:
                        log_expected_exception(
                            "Could not forward console log follow %s of inference node "
                            "%s announced by control-plane backend instance %s (%s): %s; "
                            "the live logs resume with their next renewal",
                            notification.console_log_stream_id,
                            notification.inference_node_id,
                            notification.cp_backend_instance_id,
                            type(follow_error).__name__,
                            follow_error,
                        )
                    continue
                if notification.event_type != INFERENCE_NODE_DESIRED_STATE_REVISION_CREATED:
                    continue
                if not inference_management_service.has_connected_stream(
                    notification.inference_node_id
                ):
                    continue
                try:
                    await inference_management_service.push_desired_state(
                        notification.inference_node_id
                    )
                except Exception as push_error:
                    log_expected_exception(
                        "Could not push desired state announced by control-plane backend "
                        "instance %s for inference node %s (%s): %s",
                        notification.cp_backend_instance_id,
                        notification.inference_node_id,
                        type(push_error).__name__,
                        push_error,
                    )
        except asyncio.CancelledError:
            raise
        except Exception as subscription_error:
            log_expected_exception(
                "Desired-state notification subscription failed (%s): %s; "
                "resubscribing in %.1f seconds",
                type(subscription_error).__name__,
                subscription_error,
                retry_delay_seconds,
            )
            await asyncio.sleep(retry_delay_seconds)
            retry_delay_seconds = min(retry_delay_seconds * 2, 30.0)


async def _forward_software_update_notices(software_update_bus: SoftwareUpdateBus) -> None:
    """Deliver the software update notices the bus carries to this instance's subscribers.

    Every control-plane backend instance runs this task, the one holding the
    node's management stream included: the emit path is the bus notification
    alone, exactly the console log chunk arc's one-delivery-path rule.
    """
    retry_delay_seconds = 1.0
    while True:
        try:
            async for record in software_update_bus.subscribe():
                retry_delay_seconds = 1.0
                await emit_software_update_notice(socketio_server, record)
        except asyncio.CancelledError:
            raise
        except Exception as subscription_error:
            log_expected_exception(
                "Software update notification subscription failed (%s): %s; "
                "subscribed browsers see live update progress pause until it "
                "resubscribes in %.1f seconds, while the updates themselves "
                "proceed on the inference nodes",
                type(subscription_error).__name__,
                subscription_error,
                retry_delay_seconds,
            )
            await asyncio.sleep(retry_delay_seconds)
            retry_delay_seconds = min(retry_delay_seconds * 2, 30.0)


async def _forward_console_log_chunks(console_log_bus: ConsoleLogBus) -> None:
    """Deliver the console log chunks and stream states the bus carries to this
    instance's subscribers.

    Every control-plane backend instance runs this task, the one holding the node's
    management stream included: the emit path is the bus notification alone, so there
    is one delivery path rather than a local one and a distributed one that can
    disagree. A chunk emitted to a room nobody joined is python-socketio's cheapest
    call, which is what keeps this loop from needing a subscriber check.
    """
    retry_delay_seconds = 1.0
    while True:
        try:
            async for notification in console_log_bus.subscribe():
                retry_delay_seconds = 1.0
                if isinstance(notification, ConsoleLogChunkRecord):
                    await emit_console_log_chunk(socketio_server, notification)
                else:
                    await emit_console_log_stream_state(socketio_server, notification)
        except asyncio.CancelledError:
            raise
        except Exception as subscription_error:
            log_expected_exception(
                "Console log chunk subscription failed (%s): %s; subscribed browsers "
                "see the live view pause until it resubscribes in %.1f seconds, and "
                "the replay window and the registry row keep what they already hold",
                type(subscription_error).__name__,
                subscription_error,
                retry_delay_seconds,
            )
            await asyncio.sleep(retry_delay_seconds)
            retry_delay_seconds = min(retry_delay_seconds * 2, 30.0)


async def _shutdown_step(name: str, step: Callable[[], Awaitable[None]]) -> None:
    """One teardown step, guarded: a failure is logged with its complete
    reason and the shutdown continues, so one refusing resource can never
    cost the lifetime of another -- every step after it still runs (the
    distribution service client's close, the relays', the writer's)."""
    try:
        await step()
    except Exception as error:  # noqa: BLE001 -- the guard this is
        log_expected_exception(
            "The shutdown step '%s' failed (%s): %s; the shutdown continues "
            "with the remaining steps",
            name,
            type(error).__name__,
            error,
        )


@asynccontextmanager
async def lifespan(application: FastAPI):
    # Before anything else: a control plane whose image holds no documentation is a
    # broken build, and it says so at its start instead of on the first page read.
    check_documentation_directory(DOCUMENTATION_DIRECTORY)
    control_plane_notification_bus = create_control_plane_notification_bus()
    inference_node_telemetry_cache = create_inference_node_telemetry_cache()
    inference_node_observed_progress_cache = create_inference_node_observed_progress_cache()
    console_log_buffer = create_console_log_buffer()
    console_log_bus = create_console_log_bus()
    console_log_forwarding_task: asyncio.Task[None] | None = None
    software_update_bus = create_software_update_bus()
    software_update_forwarding_task: asyncio.Task[None] | None = None
    # The operator's own certificate authorities, loaded once before any outbound
    # client is built, so every connection this process makes trusts the one set
    # the folder held at start: a file the operator
    # copies in later is trusted after `sudo onprem-ai-ctl restart`, never at the
    # next connection. Reading the folder is real disk I/O on a mount the
    # deployment owns, so it is offloaded, as the secrets reads below
    # are.
    await asyncio.to_thread(load_trusted_certificate_authorities_at_start)
    # The distribution service (the license server's download service) is a
    # destination outside the machine: its client takes the operator's proxy and
    # trusts the operator's certificate authorities.
    distribution_service_client = await build_distribution_service_client()
    control_plane_instance_registry = ControlPlaneInstanceRegistry(session_factory)
    management_server: ManagementServer | None = None
    package_store: PackageStore | None = None
    document_object_store: DocumentObjectStore | None = None
    model_catalog_seeding_task: asyncio.Task | None = None
    model_catalog_first_import_task: asyncio.Task | None = None
    model_weight_upgrade_task: asyncio.Task | None = None
    host_ram_booking_fill_task: asyncio.Task | None = None
    hardware_catalog_seeding_task: asyncio.Task | None = None
    model_catalog_update_check_task: asyncio.Task | None = None
    smoke_test_task: asyncio.Task | None = None
    smoke_test_series_writer: SmokeTestSeriesWriter | None = None
    snapshot_request_task: asyncio.Task | None = None
    node_liveness_series_task: asyncio.Task | None = None
    certificate_maintenance_task: asyncio.Task | None = None
    transport_endpoint_health_task: asyncio.Task | None = None
    ip_location_lookup_task: asyncio.Task | None = None
    # The one pool for the license server's location and public address answers. The
    # license server is a destination outside the machine: its client takes the
    # operator's proxy and trusts the operator's certificate authorities.
    license_server_location_http_client = await external_http_client()
    file_transfer_coordinator: FileTransferCoordinator | None = None
    console_log_archive_coordinator: ConsoleLogArchiveCoordinator | None = None
    compute_device_process_broker: ComputeDeviceProcessBroker | None = None
    cached_file_set_directory_broker: CachedFileSetDirectoryBroker | None = None
    untracked_cached_fileset_directory_broker: UntrackedCachedFilesetDirectoryBroker | None = None
    inference_node_restart_broker: InferenceNodeRestartBroker | None = None
    inference_node_maintenance_broker: InferenceNodeMaintenanceBroker | None = None
    container_inspect_broker: ContainerInspectBroker | None = None
    host_log_read_broker: HostLogReadBroker | None = None
    replica_job_broker: ReplicaJobBroker | None = None
    if settings.control_plane_development_checkout:
        logger.info(
            "This control plane runs from a development checkout "
            "(CONTROL_PLANE_DEVELOPMENT_CHECKOUT=1): the page labels its version \"dev\""
        )
    victoria_metrics_queries: VictoriaMetricsQueries | None = None
    # The one pool for asking the API gateway's health (LAN URL detection). The API
    # gateway is one of the control plane's own services: its client never goes
    # through the operator's proxy.
    api_gateway_health_client = await internal_service_http_client()
    application.state.api_gateway_health_client = api_gateway_health_client
    # The one pool for asking image registries how much a model image downloads. A
    # registry is a destination outside the machine: its client takes the operator's
    # proxy and trusts the operator's certificate authorities.
    image_registry_client = await image_registry_http_client()
    application.state.image_registry_client = image_registry_client
    alerts_relay: AlertsRelay | None = None
    alert_acknowledgement_task: asyncio.Task | None = None
    alertmanager_delivery: AlertmanagerDelivery | None = None
    operator_action_series_writer: OperatorActionSeriesWriter | None = None
    cp_backend_instance_lease_task: asyncio.Task | None = None
    management_address_follower_task: asyncio.Task | None = None
    network_settings_follower_task: asyncio.Task | None = None
    desired_state_forwarding_task: asyncio.Task | None = None
    socketio_tasks_started = False
    # The log ring starts filling before anything else in this lifespan can fail, so a
    # failure during startup still has the lines that led to it (docs/architecture/error-reports.md, "Capture in two stages"). The writer
    # itself is configured further down, once its session factory has a live engine.
    log_ring_handler = LogRingHandler()
    log_ring_handler.setFormatter(
        logging.Formatter("%(asctime)s %(levelname)s %(name)s %(message)s")
    )
    log_ring_loggers = install_log_ring(log_ring_handler)
    metrics_ring = MetricsSampleRing()
    metrics_sampler: MetricsSampler | None = None
    long_transaction_watch: LongTransactionWatch | None = None
    # The license server is a destination outside the machine: the validation
    # client's pool takes the operator's proxy and trusts the operator's certificate
    # authorities.
    license_validation_client = LicenseValidationClient(
        await external_http_client(timeout=settings.license_server_timeout_seconds)
    )
    application.state.license_validation_client = license_validation_client
    application.state.distribution_service_client = distribution_service_client
    # The update-sidecar exists only in an installed control plane; without one the
    # control plane's own update is unavailable here and says why. It is one of the
    # control plane's own services: its client never goes through the operator's
    # proxy.
    update_sidecar_client = (
        UpdateSidecarClient(
            settings.update_sidecar_url,
            await internal_service_http_client(timeout=httpx.Timeout(60.0)),
        )
        if settings.update_sidecar_url
        else None
    )
    application.state.update_sidecar_client = update_sidecar_client
    model_storage_broker = ModelStorageBroker(session_factory, settings)
    try:
        # Before anything is built: a control-plane backend instance without its secrets
        # cannot serve a session and cannot read the stored license key, and the operator
        # who mounted them wrongly must learn that now rather than at the first request
        # that needed one. Reading these small files is real disk I/O on an unknown
        # mount, so it is offloaded.
        await asyncio.to_thread(verify_required_secrets, settings)
        # The same for the single sign-on settings the deployment manages: an
        # OIDC_ISSUER_URL without its client id, or a secret file that cannot be read,
        # stops the start with every reason instead of failing the first sign-in.
        await asyncio.to_thread(verify_deployment_single_sign_on_settings, settings)
        # Before anything queries the database: a database at another schema version
        # than this code would fail every inference node's connection at its first
        # query, with the nodes showing as disconnected and no reason anywhere.
        await require_matching_database_schema(engine)
        # The control plane API key the deployment provides as a digest file, when it
        # provides one: its row exists before the first request, so a provisioning
        # system's first call already authenticates. Settings that cannot be applied
        # stop the start with every reason, as the single sign-on ones do.
        await apply_provisioned_control_plane_api_key(settings, session_factory)
        # The API gateway's own key, generated by the installer, so the gateway's first
        # error report already authenticates. A digest that cannot be applied stops the
        # start with the reason, as the provided key's does.
        await apply_api_gateway_service_account(settings, session_factory)
        # Local disk is scratch: the seed and the collector write into the temporary
        # directory, and the bytes that must survive go to object storage.
        await ensure_scratch_writable()
        package_store = build_package_store()
        application.state.package_store = package_store
        # Here, not at the first error report: a control plane that cannot reach its
        # object storage cannot collect one package, and the reason -- the endpoint and
        # what the store answered -- is actionable now.
        await package_store.check_reachable()
        # The same object storage, reached through its own client, holds model catalog
        # content; the two stores are closed and fail independently. Built after the
        # reachability check because it uses the same endpoint and bucket, so a store
        # the package store could not reach is not one this one gets to rediscover.
        document_object_store = build_document_object_store()
        application.state.document_object_store = document_object_store
        # The store every model catalog build reads from, for the readers that hold
        # no request (the inference service inventory, uptime, model artifact groups).
        from control_plane.model_catalog_built_state import model_catalog_built_states, prepare_code_version

        model_catalog_built_states.use_object_store(document_object_store)
        # Every build's key names the code version, a digest over the package's source
        # files: read once here, in a worker thread, never by a request on the loop.
        await prepare_code_version()
        await control_plane_notification_bus.verify_connection()
        application.state.control_plane_notification_bus = control_plane_notification_bus
        await inference_node_telemetry_cache.verify_connection()
        # Deploys read each GPU's measured use from it to know what is free.
        application.state.inference_node_telemetry_cache = inference_node_telemetry_cache
        await inference_node_observed_progress_cache.verify_connection()
        # The console log path's two Redis uses -- the replay window and the chunk
        # bus -- fail closed here for the same reason the notification bus does: an
        # instance that cannot reach them delivers neither live chunks nor replay, and
        # the operator learns that at startup rather than at the first watched update.
        await console_log_buffer.verify_connection()
        await console_log_bus.verify_connection()
        await software_update_bus.verify_connection()
        application.state.inference_node_observed_progress_cache = (
            inference_node_observed_progress_cache
        )
        from control_plane.api_gateway_sparklines import create_api_gateway_sparkline_reader
        from control_plane.victoria_metrics import validate_query_url

        if settings.victoria_metrics_query_url:
            victoria_metrics_queries = VictoriaMetricsQueries(
                query_url=validate_query_url(settings.victoria_metrics_query_url),
                # VictoriaMetrics is one of the control plane's own services: the
                # client never goes through the operator's proxy.
                client=await internal_service_http_client(timeout=httpx.Timeout(10.0)),
            )
            application.state.victoria_metrics_queries = victoria_metrics_queries
            configure_process_victoria_metrics_queries(victoria_metrics_queries)
        # The alerts relay onto the central evaluation services: one pool for
        # the Alerts page's two reads. Built only when the deployment named an
        # evaluation service, so a deployment without one says "not
        # configured" instead of failing as though the service were down.
        if settings.vmalert_url is not None:
            alerts_relay = AlertsRelay(
                vmalert_url=settings.vmalert_url,
                alertmanager_url=settings.alertmanager_url or "",
                # The alert evaluation service is one of the control plane's own
                # services: the client never goes through the operator's proxy.
                client=await internal_service_http_client(timeout=httpx.Timeout(10.0)),
            )
            application.state.alerts_relay = alerts_relay
            # Acknowledged alerts stay acknowledged while they fire
            # (control_plane.alert_silences): every instance extends them; an
            # extension is idempotent.
            if alerts_relay.silences_available:
                alert_acknowledgement_task = asyncio.create_task(
                    keep_acknowledgements_alive(alerts_relay)
                )
        # The alert notification configuration's way to Alertmanager: written on the
        # machine that runs it, announced on the notification bus elsewhere
        # (control_plane.alertmanager_delivery).
        if settings.alertmanager_url is not None:
            alertmanager_delivery = AlertmanagerDelivery(
                alertmanager_url=settings.alertmanager_url,
                # Alertmanager is one of the control plane's own services: the
                # client never goes through the operator's proxy.
                client=await internal_service_http_client(timeout=httpx.Timeout(10.0)),
                control_plane_notification_bus=control_plane_notification_bus,
            )
            configure_alertmanager_delivery(alertmanager_delivery)
        # The operator-action samples the model test request rule suppresses on;
        # None (no import endpoint) simply means the rule never suppresses.
        operator_action_series_writer = await build_operator_action_series_writer()
        if operator_action_series_writer is not None:
            application.state.operator_action_series_writer = operator_action_series_writer
        # The API gateway's live windows: same Redis as the notification bus, read-only,
        # so the live channel has something to emit the moment a gateway publishes.
        configure_socketio(
            inference_node_telemetry_cache,
            inference_node_observed_progress_cache,
            create_api_gateway_sparkline_reader(),
            console_log_buffer=console_log_buffer,
            alerts_relay=alerts_relay,
            # Always wired: without a metrics store the channel says so on the page
            # instead of leaving the charts silently empty.
            inference_node_usage_history_reader=InferenceNodeUsageHistoryReader(
                victoria_metrics_queries, inference_node_telemetry_cache
            ),
        )
        await start_socketio_background_tasks()
        socketio_tasks_started = True
        # The default model catalog, seeded from the content that ships inside this
        # image. Backgrounded and self-guarding: startup does not wait on it and does
        # not depend on it, and a seeding that fails records its complete reason on
        # the catalog's row, where Configuration → Catalogs shows it.
        model_catalog_seeding_task = asyncio.create_task(
            prepare_model_catalogs_at_start(document_object_store)
        )

        # The first import of a catalog that failed is tried again on its own.
        model_catalog_first_import_task = asyncio.create_task(
            run_first_import_retries(document_object_store)
        )

        # The hardware catalog, from the directory that ships in this image, the
        # same way: backgrounded, self-guarding, and reported when it fails.
        hardware_catalog_seeding_task = asyncio.create_task(
            seed_hardware_catalog(document_object_store)
        )
        # Every catalog's source asked for its newest revision on a schedule; every
        # instance schedules the round and the one that takes its lock runs it.
        model_catalog_update_check_task = asyncio.create_task(
            run_model_catalog_update_checks(document_object_store)
        )
        # The control plane's own API gateway keys (the smoke test's, the
        # playground's): created fresh at every startup, held in memory, and
        # replaced by the same operation a timed rotator would call. The smoke
        # test runner starts only after its key exists.
        service_api_keys = ServiceApiKeyManager()
        await service_api_keys.ensure_service_keys(session_factory)
        application.state.service_api_keys = service_api_keys
        smoke_test_series_writer = await build_smoke_test_series_writer()
        smoke_test_task = start_smoke_test_runner(service_api_keys, smoke_test_series_writer)
        # Before the instance registers: registration reads the settings row's
        # stored management address, and the row must exist for the
        # installation-time seeds (migration 0049) to be adopted at its
        # creation.
        await ensure_control_plane_settings(session_factory)
        await control_plane_instance_registry.register_cp_backend_instance()
        cp_backend_instance_lease_task = asyncio.create_task(
            control_plane_instance_registry.maintain_cp_backend_instance_lease()
        )
        inference_node_registry = InferenceNodeRegistry(
            session_factory,
            control_plane_notification_bus=control_plane_notification_bus,
            observed_progress_cache=inference_node_observed_progress_cache,
        )
        file_transfer_coordinator = FileTransferCoordinator(
            session_factory, package_store=package_store
        )
        application.state.file_transfer_coordinator = file_transfer_coordinator
        await file_transfer_coordinator.start()
        # Console log archives share the transfer registry, so the ByteStream server
        # authorizes their uploads exactly as it does error report packages.
        console_log_archive_coordinator = ConsoleLogArchiveCoordinator(
            session_factory,
            document_object_store=document_object_store,
            console_log_bus=console_log_bus,
            registry=file_transfer_coordinator.registry,
        )
        await console_log_archive_coordinator.start()

        async def _live_console_log_follows(
            inference_node_id: uuid.UUID,
        ) -> list[ConsoleLogFollow]:
            async with session_factory() as database_session:
                return await live_console_log_follows_of_inference_node(
                    database_session, inference_node_id, now=datetime.now(UTC)
                )
        compute_device_process_broker = ComputeDeviceProcessBroker()
        application.state.compute_device_process_broker = compute_device_process_broker
        cached_file_set_directory_broker = CachedFileSetDirectoryBroker()
        application.state.cached_file_set_directory_broker = cached_file_set_directory_broker
        untracked_cached_fileset_directory_broker = UntrackedCachedFilesetDirectoryBroker()
        application.state.untracked_cached_fileset_directory_broker = (
            untracked_cached_fileset_directory_broker
        )
        inference_node_restart_broker = InferenceNodeRestartBroker()
        application.state.inference_node_restart_broker = inference_node_restart_broker
        inference_node_maintenance_broker = InferenceNodeMaintenanceBroker()
        application.state.inference_node_maintenance_broker = inference_node_maintenance_broker
        container_inspect_broker = ContainerInspectBroker()
        application.state.container_inspect_broker = container_inspect_broker
        host_log_read_broker = HostLogReadBroker()
        application.state.host_log_read_broker = host_log_read_broker
        replica_job_broker = ReplicaJobBroker()
        application.state.replica_job_broker = replica_job_broker
        deployment_plan_transfers = DeploymentPlanTransfers()

        async def _end_removed_inference_node(inference_node_id: uuid.UUID) -> None:
            # A node that left: its stream here ends now, and every instance and page
            # hears of the change.
            inference_management_service.close_inference_node_stream(inference_node_id)
            await control_plane_notification_bus.publish_inference_node_state_changed(
                event_type="inference_node.administrative_state_changed",
                inference_node_id=inference_node_id,
            )

        inference_node_membership = InferenceNodeMembership(
            session_factory, on_inference_node_removed=_end_removed_inference_node
        )
        inference_management_service = InferenceManagementService(
            inference_node_registry=inference_node_registry,
            desired_state_builder=DesiredStateBuilder(session_factory),
            control_plane_topology_reader=(
                control_plane_instance_registry.read_control_plane_topology
            ),
            inference_node_telemetry_cache=inference_node_telemetry_cache,
            model_storage_broker=model_storage_broker,
            file_transfer_coordinator=file_transfer_coordinator,
            compute_device_process_broker=compute_device_process_broker,
            cached_file_set_directory_broker=cached_file_set_directory_broker,
            untracked_cached_fileset_directory_broker=untracked_cached_fileset_directory_broker,
            inference_node_restart_broker=inference_node_restart_broker,
            inference_node_maintenance_broker=inference_node_maintenance_broker,
            container_inspect_broker=container_inspect_broker,
            host_log_read_broker=host_log_read_broker,
            replica_job_broker=replica_job_broker,
            inference_node_event_cursor_reader=(
                inference_node_registry.latest_inference_node_event_sequences
            ),
            console_log_ingester=ConsoleLogIngester(
                session_factory, console_log_buffer, console_log_bus
            ),
            software_update_ingester=SoftwareUpdateIngester(
                session_factory, software_update_bus
            ),
            deployment_plan_transfers=deployment_plan_transfers,
            console_log_archive_coordinator=console_log_archive_coordinator,
            live_console_log_follows_reader=_live_console_log_follows,
            inference_node_membership=inference_node_membership,
            automatic_disk_cleanup=AutomaticDiskCleanup(session_factory),
        )
        application.state.inference_management_service = inference_management_service

        # The periodic snapshot pull (the replica deploy stage's report freshness
        # prerequisite) and the liveness series the node-lost alert reads,
        # both per backend instance: the pull reaches only the streams this
        # instance holds, and the series pushes the same authoritative
        # rows every instance reads.
        snapshot_request_task = start_snapshot_request_runner(inference_management_service)

        # Release 5.0 renamed every model weight by its model weights cache key; a
        # replica deployed before still mounts its weights under the earlier name. Once
        # the built-in catalog is seeded (the redeploy renders its current revision),
        # such replicas are replaced on their inference nodes. Backgrounded and
        # self-guarding: a service it cannot redeploy writes an error report naming it.
        async def _redeploy_renamed_replicas() -> None:
            if model_catalog_seeding_task is not None:
                await asyncio.gather(model_catalog_seeding_task, return_exceptions=True)

            async def _announce_node(inference_node_id: uuid.UUID) -> None:
                await inference_management_service.push_desired_state(inference_node_id)
                await control_plane_notification_bus.publish_inference_node_state_changed(
                    event_type=INFERENCE_NODE_DESIRED_STATE_REVISION_CREATED,
                    inference_node_id=inference_node_id,
                )

            await redeploy_replicas_with_renamed_model_weights(
                session_factory,
                ReplicaPreparationServices(
                    document_object_store=document_object_store,
                    observed_progress_cache=inference_node_observed_progress_cache,
                    telemetry_cache=inference_node_telemetry_cache,
                    # The redeploy keeps what already runs; no operator reads its disk
                    # warnings, so start-up asks no registry.
                    image_registry_client=None,
                ),
                _announce_node,
            )

        model_weight_upgrade_task = asyncio.create_task(_redeploy_renamed_replicas())

        # The host RAM booking of every replica deployed before the bookings were
        # recorded, from the deployed profile its service runs (migration 0135 cannot
        # reach object storage). Backgrounded and self-guarding: a profile it cannot
        # read writes an error report naming its service.
        host_ram_booking_fill_task = asyncio.create_task(
            fill_host_ram_allocated_from_snapshots(session_factory, document_object_store)
        )

        async def _announce_moved_management_address() -> None:
            # A moved address is part of every node's desired state: build and push it
            # here, and tell the other instances, as a save on the Configuration page
            # does (control_plane.model_weights.announce_desired_state_change).
            async with session_factory() as database_session:
                inference_node_ids = (
                    await database_session.scalars(select(InferenceNodeRow.inference_node_id))
                ).all()
            # Every node gets its announcement, whatever another one's does: the
            # failures are collected (asyncio.gather with return_exceptions is the
            # allSettled spelling; fail-fast would skip the remaining nodes) and raised
            # together, so the follower keeps the announcement due and reports it.
            async def _announce(inference_node_id: uuid.UUID) -> None:
                await inference_management_service.push_desired_state(inference_node_id)
                await control_plane_notification_bus.publish_inference_node_state_changed(
                    event_type=INFERENCE_NODE_DESIRED_STATE_REVISION_CREATED,
                    inference_node_id=inference_node_id,
                )

            outcomes = await asyncio.gather(
                *(_announce(inference_node_id) for inference_node_id in inference_node_ids),
                return_exceptions=True,
            )
            failures = [
                f"inference node {inference_node_id}: {type(outcome).__name__}: {outcome}"
                for inference_node_id, outcome in zip(inference_node_ids, outcomes, strict=True)
                if isinstance(outcome, BaseException)
            ]
            if failures:
                raise RuntimeError(
                    f"{len(failures)} of {len(inference_node_ids)} inference nodes did not "
                    "receive the moved address: " + "; ".join(failures)
                )

        management_address_follower_task = asyncio.create_task(
            control_plane_instance_registry.follow_management_address(
                _announce_moved_management_address
            )
        )
        network_settings_follower = NetworkSettingsFollower(session_factory)
        application.state.network_settings_follower = network_settings_follower
        network_settings_follower_task = asyncio.create_task(network_settings_follower.run())
        node_liveness_series_task = start_node_liveness_series_runner(session_factory)

        async def _connected_inference_node_count() -> int:
            return len(inference_management_service.connected_inference_node_ids())

        async def _socketio_client_count() -> int:
            # ``get_participants`` returns a generator, which has no length.
            return sum(
                1 for _ in socketio_server.manager.get_participants(namespace="/", room=None)
            )

        metrics_sampler = MetricsSampler(
            metrics_ring,
            database_engine=engine,
            # No Redis client is constructed in this lifespan -- the notification bus and
            # the caches own theirs -- and the sampler must not open a second connection
            # merely to measure one. The Redis round trip stays unmeasured here.
            redis_client=None,
            connected_inference_node_count=_connected_inference_node_count,
            socketio_client_count=_socketio_client_count,
        )
        await metrics_sampler.start()
        configure_error_reports(
            database_sessions=session_factory,
            log_ring=log_ring_handler,
            metrics_ring=metrics_ring,
            api_access_ring=api_access_ring,
            connection_message_ring=ConnectionMessageRing(),
            package_store=package_store,
            collector_spawner=lambda error_report_id: spawn_collector(
                error_report_id, database_sessions=session_factory
            ),
        )
        # A database transaction this instance keeps open too long makes an update fail;
        # each place in the code that does is one error report.
        long_transaction_watch = LongTransactionWatch(engine)
        await long_transaction_watch.start()
        # The reports for every file in trusted-certificate-authorities/ that cannot
        # be used: the folder was loaded at the top of this
        # lifespan, before any outbound client is built and before the error report
        # store existed, so its problems are reported here, once the store is ready,
        # from the loaded set: one report per file and reason, each id kept on its
        # problem in the loaded set. The other files stay trusted.
        await report_unusable_trusted_certificate_authorities()
        # A collector is a child of a backend instance, so a restart can leave a
        # package half-collected and a row PENDING for ever. This finishes those, and
        # then sweeps once against the cap. It guards itself: startup does not depend
        # on it.
        await reconcile_interrupted_collections(session_factory)
        # And the scratch those collections were writing into. Its row is now PARTIAL and
        # nothing will ever come back for the directory; the temporary directory of a
        # container has no sweeper of its own, so this is the sweeper. Anything younger
        # than one collector's time limit belongs to a collection that may still be
        # running, and is left alone. It guards itself: startup does not depend on it.
        await remove_orphaned_scratch_directories(
            older_than_seconds=COLLECTOR_TIMEOUT_SECONDS
        )
        # Beside ``reconcile_interrupted_collections``, and for the same reason: a stopped
        # backend instance leaves work nothing else will finish -- staged bytes no
        # completion can ever arrive for, and rows saying a package is on its way when
        # nothing is bringing it. Both guard themselves; startup does not depend on them.
        await remove_stale_staged_file_transfers()
        await reconcile_interrupted_retrievals(session_factory)
        # The control plane's root certificate, made by the init step before this
        # instance started; read here, never made: every inference node certificate
        # and the edge proxy's built-in certificates are issued from it.
        await require_active_root(session_factory)
        certificate_maintenance_task = start_certificate_maintenance_runner(session_factory)
        # The one client the gateway's health check uses also asks the transport
        # endpoint: both are plain HTTP on the compose network.
        transport_endpoint_health_task = start_transport_endpoint_health_check(
            api_gateway_health_client
        )
        # Where each machine is, for the Locations page: this machine's public address and
        # every machine's IP location, asked of the license server.
        license_server_location_client = LicenseServerLocationClient(
            license_server_location_http_client, license_key_reader(session_factory)
        )
        application.state.requester_location_cache = RequesterLocationCache(
            license_server_location_client
        )
        ip_location_lookup_task = start_ip_location_lookup(
            IpLocationLookup(session_factory, license_server_location_client)
        )
        management_server = ManagementServer(
            service=inference_management_service,
            byte_stream_servicer=ByteStreamServicer(
                file_transfer_coordinator.registry,
                inference_node_is_connected=inference_management_service.has_connected_stream,
                fail_transfer=file_transfer_coordinator.fail_transfer,
                deployment_plan_transfers=deployment_plan_transfers,
                document_object_store=document_object_store,
                fail_console_log_archive=(
                    console_log_archive_coordinator.fail_console_log_archive
                ),
                inference_node_membership=inference_node_membership,
            ),
        )
        await management_server.start()
        application.state.management_server = management_server
        desired_state_forwarding_task = asyncio.create_task(
            _forward_desired_state_revisions(
                control_plane_notification_bus, inference_management_service, session_factory
            )
        )
        console_log_forwarding_task = asyncio.create_task(
            _forward_console_log_chunks(console_log_bus)
        )
        # The Alertmanager configuration is written before this instance reports
        # healthy, so Alertmanager, which starts after it, reads the stored one; and a
        # change stored while Alertmanager or its volume was away is applied now.
        await apply_announced_alert_notifications(session_factory)
        software_update_forwarding_task = asyncio.create_task(
            _forward_software_update_notices(software_update_bus)
        )
        yield
    finally:
        if software_update_forwarding_task is not None:
            software_update_forwarding_task.cancel()
            await asyncio.gather(software_update_forwarding_task, return_exceptions=True)
        if console_log_forwarding_task is not None:
            console_log_forwarding_task.cancel()
            await asyncio.gather(console_log_forwarding_task, return_exceptions=True)
        if desired_state_forwarding_task is not None:
            desired_state_forwarding_task.cancel()
            await asyncio.gather(desired_state_forwarding_task, return_exceptions=True)
        if model_weight_upgrade_task is not None:
            model_weight_upgrade_task.cancel()
            await asyncio.gather(model_weight_upgrade_task, return_exceptions=True)
        if host_ram_booking_fill_task is not None:
            # Cancelled: a row is written only while it has no booking, so the next
            # start finishes what this one left.
            host_ram_booking_fill_task.cancel()
            await asyncio.gather(host_ram_booking_fill_task, return_exceptions=True)
        if model_catalog_seeding_task is not None:
            # Cancelled, not awaited to completion: the seed is idempotent by content
            # digest, so the next instance to start redoes it for free.
            model_catalog_seeding_task.cancel()
            await asyncio.gather(model_catalog_seeding_task, return_exceptions=True)
        if model_catalog_first_import_task is not None:
            model_catalog_first_import_task.cancel()
            await asyncio.gather(model_catalog_first_import_task, return_exceptions=True)
        if alert_acknowledgement_task is not None:
            alert_acknowledgement_task.cancel()
            await asyncio.gather(alert_acknowledgement_task, return_exceptions=True)
        if model_catalog_update_check_task is not None:
            model_catalog_update_check_task.cancel()
            await asyncio.gather(model_catalog_update_check_task, return_exceptions=True)
        if hardware_catalog_seeding_task is not None:
            # The same: the import replaces the index wholesale, so a cancelled one is
            # redone by the next instance to start.
            hardware_catalog_seeding_task.cancel()
            await asyncio.gather(hardware_catalog_seeding_task, return_exceptions=True)
        if smoke_test_task is not None:
            smoke_test_task.cancel()
            await asyncio.gather(smoke_test_task, return_exceptions=True)
        if snapshot_request_task is not None:
            snapshot_request_task.cancel()
            await asyncio.gather(snapshot_request_task, return_exceptions=True)
        if node_liveness_series_task is not None:
            node_liveness_series_task.cancel()
            await asyncio.gather(node_liveness_series_task, return_exceptions=True)
        if certificate_maintenance_task is not None:
            certificate_maintenance_task.cancel()
            await asyncio.gather(certificate_maintenance_task, return_exceptions=True)
        if transport_endpoint_health_task is not None:
            transport_endpoint_health_task.cancel()
            await asyncio.gather(transport_endpoint_health_task, return_exceptions=True)
        if ip_location_lookup_task is not None:
            ip_location_lookup_task.cancel()
            await asyncio.gather(ip_location_lookup_task, return_exceptions=True)
        if document_object_store is not None:
            try:
                await document_object_store.aclose()
            except Exception as catalog_store_error:
                log_expected_exception(
                    "Could not close the document object store's connection to "
                    "object storage (%s): %s",
                    type(catalog_store_error).__name__,
                    catalog_store_error,
                )
            del application.state.document_object_store
        if management_server is not None:
            await _shutdown_step("stop the management gRPC server", management_server.stop)
        await _shutdown_step(
            "close the API gateway health client", api_gateway_health_client.aclose
        )
        await _shutdown_step("close the image registry client", image_registry_client.aclose)
        await _shutdown_step(
            "close the license server location client",
            license_server_location_http_client.aclose,
        )
        if victoria_metrics_queries is not None:
            configure_process_victoria_metrics_queries(None)
            await _shutdown_step(
                "close the VictoriaMetrics query client", victoria_metrics_queries.aclose
            )
        # Created before the try, unconditionally: closed here, the same way --
        # and through the same guard, so no earlier step's failure can skip it.
        await _shutdown_step(
            "close the distribution service client",
            distribution_service_client.aclose,
        )
        if update_sidecar_client is not None:
            await _shutdown_step("close the update-sidecar client", update_sidecar_client.aclose)
        if alerts_relay is not None:
            await _shutdown_step("close the alerts relay", alerts_relay.aclose)
        if alertmanager_delivery is not None:
            configure_alertmanager_delivery(None)
            await _shutdown_step("close the Alertmanager delivery", alertmanager_delivery.aclose)
        if operator_action_series_writer is not None:
            await _shutdown_step(
                "close the operator action series writer",
                operator_action_series_writer.aclose,
            )
        if smoke_test_series_writer is not None:
            await _shutdown_step(
                "close the smoke test series writer",
                smoke_test_series_writer.aclose,
            )
        if compute_device_process_broker is not None:
            try:
                await compute_device_process_broker.aclose()
            except Exception as broker_error:
                log_expected_exception(
                    "Could not close the compute-device process request broker (%s): %s; an "
                    "operator waiting on a GPU process answer learns of it from their own "
                    "request deadline",
                    type(broker_error).__name__,
                    broker_error,
                )
        if untracked_cached_fileset_directory_broker is not None:
            await _shutdown_step(
                "close the untracked directory removal broker",
                untracked_cached_fileset_directory_broker.aclose,
            )
        if cached_file_set_directory_broker is not None:
            try:
                await cached_file_set_directory_broker.aclose()
            except Exception as broker_error:
                log_expected_exception(
                    "Could not close the cached file set directory request broker (%s): %s; "
                    "an operator waiting on a cached file set directory change learns of it "
                    "from their own request deadline",
                    type(broker_error).__name__,
                    broker_error,
                )
        if inference_node_restart_broker is not None:
            try:
                await inference_node_restart_broker.aclose()
            except Exception as broker_error:
                log_expected_exception(
                    "Could not close the inference node restart request broker (%s): %s; an "
                    "operator waiting on an inference node restart learns of it from their "
                    "own request deadline",
                    type(broker_error).__name__,
                    broker_error,
                )
        if inference_node_maintenance_broker is not None:
            try:
                await inference_node_maintenance_broker.aclose()
            except Exception as broker_error:
                log_expected_exception(
                    "Could not close the inference node maintenance request broker (%s): %s; "
                    "an operator waiting on a maintenance command learns of it from their own "
                    "request deadline",
                    type(broker_error).__name__,
                    broker_error,
                )
        if container_inspect_broker is not None:
            try:
                await container_inspect_broker.aclose()
            except Exception as broker_error:
                log_expected_exception(
                    "Could not close the container inspect request broker (%s): %s; an "
                    "operator waiting on a container inspection learns of it from their own "
                    "request deadline",
                    type(broker_error).__name__,
                    broker_error,
                )
        if host_log_read_broker is not None:
            try:
                await host_log_read_broker.aclose()
            except Exception as broker_error:
                log_expected_exception(
                    "Could not close the host log read request broker (%s): %s; an "
                    "operator waiting on a host log read learns of it from their own "
                    "request deadline",
                    type(broker_error).__name__,
                    broker_error,
                )
        if replica_job_broker is not None:
            try:
                await replica_job_broker.aclose()
            except Exception as broker_error:
                log_expected_exception(
                    "Could not close the replica job request broker (%s): %s; a caller "
                    "waiting on a replica job command learns of it from their own request "
                    "deadline",
                    type(broker_error).__name__,
                    broker_error,
                )
        if console_log_archive_coordinator is not None:
            await _shutdown_step(
                "stop console log archive transfers", console_log_archive_coordinator.aclose
            )
        if file_transfer_coordinator is not None:
            try:
                await file_transfer_coordinator.aclose()
            except Exception as coordinator_error:
                log_expected_exception(
                    "Could not stop inference node file transfers (%s): %s; error reports "
                    "being retrieved stay RETRIEVING until this control-plane backend "
                    "instance starts again",
                    type(coordinator_error).__name__,
                    coordinator_error,
                )
        if package_store is not None:
            try:
                await package_store.aclose()
            except Exception as store_error:
                log_expected_exception(
                    "Could not close the connection to object storage (%s): %s",
                    type(store_error).__name__,
                    store_error,
                )
        if hasattr(application.state, "package_store"):
            del application.state.package_store
        # Error report capture goes down in the reverse of the order it went up, and each
        # step is guarded so one that fails does not skip the ones after it.
        try:
            # Let a capture that is mid-write finish before the process goes; bounded,
            # because shutdown must not wait on a slow disk for ever.
            await asyncio.wait_for(drain_seed_tasks(), timeout=SEED_DRAIN_TIMEOUT_SECONDS)
        except TimeoutError:
            logger.warning(
                "Shutting down with error report seeds still being written after %.0f "
                "seconds; each of their rows stays PENDING until a collector finishes "
                "it, and the next control-plane backend instance to start marks any that "
                "no collector finished as PARTIAL",
                SEED_DRAIN_TIMEOUT_SECONDS,
            )
        except Exception as drain_error:
            log_expected_exception(
                "Could not wait for error report seeds on shutdown (%s): %s; "
                "their packages may be incomplete",
                type(drain_error).__name__,
                drain_error,
            )
        configure_error_reports()
        if long_transaction_watch is not None:
            await long_transaction_watch.stop()
        if metrics_sampler is not None:
            try:
                await metrics_sampler.stop()
            except Exception as sampler_error:
                log_expected_exception(
                    "Could not stop the error report metrics sampler (%s): %s",
                    type(sampler_error).__name__,
                    sampler_error,
                )
        for log_ring_logger in log_ring_loggers:
            log_ring_logger.removeHandler(log_ring_handler)
        await control_plane_instance_registry.stop()
        if cp_backend_instance_lease_task is not None:
            cp_backend_instance_lease_task.cancel()
            await asyncio.gather(cp_backend_instance_lease_task, return_exceptions=True)
        if network_settings_follower_task is not None:
            network_settings_follower_task.cancel()
            await asyncio.gather(network_settings_follower_task, return_exceptions=True)
        if management_address_follower_task is not None:
            management_address_follower_task.cancel()
            await asyncio.gather(management_address_follower_task, return_exceptions=True)
        if socketio_tasks_started:
            await stop_socketio_background_tasks()
        await inference_node_telemetry_cache.close()
        await inference_node_observed_progress_cache.close()
        await console_log_buffer.close()
        await console_log_bus.close()
        await control_plane_notification_bus.close()
        await license_validation_client.aclose()
        await model_storage_broker.aclose()
        await engine.dispose()


#: The control plane's OpenAPI document: under /api/, the one prefix the edge forwards to
#: the control plane, so a client reaches it at the address it opens the pages at. The
#: MCP server's instructions and the API reference name it.
OPENAPI_DOCUMENT_PATH = "/api/v1/openapi.json"

fastapi_app = ControlPlaneApplication(
    title="onprem.ai control plane",
    version=installed_build_version(),
    lifespan=lifespan,
    openapi_url=OPENAPI_DOCUMENT_PATH,
    # No interactive pages: /docs and /redoc lay outside /api/, so the edge never
    # reached them, and the document itself is what clients and agents read.
    docs_url=None,
    redoc_url=None,
    # No route ever answers with a redirect: a path with a trailing slash that is not a
    # route answers 404. Many clients do not follow a redirect for a POST (or drop its
    # body), and behind the edge the redirect would be built from the internal address.
    redirect_slashes=False,
)
fastapi_app.add_middleware(
    SessionMiddleware,
    secret_key=settings.session_secret_key,
    session_cookie=settings.session_cookie_name,
    # The outer limit only: the session length in effect, a Configuration page setting,
    # is checked on every request (control_plane.sessions).
    max_age=MAXIMUM_SESSION_MAX_AGE_SECONDS,
    same_site="lax",
    https_only=settings.secure_cookies,
)
# Outermost of the two, so the request body is buffered before anything reads it and the
# 500 an unexpected failure earns carries the error report id (error-reports.md, "Operator surfaces"). The ring is
# built here, at import, because the middleware and the handlers need it before any
# lifespan has run; the lifespan hands this same object to ``configure_error_reports``,
# so a call that fails before configuration and one that fails after it are recorded in
# one ordered list.
api_access_ring = ApiAccessRing()
fastapi_app.add_middleware(RequestBodyCaptureMiddleware, api_access_ring=api_access_ring)
register_exception_handlers(fastapi_app, api_access_ring)
fastapi_app.include_router(audit_log_router)
fastapi_app.include_router(audit_agent_reads_router)
fastapi_app.include_router(disk_usage_router)
fastapi_app.include_router(disk_usage_prune_router)
fastapi_app.include_router(catalog_git_server_router)
fastapi_app.include_router(model_weight_providers_router)
fastapi_app.include_router(auth_router)
fastapi_app.include_router(oidc_router)
fastapi_app.include_router(single_sign_on_settings_router)
fastapi_app.include_router(software_updates_router)
fastapi_app.include_router(control_plane_software_updates_router)
fastapi_app.include_router(software_components_router)
fastapi_app.include_router(catalog_router)
fastapi_app.include_router(deploy_profile_reads_router)
fastapi_app.include_router(deploy_profile_revision_reads_router)
fastapi_app.include_router(model_catalogs_router)
fastapi_app.include_router(catalog_files_router)
fastapi_app.include_router(catalog_drafts_router)
fastapi_app.include_router(agent_skills_router)
fastapi_app.include_router(deploy_profile_checks_router)
fastapi_app.include_router(license_keys_router)
fastapi_app.include_router(config_router)
fastapi_app.include_router(network_settings_router)
fastapi_app.include_router(gateway_router)
fastapi_app.include_router(inference_nodes_router)
fastapi_app.include_router(locations_router)
fastapi_app.include_router(hardware_fingerprint_router)
fastapi_app.include_router(model_weights_router)
fastapi_app.include_router(inference_node_agent_reads_router)
fastapi_app.include_router(inference_services_router)
fastapi_app.include_router(deployed_profile_reads_router)
fastapi_app.include_router(error_reports_router)
fastapi_app.include_router(error_report_agent_reads_router)
fastapi_app.include_router(error_report_submit_router)
fastapi_app.include_router(error_trace_policy_router)
fastapi_app.include_router(live_channels_router)
fastapi_app.include_router(operator_surfaces_router)
fastapi_app.include_router(compute_device_processes_router)
fastapi_app.include_router(cached_file_set_directory_router)
fastapi_app.include_router(inference_node_restart_router)
fastapi_app.include_router(inference_node_maintenance_router)
fastapi_app.include_router(container_inspect_router)
fastapi_app.include_router(replica_benchmarks_router)
fastapi_app.include_router(capability_tests_router)
fastapi_app.include_router(inference_service_replica_events_router)
fastapi_app.include_router(api_gateway_keys_router)
fastapi_app.include_router(control_plane_api_keys_router)
fastapi_app.include_router(users_router)
fastapi_app.include_router(env_files_router)
fastapi_app.include_router(service_uptime_router)
fastapi_app.include_router(service_uptime_timeline_router)
fastapi_app.include_router(service_uptime_agent_reads_router)
fastapi_app.include_router(metrics_usage_router)
fastapi_app.include_router(usage_agent_reads_router)
fastapi_app.include_router(metrics_unsuccessful_requests_router)
fastapi_app.include_router(metrics_queries_router)
fastapi_app.include_router(prometheus_api_router)
fastapi_app.include_router(devops_agent_router)
fastapi_app.include_router(metrics_inference_node_samples_router)
fastapi_app.include_router(alerts_router)
fastapi_app.include_router(alert_notifications_router)
fastapi_app.include_router(docs_router)
fastapi_app.include_router(llms_txt_router)
fastapi_app.include_router(certificates_router)
fastapi_app.include_router(console_log_streams_router)
fastapi_app.include_router(logs_router)


@fastapi_app.get("/api/version", **admin_ui())
async def control_plane_version(
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> ControlPlaneVersionResponse:
    """The version of the control-plane artifact that answered this request.

    The browser shows this as the control plane's number, so it is read from the running artifact
    rather than baked into the frontend bundle: a bundle built for one release would otherwise keep
    advertising it after the API behind it was upgraded. Control-plane instances are interchangeable
    but not always identical during a rolling upgrade, so this is the version of whichever instance
    answered, which is the honest answer and the one that cannot go stale.
    """
    return ControlPlaneVersionResponse(
        control_plane_version=installed_build_version(),
        development_checkout=settings.control_plane_development_checkout,
        features=await resolved_features(database_session),
    )


@fastapi_app.get("/health")
async def health() -> dict[str, str]:
    return {"status": "healthy"}


@fastapi_app.get("/api/control-plane/status", **shared_with_agents())
async def control_status(
    _user: User = Depends(require_permission(Permission.CONTROL_PLANE_READ)),
) -> dict[str, str]:
    """Confirm that the control plane is answering API requests for a signed-in user.

    Read only and changes nothing; it always answers {"status": "ready"} when the
    request is authenticated, and is refused when the caller is not signed in.
    """
    return {"status": "ready"}


# The MCP endpoint (control_plane/mcp_endpoint.py): the command routes above as
# tools, gated by control plane API keys, at exactly /mcp and /mcp/flat. Added last so
# the tools are generated from every router; its session manager runs for as long as
# the application does.
mcp_routes, run_mcp_session_manager, close_mcp_client, mcp_server = build_mcp_application(
    fastapi_app
)
fastapi_app.router.routes.extend(mcp_routes)


@asynccontextmanager
async def _lifespan_with_mcp(application: FastAPI):
    async with lifespan(application), run_mcp_session_manager():
        # The DevOps agent calls the MCP tools in process, so it starts with them, and
        # its model calls carry the service key the lifespan ensured.
        def devops_agent_api_gateway_key() -> str:
            return application.state.service_api_keys.key_for(DEVOPS_AGENT_SERVICE)

        # The agent's model calls go to the API gateway, one of the control plane's
        # own services: their client never goes through the operator's proxy.
        devops_agent = DevopsAgentService(
            mcp_server=mcp_server,
            in_process_client=mcp_server.client,
            api_gateway_key=devops_agent_api_gateway_key,
            model_client=await internal_service_http_client(),
        )
        configure_devops_agent(devops_agent)
        try:
            yield
        finally:
            configure_devops_agent(None)
            await _shutdown_step("stop the DevOps agent's runs", devops_agent.aclose)
            await close_mcp_client()


fastapi_app.router.lifespan_context = _lifespan_with_mcp


app = socketio.ASGIApp(
    socketio_server,
    other_asgi_app=fastapi_app,
    socketio_path="socket.io",
)
