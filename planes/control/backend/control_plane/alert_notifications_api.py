"""The Notifications page's commands: the Alertmanager configuration, the notification
templates, the secrets they refer to, and a test notification.

docs/proposals/alert-notifications.md. Every update replaces the whole value, names the
SHA-256 of the value it started from (refused with 409 when someone saved in between),
and has a dry run that checks the change and stores nothing. A change is checked with
Alertmanager's own ``amtool check-config`` before it is stored, so a stored configuration
always loads; the running Alertmanager keeps its configuration when a change is refused.

Reading the configuration and the templates needs ``settings:read`` and changing them
``settings:write``. The secrets' values are shown and replaced only with the privileged
``alert-notification-secrets:reveal``; every reveal is in the audit log.
"""

import asyncio
import logging
import re
import uuid
from datetime import UTC, datetime, timedelta
from typing import Annotated

import httpx

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.admin_ui import admin_ui
from control_plane.alert_notifications import (
    ALERTMANAGER_DOTENV_SECRET_NAME,
    checked_test_notification_labels,
    routed_receiver_names,
    AlertNotificationsInputError,
    AmtoolUnavailableError,
    check_alertmanager_config_shape,
    check_with_amtool,
    encrypt_alertmanager_dotenv,
    fill_in_alertmanager_config,
    names_a_sending_receiver,
    parse_alertmanager_dotenv,
    read_default_alertmanager_config,
    referenced_variable_names,
    refuse_oversized_text,
    sha256_of_text,
)
from control_plane.alertmanager_delivery import (
    AppliedState,
    final_files_of,
    StoredAlertNotifications,
    alertmanager_delivery,
    read_stored_alert_notifications,
)
from control_plane.audit import AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import require_permission
from control_plane.database import get_session
from control_plane.models import ControlPlaneSecretRow, ControlPlaneSettingsRow
from control_plane.permissions import Permission
from control_plane.request_identity import source_address_of
from control_plane.schemas import User

logger = logging.getLogger("uvicorn.error")

_STRICT = ConfigDict(extra="forbid", strict=True)
_SETTINGS_KEY = 1
_ROUTE_PREFIX = "/api/v1/alert-notifications"

router = APIRouter(prefix="/api/v1/alert-notifications", tags=["alert notifications"])

_SHA256_PATTERN = r"^[0-9a-f]{64}$"

#: Shown where the configuration is edited: the configuration is readable by every
#: account with settings:read, so a secret written into it is a secret shown to them.
SECRETS_NOTE = (
    "Every account that can read settings sees this configuration. Write each secret "
    "(a webhook URL, a password, an API key) under Edit secrets and refer to it here "
    "as ${NAME}."
)


# -- Shapes -------------------------------------------------------------------------


class GetAlertNotificationsConfigRequest(BaseModel):
    model_config = _STRICT


class AlertNotificationsConfigView(BaseModel):
    """The stored configuration, what it refers to, and whether Alertmanager runs it."""

    model_config = _STRICT

    alertmanager_config: str | None = Field(
        description="The stored configuration as written; null: the shipped default runs."
    )
    default_alertmanager_config: str = Field(
        description="The shipped default, which sends nothing: every alert to blackhole."
    )
    alertmanager_config_sha256: str | None = Field(
        description="SHA-256 of the stored configuration; null when none is stored. Send it "
        "back as expected_alertmanager_config_sha256."
    )
    referenced_variable_names: list[str] = Field(
        description="The ${NAME} references the configuration in effect uses."
    )
    defined_variable_names: list[str] = Field(
        description="The names the stored secrets define (never their values)."
    )
    unused_variable_names: list[str] = Field(
        description="Names the secrets define that no reference uses."
    )
    notification_configured: bool = Field(
        description="Whether the configuration in effect has a receiver that sends "
        "somewhere; false for the shipped default."
    )
    secrets_note: str
    applied: bool = Field(description="Whether Alertmanager runs the stored configuration.")
    not_applied_reason: str | None
    error_report_id: str | None


