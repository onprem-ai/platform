"""Control-plane settings and operator-facing AI Gateway endpoints."""

import asyncio
import ssl
from collections.abc import AsyncIterator
from datetime import datetime
from pathlib import Path
from typing import cast, Annotated, Literal
from urllib.parse import urlsplit, urlunsplit
from urllib.request import getproxies
from zoneinfo import ZoneInfo, ZoneInfoNotFoundError

import httpx
import ipaddress
import uuid

from fastapi import APIRouter, Body, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict, Field, field_validator
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.agent_reads import shared_with_agents
from control_plane.audit import AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited

from control_plane.atomicity import insert_if_absent
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.config import normalize_api_gateway_base_url, settings
from control_plane.control_plane_address_change import (
    ControlPlaneAddressChange,
    node_endpoint,
    read_address_change,
    retire_previous_endpoints_when_reached,
)
from control_plane.control_plane_addresses import inference_api_base_url
from control_plane.control_plane_instances import set_control_plane_address_endpoint
from control_plane.database import get_session
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports import record_error_report
from control_plane.feature_flags import BETA_FEATURES, BETA_FEATURES_LOCATION, beta_feature_named
from control_plane.control_plane_address import (
    ControlPlaneAddress,
    ControlPlaneAddressMode,
    address_in_effect_of,
    every_machine,
    inference_port_of,
    machine_by_id,
)
from control_plane.machine_addresses import MachineAddressesUnavailable, read_machine_addresses
from control_plane.log_expectations import log_expected_exception
from control_plane.model_weights import announce_desired_state_change
from control_plane.models import ControlPlaneNodeRow, ControlPlaneSettingsRow, InferenceNodeRow
from control_plane.outbound_http import AsyncHttpClient, external_http_client
from control_plane.redaction import REDACTED, redact_text
from control_plane.stored_moments import as_utc
from control_plane.schemas import User
from control_plane.smoke_test_failures import (
    DEFAULT_ERROR_MESSAGE_MAX_CHARACTERS,
    DEFAULT_MAX_COUNT,
    DEFAULT_MAX_COUNT_PER_ROUTING_MODEL,
    DEFAULT_RETENTION_DAYS,
    operator_message,
)
from control_plane.admin_ui import admin_ui
from control_plane.replica_benchmarks.images import (
    IMAGE_REFERENCE_PATTERN,
    OCR_LOAD_GENERATOR_COMPONENT,
    release_load_generator_image,
)
from control_plane.api_gateway_health import (
    api_gateway_not_running_reason,
    get_api_gateway_health_client,
)
from control_plane.trusted_certificate_authorities import OPERATOR_FOLDER

_SETTINGS_KEY = 1

#: The two ways the API gateway LAN base URL is determined. 'automatic': the
#: inference port on this machine's own network address, which the
#: machine-address-detector service detects (control_plane.machine_addresses), once
#: the gateway answered its /healthz (control_plane.api_gateway_health). 'manual':
#: the operator's stored statement. One name for the concept everywhere -- the
#: database column, the API fields, and the Configuration page's checkbox.
ApiGatewayLanBaseUrlMode = Literal["automatic", "manual"]

config_router = APIRouter(prefix="/api/config", tags=["config"])
gateway_router = APIRouter(prefix="/api/gateway", tags=["gateway"])


class SystemConfig(BaseModel):
    """Control-plane system settings."""

    model_config = ConfigDict(extra="forbid", strict=True)

    timezone: str = Field(
        description=(
            "The IANA timezone name the control plane uses for day boundaries and "
            "displayed times, for example 'UTC' or 'Europe/Berlin'. Surrounding "
            "whitespace is stripped; an empty or unknown name is refused."
        )
    )
    # The software update channel the release server answers on: "stable", or
    # a release candidate suffix. An operator's runtime choice from the
    # Configuration page.
    software_update_channel: str = Field(
        default="stable",
        description=(
            "The software update channel the control plane asks the release server on: "
            "'stable' offers stable releases only, a release candidate suffix such as "
            "'rc' also offers that suffix's candidates. Lowercase letters only; "
            "surrounding whitespace is stripped. Omitted means 'stable'."
        ),
    )

    @field_validator("timezone")
    @classmethod
    def validate_timezone(cls, value: str) -> str:
        timezone = value.strip()
        if not timezone:
            raise ValueError("Timezone cannot be empty")
        try:
            ZoneInfo(timezone)
        except ZoneInfoNotFoundError as exc:
            raise ValueError(f"Unknown IANA timezone: {timezone}") from exc
        return timezone

    @field_validator("software_update_channel")
    @classmethod
    def validate_software_update_channel(cls, value: str) -> str:
        channel = value.strip()
        if not channel or not channel.isalpha() or not channel.islower():
            raise ValueError(
                "The software update channel is 'stable' or a release candidate suffix in "
                f"lowercase letters (rc, beta), not {value!r}"
            )
        return channel


class ApiGatewayEndpointsConfig(BaseModel):
    """The base URLs clients use to reach the API gateway.

    The public URL is the one an operator fronts with DNS and TLS for clients
    outside their network; the LAN URL is the one for clients on the same
    network. The public URL is always an operator statement. The LAN URL is
    detected by the control plane when its mode is 'automatic' (nothing is stored)
    and an operator statement when the mode is 'manual'.
    """

    # Defaults, not required fields: an omitted field is "leave it as stored", which
    # only ``exclude_unset`` can tell apart from an explicit null ("reset it"). With
    # required fields, a caller saving one URL would have to restate the other.
    model_config = ConfigDict(extra="forbid", strict=True)

    api_gateway_public_base_url: str | None = Field(
        default=None,
        description=(
            "The absolute http:// or https:// base URL clients outside the operator's "
            "network use to reach the API gateway (the one fronted with DNS and TLS), "
            "without credentials, query, or fragment; a trailing slash is removed. "
            "Omit to keep the stored value; null or an empty string clears it."
        ),
    )
    api_gateway_lan_base_url: str | None = Field(
        default=None,
        description=(
            "The absolute http:// or https:// base URL clients on the same network "
            "use to reach the API gateway, without credentials, query, or fragment. "
            "Accepted only when the LAN URL mode is, or becomes, 'manual'; a non-null "
            "value while the mode is 'automatic' is refused. Omit to keep the stored "
            "value; null clears it."
        ),
    )
    api_gateway_lan_base_url_mode: ApiGatewayLanBaseUrlMode | None = Field(
        default=None,
        description=(
            "How the API gateway LAN base URL is determined. 'automatic': the control "
            "plane detects it from this machine's own network address (the inference "
            "port on it), once the API gateway answers; no URL is stored and switching "
            "to it clears a stored LAN URL. 'manual': the api_gateway_lan_base_url the "
            "operator states is used. "
            "Omit to keep the stored mode."
        ),
    )


_PUBLIC_URL_LABEL = "The API gateway public base URL"
_LAN_URL_LABEL = "The API gateway LAN base URL"


_CLEAR_DETECTION_ADVICE = (
    "clear 'Detect the LAN URL automatically' on the Configuration page and enter the "
    "LAN URL manually"
)


async def _api_gateway_lan_base_url_detected() -> tuple[str | None, str | None]:
    """The LAN base URL 'automatic' mode detects, or why there is none.

    It is the inference port, over HTTPS, on this machine's own network address: the
    address the machine-address-detector service found as the source of the machine's
    default route (``control_plane.machine_addresses``). The port is omitted when it is
    443 (``control_plane.control_plane_addresses``). The address a browser opened the
    page on is never used: the admin UI may be reached under a public name that is no
    LAN address at all.
    """
    try:
        detected = await read_machine_addresses()
    except MachineAddressesUnavailable as exc:
        return None, f"{exc} Until then, {_CLEAR_DETECTION_ADVICE}."
    if detected.lan_address is None:
        return None, (
            "This machine has no network address other networks reach it on (no default "
            "route), so there is no LAN URL to detect. Connect the machine to its "
            f"network, or {_CLEAR_DETECTION_ADVICE}."
        )
    return inference_api_base_url(detected.lan_address), None


