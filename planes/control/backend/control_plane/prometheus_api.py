"""The metrics store's reads in the Prometheus HTTP API, for Grafana and any other
Prometheus client, with a control plane API key.

A Prometheus data source in Grafana takes the base URL
``https://<control-plane-address>/api/v1/prometheus`` and the header
``Authorization: Bearer <control plane API key>``; it appends the Prometheus paths it
reads (``/api/v1/query``, ``/api/v1/query_range``, ...). Only the read paths below are
served: instant and range queries, series, label names and values, metadata and the
build information a client asks to recognize the server.

We do not publish VictoriaMetrics' own port, because the store authenticates nobody
and serves writes and deletions (``/api/v1/import``, ``/api/v1/admin/tsdb/delete_series``)
on the same port. Here every request asks for ``prometheus:read`` and for nothing else,
so a key's scopes, expiry and revocation apply, and nothing but a read reaches the store.
A key that holds only ``prometheus:read`` reads metrics here and can do nothing else: it
is the key a Grafana data source holds.

The answers are the store's own, status and body unchanged: the Prometheus JSON a
Prometheus client parses, its error answers included
(``{"status": "error", "errorType": ..., "error": ...}``). Where the store could not
answer at all, the route answers in the same error shape with the reason: 503 for no
store configured or no free query slot, 502 for a store it could not reach, 504 for a
store that did not answer in time.

Each control-plane backend instance forwards at most ``PROMETHEUS_API_CONCURRENT_QUERIES``
of these queries at a time. A dashboard with many panels waits for a slot instead of
taking every query slot of the store, which the control plane's own pages and alert
rules share.

These routes are no MCP tools (``include_in_schema=False``): the same reads in the
control plane's own answer shape are ``/api/v1/time-series/query``, ``query-range`` and
``list-names`` (``control_plane/metrics_queries.py``), which agents use.

For a reader outside the platform the metric names and labels are experimental and may
change in any release (``contracts/metrics.md``).
"""

import asyncio
import re
from typing import Literal

import httpx
from fastapi import APIRouter, Depends, Request
from fastapi.responses import JSONResponse, Response
from starlette.datastructures import UploadFile

from control_plane.auth import require_permission
from control_plane.error_reports.http import trace_answered_failure
from control_plane.permissions import Permission
from control_plane.victoria_metrics import get_victoria_metrics_queries

#: A Prometheus label name. Checked before the name becomes part of the store's path, so
#: no name can make that path another one (``..``).
_LABEL_NAME = re.compile(r"[a-zA-Z_][a-zA-Z0-9_]*")

#: The base path a Prometheus client is given; it appends ``/api/v1/...`` itself.
PROMETHEUS_API_BASE_PATH = "/api/v1/prometheus"

#: The queries one control-plane backend instance forwards at the same time. The store
#: answers about two queries per CPU core at once; this keeps most of them for the
#: control plane's own pages and alert rules.
PROMETHEUS_API_CONCURRENT_QUERIES = 4

#: Seconds a query waits for a free slot before it is refused with 503.
PROMETHEUS_API_SLOT_WAIT_SECONDS = 30.0

#: Seconds the store may take to answer. The store stops a query after 30 seconds
#: (its ``-search.maxQueryDuration`` default) and answers why; the margin is for that
#: answer to arrive.
PROMETHEUS_API_QUERY_TIMEOUT_SECONDS = 35.0

router = APIRouter(prefix=PROMETHEUS_API_BASE_PATH, tags=["prometheus"], include_in_schema=False)


def _with_report(message: str, error_report_id: str | None) -> str:
    return message if error_report_id is None else f"{message}\nReport: {error_report_id}"


async def _prometheus_error(
    request: Request, status_code: int, error_type: str, message: str
) -> JSONResponse:
    """A failure in the shape a Prometheus client reads, its ``error`` being what Grafana
    shows on the panel, traced through the error trace policy like every failure the
    control plane answers; the error report's id, when one was written, is its last line."""
    error_report_id = await trace_answered_failure(
        request, status_code=status_code, message=message
    )
    return JSONResponse(
        status_code=status_code,
        content={
            "status": "error",
            "errorType": error_type,
            "error": _with_report(message, error_report_id),
        },
    )


async def _store_failure(request: Request, upstream: httpx.Response) -> Response:
    """The store's own error answer, traced like every failure, and passed on with the
    error report's id added to its ``error`` when one was written."""
    try:
        body = upstream.json()
    except ValueError:
        body = None
    reason = (
        body["error"]
        if isinstance(body, dict) and isinstance(body.get("error"), str)
        else upstream.text[:500] or "<empty response body>"
    )
    error_report_id = await trace_answered_failure(
        request,
        status_code=upstream.status_code,
        message=f"The metrics store answered HTTP {upstream.status_code}: {reason}",
    )
    if error_report_id is None or not isinstance(body, dict):
        return Response(
            content=upstream.content,
            status_code=upstream.status_code,
            media_type=upstream.headers.get("content-type", "application/json"),
        )
    return JSONResponse(
        status_code=upstream.status_code,
        content={**body, "error": _with_report(reason, error_report_id)},
    )


def _query_slots(request: Request) -> asyncio.Semaphore:
    """The instance's query slots, made with the first query. On the application's
    state, so it belongs to the event loop that serves the application."""
    slots = getattr(request.app.state, "prometheus_api_query_slots", None)
    if slots is None:
        slots = asyncio.Semaphore(PROMETHEUS_API_CONCURRENT_QUERIES)
        request.app.state.prometheus_api_query_slots = slots
    return slots


