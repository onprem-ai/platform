"""Control-plane settings and operator-facing AI Gateway endpoints."""

import asyncio
import ssl
from collections.abc import AsyncIterator
from datetime import datetime
from pathlib import Path
from typing import Annotated, Literal
from urllib.parse import urlsplit
from zoneinfo import ZoneInfo, ZoneInfoNotFoundError

import httpx
import ipaddress
import uuid

from fastapi import APIRouter, Body, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict, Field, field_validator, model_validator
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.agent_reads import shared_with_agents
from control_plane.audit import AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited

from control_plane.atomicity import insert_if_absent
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.config import settings
from control_plane.control_plane_address_change import (
    ControlPlaneAddressChange,
    InferenceNodeAddressCheck,
    InferenceNodesNotNamedError,
    finish_address_change,
    node_endpoint,
    read_address_change,
)
from control_plane.control_plane_addresses import (
    api_url,
    host_with_port,
    plain_http_api_url,
)
from control_plane.database import get_session
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports import record_error_report
from control_plane.feature_flags import BETA_FEATURES, BETA_FEATURES_LOCATION, beta_feature_named
from control_plane.control_plane_address import (
    ControlPlaneAddressMode,
    address_in_effect_of,
    config_file_addresses_of,
    every_machine,
    inference_port_of,
    lan_addresses_of,
    where_to_set,
)
from control_plane.log_expectations import log_expected_exception
from control_plane.model_weights import announce_desired_state_change
from control_plane.models import ControlPlaneNodeRow, ControlPlaneSettingsRow, InferenceNodeRow
from control_plane.outbound_http import AsyncHttpClient, external_http_client
from control_plane.outbound_proxy import operator_proxy_settings, redacted_proxy_address
from control_plane.redaction import redact_text
from control_plane.request_identity import source_address_of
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


class ControlPlaneMachineApiUrls(BaseModel):
    """The URLs API clients reach one control-plane machine's inference API at."""

    model_config = ConfigDict(extra="forbid", strict=True)

    control_plane_node_id: uuid.UUID
    #: The machine's hostname, as it reported it when it last registered.
    hostname: str
    api_url: str | None = Field(
        description=(
            "The URL on the address an administrator chose for API clients (API_ADDRESS "
            "in the machine's config file). Null when none is set: clients then use "
            "lan_api_urls."
        )
    )
    lan_api_urls: list[str] = Field(
        description=(
            "The URLs on the network addresses the machine detected on its own, the one "
            "of its default route first. Empty when none was detected; the reason is in "
            "lan_api_urls_unavailable_reason."
        )
    )
    lan_api_urls_unavailable_reason: str | None
    plain_http_api_urls: list[str] = Field(
        description=(
            "The same API over plain HTTP, for clients that cannot use HTTPS: API keys, "
            "prompts and answers cross the network without encryption. Empty while plain "
            "HTTP is off, the default. An administrator switches it on in the machine's "
            "config file (API_TLS_MODE=allow-http, port API_HTTP_PORT), then runs "
            "'sudo onprem-ai-ctl config apply' there."
        )
    )


class GatewayEndpoints(BaseModel):
    """The URLs API clients reach the inference API at, for every control-plane machine."""

    model_config = ConfigDict(extra="forbid", strict=True)

    control_plane_machines: list[ControlPlaneMachineApiUrls] = Field(
        description="Every control-plane machine, by hostname. Each serves the same models."
    )
    api_url_for_examples: str | None = Field(
        description=(
            "The one of the HTTPS URLs to put into an example or a client's settings: the "
            "first machine's api_url, or without one the first machine's first LAN URL. "
            "Null when there is no URL at all."
        )
    )
    api_gateway_not_running_reason: str | None = Field(
        description=(
            "Why requests to these URLs fail now, when the API gateway of the machine "
            "that answered does not run; null while it runs."
        )
    )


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


# --------------------------------------------------------------------------------------
# The node-facing endpoints: the address inference nodes use to reach each control-plane
# machine, decided in control_plane.control_plane_address (NODE_CONNECT_ADDRESS of the
# machine's config file, or its detected network address), and pushed to every node on
# the topology. Every inference node connection goes to a machine's address on
# NODE_CONNECT_HTTPS_PORT, or on its API port (control_plane.control_plane_addresses).
# --------------------------------------------------------------------------------------


