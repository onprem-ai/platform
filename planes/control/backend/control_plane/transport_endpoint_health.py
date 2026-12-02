"""Whether the inference node transport endpoint answers, checked by the control plane.

Every inference node connection passes through the inference node transport endpoint
(``planes/control/inference-node-transport-endpoint``): it ends the encrypted connection
inside each node's WebSocket and passes the node's calls on. A refused or failed call is
reported by the inference node that made it, in its own error report. What only the
endpoint itself knows -- that it cannot read its certificate or the trust bundle, or that
it stopped answering -- is this check's: every control-plane backend instance asks the
endpoint's health path on the compose network every ``TRANSPORT_ENDPOINT_HEALTH_INTERVAL_SECONDS``
and writes one error report per streak of failures, naming the endpoint's own reason, so
support has something to see while inference nodes cannot connect. A recovery is logged.

The same check reads the endpoint's inference API tunnel connections
(``/inference-node/v1/tunnel/connections``): for each inference node, the connection it
holds and the last ones that ended, with the requests each carried and failed. A node
whose tunnel requests are failing -- the node stays connected, but the API gateway's
requests to it do not arrive -- gets one error report per streak, with those facts in its
context: the inference node sees nothing wrong, and the API gateway only answers its
clients. A request that succeeds again ends the streak.
"""

import asyncio
import logging

import httpx

from control_plane.config import settings
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports import record_error_report
from control_plane.outbound_http import AsyncHttpClient

logger = logging.getLogger("uvicorn.error")

#: How often each control-plane backend instance asks the endpoint.
TRANSPORT_ENDPOINT_HEALTH_INTERVAL_SECONDS = 30.0

#: How many checks in a row must fail before a report is written: the control plane's
#: containers start together, and the first check of a starting control-plane backend
#: instance may run before the endpoint's container is up; one interval later it is.
TRANSPORT_ENDPOINT_FAILED_CHECKS_BEFORE_REPORT = 2

#: How long the endpoint may take to answer before the check counts as failed.
TRANSPORT_ENDPOINT_HEALTH_TIMEOUT_SECONDS = 5.0

#: The error code of the report written when the endpoint does not answer healthy.
TRANSPORT_ENDPOINT_UNHEALTHY_CODE = "inference-node-transport-endpoint-unhealthy"

#: The error code of the report written when a node's tunnel requests keep failing.
INFERENCE_API_TUNNEL_REQUESTS_FAILING_CODE = "inference-api-tunnel-requests-failing"

#: The health path the endpoint answers (its own ``-health`` check uses it too).
_HEALTH_PATH = "/healthz"

#: The endpoint's read of its inference API tunnel connections
#: (``transport.TunnelFactsPath``).
_TUNNEL_FACTS_PATH = "/inference-node/v1/tunnel/connections"


async def transport_endpoint_unhealthy_reason(client: AsyncHttpClient) -> str | None:
    """None when the endpoint answers its health path with 200; otherwise why not, in
    operator terms, with the endpoint's complete answer."""
    url = f"{settings.inference_node_transport_endpoint_url.rstrip('/')}{_HEALTH_PATH}"
    try:
        response = await client.get(url, timeout=TRANSPORT_ENDPOINT_HEALTH_TIMEOUT_SECONDS)
    except httpx.HTTPError as error:
        return (
            "The control plane's service for inference node connections is not answering "
            f"({type(error).__name__}: {error}), so no inference node can connect. Check that "
            "the control plane's containers are all running (restart the control plane if one "
            "is stopped)."
        )
    if response.status_code != httpx.codes.OK:
        return (
            "The control plane's service for inference node connections reports that it "
            f"cannot accept connections (HTTP {response.status_code}: {response.text[:500]}), "
            "so no inference node can connect. Restart the control plane; if this persists, "
            "contact support with this error report."
        )
    return None


def _failing_connection(node: dict) -> dict | None:
    """The node's tunnel connection whose requests are failing now, or None.

    The current connection when its last requests failed; else, when the node has no
    current connection here, the last one that ended while its requests were failing.
    """
    current = node.get("current")
    if current is not None:
        return current if current.get("failed_in_a_row", 0) > 0 else None
    ended = node.get("ended") or []
    if ended and ended[-1].get("failed_in_a_row", 0) > 0:
        return ended[-1]
    return None


def _tunnel_failure_report(inference_node_id: str, connection: dict, node: dict) -> ErrorDetailView:
    """The report of one node's failing tunnel requests: an operator message, and the
    connection's facts in the context (support reads them, the operator need not)."""
    message = (
        f"Requests to the models on inference node {inference_node_id} are failing: the "
        "node is connected to the control plane, but the requests the control plane sends "
        "to its models do not arrive. The control plane retries, and closes a connection "
        "that cannot carry requests so the node reconnects. If requests keep failing for "
        "more than a minute, restart the inference node from Servers, and send this error "
        "report to support."
    )
    context: dict[str, str] = {
        "inference_node_id": inference_node_id,
        "endpoint": settings.inference_node_transport_endpoint_url,
    }
    for key in (
        "opened_at",
        "requests_sent",
        "requests_failed",
        "requests_in_flight",
        "failed_in_a_row",
        "failing_since",
        "last_succeeded_at",
        "last_failure",
        "takes_requests",
        "unusable_at",
        "unusable",
        "ended_at",
        "ended",
    ):
        if connection.get(key) is not None:
            context[f"connection_{key}"] = str(connection[key])
    for index, ended in enumerate(node.get("ended") or []):
        context[f"ended_connection_{index}"] = (
            f"opened {ended.get('opened_at')}, ended {ended.get('ended_at')} ({ended.get('ended')}), "
            f"{ended.get('requests_sent', 0)} requests, {ended.get('requests_failed', 0)} failed"
        )
    return ErrorDetailView(
        code=INFERENCE_API_TUNNEL_REQUESTS_FAILING_CODE,
        message=message,
        retryable=True,
        context=context,
    )


