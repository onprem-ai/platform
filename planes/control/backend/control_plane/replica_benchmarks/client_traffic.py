"""Whether clients use a replica: the requests the API gateway answered from it lately.

A replica the API gateway can route to is not yet a replica that serves clients: a test
service nobody calls is routable too. What counts is traffic, read from the API gateway's
own request counter (``onprem_ai_api_gateway_requests_total``) for the one replica,
without the requests the control plane sends itself with its service keys (the smoke
test, the playground, the capability tests, the DevOps agent). A request counts when it
ends.
"""

from datetime import UTC, datetime
from typing import Any

import httpx
from pydantic import BaseModel, ConfigDict

from control_plane.service_api_keys import SERVICE_API_KEYS, service_api_key_name
from control_plane.victoria_metrics import VictoriaMetricsQueries

#: How far back a request still says that clients use the replica.
CLIENT_TRAFFIC_WINDOW_MINUTES = 15


class ClientTraffic(BaseModel):
    """The client requests a replica answered within the window."""

    model_config = ConfigDict(extra="forbid", strict=True)

    requests: int
    #: When the counter last moved; None when no request ended, or the store cannot say.
    last_request_at: datetime | None


class ClientTrafficUnreadable(Exception):
    """The metrics store did not answer; the message is its complete reason."""


def _value_of(result: list[dict[str, Any]]) -> float | None:
    return float(result[0]["value"][1]) if result else None


async def recent_client_traffic(
    queries: VictoriaMetricsQueries | None, inference_service_replica_id: str
) -> ClientTraffic:
    """The replica's client requests of the last ``CLIENT_TRAFFIC_WINDOW_MINUTES``.

    Raises ``ClientTrafficUnreadable`` when it cannot be known: no answer is never read
    as no traffic."""
    if queries is None:
        raise ClientTrafficUnreadable("this control plane has no metrics store configured")
    # Names of lowercase letters and hyphens: nothing in them needs escaping.
    own_keys = "|".join(service_api_key_name(service) for service in SERVICE_API_KEYS)
    series = (
        "onprem_ai_api_gateway_requests_total{"
        f'inference_service_replica_id="{inference_service_replica_id}",'
        f'api_gateway_key_name!~"{own_keys}"}}[{CLIENT_TRAFFIC_WINDOW_MINUTES}m]'
    )
    try:
        requests = _value_of(await queries.instant_query(f"sum(increase({series}))"))
        last = _value_of(await queries.instant_query(f"max(tlast_change_over_time({series}))"))
    except (RuntimeError, httpx.HTTPError) as error:
        raise ClientTrafficUnreadable(f"{type(error).__name__}: {error}") from error
    return ClientTraffic(
        requests=round(requests or 0),
        last_request_at=datetime.fromtimestamp(last, tz=UTC) if last else None,
    )
