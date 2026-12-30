"""Where each machine is, for the Locations page (docs/architecture/data-architecture.md).

The license server provides IP geolocation: ``POST /v1/network/get-address-locations``
answers a location, or a reason why there is none, for up to 100 addresses. Which
service answers behind it is the license server's own business. The control plane is
the only caller: the browser and the inference node never ask.

Three addresses are looked up:

- An inference node's ``observed_public_address``, which the node learns from the
  license server and reports in its snapshot.
- A control-plane machine's ``observed_public_address``: every control-plane backend
  instance asks the license server's ``GET /v1/network/get-source-address`` for its own
  machine at start and every 15 minutes, as an inference node does.
- The requester's address, when the Locations page asks (``control_plane.locations``). Its
  location is never stored: it is kept in this process's memory for one hour.

The machines' answers are stored on their own rows (``MachineLocationColumns``). Every
control-plane backend instance runs the lookup; two that look up the same row write the
same answer, and a write is guarded by the address it was for, so an answer for an
address the machine no longer has never replaces a newer one.

A failure the lookup retries on its own writes one error report per streak, with its id
on every row it left without a location, and a recovery is logged.
"""

import asyncio
import ipaddress
import logging
import time
import uuid
from collections.abc import Awaitable, Callable
from datetime import UTC, datetime, timedelta
from typing import Literal

import httpx
from pydantic import BaseModel, ConfigDict, Field, ValidationError, model_validator
from sqlalchemy import or_, select, update
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.config import settings
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports import record_error_report
from control_plane.license_keys import read_decrypted_license_key
from control_plane.models import ControlPlaneNodeRow, InferenceNodeRow
from control_plane.outbound_http import AsyncHttpClient
from control_plane.redaction import redact_text
from control_plane.stored_moments import as_utc

logger = logging.getLogger("uvicorn.error")

#: How long a license server answer is valid.
IP_LOCATION_VALIDITY = timedelta(days=7)

#: How often each control-plane backend instance looks for machines to look up.
IP_LOCATION_LOOKUP_INTERVAL_SECONDS = 60.0

#: How often each control-plane backend instance asks for its machine's public address.
PUBLIC_ADDRESS_INTERVAL_SECONDS = 15 * 60.0

#: The most addresses the license server answers in one request.
MAX_ADDRESSES_PER_REQUEST = 100

#: How long the requester's location is kept in this process's memory.
REQUESTER_LOCATION_TTL_SECONDS = 3600.0

#: The error code of the report a failed lookup writes.
IP_LOCATION_LOOKUP_FAILED_CODE = "ip-location-lookup-failed"

#: The error code of the report a failed public address question writes.
PUBLIC_ADDRESS_LOOKUP_FAILED_CODE = "control-plane-public-address-lookup-failed"

_ADDRESS_LOCATIONS_PATH = "/v1/network/get-address-locations"
_SOURCE_ADDRESS_PATH = "/v1/network/get-source-address"

#: How much of the license server's answer an error keeps.
_MAX_RESPONSE_DETAIL_CHARACTERS = 500

NoLocationCode = Literal["not-public-address", "address-not-found", "invalid-address"]

LicenseKeyReader = Callable[[], Awaitable[str | None]]


class LicenseServerLocation(BaseModel):
    """One location as the license server answers it."""

    model_config = ConfigDict(extra="ignore", strict=True, frozen=True)

    latitude: float = Field(ge=-90, le=90)
    longitude: float = Field(ge=-180, le=180)
    city: str | None
    country_code: str | None = Field(min_length=2, max_length=2)


class LicenseServerAddressLocation(BaseModel):
    """One address's answer: a location, or the reason there is none."""

    model_config = ConfigDict(extra="ignore", strict=True, frozen=True)

    address: str
    location: LicenseServerLocation | None
    no_location_reason: NoLocationCode | None


class LicenseServerAddressLocations(BaseModel):
    model_config = ConfigDict(extra="ignore", strict=True, frozen=True)

    address_locations: list[LicenseServerAddressLocation]


class LicenseServerSourceAddress(BaseModel):
    model_config = ConfigDict(extra="ignore", strict=True, frozen=True)

    source_address: str


class IpLocationLookupError(Exception):
    """A lookup the license server did not answer; ``message`` is in operator words.

    ``retry_after_seconds`` is set when the license server asked to wait (429)."""

    def __init__(
        self,
        message: str,
        *,
        retry_after_seconds: float | None = None,
        license_key_refused: bool = False,
    ) -> None:
        super().__init__(message)
        self.message = message
        self.retry_after_seconds = retry_after_seconds
        self.license_key_refused = license_key_refused


