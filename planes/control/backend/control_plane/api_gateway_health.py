"""Whether the API gateway answers, asked by the control plane itself.

The LAN URL detection needs one fact besides the address the page was opened on: that
the API gateway runs. The control plane asks the gateway's ``/healthz`` over the
deployment's internal network (``API_GATEWAY_HTTP_URL``), not the browser: a browser
cannot reach the inference port on a machine whose root certificate it does not trust,
and a background check cannot ask the operator to accept a certificate warning. The
inference port is served by the same edge proxy as the page the operator already
reached, so the page's own address on that port is the LAN URL.
"""

import httpx
from fastapi import Request

from control_plane.config import settings
from control_plane.outbound_http import AsyncHttpClient

#: How long the gateway may take to answer before it counts as not running.
API_GATEWAY_HEALTH_TIMEOUT_SECONDS = 2.5


def get_api_gateway_health_client(request: Request) -> AsyncHttpClient:
    """The process's one client for asking the API gateway's health (main.py's
    lifespan creates it and closes it)."""
    return request.app.state.api_gateway_health_client


async def api_gateway_not_running_reason(client: AsyncHttpClient) -> str | None:
    """None when the API gateway answers ``{"status": "ok"}``; otherwise why it does
    not, in operator terms, with the complete underlying detail."""
    url = f"{settings.api_gateway_http_url.rstrip('/')}/healthz"
    try:
        response = await client.get(url, timeout=API_GATEWAY_HEALTH_TIMEOUT_SECONDS)
    except httpx.HTTPError as error:
        return (
            "The API gateway is not answering, so there is no LAN URL to show "
            f"({type(error).__name__}: {error}). Check that the API gateway is running, "
            "then reload this page."
        )
    if response.status_code != httpx.codes.OK:
        return (
            f"The API gateway answered its health check with HTTP {response.status_code} "
            f"({response.text[:300]}), so there is no LAN URL to show. Check that the API "
            "gateway is running, then reload this page."
        )
    try:
        body = response.json()
    except ValueError as error:
        return (
            "The API gateway's health check did not answer JSON "
            f"({type(error).__name__}: {error}), so there is no LAN URL to show. Check "
            "that the API gateway is running, then reload this page."
        )
    if not isinstance(body, dict) or body.get("status") != "ok":
        return (
            f"The API gateway reported that it is not healthy ({str(body)[:300]}), so there "
            "is no LAN URL to show. Check that the API gateway is running, then reload "
            "this page."
        )
    return None
