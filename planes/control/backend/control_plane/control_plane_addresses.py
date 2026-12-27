"""The addresses clients dial on a control-plane machine, derived in one place.

Every control-plane machine publishes two ports through its edge proxy
(docs/architecture/network-requirements.md, R2; planes/control/frontend/edge/nginx.conf):

- the **inference port** (``API_HTTPS_PORT``, default 443): the inference API, and
  every inference node connection (joining, the management stream and file transfer,
  the inference API tunnel, metrics writes). The edge proxy terminates TLS for all of
  them, presenting one certificate that names the machine's addresses, and routes
  each request by its path;
- the **control plane port** (``ADMIN_HTTPS_PORT``, default 3443): the admin UI, the
  control plane's API and MCP, over HTTPS.

So an inference node needs exactly one fact per machine, its address, and every
connection it opens goes to that address on the inference port. The URLs the control
plane shows are built here from a machine's address and its port
(``control_plane.control_plane_address``), the port omitted when it is the scheme's
default, so nothing anywhere keeps a second copy of an address that could disagree with
the first.
"""

import ipaddress
import re

from fastapi import Request

#: The port HTTPS clients dial when a URL names none.
HTTPS_DEFAULT_PORT = 443
#: The same for http:// URLs.
HTTP_DEFAULT_PORT = 80


#: One label of a host name: letters, digits, hyphens and underscores (DNS names no host
#: with one, and local networks do), not starting or ending with a hyphen.
_DNS_LABEL = re.compile(r"^(?!-)[A-Za-z0-9_-]{1,63}(?<!-)$")


def is_hostname_or_ip_address(host: str) -> bool:
    """Whether ``host`` is an IP address or a DNS hostname, and nothing else: the
    install command pastes it into a shell that runs steps as root."""
    try:
        ipaddress.ip_address(host)
    except ValueError:
        pass
    else:
        return True
    labels = host.removesuffix(".").split(".")
    return len(host) <= 253 and all(_DNS_LABEL.match(label) for label in labels)


def _bracketed(host: str) -> str:
    """An IPv6 address in brackets, as a URL or ``host:port`` needs it."""
    try:
        if isinstance(ipaddress.ip_address(host), ipaddress.IPv6Address):
            return f"[{host}]"
    except ValueError:
        return host
    return host


def host_with_port(host: str, port: int, default_port: int = HTTPS_DEFAULT_PORT) -> str:
    """``host`` with ``:port`` appended unless it is the scheme's default (HTTPS), IPv6
    bracketed: what an install command, a URL's authority, and a browser's address bar
    take."""
    if port == default_port:
        return _bracketed(host)
    return f"{_bracketed(host)}:{port}"


def api_url(host: str, api_https_port: int) -> str:
    """The inference API's URL for a client: the API owns the whole site, so its paths
    (``/v1/...``) are appended to this."""
    return f"https://{host_with_port(host, api_https_port)}"


def plain_http_api_url(host: str, api_http_port: int) -> str:
    """The same API without encryption, on the port that API_TLS_MODE=allow-http opens."""
    return f"http://{host_with_port(host, api_http_port, HTTP_DEFAULT_PORT)}"


def admin_url(host: str, admin_https_port: int) -> str:
    """The web UI, which the control plane's API and MCP share the port with."""
    return f"https://{host_with_port(host, admin_https_port)}"


def browser_origin_url(http_request: Request, path: str) -> str | None:
    """``path`` on the origin this request reached the control plane at -- the address
    the operator's own browser already uses -- exactly as it is served (no trailing
    slash added), or None when the request carried no Host header: no guess at an
    address. The scheme is the one the edge proxy states (``X-Forwarded-Proto``), else
    the request's own."""
    host = http_request.headers.get("host")
    if not host:
        return None
    scheme = http_request.headers.get("x-forwarded-proto") or http_request.url.scheme
    return f"{scheme}://{host}{path}"
