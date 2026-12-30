"""Querying VictoriaMetrics for the series this control plane shows operators.

The API gateway pushes its own metrics; the inference nodes push their own through
vmagent. This module is the control plane's read side of that store: one reusable
httpx client (the repository's one-pool rule), one query language (PromQL/MetricsQL
as VictoriaMetrics serves it), and answers that keep the metric's label semantics
instead of re-deriving them.

What it deliberately does not do: hide a failed query behind an empty answer. Every
method raises with the status and body VictoriaMetrics gave, because "no data" and
"could not ask" are different states an operator can tell apart only if the difference
survives the trip.
"""

from __future__ import annotations

import json
import logging
from datetime import UTC, datetime
from typing import Any, Literal
from urllib.parse import urlencode, urlsplit

import httpx
from fastapi import Request
from pydantic import BaseModel, ConfigDict

from control_plane.outbound_http import AsyncHttpClient

logger = logging.getLogger("uvicorn.error")

#: Seconds a usage-chart query may take. The Usage page's windows span up to 30 days of
#: `increase()` rollups, which VictoriaMetrics answers noticeably slower than the
#: instant reads the key lists do -- the shared pool's 10-second default covers those,
#: not these.
USAGE_QUERY_TIMEOUT_SECONDS = 15.0
#: The ``latency_offset`` of a range query that sums or counts over periods: samples
#: newer than this are left out, so a period is read once every source's samples for it
#: have arrived, not while a gateway's or a node's push is still on its way.
SETTLED_DATA_LATENCY_OFFSET = "30s"



def validate_query_url(raw: str) -> str:
    """Reject a query URL this process could not actually use, at startup.

    Checked once rather than per request because a bad URL means every chart fails the
    same way for hours. Credentials are expected here -- this is a connection URL --
    which is also why it is never logged.
    """
    try:
        parsed = urlsplit(raw)
    except ValueError as error:
        raise ValueError(f"VICTORIA_METRICS_QUERY_URL is not a valid URL: {error}") from error
    if parsed.scheme not in {"http", "https"}:
        raise ValueError(
            f"VICTORIA_METRICS_QUERY_URL must be an http:// or https:// URL, not {parsed.scheme!r}"
        )
    if not parsed.hostname:
        raise ValueError("VICTORIA_METRICS_QUERY_URL must name a host")
    return raw


class VictoriaMetricsQueryRefused(RuntimeError):
    """VictoriaMetrics refused the query itself (HTTP 400 or 422): the query is wrong, the
    store is fine. A caller that passes a query through from its own caller answers this
    as the caller's mistake, with VictoriaMetrics' reason, and every other failure as the
    store's."""


def _result_of(response: httpx.Response, query: str) -> list[dict[str, Any]]:
    """One answer's shape check: HTTP success and a "success" status body, or the reason.

    The instant and range queries fail the same ways and say so the same way: the status
    VictoriaMetrics answered with and the (bounded) body it gave, verbatim into the
    exception an operator reads.
    """
    if not response.is_success:
        detail = response.text[:500]
        message = (
            f"VictoriaMetrics answered HTTP {response.status_code} to {query!r}: "
            f"{detail or '<empty response body>'}"
        )
        if response.status_code in (400, 422):
            raise VictoriaMetricsQueryRefused(message)
        raise RuntimeError(message)
    payload = response.json()
    if payload.get("status") != "success":
        error = payload.get("error", "<no error in the response body>")
        raise RuntimeError(f"VictoriaMetrics query {query!r} failed: {error}")
    return payload.get("data", {}).get("result", [])


class MetricMetadata(BaseModel):
    """What a metric's writer states about it."""

    model_config = ConfigDict(extra="forbid", strict=True)

    type: str | None
    description: str | None