class UpdateAlertNotificationsConfigRequest(BaseModel):
    """Replace the stored configuration; null returns to the shipped default."""

    model_config = _STRICT

    alertmanager_config: str | None = Field(
        description="The complete Alertmanager configuration, secrets as ${NAME}; null: "
        "back to the shipped default, which sends nothing."
    )
    expected_alertmanager_config_sha256: str | None = Field(
        pattern=_SHA256_PATTERN,
        description="alertmanager_config_sha256 as last read; null when none was stored. "
        "Refused with 409 when the stored configuration changed since.",
    )
    dry_run: bool = Field(
        default=False, description="Check the change and answer; store and apply nothing."
    )


class GetAlertNotificationsTemplatesRequest(BaseModel):
    model_config = _STRICT


class AlertNotificationsTemplatesView(BaseModel):
    model_config = _STRICT

    alertmanager_templates: str | None = Field(
        description="The stored templates ({{ define }} blocks); null: built-in ones only."
    )
    alertmanager_templates_sha256: str | None
    defined_template_names: list[str] = Field(
        description="The names the stored templates define with {{ define }}."
    )
    applied: bool
    not_applied_reason: str | None
    error_report_id: str | None


class UpdateAlertNotificationsTemplatesRequest(BaseModel):
    model_config = _STRICT

    alertmanager_templates: str | None = Field(
        description="The complete templates text; null: remove them and use the built-in "
        "templates only."
    )
    expected_alertmanager_templates_sha256: str | None = Field(
        pattern=_SHA256_PATTERN,
        description="alertmanager_templates_sha256 as last read; null when none were stored. "
        "Refused with 409 when the stored templates changed since.",
    )
    dry_run: bool = Field(
        default=False, description="Check the change and answer; store and apply nothing."
    )


class RevealAlertNotificationsSecretsRequest(BaseModel):
    model_config = _STRICT


class RevealedAlertNotificationsSecrets(BaseModel):
    model_config = _STRICT

    alertmanager_dotenv: str = Field(description="The secrets as dotenv text; empty: none.")
    alertmanager_dotenv_sha256: str


class UpdateAlertNotificationsSecretsRequest(BaseModel):
    model_config = _STRICT

    alertmanager_dotenv: str = Field(
        description="The complete secrets as dotenv text (NAME=value lines); replaces them."
    )
    expected_alertmanager_dotenv_sha256: str = Field(
        pattern=_SHA256_PATTERN,
        description="alertmanager_dotenv_sha256 from the reveal this edit started from. "
        "Refused with 409 when the stored secrets changed since.",
    )
    dry_run: bool = Field(
        default=False, description="Check the change and answer; store and apply nothing."
    )


class AlertNotificationsSecretsView(BaseModel):
    model_config = _STRICT

    defined_variable_names: list[str]
    unused_variable_names: list[str]
    alertmanager_dotenv_sha256: str
    applied: bool
    not_applied_reason: str | None
    error_report_id: str | None


# -- Helpers ------------------------------------------------------------------------

#: The applied state of a deployment that runs no Alertmanager.
_NO_NOTIFICATION_SERVICE = AppliedState(
    applied=False,
    not_applied_reason=(
        "This control plane runs no notification service, so the configuration is stored "
        "and not used. The deployment's ALERTMANAGER_URL names it."
    ),
    error_report_id=None,
)


def _unprocessable(reason: str) -> HTTPException:
    return HTTPException(status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=reason)


def _changed_meanwhile(what: str) -> HTTPException:
    return HTTPException(
        status_code=status.HTTP_409_CONFLICT,
        detail=(
            f"The {what} changed after you opened it: someone else saved in between. "
            "Reload the Notifications page, apply your change to the current version, and "
            "save again."
        ),
    )


def _api_trigger(route: str) -> AuditTrigger:
    return AuditTrigger(
        kind="api",
        context={"method": "POST", "route": route, "request_id": str(uuid.uuid4())},
    )


def _client_ip_of(http_request: Request) -> str | None:
    return source_address_of(http_request)