class AddressLocation(BaseModel):
    """What one lookup answered for one address: a location, or the reason in operator
    words for an address that has none."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    address: str
    location: LicenseServerLocation | None
    no_location_reason: str | None


def is_public_address(address: str) -> bool:
    """Whether the address is globally routable: only such an address has a location."""
    try:
        return ipaddress.ip_address(address).is_global
    except ValueError:
        return False


def no_location_sentence(code: NoLocationCode, subject: str) -> str:
    """The operator sentence of a license server reason, about ``subject``."""
    if code == "not-public-address":
        return (
            f"Only a private address is known for {subject}, and a private address has no "
            "location."
        )
    if code == "address-not-found":
        return f"No location is known for the public address of {subject}."
    return f"The address known for {subject} is not a valid IP address."


def _response_detail(response: httpx.Response, license_key: str | None) -> str:
    """The license server's answer, bounded and with the license key removed."""
    text = response.text[:_MAX_RESPONSE_DETAIL_CHARACTERS]
    if license_key:
        text = text.replace(license_key, "[redacted]")
    return redact_text(text)


def _retry_after_seconds(response: httpx.Response) -> float | None:
    value = response.headers.get("Retry-After")
    if value is None:
        return None
    try:
        return max(0.0, float(value))
    except ValueError:
        return None


def _error_for_status(response: httpx.Response, license_key: str | None) -> IpLocationLookupError:
    detail = _response_detail(response, license_key)
    if response.status_code == httpx.codes.UNAUTHORIZED:
        return IpLocationLookupError(
            "The license server refused the stored license key, so no location can be looked "
            f"up (HTTP 401: {detail}). Check the key under Configuration → License key.",
            license_key_refused=True,
        )
    if response.status_code == httpx.codes.TOO_MANY_REQUESTS:
        retry_after = _retry_after_seconds(response)
        return IpLocationLookupError(
            "The license server asks the control plane to wait before it looks up more "
            f"locations (HTTP 429: {detail}). The control plane tries again on its own.",
            retry_after_seconds=retry_after,
        )
    return IpLocationLookupError(
        f"The license server could not look up locations (HTTP {response.status_code}: "
        f"{detail}). The control plane tries again on its own; if this persists, send this "
        "error report to support."
    )


class LicenseServerLocationClient:
    """The control plane's calls to the license server's two network endpoints."""

    def __init__(
        self,
        client: AsyncHttpClient,
        read_license_key: LicenseKeyReader,
        *,
        base_url: str | None = None,
        timeout_seconds: float | None = None,
    ) -> None:
        self._client = client
        self._read_license_key = read_license_key
        self._base_url = (base_url or settings.model_storage_api_url).rstrip("/")
        self._timeout_seconds = timeout_seconds or settings.license_server_timeout_seconds

    async def _request(
        self, method: str, path: str, *, json: dict | None = None
    ) -> tuple[httpx.Response, str | None]:
        license_key = await self._read_license_key()
        headers = {"Authorization": f"Bearer {license_key}"} if license_key else {}
        try:
            response = await self._client.request(
                method,
                f"{self._base_url}{path}",
                json=json,
                headers=headers,
                timeout=self._timeout_seconds,
            )
        except httpx.HTTPError as error:
            raise IpLocationLookupError(
                "The control plane cannot reach the license server "
                f"({type(error).__name__}: {redact_text(str(error))}). Locations are looked "
                "up again once the control plane can reach the internet; check its outbound "
                "network access."
            ) from error
        return response, license_key

    async def look_up_locations(self, addresses: list[str]) -> list[AddressLocation]:
        """Each address's location, or the reason there is none, in the given order.

        ``subject`` sentences are written by the caller; the reason answered here names
        the address only. Raises ``IpLocationLookupError`` when the license server did not
        answer."""
        if not addresses:
            return []
        if len(addresses) > MAX_ADDRESSES_PER_REQUEST:
            raise ValueError(
                f"{len(addresses)} addresses given; the license server answers at most "
                f"{MAX_ADDRESSES_PER_REQUEST} per request"
            )
        response, license_key = await self._request(
            "POST", _ADDRESS_LOCATIONS_PATH, json={"addresses": addresses}
        )
        if response.status_code != httpx.codes.OK:
            raise _error_for_status(response, license_key)
        try:
            answer = LicenseServerAddressLocations.model_validate_json(response.content)
        except ValidationError as error:
            raise IpLocationLookupError(
                "The license server answered the location lookup in a form the control plane "
                f"does not read ({error.error_count()} problems: "
                f"{_response_detail(response, license_key)}). Send this error report to "
                "support."
            ) from error
        if [entry.address for entry in answer.address_locations] != addresses:
            raise IpLocationLookupError(
                "The license server answered the location lookup for other addresses than "
                f"it was asked for ({len(answer.address_locations)} answers for "
                f"{len(addresses)} addresses). Send this error report to support."
            )
        results: list[AddressLocation] = []
        for entry in answer.address_locations:
            if (entry.location is None) == (entry.no_location_reason is None):
                raise IpLocationLookupError(
                    "The license server answered the location lookup for "
                    f"{entry.address} with both a location and a reason, or with neither. "
                    "Send this error report to support."
                )
            results.append(
                AddressLocation(
                    address=entry.address,
                    location=entry.location,
                    no_location_reason=entry.no_location_reason,
                )
            )
        return results

    async def observe_source_address(self) -> str:
        """This machine's public address, as the license server sees it.

        Raises ``IpLocationLookupError`` when there is none to record: no answer, or an
        address that is not public (the license server saw a proxy of ours)."""
        response, license_key = await self._request("GET", _SOURCE_ADDRESS_PATH)
        if response.status_code != httpx.codes.OK:
            raise IpLocationLookupError(
                "The license server did not answer which public address it sees for this "
                f"control-plane machine (HTTP {response.status_code}: "
                f"{_response_detail(response, license_key)}). The control plane asks again "
                "on its own."
            )
        try:
            source_address = LicenseServerSourceAddress.model_validate_json(
                response.content
            ).source_address
        except ValidationError as error:
            raise IpLocationLookupError(
                "The license server answered which public address it sees in a form the "
                f"control plane does not read ({error.error_count()} problems: "
                f"{_response_detail(response, license_key)}). Send this error report to "
                "support."
            ) from error
        if not is_public_address(source_address):
            raise IpLocationLookupError(
                f"The license server saw the address {source_address} for this control-plane "
                "machine, which is not a public address: its traffic passes a proxy of this "
                "network. The machine is shown without a location until a public address "
                "is known."
            )
        return source_address


