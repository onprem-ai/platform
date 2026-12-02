"""License-server validation for control-plane license keys."""

import re

import httpx
from fastapi import Request
from pydantic import BaseModel, ConfigDict, Field, ValidationError

from control_plane.config import settings
from control_plane.outbound_http import AsyncHttpClient, certificate_failure_layout
from control_plane.smoke_test_failures import operator_message

_LICENSE_KEY_PATTERN = re.compile(r"^ONPRM(?:-[A-Z0-9]{5}){5}$")
_MAX_ERROR_DETAIL_LENGTH = 500


class PackageRegistryCredentials(BaseModel):
    model_config = ConfigDict(extra="ignore", strict=True)

    username: str = Field(min_length=1)
    password: str = Field(min_length=1)


class PackageRegistryEntitlement(BaseModel):
    model_config = ConfigDict(extra="ignore", strict=True)

    host: str = Field(min_length=1)
    repository: str = Field(min_length=1)
    credentials: PackageRegistryCredentials


class Entitlement(BaseModel):
    model_config = ConfigDict(extra="ignore", strict=True)

    package_registry: PackageRegistryEntitlement


class LicenseValidationError(Exception):
    """A safe, operator-facing license validation failure."""

    def __init__(self, message: str, *, status_code: int) -> None:
        super().__init__(message)
        self.status_code = status_code


class LicenseValidationClient:
    """Validate license keys using one reusable asynchronous HTTP connection pool.

    The license server is a destination outside the machine, so the caller (main.py's
    lifespan) builds the client with ``external_http_client``
    (control_plane.outbound_http): TLS is verified with the system trust store plus
    every certificate authority in trusted-certificate-authorities/, and the operator's
    proxy is taken from the environment. The client this holds is closed by ``aclose``.
    """

    def __init__(
        self,
        http_client: AsyncHttpClient,
        *,
        entitlement_url: str | None = None,
    ) -> None:
        self._http_client = http_client
        self._entitlement_url = entitlement_url or settings.license_server_entitlement_url

    async def aclose(self) -> None:
        await self._http_client.aclose()

    async def validate(self, license_key: str) -> None:
        try:
            response = await self._http_client.get(
                self._entitlement_url,
                headers={"Authorization": f"Bearer {license_key}"},
            )
        except httpx.RequestError as exc:
            # A certificate this control plane does not trust is the one connection
            # failure an operator fixes on the control plane's machine (issue #350,
            # decision C7): the message is the operator layout -- the certificate
            # failure's Cause lines and Fix steps under this failure's first line,
            # the original error text kept as the last Cause line. Every other
            # connection failure keeps the message it always had.
            certificate_failure = certificate_failure_layout(exc, "The license server")
            if certificate_failure is not None:
                message = operator_message(
                    "Cannot reach the license server.",
                    [
                        certificate_failure.what,
                        *certificate_failure.cause,
                        f"({type(exc).__name__}: {exc})",
                    ],
                    certificate_failure.fix,
                )
            else:
                message = (
                    "Cannot reach the license server; check internet connectivity "
                    f"({type(exc).__name__}: {exc})"
                )
            raise LicenseValidationError(message, status_code=502) from exc

        if response.status_code == 200:
            try:
                Entitlement.model_validate(response.json())
            except (ValueError, ValidationError) as exc:
                raise LicenseValidationError(
                    "License server returned an invalid entitlement response "
                    f"({type(exc).__name__}); the license key was not stored",
                    status_code=502,
                ) from exc
            return

        response_detail = _safe_error_detail(response, license_key)
        if response.status_code in {400, 401, 403}:
            raise LicenseValidationError(
                f"License key was rejected by the license server (HTTP {response.status_code})"
                f"{response_detail}",
                status_code=422,
            )
        raise LicenseValidationError(
            f"License server validation failed (HTTP {response.status_code}){response_detail}",
            status_code=502,
        )


def validate_license_key_format(license_key: str) -> None:
    if not _LICENSE_KEY_PATTERN.fullmatch(license_key):
        raise LicenseValidationError(
            "License key must match ONPRM-XXXXX-XXXXX-XXXXX-XXXXX-XXXXX "
            "using uppercase letters and numbers",
            status_code=422,
        )


def _safe_error_detail(response: httpx.Response, license_key: str) -> str:
    """Return bounded server detail without reflecting credentials."""
    try:
        payload = response.json()
        if isinstance(payload, dict):
            detail = next(
                (
                    value
                    for key in ("detail", "error", "message")
                    if isinstance((value := payload.get(key)), str)
                ),
                "",
            )
        else:
            detail = ""
    except ValueError:
        detail = response.text

    detail = detail.strip()[:_MAX_ERROR_DETAIL_LENGTH]
    if not detail:
        return ""
    detail = detail.replace(license_key, "[REDACTED]")
    detail = re.sub(r"(?i)bearer\s+[^\s,;]+", "Bearer [REDACTED]", detail)
    return f": {detail}"


def get_license_validation_client(request: Request) -> LicenseValidationClient:
    client = getattr(request.app.state, "license_validation_client", None)
    if not isinstance(client, LicenseValidationClient):
        raise RuntimeError("License validation client is not initialized")
    return client