async def _read_stored_or_refuse(database_session: AsyncSession) -> StoredAlertNotifications:
    try:
        return await read_stored_alert_notifications(database_session)
    except (RuntimeError, ValueError) as exc:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "The stored notification secrets cannot be read: the control plane's "
                "encryption secret does not unlock them. Restore the control plane's "
                "encryption secret, or replace the secrets under Notifications → Edit "
                "secrets."
            ),
        ) from exc


async def _check_combination(
    alertmanager_config: str | None,
    alertmanager_templates: str | None,
    alertmanager_dotenv: str,
) -> list[str]:
    """Check that the three values make a configuration Alertmanager loads; answer the
    unused secret names. Refused with 422 and the reason in operator words; raises 500
    with an error report when amtool cannot run (a defect)."""
    secret_variables = parse_alertmanager_dotenv(alertmanager_dotenv)
    effective_config = (
        alertmanager_config if alertmanager_config is not None else read_default_alertmanager_config()
    )
    check_alertmanager_config_shape(effective_config)
    filled = fill_in_alertmanager_config(effective_config, secret_variables)
    try:
        refusal = await check_with_amtool(
            filled.final_alertmanager_config, alertmanager_templates, secret_variables
        )
    except AmtoolUnavailableError as exc:
        raise RuntimeError(
            f"Could not check the alert notification configuration: {exc}"
        ) from exc
    if refusal is not None:
        raise AlertNotificationsInputError(
            f"Alertmanager would not load this configuration: {refusal.reason}. Correct it "
            "and save again."
        )
    return filled.unused_variable_names


async def _apply_stored_change(database_session: AsyncSession) -> AppliedState:
    """After a stored change: announce it, and apply it where this instance can."""
    delivery = alertmanager_delivery()
    if delivery is None:
        return _NO_NOTIFICATION_SERVICE
    return await delivery.apply_stored_change(database_session)


async def _applied_state(database_session: AsyncSession) -> AppliedState:
    delivery = alertmanager_delivery()
    if delivery is None:
        return _NO_NOTIFICATION_SERVICE
    return await delivery.applied_state(database_session)


async def _settings_row(database_session: AsyncSession) -> ControlPlaneSettingsRow:
    row = await database_session.get(ControlPlaneSettingsRow, _SETTINGS_KEY)
    if row is None:
        row = ControlPlaneSettingsRow(
            singleton_key=_SETTINGS_KEY,
            timezone="UTC",
            api_gateway_lan_base_url_mode="automatic",
        )
        database_session.add(row)
    return row


_TEMPLATE_DEFINITION = re.compile(r'\{\{-?\s*define\s+"([^"]+)"')


def _defined_template_names(alertmanager_templates: str | None) -> list[str]:
    if alertmanager_templates is None:
        return []
    names: dict[str, None] = {}
    for match in _TEMPLATE_DEFINITION.finditer(alertmanager_templates):
        names.setdefault(match.group(1), None)
    return list(names)


def _config_view(
    stored: StoredAlertNotifications, applied: AppliedState
) -> AlertNotificationsConfigView:
    secret_variables = parse_alertmanager_dotenv(stored.alertmanager_dotenv)
    effective = (
        stored.alertmanager_config
        if stored.alertmanager_config is not None
        else read_default_alertmanager_config()
    )
    referenced = referenced_variable_names(effective)
    return AlertNotificationsConfigView(
        alertmanager_config=stored.alertmanager_config,
        default_alertmanager_config=read_default_alertmanager_config(),
        alertmanager_config_sha256=(
            sha256_of_text(stored.alertmanager_config)
            if stored.alertmanager_config is not None
            else None
        ),
        referenced_variable_names=referenced,
        defined_variable_names=list(secret_variables),
        unused_variable_names=[name for name in secret_variables if name not in referenced],
        notification_configured=names_a_sending_receiver(effective),
        secrets_note=SECRETS_NOTE,
        applied=applied.applied,
        not_applied_reason=applied.not_applied_reason,
        error_report_id=applied.error_report_id,
    )