class ControlPlaneMachineEndpoint(BaseModel):
    """One control-plane machine: how its address is determined, the address in
    effect, and an address change in progress."""

    model_config = ConfigDict(extra="forbid", strict=True)

    control_plane_node_id: uuid.UUID
    #: The machine's hostname, as it reported it when it last registered.
    hostname: str
    control_plane_address_mode: ControlPlaneAddressMode
    #: The address an administrator chose, NODE_CONNECT_ADDRESS in the machine's config
    #: file; NULL in 'automatic' mode, without that setting.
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
            "port always named, as inference nodes report the endpoints they use. The port "
            "is NODE_CONNECT_HTTPS_PORT of the machine's config file, else its API port. Null "
            "while there is no address in effect, or while the machine has not "
            "announced a new address yet (it does within 10 seconds)."
        )
    )
    #: A change of the address or its port in progress on this machine: the endpoints
    #: still announced beside the one in effect, and the inference nodes (every one that
    #: is not removed, connected or not) that have not reported a passed check of the new
    #: one. The previous endpoints are retired, from the topology and the machine's
    #: certificates, once that list is empty, or when an administrator finishes the change
    #: without those nodes (finish-change). NULL when only the endpoint in effect is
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
        "machine, set an address that machine reaches: "
        f"{where_to_set('NODE_CONNECT_ADDRESS', 'this machine')}."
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
    """Create the control-plane settings row at startup. An existing row is left
    exactly as it is.

    Self-guarding, on purpose, the same ruling as the default catalog's
    seeding: startup does not depend on this row existing. A row that cannot
    be created at startup is created by the first settings save instead, and the
    complete reason is logged here, the database being the one the control plane
    already requires for everything else.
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
                    "beta_features_enabled": [],
                },
            )
            if inserted:
                await database_session.commit()
    except Exception as exc:
        log_expected_exception(
            "Ensuring the control-plane settings row failed (%s): %s; the row "
            "is created by the first settings save instead",
            type(exc).__name__,
            exc,
        )


@config_router.get("/inference-node-endpoints", **admin_ui(shared_with_agents()))
async def get_inference_node_endpoints(
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> InferenceNodeEndpointsView:
    """Per control-plane machine, where inference nodes connect: address in use, how it is
    determined, change in progress.

    'automatic' = the machine's own network address, detected there; with none, the reason.
    'manual' = NODE_CONNECT_ADDRESS of the machine's config file. The address this request
    came in on plays no part.
    """
    return await _inference_node_endpoints_view(session)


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


class FinishInferenceNodeEndpointChange(BaseModel):
    """Which machine's change to finish, and the inference nodes to leave behind."""

    model_config = ConfigDict(extra="forbid")

    control_plane_node_id: uuid.UUID = Field(
        description="The control-plane machine, from GET /api/config/inference-node-endpoints."
    )
    leave_behind_inference_node_ids: list[uuid.UUID] = Field(
        max_length=10_000,
        description=(
            "Every inference node of address_change.waiting_for_inference_nodes. Each one "
            "that does not know the new endpoint stays disconnected until someone runs "
            "reconnect_command on its machine. Empty when the change waits for none; an id "
            "the change does not wait for has no effect."
        ),
    )


class FinishedInferenceNodeEndpointChange(BaseModel):
    """The change is finished: only the new endpoint is announced."""

    model_config = ConfigDict(extra="forbid", strict=True)

    control_plane_endpoint: str = Field(description="host:port, the only one announced now.")
    retired_endpoints: list[str] = Field(
        description=(
            "host:port of each previous endpoint: no longer announced, and removed from the "
            "machine's certificates. A previous port closes within 5 minutes."
        )
    )
    inference_nodes_left_behind: list[InferenceNodeAddressCheck] = Field(
        description=(
            "The inference nodes that had not reached the new endpoint. They keep their "
            "registration and their models."
        )
    )
    reconnect_command: str = Field(
        description="Run on the machine of each inference node that stays disconnected."
    )


