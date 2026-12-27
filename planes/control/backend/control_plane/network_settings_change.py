"""A change of a control-plane machine's addresses and ports, asked for in the web UI, the
API or MCP (docs/architecture/control-plane-address.md).

The home of these settings is the machine's config file
(/etc/onprem-ai/control-plane/config.env). This process never sees that file: it answers the
network and has no right to write it. It asks onprem-ai-ctl, which runs on the machine as
root, through two folders of the machine that both mount:

- ``SETTINGS_REQUEST_DIRECTORY``: ``request.json``, the change with its id; written here;
- ``SETTINGS_ANSWER_DIRECTORY``: ``answer.json``, what the config file says now and what
  became of the last change; written by onprem-ai-ctl, read-only here.

onprem-ai-ctl believes nothing in the request: it changes a fixed list of settings, checks
every value, and takes a change back that the control plane does not become healthy with.

The change starts this process again when a port of the web UI or the API moves, and it may
be meant for another control-plane machine. So the request and what became of it are columns
of the machine's row (``control_plane_nodes``), and each machine's own process passes its
own requests on (``NetworkSettingsFollower``). The row never decides a setting: what the
machine runs with, it reports itself.

A change of several machines goes through them one after the other, by hostname, so the
control plane stays reachable. The first one that it does not work on ends it for the rest.
"""

import asyncio
import logging
import os
import uuid
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Literal

from pydantic import BaseModel, ConfigDict, Field, ValidationError, field_validator
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.audit import AuditTrigger, SystemActor, record_audit
from control_plane.config import settings
from control_plane.control_plane_address import config_file_addresses_of, every_machine
from control_plane.control_plane_addresses import is_hostname_or_ip_address
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.seed import record_error_report
from control_plane.log_expectations import log_expected_exception
from control_plane.models import ControlPlaneNodeRow
from control_plane.smoke_test_failures import (
    OPERATOR_MESSAGE_MAX_CHARACTERS,
    bounded_error_message,
)
from control_plane.stored_moments import as_utc
from control_plane.web_ui_port import signed_in_browser

logger = logging.getLogger("uvicorn.error")

NETWORK_SETTINGS_CHANGE_ACTION = "settings.network-settings.change"

#: How long onprem-ai-ctl may take to pick a request up. It looks every second.
_TAKE_WITHIN = timedelta(seconds=20)
#: A request is given up only this long after that, so the two never overlap: once this
#: process says "not taken", onprem-ai-ctl does not take it any more.
_TAKE_GRACE = timedelta(seconds=10)
#: A machine that was off when the change was asked for does not make it later: nobody
#: expects a port to change then.
_PASS_ON_WITHIN = timedelta(minutes=5)
#: onprem-ai-ctl writes its answer every 30 seconds.
_ANSWER_IS_CURRENT_FOR = timedelta(minutes=2)
#: An open change that nobody ended for this long blocks no new one.
_CHANGE_IS_OPEN_FOR = timedelta(hours=1)

_FOLLOW_SECONDS = 3.0
_FOLLOW_SECONDS_DURING_A_CHANGE = 0.5
_MAXIMUM_FILE_BYTES = 256 * 1024

ChangeState = Literal[
    "requested", "applying", "applied", "refused", "taken-back", "not-taken"
]
OPEN_STATES = ("requested", "applying")

ApiTlsMode = Literal["https-only", "allow-http"]


