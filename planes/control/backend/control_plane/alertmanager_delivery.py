"""Getting the stored alert notification configuration to Alertmanager.

The control plane writes the final configuration (references filled in, the templates
file beside it) into a directory it shares with the Alertmanager container
(``ALERTMANAGER_CONFIG_DIRECTORY``) and asks Alertmanager to reload
(docs/architecture/metrics-and-observability.md, "Getting the configuration to Alertmanager").
The files are derived: every write rebuilds them from PostgreSQL, so a control-plane
backend instance holds no state of its own.

Only an instance whose machine runs Alertmanager has the directory mounted. An instance
without it writes nothing; it publishes ``alert_notifications.config_changed`` on the
notification bus after a stored change, and every instance with the directory rebuilds
the files from PostgreSQL (``control_plane.notifications``). At start, an instance with
the directory writes the files too, so a change made while Alertmanager or the volume was
away is applied.

Whether Alertmanager runs the stored configuration is derived, never stored: its own
``alertmanager_config_hash`` metric is a hash of the file bytes it loaded, compared here
with the same hash of the file this instance would write. (Its ``/api/v2/status`` cannot
answer this: it returns the configuration re-serialized, defaults added and comments
dropped, never the bytes it read.)
"""

import asyncio
import hashlib
import logging
import os
from pathlib import Path

import httpx
from pydantic import BaseModel, ConfigDict
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.alert_notifications import (
    ALERTMANAGER_CONFIG_FILE_NAME,
    ALERTMANAGER_DOTENV_SECRET_NAME,
    ALERTMANAGER_TEMPLATES_FILE_NAME,
    decrypt_alertmanager_dotenv,
    fill_in_alertmanager_config,
    parse_alertmanager_dotenv,
    read_default_alertmanager_config,
    render_final_alertmanager_config,
    send_notifications_through_the_outbound_proxy,
    sha256_of_text,
)
from control_plane.config import settings
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports import record_error_report
from control_plane.log_expectations import log_expected_exception
from control_plane.models import ControlPlaneSecretRow, ControlPlaneSettingsRow
from control_plane.notifications import ControlPlaneNotificationBus
from control_plane.outbound_http import AsyncHttpClient

logger = logging.getLogger("uvicorn.error")

_STRICT = ConfigDict(extra="forbid", strict=True)

#: The error code of a stored configuration that could not reach Alertmanager. Contract
#: vocabulary: it names the failure in error reports.
ALERTMANAGER_CONFIG_DELIVERY_FAILED_CODE = "alertmanager-config-delivery-failed"

#: Where the Alertmanager container reads the final files. The shared volume is mounted
#: at this same path in every control-plane backend instance that writes it
#: (``ALERTMANAGER_CONFIG_DIRECTORY``), so the templates path written into the
#: configuration names the same file in both containers.
ALERTMANAGER_GENERATED_DIRECTORY = "/etc/alertmanager/generated"

#: How long Alertmanager may take to answer a reload or a status read.
_ALERTMANAGER_TIMEOUT_SECONDS = 10.0

#: The answer of the applied state while the change is on its way from another
#: control-plane backend instance (open in the page: it reads the state again).
APPLYING_REASON = (
    "The change is stored and is being applied to the notification service; read the "
    "state again in a few seconds."
)


#: The answer while Alertmanager does not answer: an expected state, a wait or a start
#: of the alerting services resolves it.
_NOT_RUNNING_REASON = (
    "The configuration is stored, and the notification service is not running; it loads "
    "the configuration when it starts. Check the alerting services on the Status page, "
    "then read the state again."
)


class StoredAlertNotifications(BaseModel):
    """The three stored values the final configuration is built from."""

    model_config = _STRICT

    alertmanager_config: str | None
    alertmanager_templates: str | None
    alertmanager_dotenv: str


class AppliedState(BaseModel):
    """Whether Alertmanager runs the configuration the control plane stores."""

    model_config = _STRICT

    applied: bool
    not_applied_reason: str | None
    error_report_id: str | None


