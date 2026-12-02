import asyncio
import base64
import functools
import json
import logging
import uuid
from datetime import UTC, datetime, timedelta
from http.cookies import SimpleCookie

import socketio
from itsdangerous import BadSignature, SignatureExpired, TimestampSigner
from pydantic import BaseModel, ConfigDict, ValidationError

from control_plane.api_gateway_sparklines import (
    API_GATEWAY_CHART_WINDOWS,
    ApiGatewaySparklineReader,
    ApiGatewaySparklinesSnapshot,
)
from control_plane.log_expectations import log_expected_exception
from control_plane.alerts import AlertCountSummary, AlertsRelay
from control_plane.catalog_sources import model_catalog_views
from control_plane.config import settings
from control_plane.console_logs.buffer import ConsoleLogBuffer
# Imported for the name (the subscribe path and its tests read it here) and for
# the import itself: the module registers the channel beside its own emit.
from control_plane.software_updates.socket_channel import (
    INFERENCE_NODE_SOFTWARE_UPDATES_CHANNEL as INFERENCE_NODE_SOFTWARE_UPDATES_CHANNEL,
)
from control_plane.console_logs.socket_channel import (
    CONSOLE_LOG_STREAM_CHANNEL,
    join_console_log_stream,
    leave_console_log_stream,
)
from control_plane.database import session_factory
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.domain import UNEXPECTED_EXCEPTION_CODE
from control_plane.error_reports.inventory import (
    ErrorReportInventorySnapshot,
    build_error_report_inventory,
)
from control_plane.error_reports.seed import record_error_report
from control_plane.hardware_inventory import (
    BaseboardIdentity,
    ComputeDevice,
    DiskIdentity,
    FilesystemIdentity,
    FirmwareIdentity,
    GpuPairConnection,
    NodeHardwareInventory,
    OperatingSystemIdentity,
    ProcessorIdentity,
    SystemIdentity,
)
from control_plane.inference_node_usage_history import (
    INFERENCE_NODE_USAGE_CHART_WINDOWS,
    InferenceNodeUsageHistoryReader,
    InferenceNodeUsageHistorySnapshot,
)
from control_plane.inference_nodes import InferenceNodeResponse, read_inference_nodes
from control_plane.software_updates.connection_status import (
    reconnecting_operator_connection_status,
)
from control_plane.inference_service_inventory import (
    InferenceServiceInventorySnapshot,
    build_inference_service_inventory,
)
from control_plane.live_channels import (
    EVENT_CHANNELS,
    SNAPSHOT_CHANNELS,
    SnapshotChannel,
    event_channel,
    live_chart_channel,
    snapshot_channel,
    wire_payload_of,
)
from control_plane.live_chart_windows import LiveChartWindow
from control_plane.model_weights import (
    ModelArtifactInventorySnapshot,
    build_model_artifact_inventory,
)
from control_plane.auth import roles_of_account, single_sign_on_refusal
from control_plane.models import UserRow
from control_plane.permissions import Permission, permissions_of_roles
from control_plane.software_updates.socket_channel import INFERENCE_NODE_SOFTWARE_UPDATES_CHANNEL
from control_plane.observed_progress import InferenceNodeObservedProgressCache
from control_plane.sessions import session_has_expired, session_predates_password_change
from control_plane.single_sign_on_settings import (
    MAXIMUM_SESSION_MAX_AGE_SECONDS,
    current_single_sign_on_settings,
)
from control_plane.telemetry import InferenceNodeTelemetryCache

NOT_AUTHENTICATED_REASON = "Not authenticated"

logger = logging.getLogger("uvicorn.error")

INFERENCE_NODE_INVENTORY_CHANNEL = "inference_node_inventory"
DOCKER_CONTAINER_VERIFICATION_CHANNEL = "docker_container_verification"
MODEL_ARTIFACT_INVENTORY_CHANNEL = "model_artifact_inventory"
INFERENCE_SERVICE_INVENTORY_CHANNEL = "inference_service_inventory"
API_GATEWAY_SPARKLINES_CHANNEL = "api_gateway_sparklines"
#: The Servers page's live usage charts: every inference node's recent CPU, RAM,
#: GPU power, and GPU temperature, read from VictoriaMetrics.
INFERENCE_NODE_USAGE_HISTORY_CHANNEL = "inference_node_usage_history"
ERROR_REPORT_INVENTORY_CHANNEL = "error_report_inventory"
MODEL_CATALOG_INVENTORY_CHANNEL = "model_catalog_inventory"
#: The navigation bar's live alert count: one small summary, not an entity
#: list, but the same channel discipline (snapshot on subscribe, cadence
#: while subscribed).
ALERTS_SUMMARY_CHANNEL = "alerts_summary"
# The container verification channel: a room the Infrastructure page
# subscribes to; no backend emit exists on it yet, so the declaration beside
# the name only keeps the carried inventory honest about the channel.
event_channel(
    name=DOCKER_CONTAINER_VERIFICATION_CHANNEL,
    description="Container verification results for the Infrastructure page",
)
# The one channel whose scope is a single console log stream rather than the whole
# inventory: its subscription carries the stream id as parameters, and its rooms are
# per stream (control_plane/console_logs/socket_channel.py). The import above binds
# its name here and registers it beside its own definition as a channel with no
# whole-inventory snapshot a bare read could answer with, while its subscribe and
# unsubscribe paths are handled before the registry's branches below.
# The cadence at which a replica's progress is worth re-sending, matching the two seconds
# an inference node reports at. A control-plane-owned constant, not a setting: no operator
# can usefully tune it and it follows the node's reporting interval.
INFERENCE_SERVICE_INVENTORY_INTERVAL_SECONDS = 2.0
#: The live traffic chart cadence: the gateway's 2-second bucket, so each push carries
#: the bucket that just closed.
API_GATEWAY_SPARKLINES_INTERVAL_SECONDS = 2.0
#: The usage chart cadence: the inventory's 2 seconds, so the charts move with the
#: numbers beside them. vmagent scrapes the nodes at the same rate.
INFERENCE_NODE_USAGE_HISTORY_INTERVAL_SECONDS = 2.0
ERROR_REPORT_INVENTORY_INTERVAL_SECONDS = 2.0
#: The alert-count cadence for the navigation bar. vmalert evaluates every
#: 30 seconds; asking at half that interval lands a change on the badge
#: within one evaluation cycle. A control-plane-owned constant, like the
#: inventory cadences beside it: no operator can usefully tune it.
ALERTS_SUMMARY_INTERVAL_SECONDS = 15.0