@config_router.post(
    "/inference-node-endpoints/finish-change",
    **admin_ui(audited("settings.inference-node-endpoints.finish-change")),
)
async def finish_inference_node_endpoint_change(
    body: FinishInferenceNodeEndpointChange,
    request: Request,
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> FinishedInferenceNodeEndpointChange:
    """Finish a machine's address or port change now, without the inference nodes that
    have not reached the new endpoint. The previous endpoint stops working for them.

    A change finishes by itself once every inference node has moved: call this only for
    nodes that will not come back by themselves. Leaving one behind disconnects it; its
    models stop serving through the control plane until it is connected again. Refused with
    409 when the change waits for a node that leave_behind_inference_node_ids does not
    name, or when no change is in progress. Cannot be undone.
    """
    machine = await session.get(ControlPlaneNodeRow, body.control_plane_node_id)
    if machine is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"There is no control-plane machine {body.control_plane_node_id}. "
                "GET /api/config/inference-node-endpoints lists every one."
            ),
        )
    address = address_in_effect_of(machine).address
    port = await inference_port_of(session, machine, address) if address is not None else None
    if address is None or port is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"{machine.hostname} has no address for inference nodes now, so no change of "
                "it can be finished. Nothing was changed."
            ),
        )
    try:
        change = await finish_address_change(
            session, machine, address, port, body.leave_behind_inference_node_ids
        )
    except InferenceNodesNotNamedError as exc:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT, detail=_not_named_detail(exc.not_named)
        ) from exc
    if change is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"No change is in progress on {machine.hostname}: inference nodes use only "
                f"{node_endpoint(address, port)}. Nothing was changed."
            ),
        )
    left_behind = change.waiting_for_inference_nodes
    # The audit record joins this transaction.
    await record_audit(
        session,
        action="settings.inference-node-endpoints.finish-change",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/config/inference-node-endpoints/finish-change",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(_user),
        parameters={
            "control_plane_machine": machine.hostname,
            "control_plane_endpoint": change.new_endpoint,
            "retired_endpoints": change.previous_endpoints,
            "inference_nodes_left_behind": [node.display_name for node in left_behind],
        },
        outcome="succeeded",
        client_ip=source_address_of(request),
    )
    await session.commit()
    await announce_desired_state_change_to_every_inference_node(request, session)
    return FinishedInferenceNodeEndpointChange(
        control_plane_endpoint=change.new_endpoint,
        retired_endpoints=change.previous_endpoints,
        inference_nodes_left_behind=left_behind,
        reconnect_command=(
            f"sudo onprem-ai-node connect --control-plane-addresses {host_with_port(address, port)}"
        ),
    )


def _not_named_detail(not_named: list[InferenceNodeAddressCheck]) -> str:
    shown = ", ".join(
        f"{node.display_name} ({node.inference_node_id}, connection {node.connection_status})"
        for node in not_named[:10]
    )
    more = f", and {len(not_named) - 10} more" if len(not_named) > 10 else ""
    return (
        f"The change still waits for inference nodes that were not named: {shown}{more}. "
        "Nothing was changed. Wait until they have moved, or name them in "
        "leave_behind_inference_node_ids too: they are then disconnected."
    )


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
    """Load generator images of replica benchmarks and OCR benchmarks: the operator's
    setting (null = none), the installed release's own, the one in use."""
    return _replica_benchmark_settings_view(await _read_settings(session))