class GatewayEndpoints(BaseModel):
    """The API gateway's client-facing base URLs and how the LAN one is determined.

    Field names match the settings keys exactly, so one concept -- the API gateway's
    LAN base URL -- has one name from the database column to the browser.
    ``api_gateway_lan_base_url`` is the operator's manual statement, present only in
    'manual' mode; in 'automatic' mode the control plane detects
    ``api_gateway_lan_base_url_detected`` from this machine's own network address,
    once it checked that the API gateway answers.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    api_gateway_lan_base_url: str | None
    api_gateway_lan_base_url_mode: ApiGatewayLanBaseUrlMode
    api_gateway_public_base_url: str | None
    #: 'automatic' mode's LAN URL: the inference API on this machine's own network
    #: address, once the API gateway answered its health check.
    #: NULL when there is none (also in 'manual' mode), and then, in 'automatic' mode,
    #: the reason in operator terms is in the next field.
    api_gateway_lan_base_url_detected: str | None
    api_gateway_lan_base_url_detection_unavailable_reason: str | None


async def _read_settings(session: AsyncSession) -> ControlPlaneSettingsRow | None:
    return await session.get(ControlPlaneSettingsRow, _SETTINGS_KEY)


async def read_stored_timezone(session: AsyncSession) -> str:
    """The operator-configured timezone, or UTC before one was ever stored.

    The one read every time-bucketed surface uses, so the Usage page's day boundaries
    and the Configuration page's field cannot disagree: one settings row, one reader.
    """
    row = await _read_settings(session)
    return row.timezone if row is not None else "UTC"


async def _get_or_create_settings(session: AsyncSession) -> ControlPlaneSettingsRow:
    row = await _read_settings(session)
    if row is None:
        row = ControlPlaneSettingsRow(
            singleton_key=_SETTINGS_KEY,
            timezone="UTC",
            api_gateway_public_base_url=None,
            api_gateway_lan_base_url=None,
            api_gateway_lan_base_url_mode="automatic",
            beta_features_enabled=[],
        )
        session.add(row)
    return row


@config_router.get("/system", **admin_ui(shared_with_agents()))
async def get_system_config(
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> SystemConfig:
    """Read the control plane's system settings: the timezone and the software update
    channel.

    Read only; any signed-in user may call it. Before anything was stored it answers
    'UTC' and the channel 'stable'.
    """
    row = await _read_settings(session)
    return SystemConfig(
        timezone=row.timezone if row is not None else "UTC",
        software_update_channel=(
            row.software_update_channel if row is not None else "stable"
        ),
    )


@config_router.put("/system", **admin_ui())
async def update_system_config(
    body: SystemConfig,
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> SystemConfig:
    """Store the control plane's timezone and software update channel, replacing both
    stored values, and return what was stored.

    Administrators only. Refused with 422 for an unknown or empty IANA timezone or a
    channel that is not 'stable' or lowercase letters. Read the current values with
    GET /api/config/system.
    """
    try:
        row = await _get_or_create_settings(session)
        row.timezone = body.timezone
        row.software_update_channel = body.software_update_channel
        await session.commit()
    except Exception as exc:
        await session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=f"Failed to store timezone ({type(exc).__name__}): {exc}",
        ) from exc
    return body


@config_router.get("/api-gateway-endpoints", **shared_with_agents())
async def get_api_gateway_endpoints_config(
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> ApiGatewayEndpointsConfig:
    """Read the stored API gateway base URLs clients use: the public URL, the LAN URL,
    and whether the LAN URL is detected automatically or stated manually.

    Read only; any signed-in user may call it. Nothing stored answers null URLs and
    'automatic' mode. Change them with PUT /api/config/api-gateway-endpoints.
    """
    row = await _read_settings(session)
    return _endpoints_config_of(row)


@config_router.put("/api-gateway-endpoints", **admin_ui())
async def update_api_gateway_endpoints_config(
    body: ApiGatewayEndpointsConfig,
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> ApiGatewayEndpointsConfig:
    """Store the fields the request names; leave the others as they are.

    A field the body omits keeps its stored value; a field the body sets to ``null``
    resets it. ``exclude_unset`` is what tells those two apart, and it is the difference
    between saving one URL and blanking the other. The Configuration page always sends
    the mode, but a caller saving one field must not silently clear the other.

    The LAN URL mode and value move together: 'automatic' stores no URL (the control
    plane detects it), so naming a non-null LAN URL while the mode is -- or becomes --
    'automatic' is refused with the reason, and switching to 'automatic' clears the
    stored manual statement.

    These URLs are for API clients only: inference nodes dial each control-plane
    machine's own address (PUT /api/config/inference-node-endpoints), so a changed URL
    moves no inference node.
    """
    existing_row = await _read_settings(session)
    if body.api_gateway_lan_base_url_mode is not None:
        resulting_mode = body.api_gateway_lan_base_url_mode
    elif existing_row is not None:
        resulting_mode = existing_row.api_gateway_lan_base_url_mode
    else:
        resulting_mode = "automatic"
    try:
        named = body.model_dump(exclude_unset=True)
        if named.get("api_gateway_lan_base_url") is not None and resulting_mode == "automatic":
            raise ValueError(
                "The API gateway LAN base URL cannot be stored while the LAN URL is "
                "detected automatically. Clear 'Detect the LAN URL automatically' on "
                "the Configuration page and enter the URL there, or send "
                "api_gateway_lan_base_url_mode='manual' with the URL."
            )
        if "api_gateway_public_base_url" in named:
            named["api_gateway_public_base_url"] = normalize_api_gateway_base_url(
                named["api_gateway_public_base_url"], field_label=_PUBLIC_URL_LABEL
            )
        if "api_gateway_lan_base_url" in named:
            named["api_gateway_lan_base_url"] = normalize_api_gateway_base_url(
                named["api_gateway_lan_base_url"], field_label=_LAN_URL_LABEL
            )
    except ValueError as exc:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=str(exc),
        ) from exc
    try:
        row = await _get_or_create_settings(session)
        for field_name, value in named.items():
            setattr(row, field_name, value)
        if resulting_mode == "automatic":
            # There is no manual statement to keep in automatic mode, and a stored
            # value would be dead data a later switch to 'manual' would resurrect.
            row.api_gateway_lan_base_url = None
        row.api_gateway_lan_base_url_mode = resulting_mode
        await session.commit()
    except Exception as exc:
        await session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=f"Failed to store the API gateway endpoints ({type(exc).__name__}): {exc}",
        ) from exc
    return _endpoints_config_of(row)


def _endpoints_config_of(row: ControlPlaneSettingsRow | None) -> ApiGatewayEndpointsConfig:
    return ApiGatewayEndpointsConfig(
        api_gateway_public_base_url=(
            row.api_gateway_public_base_url if row is not None else None
        ),
        api_gateway_lan_base_url=(row.api_gateway_lan_base_url if row is not None else None),
        api_gateway_lan_base_url_mode=cast(
            ApiGatewayLanBaseUrlMode,
            row.api_gateway_lan_base_url_mode if row is not None else "automatic",
        ),
    )


# --------------------------------------------------------------------------------------
# The node-facing endpoints: the address inference nodes use to reach each control-plane
# machine. Detected (the machine's own network address) or stated by the operator, per
# machine, decided in control_plane.control_plane_address, and pushed to every node on
# the topology. The environment variable CONTROL_PLANE_ADDRESS is an installation-time
# seed, adopted once at the machine's first registration and never read again. Every
# inference node connection goes to a machine's address on its inference port, so the
# inference API tunnel and metrics URLs are derived from it
# (control_plane.control_plane_addresses), never stored.
# --------------------------------------------------------------------------------------

_MANAGEMENT_ADDRESS_LABEL = "The control-plane address for inference nodes"


def _normalize_control_plane_address(value: str | None) -> str | None:
    if value is None:
        return None
    address = value.strip()
    if not address:
        return None
    if "://" in address or "/" in address or " " in address or address.startswith("["):
        raise ValueError(
            f"{_MANAGEMENT_ADDRESS_LABEL} must be a hostname or IP address without a "
            "port, path, or scheme; the control plane's inference port is added wherever "
            "the address is shown"
        )
    if ":" in address:
        try:
            ipaddress.IPv6Address(address)
        except ValueError as exc:
            raise ValueError(
                f"{_MANAGEMENT_ADDRESS_LABEL} must be a hostname or IP address without a "
                "port, path, or scheme; the control plane's inference port is added "
                "wherever the address is shown"
            ) from exc
    return address


class InferenceNodeEndpointsConfig(BaseModel):
    """How one control-plane machine's address for inference nodes is determined, and
    its manual address.

    Field names match the columns exactly, one concept one name from the database
    column to the Configuration page. The mode and the address are defaults, not
    required fields: an omitted field is "leave it as stored", which only
    ``exclude_unset`` can tell apart from an explicit null.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    control_plane_node_id: uuid.UUID = Field(
        # A UUID arrives as a JSON string: parsed here, never coerced from another type.
        strict=False,
        description=(
            "The control-plane machine whose address this changes, as listed in "
            "control_plane_machines by GET /api/config/inference-node-endpoints. Every "
            "other machine keeps its own address."
        ),
    )
    control_plane_address_mode: ControlPlaneAddressMode | None = Field(
        default=None,
        description=(
            "How this machine's control-plane address for inference nodes is "
            "determined. 'automatic': the machine's own network address, detected on "
            "the machine; no address is stored, and switching to it clears a stored "
            "one. 'manual': the control_plane_address the operator states. Omit to keep "
            "the stored mode."
        ),
    )
    control_plane_address: str | None = Field(
        default=None,
        description=(
            "The hostname or IP address inference nodes use to connect to this "
            "control-plane machine, without port, path, or scheme (the machine's "
            "inference port is added, omitted when it is 443). Every inference node "
            "connection to this machine goes there: joining, the management stream, "
            "the inference API tunnel, and metrics. A changed address is announced beside "
            "the previous one, which stays in use until every inference node reaches the "
            "new one (address_change in the answer). Accepted only when the mode is, or "
            "becomes, 'manual'; a non-null value while the mode is 'automatic' is "
            "refused. Omit to keep the stored value; null or empty clears it, which "
            "retires the machine's addresses on purpose."
        ),
    )


class ControlPlaneMachineEndpoint(BaseModel):
    """One control-plane machine: how its address is determined, the address in
    effect, and an address change in progress."""

    model_config = ConfigDict(extra="forbid", strict=True)

    control_plane_node_id: uuid.UUID
    #: The machine's hostname, as it reported it when it last registered.
    hostname: str
    control_plane_address_mode: ControlPlaneAddressMode
    #: The operator's manual address; NULL in 'automatic' mode.
    control_plane_address: str | None
    #: 'automatic' mode's address: the machine's own network address, as the machine
    #: last reported it. NULL in 'manual' mode, and when none could be detected (the
    #: reason is in the next field).
    control_plane_address_detected: str | None
    #: 'automatic' mode with no address: why, in operator terms, and the next step.
    control_plane_address_detection_unavailable_reason: str | None
    #: When the machine last reported its detected address; NULL before it ever did.
    lan_address_reported_at: datetime | None
    #: The address inference nodes are told to use for this machine now, whatever the
    #: mode. NULL when there is none; nodes then use the machine's other addresses.
    control_plane_address_in_effect: str | None
    control_plane_endpoint: str | None = Field(
        description=(
            "host:port every inference node connection to this machine dials (the "
            "management stream, file transfers, the inference API tunnel, metrics), the "
            "port always named, as inference nodes report the endpoints they use. Null "
            "while there is no address in effect, or while the machine has not "
            "announced a new address yet (it does within 10 seconds)."
        )
    )
    #: An address change in progress on this machine: the addresses still announced
    #: beside the one in effect, and the inference nodes (every one that is not
    #: removed, connected or not) that have not reported a passed check of the new
    #: one. The previous addresses are retired, from the topology and the machine's
    #: certificates, once that list is empty. NULL when only the address in effect is
    #: announced.
    address_change: ControlPlaneAddressChange | None
    control_plane_address_warning: str | None = Field(
        description=(
            "Why no inference node on another machine can connect to the address in "
            "effect (it is this machine's own loopback address: 127.0.0.0/8, ::1 or "
            "localhost), with where to set one they reach. Null when the address is not "
            "a loopback address, or when there is none; null does not prove that other "
            "machines reach it."
        )
    )


def only_this_machine_reaches(address: str | None) -> str | None:
    """The warning for an address only the machine itself reaches: a loopback address
    works for an inference node on the same machine and for no other, so a second
    inference node's install fails on it."""
    if address is None:
        return None
    if address.lower() == "localhost" or address.lower().endswith(".localhost"):
        loopback = True
    else:
        try:
            loopback = ipaddress.ip_address(address).is_loopback
        except ValueError:
            loopback = False
    if not loopback:
        return None
    return (
        f"{address} is this machine's own loopback address: only an inference node on "
        "this machine can connect to it. Before adding an inference node on another "
        "machine, set an address that machine reaches under Configuration → Network → "
        "Inference node endpoints."
    )


class InferenceNodeEndpointsView(BaseModel):
    """Every control-plane machine's address for inference nodes."""

    model_config = ConfigDict(extra="forbid", strict=True)

    control_plane_machines: list[ControlPlaneMachineEndpoint] = Field(
        description=(
            "Every control-plane machine, by hostname, each with its own address for "
            "inference nodes. Inference nodes receive every machine's address and "
            "connect to any of them."
        )
    )


async def _machine_endpoint_view(
    database_session: AsyncSession, machine: ControlPlaneNodeRow
) -> ControlPlaneMachineEndpoint:
    in_effect = address_in_effect_of(machine)
    address = in_effect.address
    automatic = in_effect.mode == "automatic"
    port = (
        await inference_port_of(database_session, machine, address)
        if address is not None
        else None
    )
    return ControlPlaneMachineEndpoint(
        control_plane_node_id=machine.control_plane_node_id,
        hostname=machine.hostname,
        control_plane_address_mode=in_effect.mode,
        control_plane_address=None if automatic else address,
        control_plane_address_detected=address if automatic else None,
        control_plane_address_detection_unavailable_reason=in_effect.unavailable_reason,
        lan_address_reported_at=as_utc(machine.lan_address_reported_at),
        control_plane_address_in_effect=address,
        control_plane_endpoint=(
            node_endpoint(address, port) if address is not None and port is not None else None
        ),
        address_change=(
            await read_address_change(
                database_session,
                address,
                control_plane_node_id=machine.control_plane_node_id,
                management_port=port,
            )
            if port is not None
            else None
        ),
        control_plane_address_warning=only_this_machine_reaches(address),
    )


