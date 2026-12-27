"""The operator's outbound proxy as this control-plane backend instance's own environment
holds it: the forward proxy, and the destinations reached without it. Read by the
Configuration page, the connection checks and the Add Inference Node command, so all of
them name the proxy the control plane itself uses.
"""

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


def redacted_proxy_address(proxy_url: str) -> str:
    """The proxy address with its user name and password replaced by [REDACTED]
    (issue #348, decision E3): the control plane's one redactor replaces the user
    information of any URL. An address without a scheme has everything before its
    last @ as its sign-in, the way onprem-ai-ctl reads it, and the redactor sees no
    URL there, so it is replaced here. Bounded in-memory work."""
    if "://" not in proxy_url:
        at = proxy_url.rfind("@")
        return f"{REDACTED}@{proxy_url[at + 1 :]}" if at >= 0 else proxy_url
    return redact_text(proxy_url)


#: What stands in a shown command where the proxy's sign-in belongs. The angle brackets are
#: refused in an address, so a command pasted without replacing them never saves them.
PROXY_SIGN_IN_PLACEHOLDER = "<user>:<password>"


def proxy_address_to_complete(proxy_url: str) -> str:
    """The proxy address for a command a person completes: the sign-in, when the address
    has one, replaced by ``PROXY_SIGN_IN_PLACEHOLDER``."""
    scheme, separator, rest = proxy_url.rpartition("://")
    at = rest.rfind("@")
    if at < 0:
        return proxy_url
    return f"{scheme}{separator}{PROXY_SIGN_IN_PLACEHOLDER}@{rest[at + 1 :]}"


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