class NetworkSettings(BaseModel):
    """A machine's addresses and ports; the names are those of its config file, in lower
    case."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    api_address: str | None
    api_https_port: int | None
    api_tls_mode: ApiTlsMode | None
    api_http_port: int | None
    node_connect_address: str | None
    node_connect_https_port: int | None
    admin_address: str | None
    admin_https_port: int | None


class NetworkSettingsToChange(BaseModel):
    """The settings to change: one left out stays as it is, null gives it its default."""

    model_config = ConfigDict(extra="forbid")

    api_address: str | None = Field(
        default=None,
        description="Address API clients use, no scheme or port. Default: the machine's LAN addresses.",
    )
    api_https_port: int | None = Field(
        default=None,
        ge=1,
        le=65535,
        description="Port of the API, and of inference nodes without a port of their own. Default 443.",
    )
    api_tls_mode: ApiTlsMode | None = Field(
        default=None,
        description=(
            "allow-http: API also over plain HTTP on api_http_port, not encrypted. "
            "Default https-only."
        ),
    )
    api_http_port: int | None = Field(
        default=None,
        ge=1,
        le=65535,
        description="Plain HTTP port of the API, only with allow-http. Default 80.",
    )
    node_connect_address: str | None = Field(
        default=None,
        description="Address inference nodes connect to. Default: the machine's LAN address.",
    )
    node_connect_https_port: int | None = Field(
        default=None,
        ge=1,
        le=65535,
        description=(
            "A port of their own for inference nodes, to open it to another network than the "
            "API. Not needed to change the API's port. Default: api_https_port."
        ),
    )
    admin_address: str | None = Field(
        default=None,
        description="Address in links to the web UI. Default: api_address, else the LAN address.",
    )
    admin_https_port: int | None = Field(
        default=None,
        ge=1,
        le=65535,
        description=(
            "Port of the web UI, the control plane's API and MCP. The port before stays open "
            "until somebody signs in to the web UI on the new one. Default 3443."
        ),
    )

    @field_validator("api_address", "node_connect_address", "admin_address")
    @classmethod
    def _is_an_address(cls, value: str | None) -> str | None:
        if value is not None and not is_hostname_or_ip_address(value):
            raise ValueError(
                "not an IP address or a host name; give it without scheme, port and path"
            )
        return value

    def lines(self) -> dict[str, str]:
        """The settings that change, by their name in the config file; empty for one that
        gets its default."""
        changed: dict[str, str] = {}
        for field in type(self).model_fields:
            if field in self.model_fields_set:
                value = getattr(self, field)
                changed[field.upper()] = "" if value is None else str(value)
        return changed


#: The settings' names in the config file, in the order they are shown.
SETTING_NAMES = tuple(field.upper() for field in NetworkSettings.model_fields)


class _MachineChange(BaseModel):
    """What onprem-ai-ctl says of the last change it took."""

    model_config = ConfigDict(extra="ignore", frozen=True)

    change_id: uuid.UUID
    state: Literal["applying", "applied", "refused", "taken-back"]
    message: str
    #: The report onprem-ai-ctl wrote on the machine; empty for none.
    error_report_id: str
    ended_at: datetime | None


class MachineAnswer(BaseModel):
    """``answer.json``: the config file as onprem-ai-ctl read it, and the last change."""

    model_config = ConfigDict(extra="ignore", frozen=True)

    reported_at: datetime
    config_file: str
    config_file_exists: bool
    settings: dict[str, str]
    mistakes: list[str] | None
    edits_not_applied: list[str] | None
    previous_admin_https_port: int | None
    previous_node_connect_https_port: int | None
    change: _MachineChange | None


class _Request(BaseModel):
    """``request.json``."""

    model_config = ConfigDict(extra="forbid")

    change_id: uuid.UUID
    settings: dict[str, str]
    also_apply_edits: list[str]
    take_before: datetime


def _folder(variable: str) -> Path | None:
    """One of the two folders; None where onprem-ai-ctl does not run the control plane."""
    path = os.environ.get(variable)
    return Path(path) if path else None


def _read_answer() -> MachineAnswer | None:
    folder = _folder("SETTINGS_ANSWER_DIRECTORY")
    if folder is None:
        return None
    try:
        with (folder / "answer.json").open("rb") as handle:
            content = handle.read(_MAXIMUM_FILE_BYTES)
    except FileNotFoundError:
        return None
    return MachineAnswer.model_validate_json(content)


def _read_request(folder: Path) -> _Request | None:
    try:
        return _Request.model_validate_json((folder / "request.json").read_bytes())
    except (FileNotFoundError, ValidationError):
        # An unreadable request is replaced by the next one.
        return None


def _write(path: Path, content: str) -> None:
    """Whole or not at all: the other side may read at any moment."""
    beside = path.with_name(f".{path.name}.{uuid.uuid4()}")
    beside.write_text(content, encoding="utf-8")
    beside.chmod(0o600)
    beside.replace(path)


def in_effect(machine: ControlPlaneNodeRow) -> NetworkSettings:
    """What the machine runs with."""
    configured = config_file_addresses_of(machine)
    return NetworkSettings(
        api_address=configured.api_address,
        api_https_port=configured.api_https_port,
        api_tls_mode="allow-http" if machine.api_http_port is not None else "https-only",
        api_http_port=machine.api_http_port,
        node_connect_address=configured.node_connect_address,
        node_connect_https_port=configured.node_connect_https_port,
        admin_address=configured.admin_address,
        admin_https_port=configured.admin_https_port,
    )


def _by_name(lines: list[str]) -> dict[str, str]:
    return {name: value for name, _, value in (line.partition("=") for line in lines)}


def _as_lines(values: dict[str, str]) -> list[str]:
    return [f"{name}={values[name]}" for name in SETTING_NAMES if name in values]


def _port(value: str | None) -> int | None:
    if value is None or not value.isascii() or not value.isdigit():
        return None
    port = int(value)
    return port if 1 <= port <= 65535 else None


def in_config_file(machine: ControlPlaneNodeRow) -> NetworkSettings | None:
    """What the machine's config file sets, applied or not; a value that cannot be read is
    left out here and named among the file's mistakes. None without a config file."""
    if machine.config_file_lines is None:
        return None
    values = _by_name(machine.config_file_lines)
    mode = values.get("API_TLS_MODE")
    return NetworkSettings(
        api_address=values.get("API_ADDRESS"),
        api_https_port=_port(values.get("API_HTTPS_PORT")),
        api_tls_mode=mode if mode == "https-only" or mode == "allow-http" else None,
        api_http_port=_port(values.get("API_HTTP_PORT")),
        node_connect_address=values.get("NODE_CONNECT_ADDRESS"),
        node_connect_https_port=_port(values.get("NODE_CONNECT_HTTPS_PORT")),
        admin_address=values.get("ADMIN_ADDRESS"),
        admin_https_port=_port(values.get("ADMIN_HTTPS_PORT")),
    )


