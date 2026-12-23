"""The llm-d router's own prefix cache figures, written as the gateway's series."""

import httpx
import pytest
from prometheus_client import CollectorRegistry

from api_gateway.gateway_metrics import GatewayMetrics
from api_gateway.llm_d_router_metrics import LlmDRouterMetricsReader

EXPOSITION = """\
# TYPE llm_d_epp_prefix_prompt_tokens histogram
llm_d_epp_prefix_prompt_tokens_bucket{modality="none",le="+Inf"} 2
llm_d_epp_prefix_prompt_tokens_sum{modality="none"} 700
llm_d_epp_prefix_prompt_tokens_count{modality="none"} 2
llm_d_epp_prefix_prompt_tokens_sum{modality="image"} 300
# TYPE llm_d_epp_prefix_predicted_cached_tokens histogram
llm_d_epp_prefix_predicted_cached_tokens_sum{modality="none"} 400
# TYPE llm_d_epp_prefix_best_available_cached_tokens histogram
llm_d_epp_prefix_best_available_cached_tokens_sum{modality="none"} 450
# TYPE llm_d_epp_prefix_cache_affinity_filter_decisions_total counter
llm_d_epp_prefix_cache_affinity_filter_decisions_total{outcome="no_match",plugin_name="f"} 3
llm_d_epp_prefix_cache_affinity_filter_decisions_total{outcome="sticky",plugin_name="f"} 5
"""


def _reader(metrics: GatewayMetrics, answers: list[httpx.Response]) -> LlmDRouterMetricsReader:
    return LlmDRouterMetricsReader(
        metrics=metrics,
        client=httpx.AsyncClient(transport=httpx.MockTransport(lambda _request: answers.pop(0))),
    )


@pytest.fixture
def metrics() -> GatewayMetrics:
    return GatewayMetrics(registry=CollectorRegistry())


async def test_the_routers_figures_become_the_gateways_series(metrics: GatewayMetrics) -> None:
    await _reader(metrics, [httpx.Response(200, text=EXPOSITION)]).read_once()

    lines = metrics.render().splitlines()
    for line in (
        "onprem_ai_api_gateway_llm_d_router_prompt_tokens_total 1000.0",
        "onprem_ai_api_gateway_llm_d_router_predicted_cached_tokens_total 400.0",
        "onprem_ai_api_gateway_llm_d_router_best_available_cached_tokens_total 450.0",
        'onprem_ai_api_gateway_llm_d_router_prefix_affinity_decisions_total{outcome="no_match"} 3.0',
        'onprem_ai_api_gateway_llm_d_router_prefix_affinity_decisions_total{outcome="sticky"} 5.0',
    ):
        assert line in lines


async def test_a_figure_the_router_does_not_state_has_no_series(metrics: GatewayMetrics) -> None:
    await _reader(metrics, [httpx.Response(200, text="llm_d_epp_ready_endpoints 1\n")]).read_once()

    assert "\nonprem_ai_api_gateway_llm_d_router_" not in metrics.render()


async def test_a_failed_read_removes_the_series_and_says_why(
    metrics: GatewayMetrics, caplog: pytest.LogCaptureFixture
) -> None:
    reader = _reader(
        metrics,
        [httpx.Response(200, text=EXPOSITION), httpx.Response(503, text="not ready yet")],
    )
    await reader.read_once()
    await reader.read_once()

    assert "\nonprem_ai_api_gateway_llm_d_router_" not in metrics.render()
    assert "HTTP 503" in caplog.text
    assert "not ready yet" in caplog.text
