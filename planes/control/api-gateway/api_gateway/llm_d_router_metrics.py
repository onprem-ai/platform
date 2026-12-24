"""Reading the llm-d router's own prefix cache figures.

The router (``endpoint_picker.py``) predicts per request how much of the prompt each
replica holds in its prefix cache, and chooses by it. Its metrics state the predictions;
the gateway runs the router, so it reads them on loopback and writes them as its own
series. The engines' own counts, which say what the cache really answered, are the
inference node's (``onprem_ai_inference_service_replica_engine_prompt_tokens_total``).
"""

from __future__ import annotations

import asyncio

import httpx
from prometheus_client import Metric
from prometheus_client.parser import text_string_to_metric_families

from api_gateway.endpoint_picker import PICKER_METRICS_PORT
from api_gateway.error_reports import FailureStreak
from api_gateway.gateway_metrics import (
    DEFAULT_PUSH_INTERVAL_SECONDS,
    GatewayMetrics,
    LlmDRouterReading,
)
from api_gateway.outbound_http import AsyncHttpClient, internal_service_http_client

ROUTER_METRICS_URL = f"http://127.0.0.1:{PICKER_METRICS_PORT}/metrics"
READ_TIMEOUT_SECONDS = 5.0

#: How much of a refusal's body the failure message quotes.
_REFUSAL_EXCERPT_CHARACTERS = 300


def _histogram_sum(families: dict[str, Metric], name: str) -> float | None:
    """The sum of every value the histogram observed, over all its label sets."""
    family = families.get(name)
    if family is None:
        return None
    sums = [sample.value for sample in family.samples if sample.name == f"{name}_sum"]
    return sum(sums) if sums else None


def parse_router_metrics(exposition: str) -> LlmDRouterReading:
    families = {family.name: family for family in text_string_to_metric_families(exposition)}
    decisions: dict[str, float] = {}
    # The parser names a counter family without its _total.
    affinity = families.get("llm_d_epp_prefix_cache_affinity_filter_decisions")
    for sample in affinity.samples if affinity is not None else []:
        if sample.name.endswith("_total") and "outcome" in sample.labels:
            outcome = sample.labels["outcome"]
            decisions[outcome] = decisions.get(outcome, 0.0) + sample.value
    return LlmDRouterReading(
        prompt_tokens_total=_histogram_sum(families, "llm_d_epp_prefix_prompt_tokens"),
        predicted_cached_tokens_total=_histogram_sum(
            families, "llm_d_epp_prefix_predicted_cached_tokens"
        ),
        best_available_cached_tokens_total=_histogram_sum(
            families, "llm_d_epp_prefix_best_available_cached_tokens"
        ),
        prefix_affinity_decisions_total=decisions,
    )


class LlmDRouterMetricsReader:
    """Read the router's metrics on an interval into the gateway's own series."""

    def __init__(
        self,
        *,
        metrics: GatewayMetrics,
        interval_seconds: float = DEFAULT_PUSH_INTERVAL_SECONDS,
        client: AsyncHttpClient | None = None,
    ) -> None:
        self._metrics = metrics
        self._interval_seconds = interval_seconds
        self._client = client or internal_service_http_client(timeout=READ_TIMEOUT_SECONDS)
        self._failure_streak = FailureStreak(
            domain="llm-d-router-metrics", operation="read the llm-d router's metrics"
        )

    async def aclose(self) -> None:
        await self._client.aclose()

    async def run(self) -> None:
        """Read every interval until cancelled."""
        while True:
            await asyncio.sleep(self._interval_seconds)
            await self.read_once()

    async def read_once(self) -> None:
        """One read. A failed one removes the series: absent means unknown."""
        try:
            response = await self._client.get(ROUTER_METRICS_URL)
            if response.status_code != 200:
                raise ValueError(
                    f"it answered HTTP {response.status_code}: "
                    f"{response.text[:_REFUSAL_EXCERPT_CHARACTERS]}"
                )
            reading = parse_router_metrics(response.text)
        except (httpx.HTTPError, ValueError) as error:
            self._metrics.llm_d_router_readings.replace(None)
            self._failure_streak.failed(
                f"Reading the llm-d router's metrics failed ({type(error).__name__}): {error}. "
                "Its prefix cache figures are missing from the metrics until a read succeeds; "
                "requests are not affected.",
                error,
            )
            return
        self._failure_streak.succeeded()
        self._metrics.llm_d_router_readings.replace(reading)


__all__ = ["ROUTER_METRICS_URL", "LlmDRouterMetricsReader", "parse_router_metrics"]