class InferenceNodeFilesystemUsage(BaseModel):
    """How full one filesystem of the node's hardware inventory is now."""

    model_config = ConfigDict(extra="forbid", strict=True)

    # The filesystem's device, as the hardware inventory names it.
    device: str
    total_bytes: int
    used_bytes: int
    available_bytes: int
    used_percent: float
    # Why the node could not measure it; None when it could. The numbers are 0
    # then and must not be shown as usage.
    error: ErrorDetailView | None


class InferenceNodeHostStats(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    cpu_utilization_percent: float
    memory_total_bytes: int
    memory_used_bytes: int
    memory_utilization_percent: float
    # Every local filesystem's usage; empty from a node that reports none.
    filesystem_usage: list[InferenceNodeFilesystemUsage] = []
    # Swap space in use now; None when the node does not report it.
    swap_used_bytes: int | None = None


class InferenceNodeMigDeviceStats(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    mig_device_uuid: str
    profile_name: str
    vram_total_bytes: int
    vram_used_bytes: int


class InferenceNodeGpuStats(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    compute_device_id: str
    gpu_uuid: str
    pci_bus_id: str
    vendor: str
    model_name: str
    vram_total_bytes: int
    vram_used_bytes: int
    gpu_utilization_percent: float
    temperature_celsius: float
    power_usage_watts: float
    health: str
    # The NVML health counters (the per-card telemetry of
    # docs/architecture/hardware-detection.md), as the telemetry cache carries them —
    # with the cache's documented zero-for-unsampled convention: a card that
    # does not expose a counter and a card at zero read the same here.
    ecc_corrected_volatile_count: int = 0
    ecc_uncorrected_volatile_count: int = 0
    ecc_corrected_aggregate_count: int = 0
    ecc_uncorrected_aggregate_count: int = 0
    row_remapping_corrected_rows: int = 0
    row_remapping_uncorrectable_rows: int = 0
    row_remapping_pending: bool = False
    row_remapping_failure: bool = False
    total_energy_millijoules: int = 0
    sm_clock_megahertz: int = 0
    memory_clock_megahertz: int = 0
    throttle_reasons_bitmask: int = 0
    throttle_reason_names: list[str] = []
    # The values the GPU may not report, None when it did not (and in a sample
    # cached before the node sent them). The power limit is the one enforced
    # now, a cap included. A low current PCIe generation at idle is power
    # saving; a current width below the maximum is a fault. The performance
    # state is 0 (P0, full performance) to 15. The memory temperature is the
    # GPU memory's, separate from the chip's temperature_celsius; GDDR GPUs do
    # not report it.
    power_limit_enforced_watts: float | None = None
    pcie_link_generation_current: int | None = None
    pcie_link_generation_max: int | None = None
    pcie_link_width_current: int | None = None
    pcie_link_width_max: int | None = None
    fan_speed_percent: int | None = None
    performance_state: int | None = None
    memory_temperature_celsius: float | None = None
    # The NVLink links active now and the NVLink fabric now (the live
    # counterparts of the inventory's values from the node's start); None on a
    # GPU without NVLink or without a fabric.
    nvlink_active_link_count: int | None = None
    nvlink_fabric_state: str | None = None
    nvlink_fabric_health: str | None = None
    mig_devices_by_id: dict[str, InferenceNodeMigDeviceStats]


class InferenceNodeStats(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    inference_node_id: str
    telemetry_sequence: int
    observed_at: str
    cached_at: str
    expires_at: str
    host: InferenceNodeHostStats
    gpu_devices_by_id: dict[str, InferenceNodeGpuStats]


class KeyedHardwareInventory(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    schema_version: int
    observed_at: datetime
    operating_system: OperatingSystemIdentity
    system: SystemIdentity
    baseboard: BaseboardIdentity | None
    firmware: FirmwareIdentity | None
    processors_by_id: dict[str, ProcessorIdentity]
    compute_devices_by_id: dict[str, ComputeDevice]
    # The hardware fingerprint's machine-identity signals, carried beside the
    # DMI messages exactly as the inventory message carries them.
    tpm_ek_public_key: str | None
    network_interface_mac_addresses: tuple[str, ...]
    disk_serial_numbers: tuple[str, ...]
    # The machine's local disks and the filesystems on them.
    disks: tuple[DiskIdentity, ...]
    filesystems: tuple[FilesystemIdentity, ...]
    # The machine's CPUs and memory as installed; None when not reported.
    logical_cpu_count: int | None
    physical_cpu_core_count: int | None
    memory_total_bytes: int | None
    swap_total_bytes: int | None
    # How the machine's GPUs are connected to each other, one entry per pair.
    gpu_pair_connections: tuple[GpuPairConnection, ...]


class InferenceNodeInventoryOverview(InferenceNodeResponse):
    model_config = ConfigDict(extra="forbid", strict=True)

    hardware_inventory: KeyedHardwareInventory | None  # pyright: ignore[reportIncompatibleVariableOverride]


class InferenceNodeInventoryEntry(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    inference_node_id: str
    overview: InferenceNodeInventoryOverview
    stats: InferenceNodeStats | None


class InferenceNodeInventorySnapshot(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    generated_at: datetime
    inference_nodes_by_id: dict[str, InferenceNodeInventoryEntry]


socketio_server = socketio.AsyncServer(
    async_mode="asgi",
    cors_allowed_origins=[],
    logger=False,
    engineio_logger=False,
)

_telemetry_cache: InferenceNodeTelemetryCache | None = None
_observed_progress_cache: InferenceNodeObservedProgressCache | None = None
_api_gateway_sparkline_reader: ApiGatewaySparklineReader | None = None
_inference_node_usage_history_reader: InferenceNodeUsageHistoryReader | None = None
_console_log_buffer: ConsoleLogBuffer | None = None
_alerts_relay: AlertsRelay | None = None
_alerts_summary_cache: AlertCountSummary | None = None
#: The last ask's reachability, for transition logging: the stream's failure
#: state is a payload, and the LOG carries the reason once per transition
#: instead of once per 15-second tick.
_alerts_summary_reachable: bool | None = None
#: One periodic broadcaster task per snapshot channel that runs one, keyed by
#: the channel name. The registry's ``interval`` and ``enabled`` decide which
#: channels those are; starting and stopping iterates the same registry.
_broadcast_tasks: dict[str, asyncio.Task] = {}


def configure_socketio(
    inference_node_telemetry_cache: InferenceNodeTelemetryCache,
    inference_node_observed_progress_cache: InferenceNodeObservedProgressCache | None = None,
    api_gateway_sparkline_reader: ApiGatewaySparklineReader | None = None,
    console_log_buffer: ConsoleLogBuffer | None = None,
    alerts_relay: AlertsRelay | None = None,
    inference_node_usage_history_reader: InferenceNodeUsageHistoryReader | None = None,
) -> None:
    global _telemetry_cache, _observed_progress_cache, _api_gateway_sparkline_reader
    global _console_log_buffer, _alerts_relay, _inference_node_usage_history_reader
    _telemetry_cache = inference_node_telemetry_cache
    _observed_progress_cache = inference_node_observed_progress_cache
    _api_gateway_sparkline_reader = api_gateway_sparkline_reader
    _console_log_buffer = console_log_buffer
    _alerts_relay = alerts_relay
    _inference_node_usage_history_reader = inference_node_usage_history_reader


async def start_socketio_background_tasks() -> None:
    if _telemetry_cache is None:
        raise RuntimeError("Socket.IO telemetry cache is not configured")
    # One loop per registry entry that names an interval and is wired for it:
    # the sparklines only when a reader is configured, the alert count only
    # when the configuration named an evaluation service (without one there
    # is nothing to count, and the badge simply never appears), and the
    # change-pushed channels (the model catalog inventory) never.
    for channel in SNAPSHOT_CHANNELS.values():
        if channel.interval is None or not channel.enabled():
            continue
        _broadcast_tasks[channel.name] = asyncio.create_task(
            _broadcast_channel_forever(channel)
        )


async def stop_socketio_background_tasks() -> None:
    broadcast_tasks = list(_broadcast_tasks.values())
    for task in broadcast_tasks:
        task.cancel()
    if broadcast_tasks:
        await asyncio.gather(*broadcast_tasks, return_exceptions=True)
    _broadcast_tasks.clear()


def report_socketio_failures(handler):
    """Turn an unexpected failure in a Socket.IO handler into an error report.

    The exception is re-raised afterwards so ``python-socketio`` still logs it and the
    behaviour of the server is unchanged; the report is what an operator gets in addition.
    """

    @functools.wraps(handler)
    async def _wrapped(*arguments, **keyword_arguments):
        try:
            return await handler(*arguments, **keyword_arguments)
        except ConnectionRefusedError:
            # The server refusing an unauthenticated connection is not a failure: an
            # error report on every unauthenticated browser attempt would be noise no
            # operator can act on.
            raise
        except Exception as exc:
            await record_error_report(
                domain="real-time",
                operation=f"socket.io: {handler.__name__}",
                error=ErrorDetailView(
                    code=UNEXPECTED_EXCEPTION_CODE,
                    message=f"{type(exc).__name__}: {exc}",
                    retryable=False,
                    context={},
                ),
                exception=exc,
                involved_object_ids={},
                request_capture=None,
                authenticated_user_id=None,
                client_ip=None,
            )
            raise

    return _wrapped


@socketio_server.event
@report_socketio_failures
async def connect(socket_id: str, environ: dict, auth: dict | None = None) -> None:
    del auth
    browser_session = _read_browser_session(environ)
    async with session_factory() as database_session:
        # The session length in effect, the same check every HTTP request makes.
        if session_has_expired(
            browser_session,
            (await current_single_sign_on_settings(database_session)).session_max_age_seconds,
        ):
            raise ConnectionRefusedError(NOT_AUTHENTICATED_REASON)
        user_id = _user_id_of(browser_session)
        user = await database_session.get(UserRow, user_id)
        # A single sign-on account is refused while single sign-on is off or its
        # identity provider was replaced, exactly as every HTTP request refuses it.
        refused_by_single_sign_on = (
            user is not None
            and user.oidc_issuer is not None
            and single_sign_on_refusal(
                user, await current_single_sign_on_settings(database_session)
            )
            is not None
        )
    if (
        user is None
        or not user.is_active
        or user.account_kind != "person"
        # A session older than the account's last password change is signed out.
        or session_predates_password_change(browser_session, user.password_changed_at)
        or refused_by_single_sign_on
    ):
        raise ConnectionRefusedError(NOT_AUTHENTICATED_REASON)
    # The account a subscription is checked against: its permissions are read again at
    # every subscription, so a role taken away applies to the next one.
    await socketio_server.save_session(socket_id, {"user_id": str(user_id)})
    logger.info("Socket.IO connected: socket_id=%s user_id=%s", socket_id, user_id)


@socketio_server.event
@report_socketio_failures
async def disconnect(socket_id: str, reason: str | None = None) -> None:
    """Log a client leaving.

    ``python-socketio`` 5.16 passes the disconnect reason as a second positional
    argument (``"transport close"``, ``"client namespace disconnect"``, ...); a handler
    that accepted only the socket id raised ``TypeError`` on every browser disconnect
    and filed an error report each time.
    """
    logger.info("Socket.IO disconnected: socket_id=%s reason=%s", socket_id, reason)


@socketio_server.event
@report_socketio_failures
async def subscribe(socket_id: str, channel: str, parameters: dict | None = None) -> None:
    # Every channel carries the data of one API domain, and joining it needs that
    # domain's read permission, the one its HTTP reads ask for.
    required = CHANNEL_PERMISSIONS.get(channel)
    if required is not None and not await _socket_holds(socket_id, required):
        logger.info(
            "Refused a Socket.IO subscription without the permission %s: socket_id=%s channel=%s",
            required.value,
            socket_id,
            channel,
        )
        await socketio_server.emit(
            "subscription_refused",
            {
                "channel": channel,
                "reason": (
                    f"This live view needs the permission {required.value}, which your "
                    "account does not hold. An administrator gives an account a role "
                    "under Configuration → Access → Users."
                ),
            },
            to=socket_id,
        )
        return
    # The console log stream channel's scope is one stream, so its subscription names
    # the stream it wants and is answered with that stream's registry state and replay
    # before any live chunk arrives (control_plane/console_logs/socket_channel.py).
    if channel == CONSOLE_LOG_STREAM_CHANNEL:
        console_log_stream_id = _console_log_stream_id_from_parameters(
            socket_id, parameters
        )
        if console_log_stream_id is not None:
            await join_console_log_stream(
                socketio_server,
                session_factory,
                _console_log_buffer,
                socket_id=socket_id,
                console_log_stream_id=console_log_stream_id,
            )
        return
    if channel not in SUPPORTED_CHANNELS:
        await _refuse_unknown_channel(socket_id, channel)
        return
    entry = SNAPSHOT_CHANNELS.get(channel)
    window: LiveChartWindow | None = None
    if entry is not None and entry.window_choices is not None:
        window = _chart_window_from_parameters(socket_id, entry, parameters)
        # One window per socket and channel: a page that picks another window
        # leaves the room of the one it showed.
        for room, _room_window in entry.rooms():
            await socketio_server.leave_room(socket_id, room)
    await socketio_server.enter_room(
        socket_id, entry.room_of(window) if entry is not None else channel
    )
    # The snapshot on subscribe, from the one registry: every channel whose
    # current state can be read answers the subscription with it, so the
    # browser's first paint needs no tick to land. A snapshot of None (no
    # gateway publishing a traffic window, no evaluation service behind the
    # alert count) sends nothing.
    if entry is not None:
        payload = await entry.snapshot(window)
        if payload is not None:
            await socketio_server.emit(
                channel, wire_payload_of(payload), to=socket_id
            )


@socketio_server.event
@report_socketio_failures
async def unsubscribe(
    socket_id: str, channel: str, parameters: dict | None = None
) -> None:
    if channel == CONSOLE_LOG_STREAM_CHANNEL:
        console_log_stream_id = _console_log_stream_id_from_parameters(
            socket_id, parameters
        )
        if console_log_stream_id is not None:
            await leave_console_log_stream(
                socketio_server,
                socket_id=socket_id,
                console_log_stream_id=console_log_stream_id,
            )
        return
    entry = SNAPSHOT_CHANNELS.get(channel)
    if entry is not None:
        # Every window's room: a socket is in at most one, and leaving the
        # others is a no-op.
        for room, _window in entry.rooms():
            await socketio_server.leave_room(socket_id, room)
    elif channel in SUPPORTED_CHANNELS:
        await socketio_server.leave_room(socket_id, channel)


def _chart_window_from_parameters(
    socket_id: str, entry: SnapshotChannel, parameters: dict | None
) -> LiveChartWindow:
    """The window a live chart subscription names; the default one (logged) when it
    names one the channel does not offer.

    The picker renders only the offered windows, so a window outside them is a stale
    page or a hand-written client: it gets the default rather than nothing, and the
    snapshot it receives says which window it shows.
    """
    choices = entry.window_choices
    if choices is None:
        raise RuntimeError(f"The channel {entry.name!r} is not a live chart channel")
    if not isinstance(parameters, dict) or parameters.get("window_minutes") is None:
        return choices.default()
    requested = parameters["window_minutes"]
    window = (
        choices.find(requested)
        if isinstance(requested, int) and not isinstance(requested, bool)
        else None
    )
    if window is None:
        logger.warning(
            "Socket.IO subscription from socket_id=%s to %s asked for another window: "
            "%s; it gets the default window of %s minutes",
            socket_id,
            entry.name,
            choices.refusal(requested),
            choices.default_window_minutes,
        )
        return choices.default()
    return window


def _console_log_stream_id_from_parameters(
    socket_id: str, parameters: dict | None
) -> uuid.UUID | None:
    """The console log stream a subscription names, or ``None`` (logged) when it
    names none.

    A subscription without a usable stream id is ignored with its complete reason --
    the channel's scope is one stream, and a subscription that does not say which has
    nothing to join. The reason stays in the log rather than the wire because the
    caller already knows what it sent.
    """
    if not isinstance(parameters, dict) or "console_log_stream_id" not in parameters:
        logger.warning(
            "Ignoring Socket.IO console log stream subscription from socket_id=%s "
            "without a console_log_stream_id parameter: the channel's scope is one "
            "stream and the subscription did not name it",
            socket_id,
        )
        return None
    raw_stream_id = parameters["console_log_stream_id"]
    try:
        return uuid.UUID(str(raw_stream_id))
    except ValueError as value_error:
        logger.warning(
            "Ignoring Socket.IO console log stream subscription from socket_id=%s "
            "with an unreadable console_log_stream_id %r (%s): %s",
            socket_id,
            raw_stream_id,
            type(value_error).__name__,
            value_error,
        )
        return None


async def _broadcast_channel_forever(channel: SnapshotChannel) -> None:
    """Re-send one snapshot channel's payload while anyone listens.

    The one periodic heartbeat broadcaster, driven by the registry entry:
    nothing is built without local subscribers (the rooms are checked, so
    an empty control plane costs no queries), the payload is re-sent while
    anyone listens, and a snapshot of ``None`` (no gateway publishing a
    sparkline window) sends nothing rather than a stand-in. The loop is the
    failure boundary the six per-channel copies it replaced each were: a
    build that raises is logged with its complete reason and the next tick
    retries.
    """
    interval = channel.interval
    if interval is None:
        # A channel pushed on change only has no heartbeat to run: the
        # starter never starts one, and a call here is a wiring mistake that
        # exits rather than spins.
        return
    while True:
        # Each room on its own: a live chart channel has one room per window, and
        # only the windows someone watches are built.
        for room, window in channel.rooms():
            try:
                if any(socketio_server.manager.get_participants(namespace="/", room=room)):
                    payload = await channel.snapshot(window)
                    if payload is not None:
                        await socketio_server.emit(
                            channel.name,
                            wire_payload_of(payload),
                            room=room,
                        )
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.exception(
                    "Could not build the %s channel snapshot for room %s; retrying",
                    channel.name,
                    room,
                )
        await asyncio.sleep(interval())


async def _current_alerts_summary() -> AlertCountSummary:
    """One alert-count ask, cached: the badge's current answer.

    The reachability transition is logged here with its complete reason --
    once per transition, not once per tick -- because an unreachable
    evaluation service is exactly the state an operator must hear about,
    while a 15-second repeat of the same line is noise.
    """
    global _alerts_summary_cache, _alerts_summary_reachable
    if _alerts_relay is None:
        raise RuntimeError(
            "The alert count was asked for without an alerts relay: the "
            "channel is only wired when the configuration named an "
            "evaluation service"
        )
    summary, failure_reason = await _alerts_relay.fetch_count_summary(_alerts_summary_cache)
    if failure_reason is not None and _alerts_summary_reachable is not False:
        log_expected_exception(
            "The alert count for the navigation bar could not be read: %s; "
            "the badge shows the last known count until the alert evaluation "
            "service answers again",
            failure_reason,
        )
    if failure_reason is None and _alerts_summary_reachable is False:
        logger.info("The alert evaluation service answers again; the alert count is live")
    _alerts_summary_reachable = failure_reason is None
    _alerts_summary_cache = summary
    return summary


@snapshot_channel(
    name=ALERTS_SUMMARY_CHANNEL,
    description="The navigation bar's live alert counts",
    interval=lambda: ALERTS_SUMMARY_INTERVAL_SECONDS,
    # The channel is wired only when the configuration named an evaluation
    # service: without one there is nothing to count.
    enabled=lambda: _alerts_relay is not None,
)
async def _snapshot_alerts_summary() -> AlertCountSummary | None:
    """The alert count as the badge shows it, or nothing without an evaluation
    service: the channel is only wired when the configuration named one, and
    a snapshot read then answers nothing rather than a stand-in count."""
    if _alerts_relay is None:
        return None
    return await _current_alerts_summary()


@live_chart_channel(
    name=API_GATEWAY_SPARKLINES_CHANNEL,
    description=(
        "The API gateways' live traffic per model and in total (tokens, requests, "
        "bytes) over the picked window"
    ),
    window_choices=API_GATEWAY_CHART_WINDOWS,
    interval=lambda: API_GATEWAY_SPARKLINES_INTERVAL_SECONDS,
    # The channel is wired only when a sparkline reader is configured.
    enabled=lambda: _api_gateway_sparkline_reader is not None,
)
async def _build_api_gateway_sparklines(
    window: LiveChartWindow,
) -> ApiGatewaySparklinesSnapshot | None:
    if _api_gateway_sparkline_reader is None:
        raise RuntimeError("Socket.IO API gateway sparkline reader is not configured")
    return await _api_gateway_sparkline_reader.read_snapshot(window)


@live_chart_channel(
    name=INFERENCE_NODE_USAGE_HISTORY_CHANNEL,
    description=(
        "Every inference node's recent CPU, RAM, GPU power, each GPU's temperature, "
        "utilization, and compute (SM) and memory bandwidth use by its replicas, each "
        "replica's SM and memory bandwidth share of each GPU it holds, and each replica "
        "container's CPU and memory, over the picked window"
    ),
    window_choices=INFERENCE_NODE_USAGE_CHART_WINDOWS,
    interval=lambda: INFERENCE_NODE_USAGE_HISTORY_INTERVAL_SECONDS,
)
async def _build_inference_node_usage_history(
    window: LiveChartWindow,
) -> InferenceNodeUsageHistorySnapshot:
    if _inference_node_usage_history_reader is None:
        raise RuntimeError("Socket.IO inference node usage history reader is not configured")
    # Each node's CPU count, from its hardware inventory: a container's CPU is shown
    # as its share of the whole machine.
    async with session_factory() as database_session:
        inference_nodes = await read_inference_nodes(database_session)
    logical_cpu_counts = {
        str(inference_node.inference_node_id): inference_node.hardware_inventory.logical_cpu_count
        for inference_node in inference_nodes
        if inference_node.hardware_inventory is not None
        and inference_node.hardware_inventory.logical_cpu_count
    }
    return await _inference_node_usage_history_reader.read_snapshot(
        window, logical_cpu_counts=logical_cpu_counts
    )


@snapshot_channel(
    name=ERROR_REPORT_INVENTORY_CHANNEL,
    description="The newest error reports with their reasons and package states",
    interval=lambda: ERROR_REPORT_INVENTORY_INTERVAL_SECONDS,
)
async def _build_error_report_inventory() -> ErrorReportInventorySnapshot:
    async with session_factory() as database_session:
        return await build_error_report_inventory(database_session)


@snapshot_channel(
    name=MODEL_ARTIFACT_INVENTORY_CHANNEL,
    description=(
        "The desired model weights and container images, joined with what "
        "the inference nodes report about them"
    ),
    interval=lambda: settings.model_artifact_inventory_interval_seconds,
)
async def _build_model_artifact_inventory() -> ModelArtifactInventorySnapshot:
    async with session_factory() as database_session:
        return await build_model_artifact_inventory(database_session, _observed_progress_cache)


async def _build_model_catalog_inventory() -> list[dict]:
    """Every registered model catalog as Configuration → Catalogs shows it.

    The same builder the catalogs list endpoint answers with, so the page's first
    paint (an HTTP read) and its live updates (this channel) can never disagree about
    what a catalog's status is.
    """
    async with session_factory() as database_session:
        return await model_catalog_views(database_session)


@snapshot_channel(
    name=MODEL_CATALOG_INVENTORY_CHANNEL,
    description="Every registered model catalog and its import state",
    # Pushed when a catalog import changes it, never on a heartbeat.
)
async def _snapshot_model_catalog_inventory() -> dict:
    """The model catalog inventory in the envelope the channel carries:
    ``{"model_catalogs": [...]}``, the list endpoint's own shape."""
    return {"model_catalogs": await _build_model_catalog_inventory()}


async def announce_model_catalog_inventory() -> None:
    """Tell every subscriber of the model catalog channel that the inventory changed.

    Emitted to the room -- only the clients that subscribed -- the same scoping
    every other channel's announcements carry: a catalog import is one
    operator's action, and every other connected browser has no business
    receiving it. Emitted without first checking for subscribers: an import
    is rare and the inventory is a handful of registry rows, so the check
    would cost more than the build it guards.
    """
    await socketio_server.emit(
        MODEL_CATALOG_INVENTORY_CHANNEL,
        await _snapshot_model_catalog_inventory(),
        room=MODEL_CATALOG_INVENTORY_CHANNEL,
    )


@snapshot_channel(
    name=INFERENCE_SERVICE_INVENTORY_CHANNEL,
    description=(
        "Every deployed model on every inference node: phase, GPU use, "
        "failure reasons, each replica's deploy stage, and each model name's availability"
    ),
    interval=lambda: INFERENCE_SERVICE_INVENTORY_INTERVAL_SECONDS,
)
async def _build_inference_service_inventory() -> InferenceServiceInventorySnapshot:
    async with session_factory() as database_session:
        return await build_inference_service_inventory(
            database_session, _observed_progress_cache, _telemetry_cache
        )


@snapshot_channel(
    name=INFERENCE_NODE_INVENTORY_CHANNEL,
    description=(
        "Every registered inference node: its overview, connection state, "
        "and live host and GPU stats"
    ),
    interval=lambda: settings.inference_node_inventory_interval_seconds,
)
async def _build_inference_node_inventory() -> InferenceNodeInventorySnapshot:
    if _telemetry_cache is None:
        raise RuntimeError("Socket.IO telemetry cache is not configured")
    async with session_factory() as database_session:
        inference_nodes = await read_inference_nodes(database_session)
    telemetry_by_inference_node_id = {
        telemetry["inference_node_id"]: telemetry
        for telemetry in await _telemetry_cache.read_all_latest_telemetry()
    }
    inference_nodes_by_id: dict[str, InferenceNodeInventoryEntry] = {}
    for inference_node in inference_nodes:
        inference_node_id = str(inference_node.inference_node_id)
        telemetry = telemetry_by_inference_node_id.get(inference_node_id)
        overview = _keyed_overview(inference_node)
        last_reported_at = overview.last_contact_at or overview.latest_snapshot_at
        latest_live_observation_at = (
            datetime.fromisoformat(telemetry["cached_at"])
            if telemetry is not None
            else last_reported_at or datetime.min.replace(tzinfo=UTC)
        )
        if overview.connection_status == "connected" and latest_live_observation_at < (
            datetime.now(UTC)
            - timedelta(seconds=settings.inference_node_reconnecting_after_seconds)
        ):
            overview = overview.model_copy(
                update={
                    "connection_status": "reconnecting",
                    "operator_connection_status": reconnecting_operator_connection_status(
                        overview.display_name
                    ),
                    "scheduling_eligible": False,
                }
            )
        inference_nodes_by_id[inference_node_id] = InferenceNodeInventoryEntry(
            inference_node_id=inference_node_id,
            overview=overview,
            stats=_node_stats_or_none(inference_node, telemetry),
        )
    return InferenceNodeInventorySnapshot(
        generated_at=datetime.now(UTC),
        inference_nodes_by_id=inference_nodes_by_id,
    )


#: Every channel this control plane carries. Derived from what registered --
#: never a second list to keep in step (the Open/Closed rule,
#: DEVELOPMENT.md): a snapshot channel exists by its builder's
#: ``@snapshot_channel`` decorator above, and every other channel by its
#: ``event_channel`` declaration beside its own definition (the software
#: update notices, the per-stream console logs, the container verifications
#: above). A channel that registered nowhere does not exist: subscribe
#: refuses it loudly, and the exact-set pin in test_socketio_server.py
#: fails any change to this inventory until it is made deliberately.
SUPPORTED_CHANNELS = frozenset(SNAPSHOT_CHANNELS) | frozenset(EVENT_CHANNELS)

#: The read permission each channel's data needs: the same one the domain's HTTP reads
#: ask for. A test requires every supported channel to be listed.
CHANNEL_PERMISSIONS: dict[str, Permission] = {
    ALERTS_SUMMARY_CHANNEL: Permission.ALERTS_READ,
    API_GATEWAY_SPARKLINES_CHANNEL: Permission.METRICS_READ,
    INFERENCE_NODE_USAGE_HISTORY_CHANNEL: Permission.METRICS_READ,
    ERROR_REPORT_INVENTORY_CHANNEL: Permission.ERROR_REPORTS_READ,
    MODEL_ARTIFACT_INVENTORY_CHANNEL: Permission.MODEL_ARTIFACTS_READ,
    MODEL_CATALOG_INVENTORY_CHANNEL: Permission.MODEL_CATALOG_READ,
    INFERENCE_SERVICE_INVENTORY_CHANNEL: Permission.INFERENCE_SERVICES_READ,
    INFERENCE_NODE_INVENTORY_CHANNEL: Permission.INFERENCE_NODES_READ,
    CONSOLE_LOG_STREAM_CHANNEL: Permission.INFERENCE_NODE_LOGS_READ,
    DOCKER_CONTAINER_VERIFICATION_CHANNEL: Permission.INFERENCE_NODES_READ,
    INFERENCE_NODE_SOFTWARE_UPDATES_CHANNEL: Permission.SOFTWARE_UPDATES_READ,
}


#: The stable code of a subscription to a channel this control plane does not carry.
UNKNOWN_LIVE_CHANNEL_CODE = "unknown-live-channel"
#: Longer than every channel name this control plane carries (the longest is 31
#: characters); a requested name beyond it is not a channel name at all.
MAXIMUM_CHANNEL_NAME_CHARACTERS = 64


async def _refuse_unknown_channel(socket_id: str, channel: str) -> None:
    """Answer a subscription to a channel this control plane does not carry.

    Only a signed-in browser session reaches a subscription, so the caller is one of
    this app's pages, and a page asking for a channel the control plane does not carry
    is a defect: the page is newer or older than the control plane that answered. It is
    answered like a refused permission (``subscription_refused``, which the page's live
    store keeps per channel and writes to the console), so the view does not wait for a
    snapshot that never comes, and it leaves an error report (the error trace policy's
    default for a browser session), whose id the answer names. The words name the same
    channels the API's ``live-channels/get`` names for the same question; repeats of
    the same channel coalesce into one report.
    """
    # The channel is the page's own identity for what it asked, so it is shown as
    # sent; one longer than any channel name could be is refused as that instead of
    # carried into the report and the answer.
    shown = (
        channel
        if len(channel) <= MAXIMUM_CHANNEL_NAME_CHARACTERS
        else f"a name of {len(channel)} characters, longer than any channel's"
    )
    socket_session = await socketio_server.get_session(socket_id)
    error_report_id = await record_error_report(
        domain="real-time",
        operation="socket.io: subscribe",
        error=ErrorDetailView(
            code=UNKNOWN_LIVE_CHANNEL_CODE,
            message=(
                f"A page subscribed to the live channel {shown!r}, which this control "
                f"plane does not carry. The channels are {sorted(SUPPORTED_CHANNELS)}"
            ),
            retryable=False,
            context={"channel": shown},
        ),
        exception=None,
        involved_object_ids={},
        request_capture=None,
        authenticated_user_id=(socket_session or {}).get("user_id"),
        client_ip=None,
    )
    logger.warning(
        "Refused a Socket.IO subscription to a channel this control plane does not carry "
        "(error report %s): socket_id=%s channel=%r",
        error_report_id,
        socket_id,
        shown,
    )
    await socketio_server.emit(
        "subscription_refused",
        {
            "channel": shown,
            "reason": (
                f"This page asked for live updates ({shown}) this control plane does "
                "not provide, most often because the control plane runs a different "
                "version than this page. This is a defect, not something you did. An "
                "error report has been generated; contact support with the error "
                f"report id {error_report_id}."
            ),
            "error_report_id": error_report_id,
        },
        to=socket_id,
    )


async def _socket_holds(socket_id: str, required: Permission) -> bool:
    """Whether the account a socket connected as holds a permission now."""
    socket_session = await socketio_server.get_session(socket_id)
    user_id = uuid.UUID(socket_session["user_id"])
    async with session_factory() as database_session:
        roles = await roles_of_account(database_session, user_id)
    return required in permissions_of_roles(roles)


def _keyed_overview(
    inference_node: InferenceNodeResponse,
) -> InferenceNodeInventoryOverview:
    overview = inference_node.model_dump(mode="python")
    hardware_inventory = inference_node.hardware_inventory
    overview["hardware_inventory"] = (
        _key_hardware_inventory(hardware_inventory) if hardware_inventory is not None else None
    )
    return InferenceNodeInventoryOverview.model_validate(overview)


def _key_hardware_inventory(inventory: NodeHardwareInventory) -> KeyedHardwareInventory:
    # Every supported release names each processor it reports (socket-0, ...); the
    # contract keeps the field optional, and a processor without a name has no key.
    processors_by_id: dict[str, ProcessorIdentity] = {
        processor.processor_id: processor
        for processor in inventory.processors
        if processor.processor_id is not None
    }
    return KeyedHardwareInventory(
        schema_version=inventory.schema_version,
        observed_at=inventory.observed_at,
        operating_system=inventory.operating_system,
        system=inventory.system,
        baseboard=inventory.baseboard,
        firmware=inventory.firmware,
        processors_by_id=processors_by_id,
        compute_devices_by_id={
            compute_device.compute_device_id: compute_device
            for compute_device in inventory.compute_devices
        },
        tpm_ek_public_key=inventory.tpm_ek_public_key,
        network_interface_mac_addresses=inventory.network_interface_mac_addresses,
        disk_serial_numbers=inventory.disk_serial_numbers,
        disks=inventory.disks,
        filesystems=inventory.filesystems,
        logical_cpu_count=inventory.logical_cpu_count,
        physical_cpu_core_count=inventory.physical_cpu_core_count,
        memory_total_bytes=inventory.memory_total_bytes,
        swap_total_bytes=inventory.swap_total_bytes,
        gpu_pair_connections=inventory.gpu_pair_connections,
    )


def _node_stats_or_none(
    inference_node: InferenceNodeResponse,
    telemetry: dict | None,
) -> InferenceNodeStats | None:
    """One node's stats from its cached telemetry — or None, never a fleet
    view killed by one node's bad payload.

    A payload the wire model refuses (a node on a newer release reporting
    fields this control plane does not know yet, or any malformed cache
    entry) is logged with its complete validation reason and the node is
    served without stats: its overview still reaches the panel, and every
    other node's snapshot does too. The reason is preserved whole — an
    operator reading the log sees exactly which fields were refused.
    """
    if telemetry is None:
        return None
    try:
        return _stats_from_telemetry(telemetry, inference_node.hardware_inventory)
    except ValidationError as error:
        log_expected_exception(
            "Could not validate the cached telemetry of inference node %s (%s); "
            "serving the node without live stats. %s",
            inference_node.inference_node_id,
            inference_node.hostname,
            error,
        )
        return None


def _stats_from_telemetry(
    telemetry: dict,
    hardware_inventory: NodeHardwareInventory | None,
) -> InferenceNodeStats:
    compute_device_id_by_provider_device_id = {
        compute_device.provider_device_id: compute_device.compute_device_id
        for compute_device in (
            hardware_inventory.compute_devices if hardware_inventory is not None else ()
        )
        if compute_device.provider_device_id is not None
    }
    gpu_devices_by_id: dict[str, InferenceNodeGpuStats] = {}
    for gpu_device in telemetry["gpu_devices"]:
        compute_device_id: str = str(
            compute_device_id_by_provider_device_id.get(
                gpu_device["gpu_uuid"], gpu_device["gpu_uuid"]
            )
        )
        gpu_devices_by_id[compute_device_id] = InferenceNodeGpuStats(
            compute_device_id=compute_device_id,
            **{key: value for key, value in gpu_device.items() if key != "mig_devices"},
            mig_devices_by_id={
                mig_device["mig_device_uuid"]: InferenceNodeMigDeviceStats.model_validate(
                    mig_device
                )
                for mig_device in gpu_device["mig_devices"]
            },
        )
    return InferenceNodeStats(
        inference_node_id=telemetry["inference_node_id"],
        telemetry_sequence=telemetry["telemetry_sequence"],
        observed_at=telemetry["observed_at"],
        cached_at=telemetry["cached_at"],
        expires_at=telemetry["expires_at"],
        host=InferenceNodeHostStats.model_validate(telemetry["host"]),
        gpu_devices_by_id=gpu_devices_by_id,
    )


def _read_browser_session(environ: dict) -> dict:
    """The signed browser session the connection's cookie carries, or the refusal.

    The same cookie the HTTP session middleware signs, with the same outer limit; the
    session length in effect is checked by the caller (``session_has_expired``)."""
    cookie_header = environ.get("HTTP_COOKIE", "")
    parsed_cookies = SimpleCookie()
    parsed_cookies.load(cookie_header)
    session_cookie = parsed_cookies.get(settings.session_cookie_name)
    if session_cookie is None:
        raise ConnectionRefusedError(NOT_AUTHENTICATED_REASON)
    try:
        signed_data = TimestampSigner(str(settings.session_secret_key)).unsign(
            session_cookie.value.encode("utf-8"),
            max_age=MAXIMUM_SESSION_MAX_AGE_SECONDS,
        )
        session_data = json.loads(base64.b64decode(signed_data))
    except (BadSignature, ValueError) as error:
        raise ConnectionRefusedError(NOT_AUTHENTICATED_REASON) from error
    if not isinstance(session_data, dict):
        raise ConnectionRefusedError(NOT_AUTHENTICATED_REASON)
    return session_data


def _user_id_of(browser_session: dict) -> uuid.UUID:
    user_id = browser_session.get("user_id")
    if not isinstance(user_id, str):
        raise ConnectionRefusedError(NOT_AUTHENTICATED_REASON)
    try:
        return uuid.UUID(user_id)
    except ValueError as error:
        raise ConnectionRefusedError(NOT_AUTHENTICATED_REASON) from error
