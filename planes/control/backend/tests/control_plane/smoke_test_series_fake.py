"""A metrics store fake holding smoke test checks the way the series hold them.

The checks are samples of ``onprem_ai_control_plane_smoke_test_ok`` (and ``_latency_seconds``
and ``_status_code`` when the API gateway answered), labelled as the smoke test labels
them; the fake answers the raw export and the "last pass before" instant query from
them, plus the operator-action samples and the KV cache query the Status page reads.
"""

import re
from datetime import datetime

from control_plane.smoke_tests import SERIES_LATENCY, SERIES_OK, SERIES_STATUS_CODE

__all__ = ["FakeCheck", "FakeClientTraffic", "FakeSmokeTestMetricsStore"]


class FakeCheck:
    def __init__(
        self,
        *,
        checked_at: datetime,
        ok: bool,
        routing_model_id: str = "qwen3.8-27b",
        inference_service_id: str = "svc-1",
        request_target: str = "default:openai",
        latency_ms: int | None = 120,
        status_code: int | None = None,
        reason: str | None = None,
    ) -> None:
        self.checked_at = checked_at
        self.ok = ok
        self.routing_model_id = routing_model_id
        self.inference_service_id = inference_service_id
        self.request_target = request_target
        self.latency_ms = latency_ms
        self.status_code = status_code if status_code is not None else (200 if ok else 503)
        self.reason = None if ok else (reason or "model_not_available")

    def labels(self) -> dict[str, str]:
        labels = {
            "inference_service_id": self.inference_service_id,
            "routing_model_id": self.routing_model_id,
            "request_target": self.request_target,
        }
        if self.reason is not None:
            labels["reason"] = self.reason
        return labels


_MODEL_FILTER = re.compile(r'routing_model_id=~"([^"]*)"')


class FakeClientTraffic:
    """Client traffic of the API gateway, as the recent-traffic and Status page queries
    read it: 2xx answers per model and replica, every answered request per model, and
    load refusals per model. ``at`` places the traffic in time for the Status page's
    per-segment read; the recent (5 minute) reads see all of it."""

    def __init__(
        self,
        *,
        routing_model_id: str,
        inference_service_replica_id: str = "",
        successful_responses: float = 0.0,
        answered_requests: float | None = None,
        load_rejections: float = 0.0,
        at: datetime | None = None,
    ) -> None:
        self.routing_model_id = routing_model_id
        self.inference_service_replica_id = inference_service_replica_id
        self.successful_responses = successful_responses
        self.answered_requests = (
            successful_responses if answered_requests is None else answered_requests
        )
        self.load_rejections = load_rejections
        self.at = at