def node_address_with(
    machine: ControlPlaneNodeRow, lines: dict[str, str]
) -> tuple[str | None, int]:
    """The address and port inference nodes dial ``machine`` on once ``lines`` are in its
    config file and the file is applied."""
    values = {**_by_name(machine.config_file_lines or []), **lines}
    port = _port(values.get("NODE_CONNECT_HTTPS_PORT")) or _port(values.get("API_HTTPS_PORT"))
    return values.get("NODE_CONNECT_ADDRESS") or machine.lan_address_detected, port or 443


def changes_unavailable_reason(machine: ControlPlaneNodeRow, now: datetime) -> str | None:
    """Why this machine's settings cannot be changed here now, with the next step; None when
    they can."""
    reported_at = as_utc(machine.config_file_reported_at)
    if reported_at is None:
        return (
            f"onprem-ai-ctl on {machine.hostname} has not reported yet, and it makes the "
            "change. It reports within a minute after the control plane started. If this "
            "stays, run 'sudo onprem-ai-ctl start' on the machine. On a Mac, where it does "
            "not keep running, edit config.env there and run "
            "'sudo onprem-ai-ctl config apply'."
        )
    if now - reported_at > _ANSWER_IS_CURRENT_FOR:
        return (
            f"onprem-ai-ctl on {machine.hostname}, which makes the change, has not reported "
            f"since {reported_at:%Y-%m-%d %H:%M:%S} UTC. Run 'sudo onprem-ai-ctl status' on "
            "the machine: it says why."
        )
    if machine.config_file_lines is None:
        return (
            f"{machine.hostname} has no config file "
            "(/etc/onprem-ai/control-plane/config.env). Write it on the machine (every "
            "setting is in config-help.env beside it), then run "
            "'sudo onprem-ai-ctl config apply' there."
        )
    if machine.config_file_mistakes:
        return (
            f"The config file of {machine.hostname} has a mistake, so nothing of it can be "
            f"applied: {'; '.join(machine.config_file_mistakes)}. Correct it on the machine, "
            "then run 'sudo onprem-ai-ctl config apply' there."
        )
    return None


