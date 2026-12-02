"""The operator-action series: what the model test request rule suppresses on,
and what the Status page draws planned maintenance from.

A restart or undeploy makes the smoke test fail on purpose for minutes: an
engine restarts, a model goes away. The ModelTestRequestsFailing rule
(planes/control/alert-rules/model-test-requests.yaml) excludes a model with
a recent restart or undeploy, so a planned action never pages as an outage.
A deploy needs no suppression window there: the smoke test sends no request
to a service with no replica ready, and records the check as ``deploying``,
which the rule leaves out. The Status page reads every action, deploys
included, as the start of a planned maintenance window and a deploy moment.
The action itself is already recorded in PostgreSQL as desired-state
revisions; this series exists only for these readers, and is written the
same way the smoke test writes its trend series: one sample, value 1, to the
VictoriaMetrics text import endpoint.

The rule's lookback lives in the rule (15 minutes for a restart or
undeploy); this module only writes the sample. A failed write is loud and
costs exactly one suppression window -- a possible false outage alert, never
a record: the PostgreSQL history of the action is unaffected.
"""

import logging

import httpx
from fastapi import Request

from control_plane.config import settings
from control_plane.log_expectations import log_expected_exception
from control_plane.outbound_http import AsyncHttpClient, internal_service_http_client

logger = logging.getLogger("uvicorn.error")

#: One sample per operator action, value 1. Labels: the action and the
#: routing model id the action touches -- the same join key the smoke test
#: series carries, which is what the rule's `on (routing_model_id)` matches.
SERIES = "onprem_ai_control_plane_operator_action"

#: The action vocabulary. The rule's suppression windows are keyed by these
#: exact words; renaming one is a rule change in the same commit.
ACTION_DEPLOY = "deploy"
ACTION_RESTART = "restart"
ACTION_UNDEPLOY = "undeploy"


def _escape_label_value(value: str) -> str:
    """Escape a Prometheus label value (backslash, quote, newline)."""
    return value.replace("\\", "\\\\").replace('"', '\\"').replace("\n", "\\n")


class OperatorActionSeriesWriter:
    """Writes the operator-action samples over one reusable client."""

    def __init__(self, *, import_url: str, client: AsyncHttpClient) -> None:
        self._import_url = import_url.rstrip("/")
        self._client = client

    async def record(self, action: str, routing_model_id: str) -> None:
        """Append one action sample. Best effort with the complete reason on
        failure: the suppression window is lost, never the action's record."""
        payload = (
            f'{SERIES}{{action="{_escape_label_value(action)}",'
            f'routing_model_id="{_escape_label_value(routing_model_id)}"}} 1\n'
        ).encode()
        try:
            response = await self._client.post(self._import_url, content=payload)
        except httpx.HTTPError as exc:
            log_expected_exception(
                "The operator action %s on model %s could not be written to the "
                "operator-action series (%s): %s; the model test request rule cannot "
                "suppress this action's window, so a planned action may page as "
                "an outage",
                action,
                routing_model_id,
                type(exc).__name__,
                exc,
            )
            return
        if response.status_code >= 300:
            log_expected_exception(
                "The operator-action series refused the %s sample for model %s "
                "(HTTP %d): %s; the model test request rule cannot suppress this "
                "action's window, so a planned action may page as an outage",
                action,
                routing_model_id,
                response.status_code,
                response.text[:200] or "<empty response body>",
            )

    async def aclose(self) -> None:
        await self._client.aclose()


async def record_operator_action(request: Request, action: str, routing_model_id: str | None) -> None:
    """Record one operator action for rule suppression, from a route handler.

    A model without a routing name, or a deployment without an import
    endpoint, writes nothing: there is no series to join on and no store to
    reach, and both are quiet by design -- the action's own record in
    PostgreSQL is the authority either way.
    """
    if routing_model_id is None:
        return
    writer: OperatorActionSeriesWriter | None = getattr(
        request.app.state, "operator_action_series_writer", None
    )
    if writer is None:
        return
    await writer.record(action, routing_model_id)


async def build_operator_action_series_writer() -> OperatorActionSeriesWriter | None:
    """The process's writer, or None when this deployment pushes no samples.

    Same condition as the smoke test's trend series: no import endpoint
    means no operator-action samples, and the rule simply never suppresses.
    The import endpoint is VictoriaMetrics', one of the control plane's own
    services: the client never goes through the operator's proxy.
    """
    if settings.victoria_metrics_import_url is None:
        return None
    return OperatorActionSeriesWriter(
        import_url=settings.victoria_metrics_import_url,
        client=await internal_service_http_client(timeout=httpx.Timeout(10.0)),
    )
