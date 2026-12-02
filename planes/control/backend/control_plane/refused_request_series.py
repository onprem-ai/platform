"""The refused-request series: how many requests the control plane refused or failed.

``onprem_ai_control_plane_requests_refused_total`` is a counter per control-plane backend
instance, labelled by ``caller`` (ui, api, mcp), ``authentication`` (authenticated,
unauthenticated, rejected), ``status_class`` (4xx, 5xx), ``route`` (the matched route's
template, ``unrouted`` for a request that matched none -- never the raw path, so the
label set stays bounded) and ``cp_backend_instance_id`` (so two instances' counters
never land in one series). A failed request is counted when the error trace policy's
``metric`` action says so (``docs/architecture/error-trace-policy.md``).

The counts are held in memory and pushed, cumulative, with the inference node liveness
cycle (``node_liveness_series``) to VictoriaMetrics' import endpoint, the way every
other control-plane series reaches it; the alert rules in
``alert-rules/control-plane-requests.yaml`` read them with ``increase()``. A restarted
instance starts again from zero, which ``increase()`` reads as a counter reset. A lost
push costs a sample, never a count: the next push carries the running total.
"""

from typing import Literal

from control_plane.config import settings

SERIES = "onprem_ai_control_plane_requests_refused_total"

#: The route label of a request that matched no route.
UNROUTED_ROUTE = "unrouted"

StatusClass = Literal["4xx", "5xx"]

_LabelSet = tuple[str, str, str, str]


def _escape_label_value(value: str) -> str:
    """Escape a Prometheus label value (backslash, quote, newline)."""
    return value.replace("\\", "\\\\").replace('"', '\\"').replace("\n", "\\n")


def status_class_of(status_code: int) -> StatusClass | None:
    """The failure class of a status, or None for a status that is not a failure."""
    if 400 <= status_code < 500:
        return "4xx"
    if 500 <= status_code < 600:
        return "5xx"
    return None


class RefusedRequestCounter:
    """The running count per label set, in this process."""

    def __init__(self) -> None:
        self._counts: dict[_LabelSet, int] = {}

    def count(self, *, caller: str, authentication: str, status_code: int, route: str) -> None:
        """Count one refused or failed request; a status below 400 is not one."""
        status_class = status_class_of(status_code)
        if status_class is None:
            return
        key = (caller, authentication, status_class, route)
        self._counts[key] = self._counts.get(key, 0) + 1

    def counts(self) -> dict[_LabelSet, int]:
        return dict(self._counts)

    def lines(self) -> list[str]:
        """The cumulative counts as text-exposition lines, without timestamps."""
        instance = _escape_label_value(str(settings.cp_backend_instance_id))
        return [
            f'{SERIES}{{caller="{_escape_label_value(caller)}",'
            f'authentication="{_escape_label_value(authentication)}",'
            f'status_class="{status_class}",'
            f'route="{_escape_label_value(route)}",'
            f'cp_backend_instance_id="{instance}"}} {value}'
            for (caller, authentication, status_class, route), value in sorted(
                self._counts.items()
            )
        ]

    def clear(self) -> None:
        """Forget every count; for tests."""
        self._counts.clear()


#: This process's counter: one per control-plane backend instance.
refused_request_counter = RefusedRequestCounter()