@config_router.put("/replica-benchmark", **audited("settings.replica-benchmark.update"))
async def update_replica_benchmark_settings(
    body: ReplicaBenchmarkSettingsConfig,
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> ReplicaBenchmarkSettingsView:
    """Set the load generator image of replica benchmarks, OCR benchmarks or both. Field
    left out stays, null = the release's own. A running benchmark keeps its image."""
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
    """How long running requests of a removed replica may take before its inference node
    stops it: stored value (null = default), default, maximum, value in use."""
    return _replica_removal_settings_view(await _read_settings(session))


@config_router.put("/replica-removal", **admin_ui(audited("settings.replica-removal.update")))
async def update_replica_removal_settings(
    body: ReplicaRemovalSettingsConfig,
    request: Request,
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> ReplicaRemovalSettingsView:
    """Set how long running requests of a removed replica may take, null = default. In use at
    once; a removal under way keeps its value. No replica restarts."""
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


class AutomaticDiskCleanupSettings(BaseModel):
    """Whether and when the control plane cleans up an inference node's disk on its own.
    PUT replaces all four values: read them with GET first."""

    model_config = ConfigDict(extra="forbid", strict=True)

    automatic_disk_cleanup_enabled: bool = Field(
        description=(
            "When on, the control plane prunes an inference node whose filesystem of "
            "cached filesets reached start_at_used_percent, down to until_used_percent, the "
            "same as POST /api/v1/disk-usage/prune: the cached filesets (model weights, "
            "benchmark files) and model images no replica uses and nobody used or requested "
            "in the last 7 days, least recently used first. Each cleanup is one audit record. "
            "A deploy that needs a removed item downloads it again from its source, so leave "
            "it off where a source cannot be reached again. Other images, volumes and build "
            "cache are never touched. One value for every inference node; off by default."
        ),
    )
    automatic_disk_cleanup_start_at_used_percent: float = Field(
        gt=0, le=100, description="How full the filesystem is when a cleanup starts; 90 by default."
    )
    automatic_disk_cleanup_until_used_percent: float = Field(
        gt=0,
        lt=100,
        description="How full it is expected to be when the cleanup stops; below the start; 80 by default.",
    )
    automatic_disk_cleanup_untracked_cached_fileset_directories: bool = Field(
        description=(
            "On: the cleanup first deletes the directories in the cached fileset directory "
            "the node does not track (files copied in by hand, kept from an earlier "
            "installation), largest first, until until_used_percent is reached; the node "
            "keeps one a running replica may use. Nothing downloads them again. Off by default."
        ),
    )

    @model_validator(mode="after")
    def _stops_below_its_start(self) -> "AutomaticDiskCleanupSettings":
        if self.automatic_disk_cleanup_until_used_percent >= self.automatic_disk_cleanup_start_at_used_percent:
            raise ValueError(
                "automatic_disk_cleanup_until_used_percent must be below "
                "automatic_disk_cleanup_start_at_used_percent: the cleanup stops below where it starts."
            )
        return self

    @classmethod
    def of(cls, row: ControlPlaneSettingsRow | None) -> "AutomaticDiskCleanupSettings":
        if row is None:
            return cls(
                automatic_disk_cleanup_enabled=False,
                automatic_disk_cleanup_start_at_used_percent=90.0,
                automatic_disk_cleanup_until_used_percent=80.0,
                automatic_disk_cleanup_untracked_cached_fileset_directories=False,
            )
        return cls(
            automatic_disk_cleanup_enabled=row.automatic_disk_cleanup_enabled,
            automatic_disk_cleanup_start_at_used_percent=row.automatic_disk_cleanup_start_at_used_percent,
            automatic_disk_cleanup_until_used_percent=row.automatic_disk_cleanup_until_used_percent,
            automatic_disk_cleanup_untracked_cached_fileset_directories=(
                row.automatic_disk_cleanup_untracked_cached_fileset_directories
            ),
        )


@config_router.get("/automatic-disk-cleanup", **shared_with_agents())
async def get_automatic_disk_cleanup_settings(
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> AutomaticDiskCleanupSettings:
    """Whether and when the control plane prunes a node's disk on its own."""
    return AutomaticDiskCleanupSettings.of(await _read_settings(session))


@config_router.put("/automatic-disk-cleanup", **audited("settings.automatic-disk-cleanup.update"))
async def update_automatic_disk_cleanup_settings(
    body: AutomaticDiskCleanupSettings,
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> AutomaticDiskCleanupSettings:
    """Set the automatic disk cleanup: all four values. In use from each node's next snapshot."""
    await record_audit(
        session,
        action="settings.automatic-disk-cleanup.update",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "PUT",
                "route": "/api/config/automatic-disk-cleanup",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(_user),
        parameters=body.model_dump(),
        outcome="succeeded",
    )
    try:
        row = await _get_or_create_settings(session)
        row.automatic_disk_cleanup_enabled = body.automatic_disk_cleanup_enabled
        row.automatic_disk_cleanup_start_at_used_percent = body.automatic_disk_cleanup_start_at_used_percent
        row.automatic_disk_cleanup_until_used_percent = body.automatic_disk_cleanup_until_used_percent
        row.automatic_disk_cleanup_untracked_cached_fileset_directories = (
            body.automatic_disk_cleanup_untracked_cached_fileset_directories
        )
        await session.commit()
    except Exception as exc:
        await session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=f"Failed to store the automatic disk cleanup setting ({type(exc).__name__}): {exc}",
        ) from exc
    return AutomaticDiskCleanupSettings.of(row)


class ApiGatewayStreamingSettings(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    api_gateway_stream_from_engine_return_json: bool = Field(
        description=(
            "For new non-streaming Chat Completions, Completions and Messages calls, "
            "ask the engine to stream and return one JSON response to the client. "
            "Existing streaming requests are unaffected. Off by default. All API gateways "
            "read this saved setting about once a second. Requires streaming support. "
            "A broken stream or one exceeding 32 MiB including framing fails without a retry."
        )
    )


@config_router.get("/api-gateway-streaming", **admin_ui(shared_with_agents()))
async def get_api_gateway_streaming_settings(
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> ApiGatewayStreamingSettings:
    """Read whether the API gateway asks engines to stream for non-streaming clients."""
    row = await _read_settings(session)
    return ApiGatewayStreamingSettings(
        api_gateway_stream_from_engine_return_json=(
            row.api_gateway_stream_from_engine_return_json if row is not None else False
        )
    )


@config_router.put("/api-gateway-streaming", **admin_ui(audited("settings.api-gateway-streaming.update")))
async def update_api_gateway_streaming_settings(
    body: ApiGatewayStreamingSettings,
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> ApiGatewayStreamingSettings:
    """Choose whether to stream from the engine and return JSON to non-streaming clients."""
    await record_audit(
        session,
        action="settings.api-gateway-streaming.update",
        trigger=AuditTrigger(
            kind="api",
            context={"method": "PUT", "route": "/api/config/api-gateway-streaming", "request_id": str(uuid.uuid4())},
        ),
        actor=UserActor.of(_user),
        parameters=body.model_dump(),
        outcome="succeeded",
    )
    try:
        row = await _get_or_create_settings(session)
        row.api_gateway_stream_from_engine_return_json = body.api_gateway_stream_from_engine_return_json
        await session.commit()
    except Exception as exc:
        await session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=f"Failed to store the API gateway setting for non-streaming clients ({type(exc).__name__}): {exc}",
        ) from exc
    return body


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
    """When the API gateway sends a request again to another replica of the same model:
    stored values, defaults, bounds, values in use."""
    return _api_gateway_retry_settings_view(await _read_settings(session))


@config_router.put("/api-gateway-retries", **admin_ui(audited("settings.api-gateway-retries.update")))
async def update_api_gateway_retry_settings(
    body: ApiGatewayRetrySettingsConfig,
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> ApiGatewayRetrySettingsView:
    """Set when the API gateway retries a request on another replica. Field left out stays,
    null = default. In use within about a second, for new requests.

    When the gateway cannot read them it keeps the values it had and writes an error
    report. Every response carries X-Onprem-Ai-Inference-Attempts, one entry per replica the
    request was sent to: <replica id>=inference-service-replica-not-routable (it was being
    removed), =inference-service-request-not-delivered (its engine refused the connection),
    or =answered."""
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
# The operator's forward proxy: the two settings
# onprem-ai-ctl install saves in .env, HTTPS_PROXY and NO_PROXY, which the release's
# compose file passes into the control plane's containers. Read-only here: the value
# is read at start by several containers and by onprem-ai-ctl outside them, so the
# page names the command that changes it instead of a field that writes it. The values
# come from this process's own environment -- the same read the outbound clients make
# (``getproxies``, what httpx's trust_env reads), so the page shows the proxy the
# control plane actually uses, and every control-plane backend instance answers for
# itself (``cp_backend_instance_id``).
# --------------------------------------------------------------------------------------

#: The command the page names for changing the proxy settings: it
#: applies the config file, where the proxy settings are the lines HTTPS_PROXY (the
#: proxy address, with user:password@ before the host when the proxy requires
#: sign-in) and NO_PROXY (the destinations reached without it).
_OUTBOUND_PROXY_CHANGE_COMMAND = "sudo onprem-ai-ctl config apply"

#: Where the proxy settings are changed, in the Fix steps that name one of them.
_OUTBOUND_PROXY_SETTINGS_FILE = "/etc/onprem-ai/control-plane/config.env"

#: The step for a machine installed before the config file existed: from the moment
#: the file exists it is the only source of the settings.
_NEW_CONFIG_FILE_HOLDS_EVERY_SETTING = (
    "If that file does not exist yet, write into it every setting in effect that you "
    "want to keep: sudo onprem-ai-ctl doctor names the files that hold them"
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

#: The error codes of the reports failed destination checks write, one per reason.
#: Contract vocabulary, like every error code.
_OUTBOUND_DESTINATION_PROXY_AUTHENTICATION_REQUIRED_CODE = (
    "outbound-destination-proxy-authentication-required"
)
_OUTBOUND_DESTINATION_CERTIFICATE_UNTRUSTED_CODE = (
    "outbound-destination-certificate-untrusted"
)
_OUTBOUND_DESTINATION_UNREACHABLE_CODE = "outbound-destination-unreachable"

#: Every outside destination the control plane itself reaches, each with its
#: operator name and the address the control plane's settings hold
#: for it. One table, so the route, the check and the messages name the same three.
OutboundDestinationName = Literal["software-release-server", "license-server", "model-storage"]


def _outbound_destinations() -> tuple[tuple[OutboundDestinationName, str, str], ...]:
    """The table of outside destinations, read at each use so a test can point the
    settings at its own addresses."""
    return (
        ("software-release-server", "the software release server", settings.software_release_url),
        ("license-server", "the license server", settings.license_server_entitlement_url),
        ("model-storage", "the model storage", settings.model_storage_api_url),
    )


def _redacted_reason(exception: Exception) -> str:
    """The exception's complete reason as the operator reads it, through the control
    plane's redactor: a reason that names the proxy never shows its sign-in, and everything that is not a secret survives."""
    return redact_text(f"{type(exception).__name__}: {exception}")


class OutboundProxyView(BaseModel):
    """The operator's forward proxy, as this control-plane backend instance's own
    environment holds it. Read-only: the page names the command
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
    redacted_proxy = redacted_proxy_address(proxy_url) if proxy_url is not None else None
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
    """The outbound proxy the control plane uses: address (user name and password
    [REDACTED]), exceptions, command that changes them. Read only.

    The values come from this process's environment, read at start: a change needs that
    command and a restart. outbound_proxy_check_destinations checks every destination through
    the proxy."""
    proxy = operator_proxy_settings()
    return OutboundProxyView(
        cp_backend_instance_id=str(settings.cp_backend_instance_id),
        proxy_url=(
            redacted_proxy_address(proxy.proxy_url) if proxy.proxy_url is not None else None
        ),
        proxy_exceptions=proxy.proxy_exceptions,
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
    """Test every outside destination of the control plane (release server, license server,
    model storage) through the outbound proxy, one request each. Changes nothing.

    Any HTTP answer over verified TLS = reached, whatever its status. A failed destination
    writes an error report; the answer has its id and the next step. Needs the write
    permission: the proxy's credentials and traffic leave the machine."""
    proxy_url = operator_proxy_settings().proxy_url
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


def _machine_api_urls(machine: ControlPlaneNodeRow) -> ControlPlaneMachineApiUrls:
    configured = config_file_addresses_of(machine)
    port = configured.api_https_port
    lan_addresses = lan_addresses_of(machine)
    reason: str | None = None
    if port is None:
        reason = (
            f"{machine.hostname} has not reported its addresses yet. It does when its "
            "control plane is updated to this release and started."
        )
    elif not lan_addresses:
        reason = address_in_effect_of(machine).unavailable_reason or (
            machine.lan_address_detection_unavailable_reason
        )
    return ControlPlaneMachineApiUrls(
        control_plane_node_id=machine.control_plane_node_id,
        hostname=machine.hostname,
        api_url=(
            api_url(configured.api_address, port)
            if configured.api_address is not None and port is not None
            else None
        ),
        lan_api_urls=(
            [api_url(address, port) for address in lan_addresses] if port is not None else []
        ),
        lan_api_urls_unavailable_reason=reason,
        plain_http_api_urls=(
            [
                plain_http_api_url(address, machine.api_http_port)
                for address in (configured.api_address, *lan_addresses)
                if address is not None
            ]
            if machine.api_http_port is not None
            else []
        ),
    )


@gateway_router.get("/endpoints", **admin_ui(shared_with_agents()))
async def get_gateway_endpoints(
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
    session: Annotated[AsyncSession, Depends(get_session)],
    health_client: Annotated[AsyncHttpClient, Depends(get_api_gateway_health_client)],
) -> GatewayEndpoints:
    """Read the URLs API clients use, for every control-plane machine: the one on the
    address an administrator chose, and the ones on the machine's own network addresses.

    Read only; any signed-in user may call it. The address this request reached the
    control plane on plays no part. The chosen address and the port are API_ADDRESS and
    API_HTTPS_PORT in each machine's config file.
    """
    machines = [_machine_api_urls(machine) for machine in await every_machine(session)]
    candidates = [
        *(machine.api_url for machine in machines),
        *(url for machine in machines for url in machine.lan_api_urls),
    ]
    return GatewayEndpoints(
        control_plane_machines=machines,
        api_url_for_examples=next((url for url in candidates if url is not None), None),
        api_gateway_not_running_reason=await api_gateway_not_running_reason(health_client),
    )