class FakeSmokeTestMetricsStore:
    """The store: checks, operator actions, KV cache sizes, client traffic, and
    injectable failures."""

    def __init__(
        self,
        checks: list[FakeCheck] | None = None,
        *,
        actions: list[tuple[str, str, datetime]] | None = None,
        kv_cache_results: list[dict] | None = None,
        kv_cache_error: Exception | None = None,
        actions_error: Exception | None = None,
        checks_error: Exception | None = None,
        traffic: list[FakeClientTraffic] | None = None,
        traffic_error: Exception | None = None,
    ) -> None:
        self.traffic = list(traffic or [])
        self.traffic_error = traffic_error
        self.checks = list(checks or [])
        self.actions = list(actions or [])
        self.kv_cache_results = kv_cache_results or []
        self.kv_cache_error = kv_cache_error
        self.actions_error = actions_error
        self.checks_error = checks_error
        self.queries: list[str] = []
        self.exports: list[str] = []

    def add(self, *checks: FakeCheck) -> None:
        self.checks.extend(checks)

    def _traffic_sum(self, query: str) -> list[dict]:
        """One recent-traffic instant query, answered from ``traffic``."""
        if self.traffic_error is not None:
            raise self.traffic_error
        assert 'api_gateway_key_name!="service-smoke-test"' in query, query
        if "onprem_ai_api_gateway_rejections_total" in query:
            label, value_of = "routing_model_id", (lambda t: t.load_rejections)
        elif 'status_class="2xx"' in query:
            label = (
                "inference_service_replica_id"
                if "by (inference_service_replica_id)" in query
                else "routing_model_id"
            )
            value_of = lambda t: t.successful_responses  # noqa: E731
        else:
            label, value_of = "routing_model_id", (lambda t: t.answered_requests)
        totals: dict[str, float] = {}
        for traffic in self.traffic:
            key = getattr(traffic, label)
            if key:
                totals[key] = totals.get(key, 0.0) + value_of(traffic)
        return [{"metric": {label: key}, "value": [0, str(value)]} for key, value in totals.items()]

    async def query_range(
        self,
        query: str,
        *,
        start,
        end,
        step,
        latency_offset: str,
        timeout: float = 10.0,
        bypass_result_cache=False,
    ) -> list[dict]:
        """The Status page's client 2xx answers per model per segment: one point per
        traffic record, stamped at the end of the segment it fell in."""
        self.queries.append(query)
        if self.traffic_error is not None:
            raise self.traffic_error
        assert 'status_class="2xx"' in query, query
        step_seconds = int(step.rstrip("m")) * 60
        series: dict[str, list[list]] = {}
        for traffic in self.traffic:
            if traffic.at is None or traffic.successful_responses <= 0:
                continue
            stamp = (int(traffic.at.timestamp()) // step_seconds + 1) * step_seconds
            series.setdefault(traffic.routing_model_id, []).append(
                [stamp, str(traffic.successful_responses)]
            )
        return [
            {"metric": {"routing_model_id": model}, "values": values}
            for model, values in series.items()
        ]

    async def instant_query(self, query: str, *, at=None, timeout: float = 10.0) -> list[dict]:
        self.queries.append(query)
        if "onprem_ai_api_gateway_requests_total" in query or "onprem_ai_api_gateway_rejections_total" in query:
            return self._traffic_sum(query)
        if "tlast_over_time" in query and SERIES_OK in query:
            if self.checks_error is not None:
                raise self.checks_error
            last: dict[tuple[str, str], datetime] = {}
            for check in self.checks:
                if not check.ok or (at is not None and check.checked_at > at):
                    continue
                key = (check.routing_model_id, check.request_target)
                if key not in last or check.checked_at > last[key]:
                    last[key] = check.checked_at
            return [
                {
                    "metric": {"routing_model_id": model, "request_target": target},
                    "value": [0, str(moment.timestamp())],
                }
                for (model, target), moment in last.items()
            ]
        if self.kv_cache_error is not None:
            raise self.kv_cache_error
        return self.kv_cache_results

    async def export_raw_samples(self, selector: str, *, start, end, timeout: float = 10.0):
        return [
            (labels, [moment for moment, _value in samples])
            for labels, samples in await self.export_raw_values(
                selector, start=start, end=end, timeout=timeout
            )
        ]

    async def export_raw_values(self, selector: str, *, start, end, timeout: float = 10.0):
        self.exports.append(selector)
        if selector == "onprem_ai_control_plane_operator_action":
            if self.actions_error is not None:
                raise self.actions_error
            return [
                (
                    {"__name__": selector, "action": action, "routing_model_id": model},
                    [(moment, 1.0)],
                )
                for action, model, moment in self.actions
                if start <= moment <= end
            ]
        if self.checks_error is not None:
            raise self.checks_error
        series_name = selector.split("{", 1)[0]
        model_filter = _MODEL_FILTER.search(selector)
        allowed = None
        if model_filter is not None:
            # The PromQL string literal doubles each regex backslash; undo that.
            pattern = model_filter.group(1).replace("\\\\", "\\")
            allowed = re.compile(f"^(?:{pattern})$")
        series: dict[tuple[tuple[str, str], ...], list[tuple[datetime, float]]] = {}
        for check in self.checks:
            if not start <= check.checked_at <= end:
                continue
            if allowed is not None and not allowed.match(check.routing_model_id):
                continue
            if series_name == SERIES_OK:
                value: float | None = 1.0 if check.ok else 0.0
            elif series_name == SERIES_LATENCY:
                value = None if check.latency_ms is None else check.latency_ms / 1000
            elif series_name == SERIES_STATUS_CODE:
                value = None if check.status_code is None else float(check.status_code)
            else:
                raise AssertionError(f"unexpected export selector {selector!r}")
            if value is None:
                continue
            key = tuple(sorted(check.labels().items()))
            series.setdefault(key, []).append((check.checked_at, value))
        return [
            ({"__name__": series_name, **dict(key)}, sorted(samples))
            for key, samples in series.items()
        ]
