"""The operator's outbound proxy as this control-plane backend instance's own environment
holds it: the forward proxy, and the destinations reached without it. Read by the
Configuration page, the connection checks and the Add Inference Node command, so all of
them name the proxy the control plane itself uses.
"""

import re
import shlex
from urllib.request import getproxies

from pydantic import BaseModel, ConfigDict, Field

from control_plane.redaction import REDACTED, redact_text

#: The names the release's compose file always adds to NO_PROXY beside the operator's
#: exceptions (``x-outbound-proxy-environment`` in planes/control/deploy/
#: compose.template.yaml): the loopback addresses and every service of the stack, so
#: no library the control plane does not build itself sends the stack's internal
#: traffic to the operator's proxy. They are stripped here, so the operator sees their
#: own list. A service that joins the compose file joins that list there and here; the
#: test pins the two together.
ALWAYS_ADDED_NO_PROXY_NAMES = frozenset(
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
        "edge-node-connect-port",
        "edge-previous-node-connect-port",
        "edge-api-http-port",
        "edge-previous-admin-port",
    }
)


class OperatorProxySettings(BaseModel):
    """The operator's proxy settings. The addresses may carry the proxy's sign-in: never
    show one, log one or answer one without ``redacted_proxy_address`` or
    ``proxy_address_to_complete``."""

    model_config = ConfigDict(extra="forbid", frozen=True)

    #: The proxy of every HTTPS connection; None when they go directly.
    proxy_url: str | None = Field(repr=False)
    #: The proxy of the plain HTTP connections; None when they go directly.
    plain_http_proxy_url: str | None = Field(repr=False)
    #: The destinations reached without the proxy, the operator's own entries only.
    proxy_exceptions: list[str]


def operator_proxy_settings() -> OperatorProxySettings:
    """The operator's proxy settings, from the environment this process's outbound clients
    read (``getproxies``, what httpx's trust_env reads; the compose file sets the
    variables from the values onprem-ai-ctl saved). ``ALL_PROXY`` counts for a kind of
    connection without a proxy of its own, as in those clients. The names the compose
    file always adds to the exceptions are stripped. Bounded in-memory work."""
    proxies = getproxies()
    return OperatorProxySettings(
        proxy_url=proxies.get("https") or proxies.get("all") or None,
        plain_http_proxy_url=proxies.get("http") or proxies.get("all") or None,
        proxy_exceptions=[
            entry.strip()
            for entry in proxies.get("no", "").split(",")
            if entry.strip() and entry.strip() not in ALWAYS_ADDED_NO_PROXY_NAMES
        ],
    )


_SCHEME = re.compile(r"[a-z][a-z0-9+.-]*://", re.IGNORECASE)


def redacted_proxy_address(proxy_url: str) -> str:
    """The proxy address with its user name and password replaced by [REDACTED]
    (issue #348, decision E3), as onprem-ai-ctl does it. Bounded in-memory work."""
    scheme, sign_in, host = _parts_of(proxy_url)
    return f"{scheme}{REDACTED}@{host}" if sign_in else redact_text(proxy_url)


def _parts_of(proxy_url: str) -> tuple[str, str, str]:
    """An address's scheme with its ``://``, its sign-in and the rest; empty for a part it
    has not. The sign-in is everything up to the last @: a password that nobody encoded can
    hold a slash, a space or an @, so the address may not parse as a URL."""
    before, _, host = proxy_url.rpartition("@")
    scheme = _SCHEME.match(before)
    start = scheme.end() if scheme is not None else 0
    return before[:start], before[start:], host


#: What stands in a shown command where the proxy's sign-in belongs. The angle brackets are
#: refused in an address, so a command pasted without replacing them never saves them.
PROXY_SIGN_IN_PLACEHOLDER = "<user>:<password>"


def proxy_address_to_complete(proxy_url: str) -> str:
    """The proxy address for a command a person completes: the sign-in, when the address
    has one, replaced by ``PROXY_SIGN_IN_PLACEHOLDER``."""
    scheme, sign_in, host = _parts_of(proxy_url)
    return f"{scheme}{PROXY_SIGN_IN_PLACEHOLDER}@{host}" if sign_in else proxy_url


def through_the_outbound_proxy(command: str, proxy: OperatorProxySettings) -> str | None:
    """``command`` for a machine that reaches the internet through the same proxy as this
    control plane: a first line that exports the proxy to the shell, so ``curl`` and the
    installer it starts both use it. None when this control plane has no proxy. Every
    value is shell-quoted: the command is pasted into a shell."""
    if proxy.proxy_url is None:
        return None
    variables = [f"HTTPS_PROXY={shlex.quote(proxy_address_to_complete(proxy.proxy_url))}"]
    if proxy.plain_http_proxy_url is not None:
        variables.append(
            f"HTTP_PROXY={shlex.quote(proxy_address_to_complete(proxy.plain_http_proxy_url))}"
        )
    if proxy.proxy_exceptions:
        variables.append(f"NO_PROXY={shlex.quote(','.join(proxy.proxy_exceptions))}")
    return f"export {' '.join(variables)}\n{command}"