async def _inference_node_endpoints_view(
    database_session: AsyncSession,
) -> InferenceNodeEndpointsView:
    return InferenceNodeEndpointsView(
        control_plane_machines=[
            await _machine_endpoint_view(database_session, machine)
            for machine in await every_machine(database_session)
        ]
    )


async def ensure_control_plane_settings(
    database_sessions: async_sessionmaker[AsyncSession],
) -> None:
    """Create the control-plane settings row at startup, adopting the
    installation-time seed.

    One environment value reaches the row, and only here, only at its creation: the
    API gateway's public base URL seed (API_GATEWAY_PUBLIC_BASE_URL). After the first
    boot the row is authoritative and the seed is never read again -- the software
    update channel follows the same ruling. An existing row is left exactly as it is, so
    an upgrading deployment keeps its stored choices, and the Configuration page is
    where they become choices. (Each machine's address seed, CONTROL_PLANE_ADDRESS,
    reaches the machine's own row when it first registers:
    ``control_plane_instances.new_machine_row_values``.)

    Self-guarding, on purpose, the same ruling as the default catalog's
    seeding: startup does not depend on this row existing. A row that cannot
    be created at startup is created by the first settings save instead --
    without adopting the seed, which is never read again after the first
    boot -- and the complete reason is logged here, the database being the
    one the control plane already requires for everything else.
    """
    try:
        async with database_sessions() as database_session:
            inserted = await insert_if_absent(
                database_session,
                ControlPlaneSettingsRow,
                {
                    "singleton_key": _SETTINGS_KEY,
                    "timezone": "UTC",
                    "software_update_channel": "stable",
                    "api_gateway_lan_base_url_mode": "automatic",
                    "api_gateway_public_base_url": settings.api_gateway_public_base_url,
                    "beta_features_enabled": [],
                },
            )
            if inserted:
                await database_session.commit()
    except Exception as exc:
        log_expected_exception(
            "Ensuring the control-plane settings row failed (%s): %s; the row "
            "is created by the first settings save instead, and the "
            "installation-time seed is not adopted",
            type(exc).__name__,
            exc,
        )


@config_router.get("/inference-node-endpoints", **admin_ui(shared_with_agents()))
async def get_inference_node_endpoints(
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> InferenceNodeEndpointsView:
    """Read every control-plane machine's address for inference nodes: how each is
    determined, the address in effect, and an address change in progress.

    In 'automatic' mode a machine's address is its own network address, detected on
    the machine; with none, the reason is answered instead. In 'manual' mode it is the
    stored address. The address this request reached the control plane on plays no
    part. Read only; any signed-in user may call it. Change one machine's address with
    PUT /api/config/inference-node-endpoints.
    """
    return await _inference_node_endpoints_view(session)


@config_router.put("/inference-node-endpoints", **admin_ui(audited("settings.inference-node-endpoints.update")))
async def update_inference_node_endpoints(
    body: InferenceNodeEndpointsConfig,
    request: Request,
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> InferenceNodeEndpointsView:
    """Store one control-plane machine's address mode and manual address, the fields
    the request names; leave the others, and every other machine, as they are.

    An omitted field keeps its stored value; ``null`` clears it. The mode and the
    address move together: 'automatic' stores no address, so naming a non-null address
    while the mode is -- or becomes -- 'automatic' is refused with the reason, and
    switching to 'automatic' clears the stored address. An unknown machine is refused
    with 404. The machine announces its new address beside the one inference nodes use
    now: at once when this request reached that machine, otherwise at its next
    heartbeat (within 10 seconds), and its certificates name it from the certificate
    writer's next pass. The previous address is retired once every inference node
    reaches the new one. Answers every machine, as the read does.
    """
    try:
        named = body.model_dump(exclude_unset=True)
        named.pop("control_plane_node_id", None)
        if "control_plane_address" in named:
            named["control_plane_address"] = _normalize_control_plane_address(
                named["control_plane_address"]
            )
    except ValueError as exc:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=str(exc),
        ) from exc
    machine = await machine_by_id(session, body.control_plane_node_id)
    if machine is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"No control-plane machine {body.control_plane_node_id} is registered. "
                "Read the machines under Configuration → Network → Inference node "
                "endpoints (GET /api/config/inference-node-endpoints) and use one of "
                "their control_plane_node_id values."
            ),
        )
    if body.control_plane_address_mode is not None:
        resulting_mode = body.control_plane_address_mode
    elif machine.control_plane_address_mode == "manual":
        resulting_mode = "manual"
    else:
        resulting_mode = "automatic"
    if named.get("control_plane_address") is not None and resulting_mode == "automatic":
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"{_MANAGEMENT_ADDRESS_LABEL} of {machine.hostname} cannot be stored while "
                "it is detected automatically. Clear 'Detect automatically' for this "
                "machine under Configuration → Network → Inference node endpoints and "
                "enter the address there, or send control_plane_address_mode='manual' "
                "with the address."
            ),
        )
    # The audit record joins this transaction.
    await record_audit(
        session,
        action="settings.inference-node-endpoints.update",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "PUT",
                "route": "/api/config/inference-node-endpoints",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(_user),
        parameters={"control_plane_node_id": str(machine.control_plane_node_id), **named},
        outcome="succeeded",
    )
    this_machine_saved = machine.control_plane_node_id == settings.control_plane_node_id
    moved = False
    try:
        if "control_plane_address" in named:
            machine.control_plane_address = named["control_plane_address"]
        if resulting_mode == "automatic":
            # There is no manual statement to keep in automatic mode, and a stored
            # value would be dead data a later switch to 'manual' would resurrect.
            machine.control_plane_address = None
        machine.control_plane_address_mode = resulting_mode
        if this_machine_saved:
            # Only the machine itself writes its endpoint rows: they name its own
            # inference port, and its certificates follow them. Another machine
            # follows its new setting at its next heartbeat.
            moved = await _move_management_endpoint(session, address_in_effect_of(machine))
        await session.commit()
    except Exception as exc:
        await session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=f"Failed to store the inference node endpoints ({type(exc).__name__}): {exc}",
        ) from exc
    if moved:
        await announce_desired_state_change_to_every_inference_node(request, session)
    return await _inference_node_endpoints_view(session)


async def _move_management_endpoint(
    session: AsyncSession, in_effect: ControlPlaneAddress
) -> bool:
    """Move this machine's endpoint rows to the address in effect; answers whether they
    moved.

    The new address gets its endpoint row beside the ones the inference nodes use now.
    Those are retired at once when no inference node has to confirm it can reach the new
    address (none is registered, or each one already reported a passed check of it), and
    otherwise at the heartbeat after the last one did
    (``control_plane.control_plane_address_change``).

    An automatic address that could not be detected (the detector's file is missing,
    for example while the service restarts) leaves the rows as they are, as the
    heartbeat does: the nodes keep the address they know. Only a deliberate manual
    'no address' retires them."""
    if in_effect.address is None and in_effect.mode == "automatic":
        return False
    moved = await set_control_plane_address_endpoint(session, in_effect.address)
    if in_effect.address is None:
        return moved
    retired = await retire_previous_endpoints_when_reached(session, in_effect.address)
    return moved or retired


async def announce_desired_state_change_to_every_inference_node(
    request: Request, session: AsyncSession
) -> None:
    """Announce a desired state change for every registered node, so a setting that is
    part of every node's desired state (the address in effect, the replica removal grace)
    reaches the connected nodes now rather than at their next build trigger."""
    inference_node_ids = (
        await session.scalars(select(InferenceNodeRow.inference_node_id))
    ).all()
    for inference_node_id in inference_node_ids:
        await announce_desired_state_change(request, inference_node_id)


class BetaFeatureView(BaseModel):
    """One beta feature and whether it is switched on."""

    model_config = ConfigDict(extra="forbid", strict=True)

    name: str = Field(description="The feature's name, as in GET /api/version (features).")
    title: str = Field(description="The feature's name on the Configuration page.")
    description: str = Field(description="What the feature is.")
    enabled: bool = Field(description="Whether the feature is switched on.")


class BetaFeaturesView(BaseModel):
    """Every beta feature, each with its own switch."""

    model_config = ConfigDict(extra="forbid", strict=True)

    beta_features: list[BetaFeatureView]


class BetaFeatureSwitch(BaseModel):
    """Switch one beta feature on or off."""

    model_config = ConfigDict(extra="forbid", strict=True)

    name: str = Field(
        description=(
            "The beta feature to switch, one of the names GET /api/config/beta-features "
            "lists. Every other beta feature keeps its state."
        )
    )
    enabled: bool = Field(description="true switches the feature on, false switches it off.")


def _beta_features_view(row: ControlPlaneSettingsRow | None) -> BetaFeaturesView:
    enabled_names = set(row.beta_features_enabled) if row is not None else set()
    return BetaFeaturesView(
        beta_features=[
            BetaFeatureView(
                name=flag.name,
                title=flag.title,
                description=flag.description,
                enabled=flag.name in enabled_names,
            )
            for flag in BETA_FEATURES
        ]
    )


@config_router.get("/beta-features", **admin_ui(shared_with_agents()))
async def get_beta_features(
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> BetaFeaturesView:
    """List every beta feature with whether it is switched on.

    Read only. Each beta feature has its own switch; switch one with
    PUT /api/config/beta-features.
    """
    return _beta_features_view(await _read_settings(session))


@config_router.put("/beta-features", **admin_ui(audited("settings.beta-features.update")))
async def update_beta_feature(
    body: BetaFeatureSwitch,
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> BetaFeaturesView:
    """Switch one beta feature on or off, leave every other beta feature as it is, and
    answer every beta feature.

    Administrators only, and audited. A switched-off feature's page and endpoints refuse
    at once. An unknown name is refused with 422 naming the known ones.
    """
    flag = beta_feature_named(body.name)
    if flag is None:
        known = ", ".join(feature.name for feature in BETA_FEATURES)
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"There is no beta feature {body.name!r}. The beta features are: {known}; "
                f"they are listed under {BETA_FEATURES_LOCATION}."
            ),
        )
    # The audit record joins this transaction.
    await record_audit(
        session,
        action="settings.beta-features.update",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "PUT",
                "route": "/api/config/beta-features",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(_user),
        parameters={"name": flag.name, "enabled": body.enabled},
        outcome="succeeded",
    )
    try:
        row = await _get_or_create_settings(session)
        enabled_names = [name for name in row.beta_features_enabled if name != flag.name]
        if body.enabled:
            enabled_names.append(flag.name)
        # A new list, so the change is seen on a PostgreSQL array and a SQLite JSON list.
        row.beta_features_enabled = sorted(enabled_names)
        await session.commit()
    except Exception as exc:
        await session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=f"Failed to store the beta features ({type(exc).__name__}): {exc}",
        ) from exc
    return _beta_features_view(row)


