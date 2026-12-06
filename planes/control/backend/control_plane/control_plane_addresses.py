"""The addresses clients dial on a control-plane machine, derived in one place.

Every control-plane machine publishes two ports through its edge proxy
(docs/architecture/network-requirements.md, R2; planes/control/frontend/edge/nginx.conf):

- the **inference port** (``INFERENCE_PORT``, default 443): the inference API, and
  every inference node connection (joining, the management stream and file transfer,
  the inference API tunnel, metrics writes). The edge proxy terminates TLS for all of
  them, presenting one certificate that names the machine's addresses, and routes
  each request by its path;
- the **control plane port** (``CONTROL_PLANE_PORT``, default 3443): the admin UI, the
  control plane's API and MCP, over HTTPS.

So an inference node needs exactly one fact per machine, its address, and every
connection it opens goes to that address on the inference port. The URLs the control
plane shows are built here from the address and the port, the port omitted when it is
the scheme's default, so nothing anywhere keeps a second copy of an address that could
disagree with the first.
"""

import ipaddress

from fastapi import Request

from control_plane.config import settings

#: The port HTTPS clients dial when a URL names none.
HTTPS_DEFAULT_PORT = 443


def _bracketed(host: str) -> str:
    """An IPv6 address in brackets, as a URL or ``host:port`` needs it."""
    try:
        if isinstance(ipaddress.ip_address(host), ipaddress.IPv6Address):
            return f"[{host}]"
    except ValueError:
        return host
    return host


def host_with_port(host: str, port: int) -> str:
    """``host`` with ``:port`` appended unless it is the HTTPS default, IPv6 bracketed:
    what an install command, a URL's authority, and a browser's address bar take."""
    if port == HTTPS_DEFAULT_PORT:
        return _bracketed(host)
    return f"{_bracketed(host)}:{port}"


def inference_port_address(host: str) -> str:
    """The address an inference node dials for every connection to this machine:
    ``host``, with the inference port only when it is not 443."""
    return host_with_port(host, settings.inference_port)


def inference_api_base_url(host: str) -> str:
    """The inference API's base URL for a client on the inference port: the API owns
    the whole site, so its paths (``/v1/...``) are appended to this."""
    return f"https://{inference_port_address(host)}"


def control_plane_ui_url(host: str) -> str:
    """The admin UI on the control plane port."""
    return f"https://{host_with_port(host, settings.control_plane_port)}"


def caller_origin_headers(host: str | None, scheme: str | None) -> dict[str, str]:
    """The headers that carry a caller's own address into a route call the control
    plane makes for that caller in process (an MCP tool call, the DevOps agent's tool
    call): ``Host`` and ``X-Forwarded-Proto`` as the edge proxy sets them, so
    ``browser_origin_url`` in the route answers the address the caller reached the
    control plane at, never the in-process client's own. Without a host, none: the
    route then answers no address, never a guessed one."""
    if not host:
        return {}
    headers = {"Host": host}
    if scheme:
        headers["X-Forwarded-Proto"] = scheme.split(",")[0].strip().lower()
    return headers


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