class TransportEndpointHealthCheck:
    """One process's check: the streaks it is in, so a streak writes one report."""

    def __init__(self, client: AsyncHttpClient) -> None:
        self._client = client
        self._failing_since_report: str | None = None
        #: Failed checks in the current streak, before and after its report.
        self._failed_checks = 0
        #: The report of each node whose tunnel requests are failing, by node id.
        self._tunnel_reports: dict[str, str] = {}

    async def check_tunnels(self) -> list[str]:
        """Read the endpoint's tunnel connections; return the ids of reports written
        for nodes whose failing streak began since the last check."""
        url = f"{settings.inference_node_transport_endpoint_url.rstrip('/')}{_TUNNEL_FACTS_PATH}"
        response = await self._client.get(url, timeout=TRANSPORT_ENDPOINT_HEALTH_TIMEOUT_SECONDS)
        response.raise_for_status()
        nodes: list[dict] = response.json()
        written: list[str] = []
        failing_now: set[str] = set()
        for node in nodes:
            inference_node_id = str(node.get("inference_node_id", ""))
            connection = _failing_connection(node)
            if connection is None:
                if inference_node_id in self._tunnel_reports:
                    logger.info(
                        "Requests to inference node %s's models arrive again (the failure "
                        "was error report %s)",
                        inference_node_id,
                        self._tunnel_reports.pop(inference_node_id),
                    )
                continue
            failing_now.add(inference_node_id)
            if inference_node_id in self._tunnel_reports:
                continue
            error = _tunnel_failure_report(inference_node_id, connection, node)
            logger.error(
                "Requests to inference node %s's models are failing: %s",
                inference_node_id,
                connection.get("last_failure"),
            )
            report_id = await record_error_report(
                domain="inference-nodes",
                operation="inference API tunnel: requests to the node",
                error=error,
                exception=None,
                involved_object_ids={"inference_node_id": inference_node_id},
                request_capture=None,
                authenticated_user_id=None,
                client_ip=None,
            )
            self._tunnel_reports[inference_node_id] = report_id
            written.append(report_id)
        for gone in set(self._tunnel_reports) - failing_now - {
            str(node.get("inference_node_id", "")) for node in nodes
        }:
            # The endpoint forgot the node (it restarted): the streak cannot be seen.
            self._tunnel_reports.pop(gone)
        return written

    @property
    def healthy(self) -> bool:
        """Whether the last check found the endpoint healthy."""
        return self._failed_checks == 0

    async def run_once(self) -> str | None:
        """Check once; return the id of the report written when a streak began."""
        reason = await transport_endpoint_unhealthy_reason(self._client)
        if reason is None:
            if self._failing_since_report is not None:
                logger.info(
                    "The inference node transport endpoint answers again (the failure was "
                    "error report %s)",
                    self._failing_since_report,
                )
            elif self._failed_checks:
                logger.info(
                    "The inference node transport endpoint answers again after %d failed "
                    "check(s)",
                    self._failed_checks,
                )
            self._failing_since_report = None
            self._failed_checks = 0
            return None
        self._failed_checks += 1
        if self._failing_since_report is not None:
            # The streak continues: its one report stands.
            return None
        if self._failed_checks < TRANSPORT_ENDPOINT_FAILED_CHECKS_BEFORE_REPORT:
            logger.warning(
                "The inference node transport endpoint did not answer this check; a report "
                "follows if the next one fails too: %s",
                reason,
            )
            return None
        logger.error("The inference node transport endpoint is unhealthy: %s", reason)
        self._failing_since_report = await record_error_report(
            domain="inference-nodes",
            operation="inference node transport endpoint: health check",
            error=ErrorDetailView(
                code=TRANSPORT_ENDPOINT_UNHEALTHY_CODE,
                message=reason,
                retryable=True,
                context={"url": settings.inference_node_transport_endpoint_url},
            ),
            exception=None,
            involved_object_ids={},
            request_capture=None,
            authenticated_user_id=None,
            client_ip=None,
        )
        return self._failing_since_report


async def _run_forever(check: TransportEndpointHealthCheck) -> None:
    while True:
        healthy = False
        try:
            await check.run_once()
            healthy = check.healthy
        except Exception as error:  # noqa: BLE001 -- last-resort cycle guard, reason kept
            logger.exception(
                "The inference node transport endpoint's health check failed (%s: %s); the "
                "next check runs in %.0f seconds",
                type(error).__name__,
                error,
                TRANSPORT_ENDPOINT_HEALTH_INTERVAL_SECONDS,
            )
        if healthy:
            # The tunnels are read only from an endpoint that answers healthy; an
            # unreadable list is logged with its reason and read again next cycle.
            try:
                await check.check_tunnels()
            except Exception as error:  # noqa: BLE001 -- last-resort cycle guard, reason kept
                logger.exception(
                    "The inference node transport endpoint's tunnel connections could not "
                    "be read (%s: %s); the next check runs in %.0f seconds",
                    type(error).__name__,
                    error,
                    TRANSPORT_ENDPOINT_HEALTH_INTERVAL_SECONDS,
                )
        await asyncio.sleep(TRANSPORT_ENDPOINT_HEALTH_INTERVAL_SECONDS)


def start_transport_endpoint_health_check(client: AsyncHttpClient) -> asyncio.Task[None]:
    """Start the periodic check as a lifespan task."""
    return asyncio.create_task(
        _run_forever(TransportEndpointHealthCheck(client)),
        name="transport-endpoint-health-check",
    )