def _templates_view(
    stored: StoredAlertNotifications, applied: AppliedState
) -> AlertNotificationsTemplatesView:
    return AlertNotificationsTemplatesView(
        alertmanager_templates=stored.alertmanager_templates,
        alertmanager_templates_sha256=(
            sha256_of_text(stored.alertmanager_templates)
            if stored.alertmanager_templates is not None
            else None
        ),
        defined_template_names=_defined_template_names(stored.alertmanager_templates),
        applied=applied.applied,
        not_applied_reason=applied.not_applied_reason,
        error_report_id=applied.error_report_id,
    )


# -- Configuration ------------------------------------------------------------------


@router.post("/config/get", **admin_ui(shared_with_agents()))
async def get_alert_notifications_config(
    _request: GetAlertNotificationsConfigRequest,
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> AlertNotificationsConfigView:
    """Read the Alertmanager configuration that decides where alert notifications go.

    Answers the stored configuration (null when none is stored and the shipped default
    runs, which sends nothing), the default, the ${NAME} references it uses, the names
    the secrets define (never their values), and whether Alertmanager runs it. Change it
    with POST /api/v1/alert-notifications/config/update.
    """
    stored = await _read_stored_or_refuse(database_session)
    return _config_view(stored, await _applied_state(database_session))


@router.post(
    "/config/update", **admin_ui(audited("alert-notifications.config.update"))
)
async def update_alert_notifications_config(
    body: UpdateAlertNotificationsConfigRequest,
    http_request: Request,
    user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> AlertNotificationsConfigView:
    """Replace the Alertmanager configuration and apply it; null returns to the default.

    Checked before anything is stored: refused with 422 when it is not YAML, has a
    templates key (templates are edited with templates/update), refers to a ${NAME} the
    secrets do not define, or Alertmanager would not load it (amtool's reason, secrets
    redacted). Refused with 409 when expected_alertmanager_config_sha256 is not the
    stored one. dry_run=true checks and answers without storing or applying. A stored
    change is applied at once; the answer says whether Alertmanager runs it.
    """
    if body.alertmanager_config is not None:
        try:
            refuse_oversized_text("configuration", body.alertmanager_config)
        except AlertNotificationsInputError as exc:
            raise _unprocessable(str(exc)) from exc
    stored = await _read_stored_or_refuse(database_session)
    stored_sha256 = (
        sha256_of_text(stored.alertmanager_config) if stored.alertmanager_config is not None else None
    )
    if stored_sha256 != body.expected_alertmanager_config_sha256:
        raise _changed_meanwhile("configuration")
    try:
        await _check_combination(
            body.alertmanager_config, stored.alertmanager_templates, stored.alertmanager_dotenv
        )
    except AlertNotificationsInputError as exc:
        raise _unprocessable(str(exc)) from exc
    proposed = stored.model_copy(update={"alertmanager_config": body.alertmanager_config})
    if body.dry_run:
        return _config_view(
            proposed,
            AppliedState(
                applied=False,
                not_applied_reason="A dry run: the configuration was checked and not stored.",
                error_report_id=None,
            ),
        )
    row = await _settings_row(database_session)
    row.alertmanager_config = body.alertmanager_config
    await record_audit(
        database_session,
        action="alert-notifications.config.update",
        trigger=_api_trigger(f"{_ROUTE_PREFIX}/config/update"),
        actor=UserActor.of(user),
        client_ip=_client_ip_of(http_request),
        targets=[],
        parameters={
            "previous_alertmanager_config_sha256": stored_sha256,
            "alertmanager_config_sha256": (
                sha256_of_text(body.alertmanager_config)
                if body.alertmanager_config is not None
                else None
            ),
            "alertmanager_config": body.alertmanager_config,
        },
        outcome="succeeded",
    )
    await database_session.commit()
    logger.info(
        "Stored the alert notification configuration (sha256 %s), by %r",
        sha256_of_text(body.alertmanager_config) if body.alertmanager_config is not None else "default",
        user.username,
    )
    applied = await _apply_stored_change(database_session)
    return _config_view(proposed, applied)


# -- Templates ----------------------------------------------------------------------


@router.post("/templates/get", **admin_ui(shared_with_agents()))
async def get_alert_notifications_templates(
    _request: GetAlertNotificationsTemplatesRequest,
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> AlertNotificationsTemplatesView:
    """Read the notification templates: the text that shapes each notification (a Teams
    card's title and body, an email's subject), as {{ define }} blocks the configuration
    uses with {{ template "name" . }}. Null when none are stored and Alertmanager's
    built-in templates apply. Change them with POST
    /api/v1/alert-notifications/templates/update.
    """
    stored = await _read_stored_or_refuse(database_session)
    return _templates_view(stored, await _applied_state(database_session))


@router.post(
    "/templates/update", **admin_ui(audited("alert-notifications.templates.update"))
)
async def update_alert_notifications_templates(
    body: UpdateAlertNotificationsTemplatesRequest,
    http_request: Request,
    user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> AlertNotificationsTemplatesView:
    """Replace the notification templates and apply them; null removes them.

    Refused with 422, with Alertmanager's reason, when a template does not parse; with
    409 when expected_alertmanager_templates_sha256 is not the stored one. dry_run=true
    checks and answers without storing. A template that names a field an alert does not
    have renders empty when sent; send a test notification to see the result.
    """
    if body.alertmanager_templates is not None:
        try:
            refuse_oversized_text("templates", body.alertmanager_templates)
        except AlertNotificationsInputError as exc:
            raise _unprocessable(str(exc)) from exc
    stored = await _read_stored_or_refuse(database_session)
    stored_sha256 = (
        sha256_of_text(stored.alertmanager_templates)
        if stored.alertmanager_templates is not None
        else None
    )
    if stored_sha256 != body.expected_alertmanager_templates_sha256:
        raise _changed_meanwhile("templates")
    try:
        await _check_combination(
            stored.alertmanager_config, body.alertmanager_templates, stored.alertmanager_dotenv
        )
    except AlertNotificationsInputError as exc:
        raise _unprocessable(str(exc)) from exc
    proposed = stored.model_copy(update={"alertmanager_templates": body.alertmanager_templates})
    if body.dry_run:
        return _templates_view(
            proposed,
            AppliedState(
                applied=False,
                not_applied_reason="A dry run: the templates were checked and not stored.",
                error_report_id=None,
            ),
        )
    row = await _settings_row(database_session)
    row.alertmanager_templates = body.alertmanager_templates
    await record_audit(
        database_session,
        action="alert-notifications.templates.update",
        trigger=_api_trigger(f"{_ROUTE_PREFIX}/templates/update"),
        actor=UserActor.of(user),
        client_ip=_client_ip_of(http_request),
        targets=[],
        parameters={
            "previous_alertmanager_templates_sha256": stored_sha256,
            "alertmanager_templates_sha256": (
                sha256_of_text(body.alertmanager_templates)
                if body.alertmanager_templates is not None
                else None
            ),
            "alertmanager_templates": body.alertmanager_templates,
        },
        outcome="succeeded",
    )
    await database_session.commit()
    applied = await _apply_stored_change(database_session)
    return _templates_view(proposed, applied)


# -- Secrets ------------------------------------------------------------------------


@router.post(
    "/secrets/reveal", **admin_ui(audited("alert-notifications.secrets.reveal"))
)
async def reveal_alert_notifications_secrets(
    _request: RevealAlertNotificationsSecretsRequest,
    http_request: Request,
    user: Annotated[
        User, Depends(require_permission(Permission.ALERT_NOTIFICATION_SECRETS_REVEAL))
    ],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> RevealedAlertNotificationsSecrets:
    """Show the secrets alert notifications use (webhook URLs, passwords, API keys), as
    the dotenv text the configuration's ${NAME} references are filled from.

    Needs the privileged alert-notification-secrets:reveal. Every reveal is recorded in
    the audit log before the text leaves. Replace them with POST
    /api/v1/alert-notifications/secrets/update.
    """
    stored = await _read_stored_or_refuse(database_session)
    await record_audit(
        database_session,
        action="alert-notifications.secrets.reveal",
        trigger=_api_trigger(f"{_ROUTE_PREFIX}/secrets/reveal"),
        actor=UserActor.of(user),
        client_ip=_client_ip_of(http_request),
        targets=[],
        parameters={"alertmanager_dotenv_sha256": sha256_of_text(stored.alertmanager_dotenv)},
        outcome="succeeded",
    )
    # The audit record is committed before the text leaves: a reveal nobody recorded
    # must not happen.
    await database_session.commit()
    return RevealedAlertNotificationsSecrets(
        alertmanager_dotenv=stored.alertmanager_dotenv,
        alertmanager_dotenv_sha256=sha256_of_text(stored.alertmanager_dotenv),
    )


@router.post(
    "/secrets/update", **admin_ui(audited("alert-notifications.secrets.update"))
)
async def update_alert_notifications_secrets(
    body: UpdateAlertNotificationsSecretsRequest,
    http_request: Request,
    user: Annotated[
        User, Depends(require_permission(Permission.ALERT_NOTIFICATION_SECRETS_REVEAL))
    ],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> AlertNotificationsSecretsView:
    """Replace the secrets alert notifications use, stored encrypted, and apply them.

    Needs the privileged alert-notification-secrets:reveal and settings:write: the
    editor shows the values, and a write without them would erase what the writer cannot
    see. Refused with 422 when a line cannot be read or the configuration refers to a
    ${NAME} the new secrets no longer define; with 409 when
    expected_alertmanager_dotenv_sha256 is not the stored one. The audit log records the
    names added, removed and changed, never a value. dry_run=true checks and answers
    without storing.
    """
    if Permission.SETTINGS_WRITE.value not in user.permissions:
        raise HTTPException(
            status_code=status.HTTP_403_FORBIDDEN,
            detail=(
                "Replacing the notification secrets also needs the permission "
                f"{Permission.SETTINGS_WRITE.value} (the Administrator role), because it "
                "changes where alert notifications go."
            ),
        )
    try:
        refuse_oversized_text("secrets", body.alertmanager_dotenv)
        new_variables = parse_alertmanager_dotenv(body.alertmanager_dotenv)
    except AlertNotificationsInputError as exc:
        raise _unprocessable(str(exc)) from exc
    stored = await _read_stored_or_refuse(database_session)
    stored_sha256 = sha256_of_text(stored.alertmanager_dotenv)
    if stored_sha256 != body.expected_alertmanager_dotenv_sha256:
        raise _changed_meanwhile("secrets")
    try:
        unused = await _check_combination(
            stored.alertmanager_config, stored.alertmanager_templates, body.alertmanager_dotenv
        )
    except AlertNotificationsInputError as exc:
        raise _unprocessable(str(exc)) from exc
    new_sha256 = sha256_of_text(body.alertmanager_dotenv)
    if body.dry_run:
        return AlertNotificationsSecretsView(
            defined_variable_names=list(new_variables),
            unused_variable_names=unused,
            alertmanager_dotenv_sha256=stored_sha256,
            applied=False,
            not_applied_reason="A dry run: the secrets were checked and not stored.",
            error_report_id=None,
        )
    old_variables = parse_alertmanager_dotenv(stored.alertmanager_dotenv)
    encrypted = await asyncio.to_thread(encrypt_alertmanager_dotenv, body.alertmanager_dotenv)
    secret_row = await database_session.get(ControlPlaneSecretRow, ALERTMANAGER_DOTENV_SECRET_NAME)
    if secret_row is None:
        database_session.add(
            ControlPlaneSecretRow(
                secret_name=ALERTMANAGER_DOTENV_SECRET_NAME, encrypted_value=encrypted
            )
        )
    else:
        secret_row.encrypted_value = encrypted
    await record_audit(
        database_session,
        action="alert-notifications.secrets.update",
        trigger=_api_trigger(f"{_ROUTE_PREFIX}/secrets/update"),
        actor=UserActor.of(user),
        client_ip=_client_ip_of(http_request),
        targets=[],
        parameters={
            "previous_alertmanager_dotenv_sha256": stored_sha256,
            "alertmanager_dotenv_sha256": new_sha256,
            "added_variable_names": [name for name in new_variables if name not in old_variables],
            "removed_variable_names": [name for name in old_variables if name not in new_variables],
            "changed_variable_names": [
                name
                for name in new_variables
                if name in old_variables and old_variables[name] != new_variables[name]
            ],
        },
        outcome="succeeded",
    )
    await database_session.commit()
    logger.info(
        "Stored the alert notification secrets (sha256 %s, %d names), by %r",
        new_sha256,
        len(new_variables),
        user.username,
    )
    applied = await _apply_stored_change(database_session)
    return AlertNotificationsSecretsView(
        defined_variable_names=list(new_variables),
        unused_variable_names=unused,
        alertmanager_dotenv_sha256=new_sha256,
        applied=applied.applied,
        not_applied_reason=applied.not_applied_reason,
        error_report_id=applied.error_report_id,
    )



# -- Test notification --------------------------------------------------------------

#: How long a test alert stays firing before Alertmanager resolves it. Receivers that
#: send resolved notices send a second message then.
TEST_NOTIFICATION_DURATION = timedelta(minutes=5)


class SendTestNotificationRequest(BaseModel):
    model_config = _STRICT

    labels: dict[str, str] | None = Field(
        default=None,
        description="The labels the test alert carries, which decide where the routing "
        "sends it (for example severity: critical); null: alertname NotificationTest, "
        "severity warning. alertname is added when missing.",
    )
    dry_run: bool = Field(
        default=False,
        description="Answer where the routing would send it, and send nothing.",
    )


class SentTestNotification(BaseModel):
    model_config = _STRICT

    labels: dict[str, str] = Field(description="The labels the test alert carries.")
    routed_receiver_names: list[str] = Field(
        description="The receivers the routing sends it to, in routing order. Where it "
        "went, not proof it arrived: a refused delivery raises the "
        "AlertNotificationDeliveryFailures alert."
    )
    resolves_at: str | None = Field(
        description="When Alertmanager resolves the test alert (ISO 8601); null on a dry run."
    )


@router.post(
    "/send-test-notification", **admin_ui(audited("alert-notifications.send-test-notification"))
)
async def send_test_notification(
    body: SendTestNotificationRequest,
    http_request: Request,
    user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> SentTestNotification:
    """Send one test alert through the running notification routing, to check that a
    destination (a Teams channel, a mailbox) receives it.

    The alert carries the labels given, which decide its route, and the summary "Test
    notification sent from the control plane by <account>". It is resolved after five
    minutes, and destinations that send resolved notices send a second message then. It
    is not an alert rule: it never shows on the Alerts page or in the alert history.
    dry_run=true answers where it would go and sends nothing. Refused with 409 when no
    notification service runs.
    """
    try:
        labels = checked_test_notification_labels(body.labels)
    except AlertNotificationsInputError as exc:
        raise _unprocessable(str(exc)) from exc
    delivery = alertmanager_delivery()
    if delivery is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=_NO_NOTIFICATION_SERVICE.not_applied_reason,
        )
    stored = await _read_stored_or_refuse(database_session)
    final_alertmanager_config, _ = final_files_of(stored)
    try:
        receivers = await routed_receiver_names(final_alertmanager_config, labels)
    except AmtoolUnavailableError as exc:
        raise RuntimeError(f"Could not test the notification routing: {exc}") from exc
    if body.dry_run:
        return SentTestNotification(labels=labels, routed_receiver_names=receivers, resolves_at=None)
    resolves_at = (datetime.now(UTC) + TEST_NOTIFICATION_DURATION).isoformat()
    try:
        await delivery.post_test_alert(
            labels,
            f"Test notification sent from the control plane by {user.username}",
            resolves_at,
        )
    except httpx.HTTPError as exc:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "The notification service did not answer, so the test notification was not "
                "sent. Check the alerting services on the Status page, then send again."
            ),
        ) from exc
    await record_audit(
        database_session,
        action="alert-notifications.send-test-notification",
        trigger=_api_trigger(f"{_ROUTE_PREFIX}/send-test-notification"),
        actor=UserActor.of(user),
        client_ip=_client_ip_of(http_request),
        targets=[],
        parameters={"labels": labels, "routed_receiver_names": receivers},
        outcome="succeeded",
    )
    await database_session.commit()
    return SentTestNotification(labels=labels, routed_receiver_names=receivers, resolves_at=resolves_at)
