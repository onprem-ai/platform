"""The lowest TLS version the edge proxy accepts, one setting per port.

Each of the edge's two ports (the inference port and the control plane port) accepts
TLS 1.2 and 1.3, or TLS 1.3 only. The default is TLS 1.2, Mozilla's "intermediate"
server profile: reverse proxies, older SDKs and corporate middleboxes that cannot speak
TLS 1.3 then connect, while every client that can (browsers, curl, inference nodes)
still negotiates TLS 1.3 with the hybrid post-quantum key exchange, and TLS 1.3's
downgrade protection keeps it there. TLS 1.2 is limited to forward-secret AEAD suites.
Inference nodes refuse anything below TLS 1.3 themselves, whatever this says.

The value is the operator's (Configuration, Security; ``control_plane_settings``), or
the deployment's when ``MINIMUM_TLS_VERSION_INFERENCE_PORT`` or
``MINIMUM_TLS_VERSION_CONTROL_PLANE_PORT`` is set: then it applies instead and the page
shows it read-only. The certificate writer renders it into ``edge-tls-policy-*.conf``
beside the certificates, and the edge proxy reloads like it does for a new certificate.
"""

from typing import Literal

from pydantic import BaseModel, ConfigDict
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.config import settings
from control_plane.edge_tls_policy_conf import (
    TLS_1_2_CIPHERS,
    MinimumTlsVersion,
    edge_tls_policy_conf,
)
from control_plane.models import ControlPlaneSettingsRow

MinimumTlsVersionSource = Literal["default", "stored", "deployment"]
EdgePort = Literal["inference_port", "control_plane_port"]

#: The minimum when neither the operator nor the deployment chose one.
DEFAULT_MINIMUM_TLS_VERSION: MinimumTlsVersion = "1.2"

#: The two ports, in the order the page shows them.
EDGE_PORTS: tuple[EdgePort, ...] = ("inference_port", "control_plane_port")

#: The deployment's variable for each port.
DEPLOYMENT_VARIABLE: dict[EdgePort, str] = {
    "inference_port": "MINIMUM_TLS_VERSION_INFERENCE_PORT",
    "control_plane_port": "MINIMUM_TLS_VERSION_CONTROL_PLANE_PORT",
}

#: The file the edge proxy includes in each port's server block (edge/nginx.conf).
POLICY_FILE: dict[EdgePort, str] = {
    "inference_port": "edge-tls-policy-inference-port.conf",
    "control_plane_port": "edge-tls-policy-control-plane-port.conf",
}

class PortMinimumTlsVersion(BaseModel):
    """The minimum in effect on one port, and where it comes from."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    port: EdgePort
    minimum_tls_version: MinimumTlsVersion
    #: ``default`` (nothing chosen), ``stored`` (Configuration page) or ``deployment``
    #: (the port's variable; the page cannot change it).
    source: MinimumTlsVersionSource
    #: The value stored on the Configuration page; None means the default applies.
    stored_minimum_tls_version: MinimumTlsVersion | None
    #: The deployment's variable for this port, named on the page when it is the source.
    deployment_variable: str


def _deployment_value(port: EdgePort) -> MinimumTlsVersion | None:
    if port == "inference_port":
        return settings.minimum_tls_version_inference_port
    return settings.minimum_tls_version_control_plane_port


def _stored_value(
    control_plane_settings: ControlPlaneSettingsRow | None, port: EdgePort
) -> MinimumTlsVersion | None:
    if control_plane_settings is None:
        return None
    value = (
        control_plane_settings.inference_port_minimum_tls_version
        if port == "inference_port"
        else control_plane_settings.control_plane_port_minimum_tls_version
    )
    if value is None:
        return None
    if value == "1.2":
        return "1.2"
    if value == "1.3":
        return "1.3"
    # The database's check constraint refuses anything else; a value here means the
    # constraint is missing, which is a defect, not an operator's choice.
    raise RuntimeError(
        f"control_plane_settings holds {value!r} as the {port} minimum TLS version, "
        "which is neither 1.2 nor 1.3; the database's check constraint should have "
        "refused it"
    )


def effective_minimum_tls_version(
    control_plane_settings: ControlPlaneSettingsRow | None, port: EdgePort
) -> PortMinimumTlsVersion:
    """The minimum in effect on ``port``: the deployment's, else the stored one, else
    the default."""
    stored = _stored_value(control_plane_settings, port)
    deployment = _deployment_value(port)
    if deployment is not None:
        version, source = deployment, "deployment"
    elif stored is not None:
        version, source = stored, "stored"
    else:
        version, source = DEFAULT_MINIMUM_TLS_VERSION, "default"
    return PortMinimumTlsVersion(
        port=port,
        minimum_tls_version=version,
        source=source,
        stored_minimum_tls_version=stored,
        deployment_variable=DEPLOYMENT_VARIABLE[port],
    )


async def read_minimum_tls_versions(
    database_session: AsyncSession,
) -> list[PortMinimumTlsVersion]:
    """The minimum in effect on both ports, in page order."""
    control_plane_settings = await database_session.get(ControlPlaneSettingsRow, 1)
    return [effective_minimum_tls_version(control_plane_settings, port) for port in EDGE_PORTS]


__all__ = [
    "DEFAULT_MINIMUM_TLS_VERSION",
    "DEPLOYMENT_VARIABLE",
    "EDGE_PORTS",
    "POLICY_FILE",
    "TLS_1_2_CIPHERS",
    "EdgePort",
    "MinimumTlsVersion",
    "MinimumTlsVersionSource",
    "PortMinimumTlsVersion",
    "edge_tls_policy_conf",
    "effective_minimum_tls_version",
    "read_minimum_tls_versions",
]