async def read_stored_alert_notifications(
    database_session: AsyncSession,
) -> StoredAlertNotifications:
    """The stored configuration, templates and secrets; the secrets decrypted.

    Raises with the complete reason when the stored secrets cannot be decrypted.
    """
    settings_row = await database_session.get(ControlPlaneSettingsRow, 1)
    secret_row = await database_session.get(ControlPlaneSecretRow, ALERTMANAGER_DOTENV_SECRET_NAME)
    alertmanager_dotenv = ""
    if secret_row is not None:
        alertmanager_dotenv = await asyncio.to_thread(
            decrypt_alertmanager_dotenv, secret_row.encrypted_value
        )
    return StoredAlertNotifications(
        alertmanager_config=settings_row.alertmanager_config if settings_row else None,
        alertmanager_templates=settings_row.alertmanager_templates if settings_row else None,
        alertmanager_dotenv=alertmanager_dotenv,
    )


def final_files_of(stored: StoredAlertNotifications) -> tuple[str, str | None]:
    """The final configuration and templates texts, as Alertmanager reads them from
    ``ALERTMANAGER_GENERATED_DIRECTORY``. A stored configuration that no longer fills in (a reference whose
    secret was removed by hand in the database) raises the reason; the routes refuse
    such a change before storing it."""
    alertmanager_config = (
        stored.alertmanager_config
        if stored.alertmanager_config is not None
        else read_default_alertmanager_config()
    )
    filled = fill_in_alertmanager_config(
        alertmanager_config, parse_alertmanager_dotenv(stored.alertmanager_dotenv)
    )
    final_alertmanager_config = render_final_alertmanager_config(
        filled.final_alertmanager_config,
        stored.alertmanager_templates,
        f"{ALERTMANAGER_GENERATED_DIRECTORY}/{ALERTMANAGER_TEMPLATES_FILE_NAME}",
    )
    return (
        send_notifications_through_the_outbound_proxy(final_alertmanager_config),
        stored.alertmanager_templates,
    )


def alertmanager_config_directory() -> Path | None:
    """The directory shared with Alertmanager on this machine, or None when this
    control-plane backend instance has none (Alertmanager runs on another machine, or
    the deployment runs no Alertmanager)."""
    if not settings.alertmanager_config_directory:
        return None
    return Path(settings.alertmanager_config_directory)


def _write_atomically(path: Path, text: str) -> None:
    """Write ``text`` to ``path`` so a reader sees the old file or the new one, never
    half of one: a temporary file in the same directory, mode 0600, renamed over it."""
    temporary = path.with_name(f".{path.name}.{os.getpid()}.tmp")
    descriptor = os.open(temporary, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    try:
        with os.fdopen(descriptor, "w", encoding="utf-8") as stream:
            stream.write(text)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temporary, path)
    except BaseException:
        temporary.unlink(missing_ok=True)
        raise


def _write_final_files(
    directory: Path, final_alertmanager_config: str, alertmanager_templates: str | None
) -> None:
    # The templates first: the configuration that names them must never be read before
    # they exist.
    templates_path = directory / ALERTMANAGER_TEMPLATES_FILE_NAME
    if alertmanager_templates is not None:
        _write_atomically(templates_path, alertmanager_templates)
    _write_atomically(directory / ALERTMANAGER_CONFIG_FILE_NAME, final_alertmanager_config)
    if alertmanager_templates is None:
        templates_path.unlink(missing_ok=True)


def alertmanager_config_hash_of(final_alertmanager_config: str) -> float:
    """The value Alertmanager's ``alertmanager_config_hash`` gauge shows for a file: the
    first 48 bits of the MD5 of its bytes, read little-endian (its
    ``md5HashAsMetricValue``). Not a security hash: it only tells two files apart."""
    digest = hashlib.md5(final_alertmanager_config.encode("utf-8"), usedforsecurity=False).digest()
    return float(int.from_bytes(digest[:6] + b"\0\0", "little"))