def _due(row: InferenceNodeRow | ControlPlaneNodeRow, now: datetime) -> bool:
    """Whether the row's public address must be looked up."""
    if row.observed_public_address is None:
        return False
    if row.ip_location_address != row.observed_public_address:
        return True
    looked_up_at = as_utc(row.ip_location_looked_up_at)
    if looked_up_at is None:
        # Looked up before and failed: the streak's retry is due every interval.
        return True
    return now - looked_up_at >= IP_LOCATION_VALIDITY


class _Machine(BaseModel):
    """One row to look up: its id, which names its table (exactly one is set), its
    address, and its name."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    inference_node_id: uuid.UUID | None = None
    control_plane_node_id: uuid.UUID | None = None
    address: str
    subject: str

    @model_validator(mode="after")
    def _names_one_row(self) -> "_Machine":
        if (self.inference_node_id is None) == (self.control_plane_node_id is None):
            raise ValueError("exactly one of inference_node_id and control_plane_node_id is set")
        return self


def _subject_of_inference_node(row: InferenceNodeRow) -> str:
    return f"inference node {row.display_name}"


def _subject_of_control_plane_node(row: ControlPlaneNodeRow) -> str:
    return f"control-plane machine {row.hostname}"


class IpLocationLookup:
    """One process's lookup: the streak it is in, so a streak writes one report."""

    def __init__(
        self,
        session_factory: async_sessionmaker[AsyncSession],
        location_client: LicenseServerLocationClient,
        *,
        clock: Callable[[], datetime] = lambda: datetime.now(UTC),
    ) -> None:
        self._session_factory = session_factory
        self._location_client = location_client
        self._clock = clock
        self._failing_report_id: str | None = None
        self._public_address_report_id: str | None = None
        #: The monotonic time before which the license server asked not to be asked.
        self._wait_until: float = 0.0

    async def _machines_due(self) -> list[_Machine]:
        now = self._clock()
        machines: list[_Machine] = []
        async with self._session_factory() as session:
            for inference_node in (
                await session.scalars(
                    select(InferenceNodeRow).where(
                        InferenceNodeRow.observed_public_address.is_not(None),
                        InferenceNodeRow.administrative_state != "removed",
                    )
                )
            ).all():
                if _due(inference_node, now):
                    machines.append(
                        _Machine(
                            inference_node_id=inference_node.inference_node_id,
                            address=str(inference_node.observed_public_address),
                            subject=_subject_of_inference_node(inference_node),
                        )
                    )
            for control_plane_node in (
                await session.scalars(
                    select(ControlPlaneNodeRow).where(
                        ControlPlaneNodeRow.observed_public_address.is_not(None)
                    )
                )
            ).all():
                if _due(control_plane_node, now):
                    machines.append(
                        _Machine(
                            control_plane_node_id=control_plane_node.control_plane_node_id,
                            address=str(control_plane_node.observed_public_address),
                            subject=_subject_of_control_plane_node(control_plane_node),
                        )
                    )
        return machines

    async def _write(self, machine: _Machine, values: dict) -> None:
        """Write one machine's answer, only while its public address is still the one
        the answer was for."""
        if machine.inference_node_id is not None:
            statement = update(InferenceNodeRow).where(
                InferenceNodeRow.inference_node_id == machine.inference_node_id,
                InferenceNodeRow.observed_public_address == machine.address,
            )
        else:
            statement = update(ControlPlaneNodeRow).where(
                ControlPlaneNodeRow.control_plane_node_id == machine.control_plane_node_id,
                ControlPlaneNodeRow.observed_public_address == machine.address,
            )
        async with self._session_factory() as session:
            await session.execute(statement.values(**values))
            await session.commit()

    async def run_once(self) -> str | None:
        """Look up every machine that is due; return the id of the report written when a
        failing streak began."""
        if time.monotonic() < self._wait_until:
            return None
        machines = await self._machines_due()
        for start in range(0, len(machines), MAX_ADDRESSES_PER_REQUEST):
            batch = machines[start : start + MAX_ADDRESSES_PER_REQUEST]
            try:
                answers = await self._location_client.look_up_locations(
                    [machine.address for machine in batch]
                )
            except IpLocationLookupError as error:
                return await self._fail(batch, error)
            now = self._clock()
            for machine, answer in zip(batch, answers, strict=True):
                if answer.location is not None:
                    await self._write(
                        machine,
                        {
                            "ip_location_address": machine.address,
                            "ip_location_latitude": answer.location.latitude,
                            "ip_location_longitude": answer.location.longitude,
                            "ip_location_city": answer.location.city,
                            "ip_location_country_code": answer.location.country_code,
                            "ip_location_looked_up_at": now,
                            "ip_location_unavailable_reason": None,
                            "ip_location_error_report_id": None,
                        },
                    )
                    continue
                code: NoLocationCode = answer.no_location_reason  # type: ignore[assignment]
                await self._write(
                    machine,
                    {
                        "ip_location_address": machine.address,
                        "ip_location_latitude": None,
                        "ip_location_longitude": None,
                        "ip_location_city": None,
                        "ip_location_country_code": None,
                        "ip_location_looked_up_at": now,
                        "ip_location_unavailable_reason": no_location_sentence(
                            code, machine.subject
                        ),
                        "ip_location_error_report_id": None,
                    },
                )
        if self._failing_report_id is not None:
            logger.info(
                "Machine locations are looked up again (the failure was error report %s)",
                self._failing_report_id,
            )
            self._failing_report_id = None
        return None

    async def _fail(self, batch: list[_Machine], error: IpLocationLookupError) -> str | None:
        written: str | None = None
        if error.retry_after_seconds is not None:
            self._wait_until = time.monotonic() + error.retry_after_seconds
        if self._failing_report_id is None:
            logger.error("Machine locations could not be looked up: %s", error.message)
            self._failing_report_id = await record_error_report(
                domain="locations",
                operation="IP location lookup",
                error=ErrorDetailView(
                    code=IP_LOCATION_LOOKUP_FAILED_CODE,
                    message=error.message,
                    retryable=not error.license_key_refused,
                    context={
                        "license_server_url": settings.model_storage_api_url,
                        "addresses_asked": str(len(batch)),
                    },
                ),
                exception=error,
                involved_object_ids={},
                request_capture=None,
                authenticated_user_id=None,
                client_ip=None,
            )
            written = self._failing_report_id
        for machine in batch:
            # The address is not recorded as looked up, so the next round asks again.
            await self._write(
                machine,
                {
                    "ip_location_address": None,
                    "ip_location_looked_up_at": None,
                    "ip_location_latitude": None,
                    "ip_location_longitude": None,
                    "ip_location_city": None,
                    "ip_location_country_code": None,
                    "ip_location_unavailable_reason": error.message,
                    "ip_location_error_report_id": self._failing_report_id,
                },
            )
        return written

    async def observe_public_address(self) -> str | None:
        """Ask for this machine's public address and store it on its row; return the id of
        the report written when a failing streak began."""
        control_plane_node_id = settings.control_plane_node_id
        try:
            source_address = await self._location_client.observe_source_address()
        except IpLocationLookupError as error:
            if self._public_address_report_id is not None:
                return None
            logger.error(
                "The public address of this control-plane machine could not be learned: %s",
                error.message,
            )
            self._public_address_report_id = await record_error_report(
                domain="locations",
                operation="control-plane machine public address",
                error=ErrorDetailView(
                    code=PUBLIC_ADDRESS_LOOKUP_FAILED_CODE,
                    message=error.message,
                    retryable=True,
                    context={"license_server_url": settings.model_storage_api_url},
                ),
                exception=error,
                involved_object_ids={"control_plane_node_id": str(control_plane_node_id)},
                request_capture=None,
                authenticated_user_id=None,
                client_ip=None,
            )
            async with self._session_factory() as session:
                await session.execute(
                    update(ControlPlaneNodeRow)
                    .where(
                        ControlPlaneNodeRow.control_plane_node_id == control_plane_node_id,
                        or_(
                            ControlPlaneNodeRow.observed_public_address.is_(None),
                            ControlPlaneNodeRow.ip_location_latitude.is_(None),
                        ),
                    )
                    .values(
                        ip_location_unavailable_reason=error.message,
                        ip_location_error_report_id=self._public_address_report_id,
                    )
                )
                await session.commit()
            return self._public_address_report_id
        if self._public_address_report_id is not None:
            logger.info(
                "The public address of this control-plane machine is known again (the "
                "failure was error report %s)",
                self._public_address_report_id,
            )
            self._public_address_report_id = None
        async with self._session_factory() as session:
            await session.execute(
                update(ControlPlaneNodeRow)
                .where(ControlPlaneNodeRow.control_plane_node_id == control_plane_node_id)
                .values(
                    observed_public_address=source_address,
                    observed_public_address_observed_at=self._clock(),
                )
            )
            await session.commit()
        return None