class ErrorReportSettingsConfig(BaseModel):
    """Where error report packages are kept, and how many bytes of them (docs/architecture/error-reports.md, "Storage on the control plane").

    Where they go is a setting on an inference node only: the control plane keeps its own
    packages in object storage. ``None`` means the default: 2 GiB on the control plane,
    and the inference node's own defaults on a node.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    error_report_package_cap_bytes: int | None = Field(
        default=None,
        description=(
            "The most bytes of error report packages the control plane keeps in its "
            "object storage; must be more than zero. Omit to keep the stored value; "
            "null resets it to the default of 2 GiB."
        ),
    )
    inference_node_error_report_package_directory: str | None = Field(
        default=None,
        description=(
            "The absolute directory path on every inference node where it writes its "
            "error report packages; a trailing slash is removed and a relative path "
            "is refused. Omit to keep the stored value; null or empty resets it to "
            "the inference node's own default."
        ),
    )
    inference_node_error_report_package_cap_bytes: int | None = Field(
        default=None,
        description=(
            "The most bytes of error report packages each inference node keeps in its "
            "package directory; must be more than zero. Omit to keep the stored "
            "value; null resets it to the inference node's own default."
        ),
    )

    @field_validator("inference_node_error_report_package_directory")
    @classmethod
    def _absolute_directory(cls, value: str | None) -> str | None:
        if value is None:
            return None
        directory = value.strip()
        if not directory:
            return None
        if not directory.startswith("/"):
            raise ValueError(
                f"The error report package directory {directory!r} must be an absolute path"
            )
        return directory.rstrip("/")

    @field_validator(
        "error_report_package_cap_bytes", "inference_node_error_report_package_cap_bytes"
    )
    @classmethod
    def _positive_cap(cls, value: int | None) -> int | None:
        if value is not None and value <= 0:
            raise ValueError(
                "The error report package cap must be more than zero bytes; leave it unset "
                "to use the default of 2 GiB"
            )
        return value


@config_router.get("/error-reports", **admin_ui(shared_with_agents()))
async def get_error_report_settings(
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> ErrorReportSettingsConfig:
    """Read the error report package settings: the control plane's byte cap and the
    inference nodes' package directory and byte cap.

    Read only; any signed-in user may call it. A null field means the default applies
    (2 GiB on the control plane, the inference node's own defaults on a node). Change
    them with PUT /api/config/error-reports.
    """
    row = await _read_settings(session)
    if row is None:
        return ErrorReportSettingsConfig()
    return ErrorReportSettingsConfig(
        error_report_package_cap_bytes=row.error_report_package_cap_bytes,
        inference_node_error_report_package_directory=(
            row.inference_node_error_report_package_directory
        ),
        inference_node_error_report_package_cap_bytes=(
            row.inference_node_error_report_package_cap_bytes
        ),
    )


@config_router.put("/error-reports", **admin_ui(audited("settings.error-reports.update")))
async def update_error_report_settings(
    body: ErrorReportSettingsConfig,
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> ErrorReportSettingsConfig:
    """Store the fields the request names; leave the others as they are.

    A field the body omits keeps its stored value; a field the body sets to ``null``
    resets it to the default. ``exclude_unset`` is what tells those two apart, and it is
    the difference between saving one section of the Configuration page and blanking the
    rest of it.
    """
    # The audit record joins this transaction.
    await record_audit(
        session,
        action="settings.error-reports.update",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "PUT",
                "route": "/api/v1/config/error-reports",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(_user),
        parameters=body.model_dump(exclude_unset=True),
        outcome="succeeded",
    )
    try:
        row = await _get_or_create_settings(session)
        for field_name, value in body.model_dump(exclude_unset=True).items():
            setattr(row, field_name, value)
        await session.commit()
    except Exception as exc:
        await session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=f"Failed to store the error report settings ({type(exc).__name__}): {exc}",
        ) from exc
    return ErrorReportSettingsConfig(
        error_report_package_cap_bytes=row.error_report_package_cap_bytes,
        inference_node_error_report_package_directory=(
            row.inference_node_error_report_package_directory
        ),
        inference_node_error_report_package_cap_bytes=(
            row.inference_node_error_report_package_cap_bytes
        ),
    )


#: The shortest error message length an operator may set. The length limit keeps the
#: beginning and the end of a message around a truncation marker, and the marker alone
#: is about a hundred characters: below this, a stored message would be little but the
#: marker.
MIN_ERROR_MESSAGE_MAX_CHARACTERS = 500
#: The longest error message length an operator may set: an engine's error body past
#: this is a stack dump, and each of up to the total count of rows would carry it.
MAX_ERROR_MESSAGE_MAX_CHARACTERS = 100_000
#: The largest value the settings columns hold (32-bit integers). A larger value would
#: fail at the database; refused here, with a sentence, instead.
_MAX_STORED_INTEGER = 2_147_483_647

_WHERE_TO_FIX = "Configuration → Diagnostics → Test request failures"


def _positive_limit(value: int | None, what: str, unit: str, default: int) -> int | None:
    """``value`` when it is a whole number from 1 up to what the database stores."""
    if value is None:
        return None
    if value <= 0 or value > _MAX_STORED_INTEGER:
        raise ValueError(
            f"The {what} must be a whole number of {unit} from 1 to {_MAX_STORED_INTEGER}, "
            f"not {value}. Enter one under {_WHERE_TO_FIX}, or leave the field empty to use "
            f"the default of {default} {unit}."
        )
    return value


class SmokeTestFailureSettingsConfig(BaseModel):
    """How long, how long each, and how many of the test request failures are kept.

    The control plane keeps the error message of every distinct failed test request
    (``smoke_test_failures``) within these four limits. ``None`` means the default
    (``control_plane.smoke_test_failures.DEFAULT_*``); field names match the settings
    columns exactly.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    smoke_test_failure_retention_days: int | None = Field(
        default=None,
        description=(
            "How many days a test request failure is kept, a whole number from 1 to "
            "2147483647. Omit to keep the stored value; null resets it to the default "
            "(default_retention_days in GET /api/config/test-request-failures)."
        ),
    )
    smoke_test_failure_error_message_max_characters: int | None = Field(
        default=None,
        description=(
            "The longest error message kept for one test request failure, in "
            "characters, from 500 to 100000; a longer message keeps its beginning and "
            "end around a marker. Omit to keep the stored value; null resets it to "
            "the default (default_error_message_max_characters in "
            "GET /api/config/test-request-failures)."
        ),
    )
    smoke_test_failure_max_count: int | None = Field(
        default=None,
        description=(
            "How many test request failures are kept in total, a whole number from 1 "
            "to 2147483647; must not be smaller than the per-model count. Omit to keep "
            "the stored value; null resets it to the default (default_max_count in "
            "GET /api/config/test-request-failures)."
        ),
    )
    smoke_test_failure_max_count_per_routing_model: int | None = Field(
        default=None,
        description=(
            "How many test request failures are kept per routing model, a whole number "
            "from 1 to 2147483647; must not be larger than the total count as it takes "
            "effect. Omit to keep the stored value; null resets it to the default "
            "(default_max_count_per_routing_model in GET /api/config/test-request-failures)."
        ),
    )

    @field_validator("smoke_test_failure_retention_days")
    @classmethod
    def _positive_retention_days(cls, value: int | None) -> int | None:
        return _positive_limit(
            value, "number of days a test request failure is kept", "days",
            DEFAULT_RETENTION_DAYS,
        )

    @field_validator("smoke_test_failure_error_message_max_characters")
    @classmethod
    def _bounded_error_message_length(cls, value: int | None) -> int | None:
        if value is None:
            return None
        if not MIN_ERROR_MESSAGE_MAX_CHARACTERS <= value <= MAX_ERROR_MESSAGE_MAX_CHARACTERS:
            raise ValueError(
                "The longest error message kept for a test request failure must be from "
                f"{MIN_ERROR_MESSAGE_MAX_CHARACTERS} to {MAX_ERROR_MESSAGE_MAX_CHARACTERS} "
                f"characters, not {value}: a shorter limit leaves room for little but the "
                "note that marks where the message was shortened. Enter a length in that "
                f"range under {_WHERE_TO_FIX}, or leave the field empty to use the default "
                f"of {DEFAULT_ERROR_MESSAGE_MAX_CHARACTERS} characters."
            )
        return value

    @field_validator("smoke_test_failure_max_count")
    @classmethod
    def _positive_max_count(cls, value: int | None) -> int | None:
        return _positive_limit(
            value, "number of test request failures kept in total", "failures",
            DEFAULT_MAX_COUNT,
        )

    @field_validator("smoke_test_failure_max_count_per_routing_model")
    @classmethod
    def _positive_max_count_per_routing_model(cls, value: int | None) -> int | None:
        return _positive_limit(
            value, "number of test request failures kept per model", "failures",
            DEFAULT_MAX_COUNT_PER_ROUTING_MODEL,
        )


class SmokeTestFailureSettingsView(BaseModel):
    """The stored limits (``None``: the default applies) and the defaults themselves.

    The defaults ride the answer so the Configuration page shows them as placeholders
    without a copy of its own.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    smoke_test_failure_retention_days: int | None
    smoke_test_failure_error_message_max_characters: int | None
    smoke_test_failure_max_count: int | None
    smoke_test_failure_max_count_per_routing_model: int | None
    default_retention_days: int
    default_error_message_max_characters: int
    default_max_count: int
    default_max_count_per_routing_model: int


def _smoke_test_failure_settings_view(
    row: ControlPlaneSettingsRow | None,
) -> SmokeTestFailureSettingsView:
    return SmokeTestFailureSettingsView(
        smoke_test_failure_retention_days=(
            row.smoke_test_failure_retention_days if row is not None else None
        ),
        smoke_test_failure_error_message_max_characters=(
            row.smoke_test_failure_error_message_max_characters if row is not None else None
        ),
        smoke_test_failure_max_count=(
            row.smoke_test_failure_max_count if row is not None else None
        ),
        smoke_test_failure_max_count_per_routing_model=(
            row.smoke_test_failure_max_count_per_routing_model if row is not None else None
        ),
        default_retention_days=DEFAULT_RETENTION_DAYS,
        default_error_message_max_characters=DEFAULT_ERROR_MESSAGE_MAX_CHARACTERS,
        default_max_count=DEFAULT_MAX_COUNT,
        default_max_count_per_routing_model=DEFAULT_MAX_COUNT_PER_ROUTING_MODEL,
    )


def _refuse_per_model_count_above_total(
    named: dict[str, int | None], row: ControlPlaneSettingsRow | None
) -> None:
    """Refuse a per-model count larger than the total count they would take effect with.

    Each count is the one this request names, else the stored one, else the default: a
    request that names only one of them is checked against the other as it stands.
    """

    def effective(field_name: str, default: int) -> int:
        if field_name in named:
            value = named[field_name]
        else:
            value = getattr(row, field_name) if row is not None else None
        return value if value is not None else default

    total = effective("smoke_test_failure_max_count", DEFAULT_MAX_COUNT)
    per_model = effective(
        "smoke_test_failure_max_count_per_routing_model", DEFAULT_MAX_COUNT_PER_ROUTING_MODEL
    )
    if per_model > total:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"The number of test request failures kept per model ({per_model}) cannot "
                f"be larger than the number kept in total ({total}). Under {_WHERE_TO_FIX}, "
                "lower the per-model number or raise the total, then save again."
            ),
        )


@config_router.get("/test-request-failures", **admin_ui(shared_with_agents()))
async def get_smoke_test_failure_settings(
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> SmokeTestFailureSettingsView:
    """Read the limits on kept test request failures (retention days, longest error
    message, total count, count per routing model) together with their defaults.

    Read only; any signed-in user may call it. A null limit means its default applies.
    Change them with PUT /api/config/test-request-failures.
    """
    return _smoke_test_failure_settings_view(await _read_settings(session))


@config_router.put(
    "/test-request-failures", **admin_ui(audited("settings.test-request-failures.update"))
)
async def update_smoke_test_failure_settings(
    body: SmokeTestFailureSettingsConfig,
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> SmokeTestFailureSettingsView:
    """Store the fields the request names; leave the others as they are.

    The error report settings' semantics: a field the body omits keeps its stored value;
    a field the body sets to ``null`` resets it to the default. The next sweep and the
    next stored failure read the new limits.
    """
    named = body.model_dump(exclude_unset=True)
    _refuse_per_model_count_above_total(named, await _read_settings(session))
    # The audit record joins this transaction.
    await record_audit(
        session,
        action="settings.test-request-failures.update",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "PUT",
                "route": "/api/config/test-request-failures",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(_user),
        parameters=named,
        outcome="succeeded",
    )
    try:
        row = await _get_or_create_settings(session)
        for field_name, value in named.items():
            setattr(row, field_name, value)
        await session.commit()
    except Exception as exc:
        await session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=(
                "Failed to store the test request failure settings "
                f"({type(exc).__name__}): {exc}"
            ),
        ) from exc
    return _smoke_test_failure_settings_view(row)


class ReplicaBenchmarkSettingsConfig(BaseModel):
    """The images replica benchmarks run: the load generator, and the OCR load generator
    an OCR benchmark runs."""

    model_config = ConfigDict(extra="forbid", strict=True)

    replica_benchmark_image: str | None = Field(
        default=None,
        description=(
            "The load generator image every replica benchmark runs as its job, on every "
            "inference node, pinned as <repository>:<tag>@sha256:<digest>: the digest "
            "decides which image runs, the tag only names it. Only the form is checked; "
            "an image the node cannot pull fails the next benchmark with the registry's "
            "reason. It stays set across updates, so it replaces each new release's own "
            "load generator until it is reset: null returns to the release's "
            "(release_image in GET /api/config/replica-benchmark). Left out of the body: the stored "
            "value stays as it is. An OCR benchmark does not run this image: see "
            "replica_ocr_benchmark_image."
        ),
    )
    replica_ocr_benchmark_image: str | None = Field(
        default=None,
        description=(
            "The OCR load generator image every OCR replica benchmark runs as its job: the load "
            "generator with the olmOCR-Bench checker that scores the page texts, pinned as "
            "<repository>:<tag>@sha256:<digest>. Null returns to the release's own "
            "(ocr_release_image in GET /api/config/replica-benchmark). Left out of the body: the "
            "stored value stays as it is. Each of the two images is set, reset or left alone on "
            "its own: a body names only the one it changes."
        ),
    )

    @field_validator("replica_benchmark_image", "replica_ocr_benchmark_image")
    @classmethod
    def _pinned_image(cls, value: str | None) -> str | None:
        if value is None:
            return None
        value = value.strip()
        if not IMAGE_REFERENCE_PATTERN.match(value) or len(value) > 512:
            raise ValueError(
                f"{value!r} is not an image pinned by digest. Write it as "
                "<repository>:<tag>@sha256:<64 hex characters>, such as "
                "platform.registry.onprem.ai/platform/control-plane/load-generator:<tag>@sha256:..., "
                "or null to use the release's own load generator."
            )
        return value


class ReplicaBenchmarkSettingsView(BaseModel):
    """The stored image (null: the release's applies), the release's own, and the one a
    benchmark runs now."""

    model_config = ConfigDict(extra="forbid", strict=True)

    replica_benchmark_image: str | None
    release_image: str | None = Field(
        description=(
            "The installed release's own load generator, by digest; null where the control "
            "plane runs from no installed release that names one (a development checkout)."
        )
    )
    image_in_use: str | None = Field(
        description=(
            "The image a benchmark started now runs, for every kind but OCR; null when there is "
            "none to run."
        )
    )
    replica_ocr_benchmark_image: str | None = Field(
        description="The stored OCR load generator image; null: the release's applies."
    )
    ocr_release_image: str | None = Field(
        description=(
            "The installed release's own OCR load generator, by digest; null where the control "
            "plane runs from no installed release that names one (a development checkout, or a "
            "release before the OCR load generator was published)."
        )
    )
    ocr_image_in_use: str | None = Field(
        description="The image an OCR benchmark started now runs; null when there is none to run."
    )


def _replica_benchmark_settings_view(row: ControlPlaneSettingsRow | None) -> ReplicaBenchmarkSettingsView:
    configured = row.replica_benchmark_image if row is not None else None
    ocr_configured = row.replica_ocr_benchmark_image if row is not None else None
    record = Path(settings.installed_release_file) if settings.installed_release_file else None
    released = release_load_generator_image(record)
    ocr_released = release_load_generator_image(record, OCR_LOAD_GENERATOR_COMPONENT)
    return ReplicaBenchmarkSettingsView(
        replica_benchmark_image=configured,
        release_image=released,
        image_in_use=configured or released,
        replica_ocr_benchmark_image=ocr_configured,
        ocr_release_image=ocr_released,
        ocr_image_in_use=ocr_configured or ocr_released,
    )


@config_router.get("/replica-benchmark", **shared_with_agents())
async def get_replica_benchmark_settings(
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> ReplicaBenchmarkSettingsView:
    """Read the load generator image a replica benchmark runs, and the OCR load generator
    image an OCR benchmark runs: for each, the operator's setting (null: none), the
    installed release's own, and the one in use. Change them with
    PUT /api/config/replica-benchmark."""
    return _replica_benchmark_settings_view(await _read_settings(session))


@config_router.put("/replica-benchmark", **audited("settings.replica-benchmark.update"))
async def update_replica_benchmark_settings(
    body: ReplicaBenchmarkSettingsConfig,
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> ReplicaBenchmarkSettingsView:
    """Set the load generator image replica benchmarks run, the OCR load generator image
    OCR benchmarks run, or both: each field in the body is stored (null returns to the
    release's own), and a field left out stays as it is. A benchmark already running
    keeps its image; the next one runs the stored one. Answers both images as they are
    stored now."""
    sets_image = "replica_benchmark_image" in body.model_fields_set
    sets_ocr_image = "replica_ocr_benchmark_image" in body.model_fields_set
    parameters: dict[str, str | None] = {}
    if sets_image:
        parameters["replica_benchmark_image"] = body.replica_benchmark_image
    if sets_ocr_image:
        parameters["replica_ocr_benchmark_image"] = body.replica_ocr_benchmark_image
    await record_audit(
        session,
        action="settings.replica-benchmark.update",
        trigger=AuditTrigger(
            kind="api",
            context={"method": "PUT", "route": "/api/config/replica-benchmark", "request_id": str(uuid.uuid4())},
        ),
        actor=UserActor.of(_user),
        parameters=parameters,
        outcome="succeeded",
    )
    try:
        row = await _get_or_create_settings(session)
        if sets_image:
            row.replica_benchmark_image = body.replica_benchmark_image
        if sets_ocr_image:
            row.replica_ocr_benchmark_image = body.replica_ocr_benchmark_image
        await session.commit()
    except Exception as exc:
        await session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=f"Failed to store the replica benchmark image setting ({type(exc).__name__}): {exc}",
        ) from exc
    return _replica_benchmark_settings_view(row)


#: The inference node's own grace when none is set (reconciliation.
#: DefaultReplicaRemovalRequestGrace), and the most it accepts
#: (MaximumReplicaRemovalRequestGrace). Shown to the operator, never sent unset.
DEFAULT_REPLICA_REMOVAL_REQUEST_GRACE_SECONDS = 30
MAXIMUM_REPLICA_REMOVAL_REQUEST_GRACE_SECONDS = 600
_REPLICA_REMOVAL_WHERE_TO_FIX = "Configuration → Network → Replica removal"


class ReplicaRemovalSettingsConfig(BaseModel):
    """How long a removed replica's running requests may take to finish."""

    model_config = ConfigDict(extra="forbid", strict=True)

    replica_removal_request_grace_seconds: int | None = Field(
        description=(
            "When a replica is removed (fewer replicas, an undeploy, a replacement), its "
            "inference node first takes it out of the API gateway's routes (waiting at most "
            "5 seconds for the API gateway to confirm), then waits for the requests already "
            "running on it, at most this many seconds, then stops it. A request still "
            "running at the end is cut: its client gets an incomplete answer. A whole "
            f"number from 0 to {MAXIMUM_REPLICA_REMOVAL_REQUEST_GRACE_SECONDS}; 0 stops the "
            "replica without waiting for its running requests. Longer keeps a long streamed "
            "answer whole but keeps the replica's GPUs held that much longer on every "
            "removal. One value for every model and every inference node. Required in the "
            "body; null returns to the default of "
            f"{DEFAULT_REPLICA_REMOVAL_REQUEST_GRACE_SECONDS} seconds. Sent to every "
            "inference node in a new desired state at once; a node that is offline gets it "
            "when it reconnects, and a node of a release without this setting ignores it "
            "and does not wait. Restarts no replica."
        ),
    )

    @field_validator("replica_removal_request_grace_seconds")
    @classmethod
    def _bounded_grace(cls, value: int | None) -> int | None:
        if value is None:
            return None
        if not 0 <= value <= MAXIMUM_REPLICA_REMOVAL_REQUEST_GRACE_SECONDS:
            raise ValueError(
                f"The time a removed replica's running requests may take to finish must be "
                f"from 0 to {MAXIMUM_REPLICA_REMOVAL_REQUEST_GRACE_SECONDS} seconds, not "
                f"{value}. Enter a value in that range under {_REPLICA_REMOVAL_WHERE_TO_FIX}, "
                f"or leave it empty to use the default of "
                f"{DEFAULT_REPLICA_REMOVAL_REQUEST_GRACE_SECONDS} seconds."
            )
        return value


class ReplicaRemovalSettingsView(BaseModel):
    """The stored grace (null: the default applies), the default, the maximum, and the
    grace the inference nodes are sent."""

    model_config = ConfigDict(extra="forbid", strict=True)

    replica_removal_request_grace_seconds: int | None
    default_replica_removal_request_grace_seconds: int
    maximum_replica_removal_request_grace_seconds: int
    replica_removal_request_grace_seconds_sent_to_inference_nodes: int = Field(
        description=(
            "The grace every inference node's desired state carries: the stored value, or "
            "the default when none is stored. What a node applies is its own report; an "
            "offline node applies it when it reconnects."
        )
    )


def _replica_removal_settings_view(row: ControlPlaneSettingsRow | None) -> ReplicaRemovalSettingsView:
    stored = row.replica_removal_request_grace_seconds if row is not None else None
    return ReplicaRemovalSettingsView(
        replica_removal_request_grace_seconds=stored,
        default_replica_removal_request_grace_seconds=DEFAULT_REPLICA_REMOVAL_REQUEST_GRACE_SECONDS,
        maximum_replica_removal_request_grace_seconds=MAXIMUM_REPLICA_REMOVAL_REQUEST_GRACE_SECONDS,
        replica_removal_request_grace_seconds_sent_to_inference_nodes=(
            stored if stored is not None else DEFAULT_REPLICA_REMOVAL_REQUEST_GRACE_SECONDS
        ),
    )


@config_router.get("/replica-removal", **admin_ui(shared_with_agents()))
async def get_replica_removal_settings(
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> ReplicaRemovalSettingsView:
    """Read how long a removed replica's running requests may take to finish before its
    inference node stops it: the stored value (null: the default), the default, the
    maximum and the value in use. Change it with PUT /api/config/replica-removal."""
    return _replica_removal_settings_view(await _read_settings(session))


@config_router.put("/replica-removal", **admin_ui(audited("settings.replica-removal.update")))
async def update_replica_removal_settings(
    body: ReplicaRemovalSettingsConfig,
    request: Request,
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> ReplicaRemovalSettingsView:
    """Set how long a removed replica's running requests may take to finish, or null for
    the default. Every inference node receives it in a new desired state at once; a
    removal already under way keeps the value it started with. No replica restarts."""
    await record_audit(
        session,
        action="settings.replica-removal.update",
        trigger=AuditTrigger(
            kind="api",
            context={"method": "PUT", "route": "/api/config/replica-removal", "request_id": str(uuid.uuid4())},
        ),
        actor=UserActor.of(_user),
        parameters={
            "replica_removal_request_grace_seconds": body.replica_removal_request_grace_seconds
        },
        outcome="succeeded",
    )
    try:
        row = await _get_or_create_settings(session)
        row.replica_removal_request_grace_seconds = body.replica_removal_request_grace_seconds
        await session.commit()
    except Exception as exc:
        await session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=f"Failed to store the replica removal setting ({type(exc).__name__}): {exc}",
        ) from exc
    # Part of every node's desired state: announced to each now, as a moved address is.
    await announce_desired_state_change_to_every_inference_node(request, session)
    return _replica_removal_settings_view(row)


#: The API gateway's own defaults and bounds (api_gateway/replica_retries.py), shown to
#: the operator; the gateway applies the same when a column is NULL.
DEFAULT_API_GATEWAY_RETRIES_ENABLED = True
DEFAULT_API_GATEWAY_RETRY_MAX_ATTEMPTS = 2
MAXIMUM_API_GATEWAY_RETRY_MAX_ATTEMPTS = 5
DEFAULT_API_GATEWAY_RETRY_BACKOFF_MILLISECONDS = 0
MAXIMUM_API_GATEWAY_RETRY_BACKOFF_MILLISECONDS = 5000
_API_GATEWAY_RETRIES_WHERE_TO_FIX = "Configuration → Network → Retry on another replica"


class ApiGatewayRetrySettingsConfig(BaseModel):
    """When the API gateway sends a request again to another replica."""

    model_config = ConfigDict(extra="forbid", strict=True)

    api_gateway_retries_enabled: bool | None = Field(
        default=None,
        description=(
            "true: when the replica a request was sent to provably never took it (it was "
            "being removed, it was no longer routable, or its engine refused or dropped "
            "the connection before answering anything), the API gateway sends the request "
            "to another replica of the same model. Never after the replica answered "
            "anything, so no answer is produced twice. false: the client gets the first "
            "replica's failure. One setting for every model and every API gateway. Omit to "
            "keep the stored value; null returns to the default, true."
        ),
    )
    api_gateway_retry_max_attempts: int | None = Field(
        default=None,
        description=(
            f"Attempts in total, the first one included, from 1 to "
            f"{MAXIMUM_API_GATEWAY_RETRY_MAX_ATTEMPTS}; each further attempt goes to a "
            "replica not tried yet for that request, and with none left the first failure "
            "is answered. More attempts ride out more replicas going away at once, and add "
            "their time to a request that fails anyway. Each attempt has the request's own "
            "time limit. Omit to keep the stored value; null returns to the default of "
            f"{DEFAULT_API_GATEWAY_RETRY_MAX_ATTEMPTS}."
        ),
    )
    api_gateway_retry_backoff_milliseconds: int | None = Field(
        default=None,
        description=(
            f"The wait before each further attempt, from 0 to "
            f"{MAXIMUM_API_GATEWAY_RETRY_BACKOFF_MILLISECONDS} milliseconds; every "
            "millisecond is added to the answer time of each retried request. Omit to keep "
            "the stored value; null returns to the default of "
            f"{DEFAULT_API_GATEWAY_RETRY_BACKOFF_MILLISECONDS}."
        ),
    )

    @field_validator("api_gateway_retry_max_attempts")
    @classmethod
    def _bounded_attempts(cls, value: int | None) -> int | None:
        if value is not None and not 1 <= value <= MAXIMUM_API_GATEWAY_RETRY_MAX_ATTEMPTS:
            raise ValueError(
                f"The number of attempts must be from 1 to "
                f"{MAXIMUM_API_GATEWAY_RETRY_MAX_ATTEMPTS}, not {value}. Enter one under "
                f"{_API_GATEWAY_RETRIES_WHERE_TO_FIX}, or leave it empty for the default of "
                f"{DEFAULT_API_GATEWAY_RETRY_MAX_ATTEMPTS}."
            )
        return value

    @field_validator("api_gateway_retry_backoff_milliseconds")
    @classmethod
    def _bounded_backoff(cls, value: int | None) -> int | None:
        if value is not None and not 0 <= value <= MAXIMUM_API_GATEWAY_RETRY_BACKOFF_MILLISECONDS:
            raise ValueError(
                f"The wait before another attempt must be from 0 to "
                f"{MAXIMUM_API_GATEWAY_RETRY_BACKOFF_MILLISECONDS} milliseconds, not {value}. "
                f"Enter one under {_API_GATEWAY_RETRIES_WHERE_TO_FIX}, or leave it empty for "
                f"the default of {DEFAULT_API_GATEWAY_RETRY_BACKOFF_MILLISECONDS}."
            )
        return value


class ApiGatewayRetrySettingsView(BaseModel):
    """The stored values (null: the default applies), the defaults, the bounds, and the
    values the API gateway reads now."""

    model_config = ConfigDict(extra="forbid", strict=True)

    api_gateway_retries_enabled: bool | None
    api_gateway_retry_max_attempts: int | None
    api_gateway_retry_backoff_milliseconds: int | None
    default_api_gateway_retries_enabled: bool
    default_api_gateway_retry_max_attempts: int
    maximum_api_gateway_retry_max_attempts: int
    default_api_gateway_retry_backoff_milliseconds: int
    maximum_api_gateway_retry_backoff_milliseconds: int
    api_gateway_retries_enabled_read_by_api_gateway: bool = Field(
        description=(
            "What the API gateway applies once it read this, within about a second: the "
            "stored value, else the default. It stays different from what a gateway applies "
            "only while that gateway cannot read the database, which writes an error report."
        )
    )
    api_gateway_retry_max_attempts_read_by_api_gateway: int
    api_gateway_retry_backoff_milliseconds_read_by_api_gateway: int


def _api_gateway_retry_settings_view(row: ControlPlaneSettingsRow | None) -> ApiGatewayRetrySettingsView:
    enabled = row.api_gateway_retries_enabled if row is not None else None
    attempts = row.api_gateway_retry_max_attempts if row is not None else None
    backoff = row.api_gateway_retry_backoff_milliseconds if row is not None else None
    return ApiGatewayRetrySettingsView(
        api_gateway_retries_enabled=enabled,
        api_gateway_retry_max_attempts=attempts,
        api_gateway_retry_backoff_milliseconds=backoff,
        default_api_gateway_retries_enabled=DEFAULT_API_GATEWAY_RETRIES_ENABLED,
        default_api_gateway_retry_max_attempts=DEFAULT_API_GATEWAY_RETRY_MAX_ATTEMPTS,
        maximum_api_gateway_retry_max_attempts=MAXIMUM_API_GATEWAY_RETRY_MAX_ATTEMPTS,
        default_api_gateway_retry_backoff_milliseconds=DEFAULT_API_GATEWAY_RETRY_BACKOFF_MILLISECONDS,
        maximum_api_gateway_retry_backoff_milliseconds=MAXIMUM_API_GATEWAY_RETRY_BACKOFF_MILLISECONDS,
        api_gateway_retries_enabled_read_by_api_gateway=(
            enabled if enabled is not None else DEFAULT_API_GATEWAY_RETRIES_ENABLED
        ),
        api_gateway_retry_max_attempts_read_by_api_gateway=(
            attempts if attempts is not None else DEFAULT_API_GATEWAY_RETRY_MAX_ATTEMPTS
        ),
        api_gateway_retry_backoff_milliseconds_read_by_api_gateway=(
            backoff if backoff is not None else DEFAULT_API_GATEWAY_RETRY_BACKOFF_MILLISECONDS
        ),
    )


@config_router.get("/api-gateway-retries", **admin_ui(shared_with_agents()))
async def get_api_gateway_retry_settings(
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> ApiGatewayRetrySettingsView:
    """Read when the API gateway sends a request again to another replica of the same
    model: the stored values, the defaults, the bounds and what the gateway applies.
    Change them with PUT /api/config/api-gateway-retries."""
    return _api_gateway_retry_settings_view(await _read_settings(session))


@config_router.put("/api-gateway-retries", **admin_ui(audited("settings.api-gateway-retries.update")))
async def update_api_gateway_retry_settings(
    body: ApiGatewayRetrySettingsConfig,
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> ApiGatewayRetrySettingsView:
    """Store the retry fields the request names and leave the others as they are; null
    returns a field to its default. The API gateway reads them within about a second
    (a read it could not make keeps the values it had, and writes an error report);
    requests already running keep the values they started with. Every response carries
    the X-Onprem-Ai-Inference-Attempts header naming each replica a request was sent to:
    <replica id>=inference-service-replica-not-routable (it was being removed),
    =inference-service-request-not-delivered (its engine refused the connection), or
    =answered."""
    named = body.model_dump(exclude_unset=True)
    await record_audit(
        session,
        action="settings.api-gateway-retries.update",
        trigger=AuditTrigger(
            kind="api",
            context={"method": "PUT", "route": "/api/config/api-gateway-retries", "request_id": str(uuid.uuid4())},
        ),
        actor=UserActor.of(_user),
        parameters=named,
        outcome="succeeded",
    )
    try:
        row = await _get_or_create_settings(session)
        for field_name, value in named.items():
            setattr(row, field_name, value)
        await session.commit()
    except Exception as exc:
        await session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=f"Failed to store the API gateway retry settings ({type(exc).__name__}): {exc}",
        ) from exc
    return _api_gateway_retry_settings_view(row)


# --------------------------------------------------------------------------------------
# The operator's forward proxy (issue #348, decisions E9 and E10): the two settings
# onprem-ai-ctl install saves in .env, HTTPS_PROXY and NO_PROXY, which the release's
# compose file passes into the control plane's containers. Read-only here: the value
# is read at start by several containers and by onprem-ai-ctl outside them, so the
# page names the command that changes it instead of a field that writes it. The values
# come from this process's own environment -- the same read the outbound clients make
# (``getproxies``, what httpx's trust_env reads), so the page shows the proxy the
# control plane actually uses, and every control-plane backend instance answers for
# itself (``cp_backend_instance_id``).
# --------------------------------------------------------------------------------------

#: The command the page names for changing the proxy settings (decision E10): it
#: applies the config file, where the proxy settings are the lines HTTPS_PROXY (the
#: proxy address, with user:password@ before the host when the proxy requires
#: sign-in) and NO_PROXY (the destinations reached without it).
_OUTBOUND_PROXY_CHANGE_COMMAND = "sudo onprem-ai-ctl apply"

#: Where the proxy settings are changed, in the Fix steps that name one of them.
_OUTBOUND_PROXY_SETTINGS_FILE = "/etc/onprem-ai/control-plane/config.env"

#: The step for a machine installed before the config file existed: from the moment
#: the file exists it is the only source of the settings.
_NEW_CONFIG_FILE_HOLDS_EVERY_SETTING = (
    "If that file does not exist yet, write into it every setting in effect that you "
    "want to keep: sudo onprem-ai-ctl doctor names the files that hold them"
)

#: The names the release's compose file always adds to NO_PROXY beside the operator's
#: exceptions (``x-outbound-proxy-environment`` in planes/control/deploy/
#: compose.template.yaml): the loopback addresses and every service of the stack, so
#: no library the control plane does not build itself sends the stack's internal
#: traffic to the operator's proxy. The view strips them, so the operator sees their
#: own list. A service that joins the compose file joins that list there and here; the
#: test pins the two together.
_ALWAYS_ADDED_NO_PROXY_NAMES = frozenset(
    {
        "localhost",
        "127.0.0.1",
        "::1",
        "postgres",
        "redis",
        "object-storage",
        "object-storage-init",
        "garage",
        "object-storage-copy",
        "catalog-git",
        "victoria-metrics",
        "vmalert",
        "vmalertmanager",
        "directory-preparation",
        "trusted-certificate-authorities-bundle-writer",
        "init",
        "backend",
        "api-gateway",
        "update-sidecar",
        "container-admission-control",
        "machine-address-detector",
        "edge-certificate-writer",
        "inference-node-transport-endpoint",
        "edge",
    }
)

#: How long one destination check may take: long enough for a slow proxy, short
#: enough that an operator running the check is not left waiting on a destination
#: that never answers.
_OUTBOUND_DESTINATION_CHECK_TIMEOUT_SECONDS = 10.0

#: Step 1 of every unreachable destination's fix: allow the destination, from this
#: machine, on the network the control plane's own connections take.
_ALLOW_DESTINATION_STEP = (
    "Ask the network team to allow connections to {host} from the control plane's machine."
)

#: The error codes of the reports failed destination checks write, one per reason
#: (issue #348, decision E9). Contract vocabulary, like every error code.
_OUTBOUND_DESTINATION_PROXY_AUTHENTICATION_REQUIRED_CODE = (
    "outbound-destination-proxy-authentication-required"
)
_OUTBOUND_DESTINATION_CERTIFICATE_UNTRUSTED_CODE = (
    "outbound-destination-certificate-untrusted"
)
_OUTBOUND_DESTINATION_UNREACHABLE_CODE = "outbound-destination-unreachable"

#: Every outside destination the control plane itself reaches (issue #348, decision
#: E9), each with its operator name and the address the control plane's settings hold
#: for it. One table, so the route, the check and the messages name the same three.
OutboundDestinationName = Literal["software-release-server", "license-server", "model-storage"]


def _outbound_destinations() -> tuple[tuple[OutboundDestinationName, str, str], ...]:
    """The table of outside destinations, read at each use so a test can point the
    settings at its own addresses."""
    return (
        ("software-release-server", "the software release server", settings.distribution_base_url),
        ("license-server", "the license server", settings.license_server_entitlement_url),
        ("model-storage", "the model storage", settings.model_storage_api_url),
    )


def _redacted_proxy_address(proxy_url: str) -> str:
    """The proxy address with its user name and password replaced by [REDACTED]
    (issue #348, decision E3): the control plane's one redactor replaces the user
    information of any URL. An address without a scheme has everything before its
    last @ as its sign-in, the way onprem-ai-ctl reads it, and the redactor sees no
    URL there, so it is replaced here. Bounded in-memory work."""
    if "://" not in proxy_url:
        at = proxy_url.rfind("@")
        return f"{REDACTED}@{proxy_url[at + 1 :]}" if at >= 0 else proxy_url
    return redact_text(proxy_url)


def _redacted_reason(exception: Exception) -> str:
    """The exception's complete reason as the operator reads it, through the control
    plane's redactor: a reason that names the proxy never shows its sign-in (decision
    E3), and everything that is not a secret survives."""
    return redact_text(f"{type(exception).__name__}: {exception}")


def _operator_proxy_settings() -> tuple[str | None, list[str]]:
    """The forward proxy this process's outbound clients use, and the operator's own
    exceptions, from the environment those clients read (``getproxies``, what httpx's
    trust_env reads; the compose file sets HTTPS_PROXY and NO_PROXY from the values
    onprem-ai-ctl install saved). The exceptions keep the operator's entries only: the
    names the compose file always adds are stripped, and empty entries are dropped.
    Bounded in-memory work."""
    proxies = getproxies()
    proxy_url = proxies.get("https") or None
    proxy_exceptions = [
        entry.strip()
        for entry in proxies.get("no", "").split(",")
        if entry.strip() and entry.strip() not in _ALWAYS_ADDED_NO_PROXY_NAMES
    ]
    return proxy_url, proxy_exceptions


class OutboundProxyView(BaseModel):
    """The operator's forward proxy, as this control-plane backend instance's own
    environment holds it. Read-only (decisions E9 and E10): the page names the command
    that changes it."""

    model_config = ConfigDict(extra="forbid", strict=True)

    cp_backend_instance_id: str = Field(
        description=(
            "The control-plane backend instance whose environment holds these values. "
            "Every instance reads its own, so another instance answers for itself."
        )
    )
    proxy_url: str | None = Field(
        description=(
            "The forward proxy every outbound connection of the control plane goes "
            "through (HTTPS_PROXY), its user name and password replaced by [REDACTED]. "
            "Null when no proxy is set: every connection goes directly."
        )
    )
    proxy_exceptions: list[str] = Field(
        description=(
            "The destinations reached without the proxy, as the operator saved them "
            "(the setting NO_PROXY of the config file). The addresses the "
            "control plane adds itself -- its own services and the loopback addresses "
            "-- are not listed."
        )
    )
    change_command: str = Field(
        description=(
            "The command that applies changed proxy settings. The settings are the "
            "lines HTTPS_PROXY and NO_PROXY of /etc/onprem-ai/control-plane/config.env "
            "on the control plane's machine. The command runs there and starts again "
            "every service whose settings changed. A machine installed before that "
            "file existed has none: the file must then hold every setting in effect "
            "that is to stay (sudo onprem-ai-ctl doctor names the files that hold them)."
        )
    )


class OutboundProxyDestinationsCheckRequest(BaseModel):
    """The check takes no parameters: it checks the destinations the control plane's
    own settings name, through the proxy this process's environment holds."""

    model_config = ConfigDict(extra="forbid", strict=True)


class OutboundDestinationCheck(BaseModel):
    """One outside destination the control plane itself reaches, and what a check of
    it found."""

    model_config = ConfigDict(extra="forbid", strict=True)

    destination: OutboundDestinationName = Field(
        description=(
            "The destination that was checked: the software release server, the "
            "license server, or model storage."
        )
    )
    checked_url: str = Field(
        description=(
            "The exact address the check requested, from the control plane's settings."
        )
    )
    reachable: bool = Field(
        description=(
            "Whether the destination answered over TLS with a certificate the control "
            "plane verified: any HTTP status counts, because the check proves the "
            "connection, not the answer's content. False when no TLS-verified answer "
            "arrived; the message then says why and what to do next."
        )
    )
    message: str = Field(
        description=(
            "What happened, and on failure the next step: the proxy asking for a "
            "sign-in names the install command that adds user and password; a "
            "certificate the control plane does not trust names the folder "
            "/etc/onprem-ai/trusted-certificate-authorities/ and the restart; a destination "
            "that cannot be reached names the network team and the exceptions list."
        )
    )
    error_report_id: str | None = Field(
        description=(
            "The error report the failed check wrote, which the message names too; "
            "null when the check succeeded."
        )
    )


class OutboundProxyDestinationsCheck(BaseModel):
    """What the check of every outside destination the control plane itself reaches
    found, each destination in its own request. Nothing is saved."""

    model_config = ConfigDict(extra="forbid", strict=True)

    cp_backend_instance_id: str = Field(
        description=(
            "The control-plane backend instance that made the checks. Every instance "
            "reads its own environment, so another instance answers for itself."
        )
    )
    through_proxy: bool = Field(
        description=(
            "Whether the checked requests go through the control plane's forward proxy "
            "(the HTTPS_PROXY its outbound clients read): false when no proxy is set "
            "and the control plane connects directly. A destination the exceptions "
            "list names is reached without the proxy even when this is true."
        )
    )
    destinations: list[OutboundDestinationCheck] = Field(
        description=(
            "Every outside destination the control plane itself reaches, in its own "
            "request: the software release server, the license server and model "
            "storage, each with what a check of it found."
        )
    )


def _proxy_requires_sign_in(refusal: httpx.ProxyError) -> bool:
    """Whether the proxy refused the connection because it requires a sign-in: the
    407 status, first in the reason the refused tunnel carries."""
    return str(refusal).lstrip().startswith("407")


def _certificate_verification_failed(exception: BaseException) -> bool:
    """Whether the destination's certificate was the reason the connection closed:
    the verification error ssl raises, anywhere in the exception's cause chain, or
    its text in the reason httpx carries."""
    cause: BaseException | None = exception
    while cause is not None:
        if isinstance(cause, ssl.SSLCertVerificationError):
            return True
        cause = cause.__cause__
    reason = str(exception)
    return "CERTIFICATE_VERIFY_FAILED" in reason or "certificate verify failed" in reason.lower()


async def _report_failed_destination_check(
    destination: OutboundDestinationName,
    what: str,
    cause: list[str],
    fix: list[str],
    exception: Exception,
    code: str,
) -> tuple[str, str]:
    """Log the failed destination check and write its error report: the control
    plane's one way of reporting a failure. The destination is the report's involved
    object id and the reason its error code, so the same failure again joins the
    report it already wrote (coalesced per destination and reason), while another
    destination, or another reason, writes its own. Expected: the next step the
    message names resolves it. Returns the message and the report id: the answer's
    message is the layout without the Report line, because its error_report_id
    field carries the id, and the log line carries the Report line, because the
    log shows the message without that field."""
    message = operator_message(what, cause, fix)
    error_report_id = await record_error_report(
        domain="settings",
        operation="check the outbound proxy destinations",
        error=ErrorDetailView(
            code=code,
            message=message,
            retryable=False,
            context={"destination": destination},
        ),
        exception=exception,
        involved_object_ids={
            "destination": destination,
            "cp_backend_instance_id": str(settings.cp_backend_instance_id),
        },
        request_capture=None,
        authenticated_user_id=None,
        client_ip=None,
    )
    log_expected_exception(
        "The check of the outbound destinations failed at %s: %s",
        destination,
        operator_message(what, cause, fix, report_id=error_report_id),
    )
    return message, error_report_id


async def _failed_destination_check(
    destination: OutboundDestinationName,
    checked_url: str,
    what: str,
    cause: list[str],
    fix: list[str],
    exception: Exception,
    code: str,
) -> OutboundDestinationCheck:
    """One failed destination's answer: the message in the operator layout, with
    its report id in the answer's own field, which every surface that shows the
    failure carries."""
    message, report_id = await _report_failed_destination_check(
        destination, what, cause, fix, exception, code
    )
    return OutboundDestinationCheck(
        destination=destination,
        checked_url=checked_url,
        reachable=False,
        message=message,
        error_report_id=report_id,
    )


async def _check_outbound_destination(
    client: AsyncHttpClient,
    destination: OutboundDestinationName,
    operator_name: str,
    checked_url: str,
    proxy_url: str | None,
) -> OutboundDestinationCheck:
    """Check one outside destination with one request, and answer what happened, or
    why it failed and the next step for the reason. Any TLS-verified HTTP answer
    counts as reached: the check proves the connection, not the answer's content."""
    host = urlsplit(checked_url).hostname or checked_url
    redacted_proxy = _redacted_proxy_address(proxy_url) if proxy_url is not None else None
    at_proxy = f" at {redacted_proxy}" if redacted_proxy is not None else ""
    through_proxy = f" through the proxy at {redacted_proxy}" if redacted_proxy is not None else ""
    try:
        response = await client.get(checked_url)
    except httpx.ProxyError as exception:
        reason = _redacted_reason(exception)
        if _proxy_requires_sign_in(exception):
            return await _failed_destination_check(
                destination,
                checked_url,
                f"The control plane could not reach {operator_name} through the proxy.",
                [f"the proxy{at_proxy} requires a sign-in ({reason})"],
                [
                    "Add the proxy's user name and password: write "
                    "HTTPS_PROXY=http://user:password@<host>:<port> in "
                    f"{_OUTBOUND_PROXY_SETTINGS_FILE}",
                    _NEW_CONFIG_FILE_HOLDS_EVERY_SETTING,
                    f"Run {_OUTBOUND_PROXY_CHANGE_COMMAND}"
                ],
                exception,
                _OUTBOUND_DESTINATION_PROXY_AUTHENTICATION_REQUIRED_CODE,
            )
        return await _unreachable_destination_check(
            destination,
            checked_url,
            host,
            f"The control plane could not reach {operator_name} through the proxy.",
            f"the proxy{at_proxy} refused the connection ({reason})",
            f"Ask the network team to allow connections to {host} through the proxy.",
            through_proxy,
            exception,
        )
    except httpx.ConnectError as exception:
        reason = _redacted_reason(exception)
        if _certificate_verification_failed(exception):
            return await _failed_destination_check(
                destination,
                checked_url,
                f"{operator_name.capitalize()} at {host} presented a certificate the "
                "control plane does not trust.",
                [f"the certificate did not verify{through_proxy} ({reason})"],
                [
                    f"Copy the certificate authority's PEM file into {OPERATOR_FOLDER} "
                    "on the control plane's machine",
                    "Run sudo onprem-ai-ctl restart",
                ],
                exception,
                _OUTBOUND_DESTINATION_CERTIFICATE_UNTRUSTED_CODE,
            )
        return await _unreachable_destination_check(
            destination,
            checked_url,
            host,
            f"The control plane could not reach {operator_name} at {host}.",
            f"the connection failed{through_proxy} ({reason})",
            _ALLOW_DESTINATION_STEP.format(host=host),
            through_proxy,
            exception,
        )
    except httpx.HTTPError as exception:
        return await _unreachable_destination_check(
            destination,
            checked_url,
            host,
            f"The control plane could not reach {operator_name} at {host}.",
            f"the connection failed{through_proxy} ({_redacted_reason(exception)})",
            _ALLOW_DESTINATION_STEP.format(host=host),
            through_proxy,
            exception,
        )
    return OutboundDestinationCheck(
        destination=destination,
        checked_url=checked_url,
        reachable=True,
        message=(
            f"{operator_name.capitalize()} at {host} answered HTTP {response.status_code}. "
            "The control plane reached it and verified its certificate."
        ),
        error_report_id=None,
    )


async def _unreachable_destination_check(
    destination: OutboundDestinationName,
    checked_url: str,
    host: str,
    first_line: str,
    cause: str,
    allow_step: str,
    through_proxy: str,
    exception: Exception,
) -> OutboundDestinationCheck:
    """The answer for a destination no TLS-verified answer arrived from: the first
    line and the cause the caller states (a proxy that refused, a connection that
    failed), and the next step -- allow the destination, or name it in the exceptions
    when this machine reaches it without the proxy. An exceptions list does nothing
    while no proxy is set, so that step is named only then."""
    fix = [allow_step]
    if through_proxy:
        fix.append(
            f"When this machine reaches {host} without a proxy, name it in the "
            f"exceptions: add it to NO_PROXY in {_OUTBOUND_PROXY_SETTINGS_FILE}, then "
            f"run {_OUTBOUND_PROXY_CHANGE_COMMAND}. {_NEW_CONFIG_FILE_HOLDS_EVERY_SETTING}"
        )
    return await _failed_destination_check(
        destination,
        checked_url,
        first_line,
        [cause],
        fix,
        exception,
        _OUTBOUND_DESTINATION_UNREACHABLE_CODE,
    )


@config_router.get("/outbound-proxy", **admin_ui(shared_with_agents()))
async def get_outbound_proxy(
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
) -> OutboundProxyView:
    """The forward proxy this control-plane backend instance's outbound connections
    use, read-only: the address (its user name and password replaced by [REDACTED]),
    the operator's own exceptions, and the command that changes them. The values come
    from this process's environment, which onprem-ai-ctl install writes and the
    control plane reads at start, so a change needs that command and a restart. Check
    every destination through the proxy with
    POST /api/config/outbound-proxy/check-destinations."""
    proxy_url, proxy_exceptions = _operator_proxy_settings()
    return OutboundProxyView(
        cp_backend_instance_id=str(settings.cp_backend_instance_id),
        proxy_url=(
            _redacted_proxy_address(proxy_url) if proxy_url is not None else None
        ),
        proxy_exceptions=proxy_exceptions,
        change_command=_OUTBOUND_PROXY_CHANGE_COMMAND,
    )


async def outbound_destination_check_client() -> AsyncIterator[AsyncHttpClient]:
    """One client for one destination check: the pool ``external_http_client``
    (control_plane.outbound_http) builds for a destination outside the machine -- TLS
    verified with the system trust store plus every certificate authority in
    trusted-certificate-authorities/, the operator's proxy taken from the
    environment -- closed when the check ends, because a check is an operator
    command, not a connection the process keeps."""
    client = await external_http_client(timeout=_OUTBOUND_DESTINATION_CHECK_TIMEOUT_SECONDS)
    try:
        yield client
    finally:
        await client.aclose()


@config_router.post("/outbound-proxy/check-destinations", **admin_ui())
async def check_outbound_proxy_destinations(
    client: Annotated[AsyncHttpClient, Depends(outbound_destination_check_client)],
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    body: Annotated[
        OutboundProxyDestinationsCheckRequest | None,
        Body(
            description=(
                "The check takes no parameters; send {} or no body. The destinations "
                "come from the control plane's settings and the proxy from its "
                "environment."
            )
        ),
    ] = None,
) -> OutboundProxyDestinationsCheck:
    """Check every outside destination the control plane itself reaches -- the
    software release server, the license server and model storage, at the addresses
    its settings name -- with one request each, in parallel, through the operator's
    proxy. Any TLS-verified HTTP answer counts as reached, whatever its status. A
    failed destination writes an error report and the answer carries its id with the
    next step for the reason. Nothing is saved and nothing is changed; the write
    permission is needed all the same, because the check sends the proxy's
    credentials and traffic outside the machine."""
    proxy_url, _operator_exceptions = _operator_proxy_settings()
    destinations = await asyncio.gather(
        *(
            _check_outbound_destination(client, destination, operator_name, checked_url, proxy_url)
            for destination, operator_name, checked_url in _outbound_destinations()
        )
    )
    return OutboundProxyDestinationsCheck(
        cp_backend_instance_id=str(settings.cp_backend_instance_id),
        through_proxy=proxy_url is not None,
        destinations=list(destinations),
    )


@gateway_router.get("/endpoints", **admin_ui(shared_with_agents()))
async def get_gateway_endpoints(
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
    session: Annotated[AsyncSession, Depends(get_session)],
    health_client: Annotated[AsyncHttpClient, Depends(get_api_gateway_health_client)],
) -> GatewayEndpoints:
    """Read the API gateway's client-facing base URLs: the public URL, the LAN URL and
    its mode, and in 'automatic' mode the detected LAN URL: the inference API on this
    machine's own network address, once the API gateway answered its health check (or
    why there is none). The address this request reached the control plane on plays no
    part.

    Read only; any signed-in user may call it. In 'automatic' mode
    api_gateway_lan_base_url is null and the detection is in
    api_gateway_lan_base_url_detected. Change the URLs with
    PUT /api/config/api-gateway-endpoints.
    """
    row = await _read_settings(session)
    mode = cast(
        ApiGatewayLanBaseUrlMode,
        row.api_gateway_lan_base_url_mode if row is not None else "automatic",
    )
    detected: str | None = None
    unavailable_reason: str | None = None
    if mode == "automatic":
        detected, unavailable_reason = await _api_gateway_lan_base_url_detected()
        if detected is not None:
            unavailable_reason = await api_gateway_not_running_reason(health_client)
            if unavailable_reason is not None:
                detected = None
    return GatewayEndpoints(
        api_gateway_lan_base_url=(row.api_gateway_lan_base_url if row is not None else None),
        api_gateway_lan_base_url_mode=mode,
        api_gateway_public_base_url=(
            row.api_gateway_public_base_url if row is not None else None
        ),
        api_gateway_lan_base_url_detected=detected,
        api_gateway_lan_base_url_detection_unavailable_reason=unavailable_reason,
    )