def _loaded_config_of(metrics_text: str) -> tuple[float, bool]:
    """The loaded configuration's hash and whether the last reload succeeded, from
    Alertmanager's metrics. Raises ``ValueError`` when either is missing."""
    values: dict[str, float] = {}
    for line in metrics_text.splitlines():
        name, _, value = line.partition(" ")
        if name in ("alertmanager_config_hash", "alertmanager_config_last_reload_successful"):
            values[name] = float(value)
    if len(values) != 2:
        raise ValueError(
            "Alertmanager's metrics carry no alertmanager_config_hash or "
            "alertmanager_config_last_reload_successful"
        )
    return values["alertmanager_config_hash"], values["alertmanager_config_last_reload_successful"] == 1


class AlertmanagerDelivery:
    """Writes the final files and talks to Alertmanager, over one connection pool."""

    def __init__(
        self,
        *,
        alertmanager_url: str,
        client: AsyncHttpClient,
        control_plane_notification_bus: ControlPlaneNotificationBus | None,
    ) -> None:
        self._alertmanager_url = alertmanager_url.rstrip("/")
        self._client = client
        self._control_plane_notification_bus = control_plane_notification_bus

    async def aclose(self) -> None:
        await self._client.aclose()

    async def apply_stored_change(self, database_session: AsyncSession) -> AppliedState:
        """After a change is committed: announce it to the other instances, and write and
        reload here when this instance holds the directory. Answers the applied state."""
        if self._control_plane_notification_bus is not None:
            await self._control_plane_notification_bus.publish_alert_notifications_config_changed()
        return await self.write_and_reload(database_session)

    async def write_and_reload(self, database_session: AsyncSession) -> AppliedState:
        """Rebuild the files from PostgreSQL, write them, and reload Alertmanager.

        Answers the applied state: applied, or why not with the error report id. An
        instance without the shared directory writes nothing and answers that the
        change is on its way (the instance that holds the directory applies it). A
        failed write or reload is a defect, not the operator's: it writes one error
        report, coalesced by its cause.
        """
        directory = alertmanager_config_directory()
        if directory is None:
            return AppliedState(applied=False, not_applied_reason=APPLYING_REASON, error_report_id=None)
        try:
            stored = await read_stored_alert_notifications(database_session)
            final_alertmanager_config, alertmanager_templates = final_files_of(stored)
            await asyncio.to_thread(
                _write_final_files, directory, final_alertmanager_config, alertmanager_templates
            )
            try:
                response = await self._client.post(
                    f"{self._alertmanager_url}/-/reload", timeout=_ALERTMANAGER_TIMEOUT_SECONDS
                )
            except httpx.ConnectError as exc:
                # Alertmanager is not running (it starts after the control plane, or is
                # restarting): it reads the file just written when it starts. Not a
                # defect, and the applied state shows it until then.
                logger.info(
                    "Wrote the Alertmanager configuration (sha256 %s); Alertmanager is not "
                    "running (%s: %s) and loads it when it starts",
                    sha256_of_text(final_alertmanager_config),
                    type(exc).__name__,
                    exc,
                )
                return AppliedState(
                    applied=False,
                    not_applied_reason=_NOT_RUNNING_REASON,
                    error_report_id=None,
                )
            if not response.is_success:
                raise RuntimeError(
                    f"Alertmanager refused the reload with HTTP {response.status_code}: "
                    f"{response.text.strip()[:1000] or '<empty response body>'}"
                )
        except Exception as exc:
            return await self._report_delivery_failure(exc)
        logger.info(
            "Wrote the Alertmanager configuration (sha256 %s) and Alertmanager reloaded it",
            sha256_of_text(final_alertmanager_config),
        )
        return AppliedState(applied=True, not_applied_reason=None, error_report_id=None)

    async def _report_delivery_failure(self, exc: Exception) -> AppliedState:
        reason = f"{type(exc).__name__}: {exc}"
        log_expected_exception(
            "Could not apply the stored alert notification configuration (%s): %s",
            type(exc).__name__,
            exc,
        )
        error_report_id = await record_error_report(
            domain="alert-notifications",
            operation="apply the alert notification configuration",
            error=ErrorDetailView(
                code=ALERTMANAGER_CONFIG_DELIVERY_FAILED_CODE,
                message=reason,
                retryable=True,
                context={},
            ),
            exception=exc,
            involved_object_ids={},
            request_capture=None,
            authenticated_user_id=None,
            client_ip=None,
        )
        return AppliedState(
            applied=False,
            not_applied_reason=(
                "The configuration is stored, but the notification service could not load "
                "it: this is a defect, not an error in your configuration. An error report "
                f"has been generated; contact support with the error report id "
                f"{error_report_id}."
            ),
            error_report_id=error_report_id,
        )

    async def post_test_alert(self, labels: dict[str, str], summary: str, ends_at: str) -> None:
        """Hand one alert to Alertmanager (``POST /api/v2/alerts``), resolved at
        ``ends_at``. Raises with Alertmanager's answer when it refuses or cannot be
        reached."""
        response = await self._client.post(
            f"{self._alertmanager_url}/api/v2/alerts",
            json=[{"labels": labels, "annotations": {"summary": summary}, "endsAt": ends_at}],
            timeout=_ALERTMANAGER_TIMEOUT_SECONDS,
        )
        if not response.is_success:
            raise RuntimeError(
                f"Alertmanager refused the test alert with HTTP {response.status_code}: "
                f"{response.text.strip()[:1000] or '<empty response body>'}"
            )

    async def applied_state(self, database_session: AsyncSession) -> AppliedState:
        """Whether Alertmanager runs what the control plane would write now: its last
        reload succeeded, and the hash of the file it loaded is the hash of this one."""
        try:
            stored = await read_stored_alert_notifications(database_session)
            expected, _ = final_files_of(stored)
        except Exception as exc:
            return await self._report_delivery_failure(exc)
        try:
            response = await self._client.get(
                f"{self._alertmanager_url}/metrics", timeout=_ALERTMANAGER_TIMEOUT_SECONDS
            )
            response.raise_for_status()
            loaded_hash, last_reload_successful = _loaded_config_of(response.text)
        except (httpx.HTTPError, ValueError) as exc:
            log_expected_exception(
                "Could not read the notification service's status for the applied state "
                "(%s): %s",
                type(exc).__name__,
                exc,
            )
            return AppliedState(
                applied=False, not_applied_reason=_NOT_RUNNING_REASON, error_report_id=None
            )
        if last_reload_successful and loaded_hash == alertmanager_config_hash_of(expected):
            return AppliedState(applied=True, not_applied_reason=None, error_report_id=None)
        return AppliedState(
            applied=False,
            not_applied_reason=APPLYING_REASON
            if alertmanager_config_directory() is None
            else (
                "The notification service runs another configuration than the stored one. "
                "Save the configuration again to apply it; if this stays, an error report "
                "names the reason under Error reports."
            ),
            error_report_id=None,
        )


#: The process's delivery, set once at start (``configure_alertmanager_delivery``); None
#: when the deployment names no Alertmanager.
_alertmanager_delivery: AlertmanagerDelivery | None = None


def configure_alertmanager_delivery(delivery: AlertmanagerDelivery | None) -> None:
    """Set the process's delivery, at start."""
    global _alertmanager_delivery
    _alertmanager_delivery = delivery


def alertmanager_delivery() -> AlertmanagerDelivery | None:
    """The process's delivery, or None when the deployment names no Alertmanager."""
    return _alertmanager_delivery


async def apply_announced_alert_notifications(
    database_sessions: async_sessionmaker[AsyncSession],
) -> None:
    """Apply a change another instance stored, when this instance holds the directory.

    Called for each ``alert_notifications.config_changed`` notice and once at start.
    Raises nothing: a failure is reported by ``write_and_reload`` and shows as the
    applied state.
    """
    delivery = _alertmanager_delivery
    if delivery is None or alertmanager_config_directory() is None:
        return
    async with database_sessions() as database_session:
        await delivery.write_and_reload(database_session)