def has_open_change(machine: ControlPlaneNodeRow, now: datetime) -> bool:
    requested_at = as_utc(machine.settings_change_requested_at)
    return (
        machine.settings_change_state in OPEN_STATES
        and requested_at is not None
        and now - requested_at < _CHANGE_IS_OPEN_FOR
    )


def lines_of_the_open_change(
    machine: ControlPlaneNodeRow, now: datetime
) -> dict[str, str] | None:
    """What a change in progress writes into the machine's config file; None without one."""
    return _by_name(machine.settings_change_lines or []) if has_open_change(machine, now) else None


def request_change(
    machine: ControlPlaneNodeRow,
    *,
    change_id: uuid.UUID,
    lines: dict[str, str],
    also_apply_edits: list[str],
    now: datetime,
) -> None:
    """Ask for the change on the machine's row; the caller commits, and the machine's own
    process passes it on."""
    machine.settings_change_id = change_id
    machine.settings_change_requested_at = now
    machine.settings_change_lines = _as_lines(lines)
    machine.settings_change_also_apply_edits = also_apply_edits
    machine.settings_change_state = "requested"
    machine.settings_change_message = None
    machine.settings_change_error_report_id = None
    machine.settings_change_ended_at = None


#: How each end of a change is audited.
_AUDIT_OUTCOMES: dict[str, str] = {
    "applied": "succeeded",
    "refused": "refused",
    "taken-back": "failed",
    "not-taken": "failed",
}


async def _end_change(
    database_session: AsyncSession,
    machine: ControlPlaneNodeRow,
    state: ChangeState,
    message: str,
    now: datetime,
    machine_error_report_id: str = "",
) -> None:
    """Record what became of the machine's change: on its row, in the audit log, and, when
    something of it did not work, in an error report. Joins the caller's transaction."""
    message = bounded_error_message(message, OPERATOR_MESSAGE_MAX_CHARACTERS)
    error_report_id = None
    # An applied change has a report of the machine when its firewall stayed closed.
    if state != "applied" or machine_error_report_id:
        context = {"control_plane_machine": machine.hostname, "state": state}
        if machine_error_report_id:
            context["error_report_id_on_the_machine"] = machine_error_report_id
        error_report_id = await record_error_report(
            domain="control-plane",
            operation="change the network settings of a control-plane machine",
            error=ErrorDetailView(
                code=f"network-settings-{state}", message=message, retryable=True, context=context
            ),
            exception=None,
            involved_object_ids={"control_plane_node_id": str(machine.control_plane_node_id)},
            request_capture=None,
            authenticated_user_id=None,
            client_ip=None,
        )
        logger.warning(
            "The change of the network settings of %s ended with a problem (%s, error report "
            "%s): %s", machine.hostname, state, error_report_id, message,
        )
    machine.settings_change_state = state
    machine.settings_change_message = message
    machine.settings_change_error_report_id = error_report_id
    machine.settings_change_ended_at = now
    await record_audit(
        database_session,
        action=NETWORK_SETTINGS_CHANGE_ACTION,
        trigger=AuditTrigger(
            kind="internal", context={"function": "network_settings_change.NetworkSettingsFollower"}
        ),
        actor=SystemActor(),
        parameters={
            "change_id": str(machine.settings_change_id),
            "control_plane_machine": machine.hostname,
            "settings": _by_name(machine.settings_change_lines or []),
            "state": state,
        },
        outcome=_AUDIT_OUTCOMES[state],
        outcome_reason=None if state == "applied" else message,
        error_report_id=error_report_id,
    )


