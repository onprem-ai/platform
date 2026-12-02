"""Reading the smoke test checks back from the series they were written to.

Every check is one sample of ``onprem_ai_control_plane_smoke_test_ok`` (and, when the API
gateway answered, one of ``_latency_seconds`` and ``_status_code``), all three
stamped with the check's own moment and carrying the same labels. The Status page,
the events timeline, and the replica deploy stage read the checks here, as written: the
raw export, one observation per sample, never a range query's resampled points.

"Could not ask" is never "no checks": a deployment without a metrics store, or a
read the store refused, raises ``SmokeTestChecksUnavailable`` with the complete
reason, and every caller shows that reason where the checks would be.
"""

import re
from datetime import datetime

import httpx
from pydantic import BaseModel, ConfigDict

from control_plane.smoke_tests import SERIES_LATENCY, SERIES_OK, SERIES_STATUS_CODE
from control_plane.victoria_metrics import VictoriaMetricsQueries

_STRICT = ConfigDict(extra="forbid", strict=True)

#: What the Status page, the timeline, and the replica deploy stage say when this control
#: plane names no metrics store to read the checks from.
NO_METRICS_STORE_REASON = (
    "This control plane has no metrics store configured, so the test requests' results "
    "cannot be read. The deployment must set VICTORIA_METRICS_QUERY_URL."
)


class SmokeTestChecksUnavailable(Exception):
    """The checks could not be read; the message is the complete, operator-facing reason."""


class SmokeTestCheck(BaseModel):
    """One check, as its samples recorded it."""

    model_config = _STRICT

    checked_at: datetime
    inference_service_id: str
    routing_model_id: str
    request_target: str
    ok: bool
    reason: str | None
    latency_ms: int | None
    status_code: int | None


def _selector(series: str, routing_model_ids: list[str] | None) -> str:
    if routing_model_ids is None:
        return series
    alternatives = "|".join(_escape_regex(model) for model in routing_model_ids)
    return f'{series}{{routing_model_id=~"{alternatives}"}}'


def _escape_regex(value: str) -> str:
    """A routing model id as a literal inside a double-quoted PromQL regex."""
    return re.escape(value).replace("\\", "\\\\").replace('"', '\\"')


def _identity(labels: dict[str, str]) -> tuple[str, str, str] | None:
    service = labels.get("inference_service_id")
    model = labels.get("routing_model_id")
    target = labels.get("request_target")
    if not service or not model or not target:
        return None
    return service, model, target


async def read_smoke_test_checks(
    queries: VictoriaMetricsQueries | None,
    *,
    start: datetime,
    end: datetime,
    routing_model_ids: list[str] | None = None,
) -> list[SmokeTestCheck]:
    """Every check in the window, oldest first; optionally only these models'.

    A sample without the request target label is not a check this module can place
    on a surface, so it is left out; every check the smoke test writes carries it.
    """
    if queries is None:
        raise SmokeTestChecksUnavailable(NO_METRICS_STORE_REASON)
    if routing_model_ids is not None and not routing_model_ids:
        return []
    try:
        ok_series = await queries.export_raw_values(
            _selector(SERIES_OK, routing_model_ids), start=start, end=end, timeout=15.0
        )
        latency_series = await queries.export_raw_values(
            _selector(SERIES_LATENCY, routing_model_ids), start=start, end=end, timeout=15.0
        )
        status_series = await queries.export_raw_values(
            _selector(SERIES_STATUS_CODE, routing_model_ids), start=start, end=end, timeout=15.0
        )
    except (RuntimeError, httpx.HTTPError) as error:
        raise SmokeTestChecksUnavailable(
            f"The test requests' results could not be read from the metrics store: {error}"
        ) from error

    def by_moment(
        series: list[tuple[dict[str, str], list[tuple[datetime, float]]]],
    ) -> dict[tuple[str, str, str, datetime], float]:
        values: dict[tuple[str, str, str, datetime], float] = {}
        for labels, samples in series:
            identity = _identity(labels)
            if identity is None:
                continue
            for moment, value in samples:
                values[(*identity, moment)] = value
        return values

    latencies = by_moment(latency_series)
    status_codes = by_moment(status_series)
    checks: list[SmokeTestCheck] = []
    for labels, samples in ok_series:
        identity = _identity(labels)
        if identity is None:
            continue
        service, model, target = identity
        for moment, value in samples:
            latency = latencies.get((*identity, moment))
            status_code = status_codes.get((*identity, moment))
            checks.append(
                SmokeTestCheck(
                    checked_at=moment,
                    inference_service_id=service,
                    routing_model_id=model,
                    request_target=target,
                    ok=value >= 1,
                    reason=labels.get("reason") or None,
                    # The series holds seconds; a check carries whole milliseconds.
                    latency_ms=None if latency is None else round(latency * 1000),
                    status_code=None if status_code is None else int(status_code),
                )
            )
    checks.sort(key=lambda check: (check.checked_at, check.inference_service_id))
    return checks