class RequesterLocationCache:
    """The requester's location, kept in this process's memory for one hour per address.

    Never stored: losing it costs one more lookup."""

    def __init__(
        self,
        location_client: LicenseServerLocationClient,
        *,
        monotonic: Callable[[], float] = time.monotonic,
    ) -> None:
        self._location_client = location_client
        self._monotonic = monotonic
        self._answers: dict[str, tuple[float, AddressLocation, datetime]] = {}

    async def location_of(self, address: str) -> tuple[AddressLocation, datetime]:
        """The address's answer and when it was looked up. Raises
        ``IpLocationLookupError`` when the license server did not answer."""
        now = self._monotonic()
        cached = self._answers.get(address)
        if cached is not None and now - cached[0] < REQUESTER_LOCATION_TTL_SECONDS:
            return cached[1], cached[2]
        for stale in [key for key, value in self._answers.items() if now - value[0] >= REQUESTER_LOCATION_TTL_SECONDS]:
            del self._answers[stale]
        (answer,) = await self._location_client.look_up_locations([address])
        looked_up_at = datetime.now(UTC)
        self._answers[address] = (now, answer, looked_up_at)
        return answer, looked_up_at


async def _run_forever(lookup: IpLocationLookup) -> None:
    last_public_address_check = float("-inf")
    while True:
        if time.monotonic() - last_public_address_check >= PUBLIC_ADDRESS_INTERVAL_SECONDS:
            last_public_address_check = time.monotonic()
            try:
                await lookup.observe_public_address()
            except Exception as error:  # noqa: BLE001 -- last-resort cycle guard, reason kept
                logger.exception(
                    "Asking for this control-plane machine's public address failed (%s: %s); "
                    "it is asked again in %.0f seconds",
                    type(error).__name__,
                    error,
                    PUBLIC_ADDRESS_INTERVAL_SECONDS,
                )
        try:
            await lookup.run_once()
        except Exception as error:  # noqa: BLE001 -- last-resort cycle guard, reason kept
            logger.exception(
                "The machine location lookup failed (%s: %s); the next round runs in %.0f "
                "seconds",
                type(error).__name__,
                error,
                IP_LOCATION_LOOKUP_INTERVAL_SECONDS,
            )
        await asyncio.sleep(IP_LOCATION_LOOKUP_INTERVAL_SECONDS)


def license_key_reader(session_factory: async_sessionmaker[AsyncSession]) -> LicenseKeyReader:
    """Read the stored license key, or None, for each call to the license server."""

    async def read() -> str | None:
        async with session_factory() as session:
            return await read_decrypted_license_key(session) or None

    return read


def start_ip_location_lookup(lookup: IpLocationLookup) -> asyncio.Task[None]:
    """Start the periodic lookup as a lifespan task."""
    return asyncio.create_task(_run_forever(lookup), name="ip-location-lookup")