class NetworkSettingsFollower:
    """Passes this machine's requested changes to onprem-ai-ctl, and records what it
    answers. Every control-plane backend instance runs one; two on one machine do the same
    work, and the machine's locked row makes one of them record the end."""

    def __init__(self, database_sessions: async_sessionmaker[AsyncSession]) -> None:
        self.database_sessions = database_sessions
        self._wake = asyncio.Event()

    def wake(self) -> None:
        """Look now: a change was just asked for."""
        self._wake.set()

    async def run(self) -> None:
        failure_streak_report_id: str | None = None
        seconds = 0.0
        while True:
            try:
                await asyncio.wait_for(self._wake.wait(), timeout=seconds)
            except TimeoutError:
                pass
            self._wake.clear()
            try:
                is_open = await self.follow_once(datetime.now(UTC))
                seconds = _FOLLOW_SECONDS_DURING_A_CHANGE if is_open else _FOLLOW_SECONDS
                if failure_streak_report_id is not None:
                    logger.info(
                        "The network settings of this machine are followed again (the "
                        "failure was error report %s)", failure_streak_report_id,
                    )
                    failure_streak_report_id = None
            except Exception as exc:
                seconds = _FOLLOW_SECONDS
                if failure_streak_report_id is None:
                    failure_streak_report_id = await _report_follow_failure(exc)
                else:
                    log_expected_exception(
                        "Following the network settings of this machine failed again (%s): "
                        "%s; error report %s stands", type(exc).__name__, exc,
                        failure_streak_report_id,
                    )

    async def follow_once(self, now: datetime) -> bool:
        """One look; answers whether a change is open on this machine."""
        answer = await asyncio.to_thread(_read_answer)
        async with self.database_sessions() as database_session:
            machine = await database_session.get(
                ControlPlaneNodeRow, settings.control_plane_node_id
            )
            if machine is None:
                return False
            if machine.settings_change_state in OPEN_STATES:
                await database_session.refresh(machine, with_for_update=True)
            if answer is not None:
                _record_config_file(machine, answer)
            if machine.settings_change_state in OPEN_STATES:
                await self._follow_change(database_session, machine, answer, now)
            is_open = machine.settings_change_state in OPEN_STATES
            await database_session.commit()
        if answer is not None:
            await asyncio.to_thread(_tell_that_the_web_ui_was_reached, answer)
        return is_open

    async def _follow_change(
        self,
        database_session: AsyncSession,
        machine: ControlPlaneNodeRow,
        answer: MachineAnswer | None,
        now: datetime,
    ) -> None:
        change = answer.change if answer is not None else None
        if change is not None and change.change_id == machine.settings_change_id:
            if change.state == "applying":
                machine.settings_change_state = "applying"
            else:
                await _end_change(
                    database_session, machine, change.state, change.message,
                    change.ended_at or now, change.error_report_id,
                )
            return
        if machine.settings_change_state != "requested":
            return
        since = as_utc(machine.settings_change_requested_at) or now
        for earlier in await every_machine(database_session):
            if earlier.control_plane_node_id == machine.control_plane_node_id:
                break
            if earlier.settings_change_id != machine.settings_change_id:
                continue
            if has_open_change(earlier, now):
                return
            if earlier.settings_change_state != "applied":
                await _end_change(
                    database_session, machine, "refused",
                    "The settings were not changed. Nothing was restarted.\n"
                    f"Cause:   the same change did not work on {earlier.hostname} first\n"
                    f"Fix:     1. Read what {earlier.hostname} says\n"
                    "         2. Change the settings again",
                    now,
                )
                return
            since = max(since, as_utc(earlier.settings_change_ended_at) or since)
        await self._pass_on(database_session, machine, since, now)

    async def _pass_on(
        self,
        database_session: AsyncSession,
        machine: ControlPlaneNodeRow,
        since: datetime,
        now: datetime,
    ) -> None:
        folder = _folder("SETTINGS_REQUEST_DIRECTORY")
        if folder is None:
            await _end_change(
                database_session, machine, "not-taken",
                _not_taken(machine, "this control plane was not installed with onprem-ai-ctl"), now,
            )
            return
        written = await asyncio.to_thread(_read_request, folder)
        if written is not None and written.change_id == machine.settings_change_id:
            if now <= written.take_before + _TAKE_GRACE:
                return
            await asyncio.to_thread((folder / "request.json").unlink, missing_ok=True)
            await _end_change(
                database_session, machine, "not-taken",
                _not_taken(machine, "onprem-ai-ctl, which makes the change, did not take it in time"), now,
            )
            return
        if now - since > _PASS_ON_WITHIN:
            await _end_change(
                database_session, machine, "not-taken",
                _not_taken(machine, "its control plane did not run when the change was asked for"), now,
            )
            return
        request = _Request(
            change_id=machine.settings_change_id or uuid.uuid4(),
            settings=_by_name(machine.settings_change_lines or []),
            also_apply_edits=machine.settings_change_also_apply_edits or [],
            take_before=now + _TAKE_WITHIN,
        )
        await asyncio.to_thread(_write, folder / "request.json", request.model_dump_json())


