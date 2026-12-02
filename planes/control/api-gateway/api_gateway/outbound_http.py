"""The one builder of an outbound HTTP client the API gateway has.

``internal_service_http_client()`` builds the client for the control plane's
own services in the deployment's compose file, which is every destination the
API gateway calls: the transport endpoints that carry the inference nodes'
connections (api_gateway/tunnel.py), the control plane the error reports go to
(api_gateway/error_reports.py, at API_GATEWAY_CONTROL_PLANE_URL on the
internal network), VictoriaMetrics the metrics go to
(api_gateway/gateway_metrics.py, at VICTORIA_METRICS_IMPORT_URL). That traffic
never leaves the machine, so the client ignores the proxy environment entirely
(``trust_env=False``): an operator's proxy cannot capture it, and no operator
has to list the service names in ``NO_PROXY`` (issue #348).

The API gateway has no destination outside the machine, so it has no
``external_http_client()`` like the backend's control_plane/outbound_http.py
(TLS verified with the system trust store, which the image's ``SSL_CERT_FILE``
points at the shared trust bundle, and the operator's proxy taken from the
environment, issue #350). A destination
outside the machine would need that builder; no client this gateway sends
anything on goes there today.

Unlike the backend's builders, this one is a plain synchronous function. Two
of its three call sites construct their client in a synchronous ``__init__``:
``InferenceTunnelRegistry.__init__`` runs at module import, where no event loop
exists yet, and ``VictoriaMetricsPusher.__init__`` runs inside the running
lifespan, where no ``await`` can reach it; the third, the error reports
outbox's lazy ``_client_of``, can call either shape. The builder also has no
work to offload: the backend's builders are ``async def`` because
``external_http_client()`` reads the trusted folder and loads the operator's
certificates into the SSL context through ``asyncio.to_thread``, and this
builder does none of that. Building the client does read one small, local,
fixed CA file: certifi's bundle, which ``httpx.AsyncClient`` loads into the
default transport's SSL context at construction, unless the caller injects a
``transport`` of its own. That is a bounded read of a file the code ships, not
certificate loading from an operator's folder.

Every other ``httpx.AsyncClient`` option (``timeout``, ``base_url``,
``headers``, ``follow_redirects``, ``limits``, ``transport``, ...) is passed
to the client unchanged. ``verify`` and ``trust_env`` are not: the builder
supplies them itself, so no client's trust or proxy setting can differ from
the rest's, and supplying one is a ``TypeError`` that says which setting the
builder owns and why.
"""

from typing import Any

import httpx

#: The client the builder returns, as a name the rest of the API gateway
#: imports: ruff's TID251 (the banned-api list in pyproject.toml, issue #350)
#: bans every reference to ``httpx.AsyncClient`` outside this module, a type
#: annotation included, so every other module annotates one of these clients
#: with this alias.
type AsyncHttpClient = httpx.AsyncClient

#: Why the builder owns each of the two ``httpx.AsyncClient`` options it
#: refuses, as the message a caller that supplies one receives. A caller that
#: could pass them could give one client a trust or proxy setting every other
#: client does not have.
_OWNED_OPTIONS: dict[str, str] = {
    "verify": (
        "no client of the control plane's own services verifies differently from the rest"
    ),
    "trust_env": (
        "it never sends the control plane's own traffic through the operator's proxy"
    ),
}


def internal_service_http_client(**options: Any) -> AsyncHttpClient:
    """A client for one of the control plane's own services, never through the
    operator's proxy (``trust_env=False``). The module docstring says which
    destinations the API gateway has and why there is no builder for a
    destination outside the machine."""
    for name, reason in _OWNED_OPTIONS.items():
        if name in options:
            raise TypeError(
                f"internal_service_http_client() does not accept {name}=: {reason}. "
                "Remove the argument."
            )
    return httpx.AsyncClient(trust_env=False, **options)