async def _parameters(request: Request) -> list[tuple[str, str]] | JSONResponse:
    """The request's parameters: the query string, and for a POST also its form body,
    in order, repeated names kept (``match[]``). A file in the form is refused."""
    parameters = list(request.query_params.multi_items())
    if request.method == "POST":
        form = await request.form()
        for name, value in form.multi_items():
            if isinstance(value, UploadFile):
                return await _prometheus_error(
                    request,
                    400,
                    "bad_data",
                    f"The form field {name!r} is a file. Send the query parameters as "
                    "application/x-www-form-urlencoded, as a Prometheus client does.",
                )
            parameters.append((name, value))
    return parameters


async def _forward(request: Request, store_path: str) -> Response:
    """One read, forwarded to the store and answered as the store answered it."""
    queries = get_victoria_metrics_queries(request)
    if queries is None:
        return await _prometheus_error(
            request,
            503,
            "unavailable",
            "No metrics to read: this control plane has no metrics store.\n"
            "Cause: the deployment sets no VICTORIA_METRICS_QUERY_URL.\n"
            "Fix: 1. Set VICTORIA_METRICS_QUERY_URL in the control plane's configuration "
            "and restart the control plane.",
        )
    parameters = await _parameters(request)
    if isinstance(parameters, JSONResponse):
        return parameters
    method: Literal["GET", "POST"] = "POST" if request.method == "POST" else "GET"
    slots = _query_slots(request)
    try:
        async with asyncio.timeout(PROMETHEUS_API_SLOT_WAIT_SECONDS):
            await slots.acquire()
    except TimeoutError:
        return await _prometheus_error(
            request,
            503,
            "unavailable",
            f"Query not run: {PROMETHEUS_API_CONCURRENT_QUERIES} other queries from "
            f"Prometheus clients ran for {PROMETHEUS_API_SLOT_WAIT_SECONDS:.0f} seconds.\n"
            "Cause: more panels query at the same time than the control plane runs.\n"
            "Fix: 1. Refresh the dashboard less often. "
            "2. Show fewer panels at a time, or narrow the time range.",
        )
    try:
        # The slot is given back before any failure is traced: tracing may write an
        # error report, and no other query waits for that.
        try:
            upstream = await queries.forward_prometheus_read(
                method,
                store_path,
                parameters=parameters,
                timeout=PROMETHEUS_API_QUERY_TIMEOUT_SECONDS,
            )
        finally:
            slots.release()
    except httpx.TimeoutException as error:
        return await _prometheus_error(
            request,
            504,
            "timeout",
            f"The metrics store did not answer within "
            f"{PROMETHEUS_API_QUERY_TIMEOUT_SECONDS:.0f} seconds "
            f"({type(error).__name__}: {error}).\n"
            "Cause: the query reads too many series or too long a time range.\n"
            "Fix: 1. Narrow the time range or the label selectors. "
            "2. Set a larger Min interval on the panel.",
        )
    except httpx.HTTPError as error:
        return await _prometheus_error(
            request,
            502,
            "unavailable",
            f"The control plane could not reach its metrics store "
            f"({type(error).__name__}: {error}).\n"
            "Cause: the metrics store is not running, or is restarting.\n"
            "Fix: 1. Retry in a minute. 2. If it stays, check the control plane's "
            "containers (guide: Platform Containers).",
        )
    if upstream.status_code >= 400:
        return await _store_failure(request, upstream)
    return Response(
        content=upstream.content,
        status_code=upstream.status_code,
        media_type=upstream.headers.get("content-type", "application/json"),
    )


_PROMETHEUS_READ = Depends(require_permission(Permission.PROMETHEUS_READ))


@router.api_route("/api/v1/query", methods=["GET", "POST"])
async def prometheus_query(request: Request, _user: None = _PROMETHEUS_READ) -> Response:
    """Prometheus instant query (``query``, ``time``); reads only."""
    return await _forward(request, "/api/v1/query")


@router.api_route("/api/v1/query_range", methods=["GET", "POST"])
async def prometheus_query_range(request: Request, _user: None = _PROMETHEUS_READ) -> Response:
    """Prometheus range query (``query``, ``start``, ``end``, ``step``); reads only."""
    return await _forward(request, "/api/v1/query_range")


@router.api_route("/api/v1/series", methods=["GET", "POST"])
async def prometheus_series(request: Request, _user: None = _PROMETHEUS_READ) -> Response:
    """The series matching ``match[]``; reads only."""
    return await _forward(request, "/api/v1/series")


@router.api_route("/api/v1/labels", methods=["GET", "POST"])
async def prometheus_labels(request: Request, _user: None = _PROMETHEUS_READ) -> Response:
    """The label names, optionally of the series matching ``match[]``; reads only."""
    return await _forward(request, "/api/v1/labels")


@router.get("/api/v1/label/{label_name}/values")
async def prometheus_label_values(
    request: Request, label_name: str, _user: None = _PROMETHEUS_READ
) -> Response:
    """The values of one label, optionally of the series matching ``match[]``; reads only."""
    if not _LABEL_NAME.fullmatch(label_name):
        return await _prometheus_error(
            request,
            400,
            "bad_data",
            f"{label_name!r} is not a label name: a label name starts with a letter or "
            "an underscore and holds only letters, digits and underscores.",
        )
    return await _forward(request, f"/api/v1/label/{label_name}/values")


@router.get("/api/v1/metadata")
async def prometheus_metadata(request: Request, _user: None = _PROMETHEUS_READ) -> Response:
    """The metric metadata (type and help) the store holds; reads only."""
    return await _forward(request, "/api/v1/metadata")


@router.get("/api/v1/status/buildinfo")
async def prometheus_build_information(request: Request, _user: None = _PROMETHEUS_READ) -> Response:
    """The store's build information, which a Prometheus client reads to recognize the
    server; reads only."""
    return await _forward(request, "/api/v1/status/buildinfo")