def _not_taken(machine: ControlPlaneNodeRow, cause: str) -> str:
    return (
        "The settings were not changed. Nothing was restarted.\n"
        f"Cause:   {machine.hostname}: {cause}\n"
        "Fix:     1. Run sudo onprem-ai-ctl status on the machine: it says what to do\n"
        "         2. Change the settings again"
    )


def _record_config_file(machine: ControlPlaneNodeRow, answer: MachineAnswer) -> None:
    machine.config_file_reported_at = answer.reported_at
    machine.config_file_lines = _as_lines(answer.settings) if answer.config_file_exists else None
    # A mistake quotes the line, and the file may hold a password (of an outbound proxy).
    machine.config_file_mistakes = [
        bounded_error_message(mistake, OPERATOR_MESSAGE_MAX_CHARACTERS)
        for mistake in answer.mistakes or []
    ]
    machine.config_file_edits_not_applied = answer.edits_not_applied or []
    machine.previous_admin_https_port = answer.previous_admin_https_port
    machine.previous_node_connect_https_port = answer.previous_node_connect_https_port


def _tell_that_the_web_ui_was_reached(answer: MachineAnswer) -> None:
    """Tell onprem-ai-ctl that somebody signed in to the web UI on its new port, so it
    closes the one before. A sign-in counts only after the change ended: until then the
    edge proxy may still publish the port before."""
    folder = _folder("SETTINGS_REQUEST_DIRECTORY")
    seen_at = signed_in_browser.seen_at
    ended_at = answer.change.ended_at if answer.change is not None else None
    if (
        folder is None
        or answer.previous_admin_https_port is None
        or seen_at is None
        or ended_at is None
        or seen_at <= ended_at
    ):
        return
    path = folder / "web-ui-reached.json"
    if not path.exists():
        _write(path, f'{{"admin_https_port": {settings.admin_https_port}}}')


async def _report_follow_failure(exc: Exception) -> str:
    """One report for a streak of failures; the control plane tries again on its own."""
    message = (
        "The control plane could not read or pass on this machine's network settings "
        f"({type(exc).__name__}): {exc}. It tries again every few seconds on its own; until "
        "then the Configuration page may show older settings, and changes wait."
    )
    log_expected_exception("%s", message)
    return await record_error_report(
        domain="control-plane",
        operation="follow the network settings of this machine",
        error=ErrorDetailView(
            code="network-settings-follow-failed", message=message, retryable=True, context={}
        ),
        exception=exc,
        involved_object_ids={"control_plane_node_id": str(settings.control_plane_node_id)},
        request_capture=None,
        authenticated_user_id=None,
        client_ip=None,
    )


async def wait_until_taken(
    database_sessions: async_sessionmaker[AsyncSession], change_id: uuid.UUID, seconds: float
) -> None:
    """Wait until the first machine of the change began or ended it, at most ``seconds``:
    most refusals then come back with the answer to the request itself."""
    deadline = asyncio.get_running_loop().time() + seconds
    while asyncio.get_running_loop().time() < deadline:
        async with database_sessions() as database_session:
            states = (
                await database_session.scalars(
                    select(ControlPlaneNodeRow.settings_change_state).where(
                        ControlPlaneNodeRow.settings_change_id == change_id
                    )
                )
            ).all()
        if any(state != "requested" for state in states):
            return
        await asyncio.sleep(0.25)