class VictoriaMetricsQueries:
    """The queries the operator surfaces need, against one connection pool."""

    def __init__(self, *, query_url: str, client: AsyncHttpClient) -> None:
        self._query_url = query_url.rstrip("/")
        self._client = client

    async def _instant(self, query: str) -> list[dict[str, Any]]:
        response = await self._client.get(
            f"{self._query_url}/api/v1/query",
            params={"query": query},
        )
        return _result_of(response, query)

    async def instant_query(
        self, query: str, *, at: datetime | None = None, timeout: float = 10.0
    ) -> list[dict[str, Any]]:
        """One instant query, evaluated now or at ``at``: one sample per series.

        An empty list is a successful "no such series at that moment" answer; a
        query that could not be asked raises with the status and body
        VictoriaMetrics gave (``_result_of``).
        """
        params: dict[str, str | float] = {"query": query}
        if at is not None:
            params["time"] = at.timestamp()
        response = await self._client.get(
            f"{self._query_url}/api/v1/query", params=params, timeout=timeout
        )
        return _result_of(response, query)

    async def export_raw_samples(
        self, selector: str, *, start: datetime, end: datetime, timeout: float = 10.0
    ) -> list[tuple[dict[str, str], list[datetime]]]:
        """Every raw sample of the matching series in the window: labels and timestamps.

        For one-shot event series (one sample per event), where a range query is the
        wrong tool: its lookback carries a single sample forward across later steps and
        turns one event into several. The export endpoint answers the samples exactly as
        written, one JSON line per series. A failed read raises with the status and body.
        """
        return [
            (labels, [moment for moment, _value in samples])
            for labels, samples in await self.export_raw_values(
                selector, start=start, end=end, timeout=timeout
            )
        ]

    async def export_raw_values(
        self, selector: str, *, start: datetime, end: datetime, timeout: float = 10.0
    ) -> list[tuple[dict[str, str], list[tuple[datetime, float]]]]:
        """Every raw sample of the matching series in the window: labels, moments, values.

        The one reader of the export endpoint; ``export_raw_samples`` is its view
        without the values. For series whose every sample is one observation (one
        check, one event), read as written rather than resampled by a range query.
        A failed read raises with the status and body.
        """
        response = await self._client.get(
            f"{self._query_url}/api/v1/export",
            params={"match[]": selector, "start": start.timestamp(), "end": end.timestamp()},
            timeout=timeout,
        )
        if not response.is_success:
            raise RuntimeError(
                f"VictoriaMetrics answered HTTP {response.status_code} to the export of "
                f"{selector!r}: {response.text[:500] or '<empty response body>'}"
            )
        series: list[tuple[dict[str, str], list[tuple[datetime, float]]]] = []
        for line in response.text.splitlines():
            if not line.strip():
                continue
            try:
                item = json.loads(line)
                labels = {str(key): str(value) for key, value in item["metric"].items()}
                stamps = item["timestamps"]
                values = item["values"]
                if len(stamps) != len(values):
                    raise ValueError(f"{len(stamps)} timestamps but {len(values)} values")
                samples = [
                    (datetime.fromtimestamp(float(stamp) / 1000, tz=UTC), float(value))
                    for stamp, value in zip(stamps, values, strict=True)
                ]
            except (ValueError, KeyError, TypeError, AttributeError) as error:
                raise RuntimeError(
                    f"VictoriaMetrics answered the export of {selector!r} with a line that "
                    f"is not a series ({type(error).__name__}: {error}): {line[:200]!r}"
                ) from error
            series.append((labels, samples))
        return series

    async def query_range(
        self,
        query: str,
        *,
        start: datetime,
        end: datetime,
        step: str,
        latency_offset: str,
        timeout: float = 10.0,
        bypass_result_cache: bool = False,
    ) -> list[dict[str, Any]]:
        """The range query the usage charts read: one series per group, samples at ``step``.

        An empty list is a genuinely successful "no data in the window" answer and is
        returned as-is; a query that could not be asked raises with the status and body
        VictoriaMetrics gave (``_result_of``), which the caller turns into the 502 an
        operator reads -- an all-zero chart would be the silent failure this module
        exists to prevent.

        ``latency_offset`` is how close to now a sample may be and still be answered
        (VictoriaMetrics' ``latency_offset`` parameter, e.g. ``"1s"`` or ``"30s"``; it
        refuses 0).
        Every caller states it, because the store's own setting would otherwise decide
        unseen how fresh a chart is: a live chart asks for ``"1s"`` and draws its newest
        point while it still fills; a read that sums finished periods asks for more.

        With its result cache on, VictoriaMetrics moves ``start`` and ``end`` down to
        epoch multiples of ``step``; ``bypass_result_cache`` (its ``nocache`` parameter)
        keeps the points exactly where the caller put them.
        """
        params: dict[str, str | float] = {
            "query": query,
            "start": start.timestamp(),
            "end": end.timestamp(),
            "step": step,
            "latency_offset": latency_offset,
        }
        if bypass_result_cache:
            params["nocache"] = "1"
        response = await self._client.get(
            f"{self._query_url}/api/v1/query_range",
            params=params,
            timeout=timeout,
        )
        return _result_of(response, query)

    async def metric_names(self, *, timeout: float = 10.0) -> list[str]:
        """Every metric name the store holds a series for, sorted.

        The values of the ``__name__`` label, as VictoriaMetrics lists them. A failed read
        raises with the status and body it gave.
        """
        response = await self._client.get(
            f"{self._query_url}/api/v1/label/__name__/values", timeout=timeout
        )
        if not response.is_success:
            raise RuntimeError(
                f"VictoriaMetrics answered HTTP {response.status_code} to the list of "
                f"metric names: {response.text[:500] or '<empty response body>'}"
            )
        payload = response.json()
        if payload.get("status") != "success":
            error = payload.get("error", "<no error in the response body>")
            raise RuntimeError(f"VictoriaMetrics could not list the metric names: {error}")
        return sorted(str(name) for name in payload.get("data", []))

    async def metric_metadata(self, *, timeout: float = 10.0) -> dict[str, MetricMetadata]:
        """Each metric's type and help text by its name, as its writer states them. A
        metric whose writer states none is absent. A failed read raises with the status
        and body it gave."""
        response = await self._client.get(f"{self._query_url}/api/v1/metadata", timeout=timeout)
        if not response.is_success:
            raise RuntimeError(
                f"VictoriaMetrics answered HTTP {response.status_code} to the metrics' "
                f"descriptions: {response.text[:500] or '<empty response body>'}"
            )
        payload = response.json()
        if payload.get("status") != "success":
            error = payload.get("error", "<no error in the response body>")
            raise RuntimeError(f"VictoriaMetrics could not describe the metrics: {error}")
        return {
            str(name): MetricMetadata(
                type=entries[0].get("type") or None, description=entries[0].get("help") or None
            )
            for name, entries in (payload.get("data") or {}).items()
            if entries
        }

    async def sum_by_key(self, series: str) -> dict[str, int]:
        """The current value of a counter summed per `api_gateway_key_name` label."""
        results = await self._instant(
            f"sum by (api_gateway_key_name) ({series})"
        )
        sums: dict[str, int] = {}
        for item in results:
            metric = item.get("metric", {})
            key_name = metric.get("api_gateway_key_name")
            value = item.get("value", [])
            if isinstance(key_name, str) and isinstance(value, list) and len(value) == 2:
                try:
                    sums[key_name] = int(float(value[1]))
                except (TypeError, ValueError):
                    logger.warning(
                        "Ignoring an unparseable %s sample for key %r: %r",
                        series,
                        key_name,
                        value[1],
                    )
        return sums

    async def last_sample_by_key(self, series: str) -> dict[str, datetime]:
        """When each key's series last moved, via VictoriaMetrics' tlast_over_time.

        The rollup returns the last raw sample's timestamp as the VALUE -- the reason
        this is an instant query and not a range query with a step to guess at. Series
        are grouped here rather than with `by (api_gateway_key_name)`, because a rollup
        function is not an aggregation and adding `by` silently returns nothing.
        """
        results = await self._instant(f"tlast_over_time({series}[90d])")
        last_used: dict[str, datetime] = {}
        for item in results:
            metric = item.get("metric", {})
            key_name = metric.get("api_gateway_key_name")
            value = item.get("value", [])
            if not (isinstance(key_name, str) and isinstance(value, list) and len(value) == 2):
                continue
            try:
                when = datetime.fromtimestamp(float(value[1]), tz=UTC)
            except (TypeError, ValueError, OSError):
                logger.warning(
                    "Ignoring an unparseable %s timestamp for key %r: %r",
                    series,
                    key_name,
                    value[1],
                )
                continue
            current = last_used.get(key_name)
            if current is None or when > current:
                last_used[key_name] = when
        return last_used

    async def forward_prometheus_read(
        self,
        method: Literal["GET", "POST"],
        path: str,
        *,
        parameters: list[tuple[str, str]],
        timeout: float,
    ) -> httpx.Response:
        """Ask one read of the store's Prometheus HTTP API and answer its response as
        it came, status and body unchanged, for a caller that passes it on to its own
        Prometheus client (``control_plane/prometheus_api.py``).

        ``path`` is the store's path, ``/api/v1/...``; the caller names only read paths.
        A POST sends the parameters as the form body, as a Prometheus client does. The
        response is not checked here: an error answer is the client's to read, in the
        Prometheus error shape the store wrote. A store that could not be asked raises
        the ``httpx`` error.
        """
        url = f"{self._query_url}{path}"
        if method == "GET":
            return await self._client.get(url, params=tuple(parameters), timeout=timeout)
        return await self._client.post(
            url,
            content=urlencode(parameters),
            headers={"content-type": "application/x-www-form-urlencoded"},
            timeout=timeout,
        )

    async def aclose(self) -> None:
        await self._client.aclose()


#: The process's query pool, for the readers that run outside a request (the serving
#: verdict inside the inventory builds, the Socket.IO channels). Set by the lifespan
#: next to ``app.state.victoria_metrics_queries``: the same one pool, never a second.
_process_victoria_metrics_queries: VictoriaMetricsQueries | None = None


def configure_process_victoria_metrics_queries(queries: VictoriaMetricsQueries | None) -> None:
    global _process_victoria_metrics_queries
    _process_victoria_metrics_queries = queries


def process_victoria_metrics_queries() -> VictoriaMetricsQueries | None:
    """The process's query pool, or None when the deployment named no metrics store."""
    return _process_victoria_metrics_queries


def get_victoria_metrics_queries(request: Request) -> VictoriaMetricsQueries | None:
    """The process's query pool, or None when the deployment named no metrics store.

    None rather than an error: a control plane without a queryable VictoriaMetrics still
    manages keys, models and nodes -- it just shows no usage columns, and the caller
    says so rather than pretending the numbers are zero.
    """
    return getattr(request.app.state, "victoria_metrics_queries", None)
