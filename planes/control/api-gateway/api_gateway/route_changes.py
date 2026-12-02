"""The API gateway's recent route changes, for the timeline of its error reports.

The route table (``tunnel.InferenceTunnelRegistry``) changes when an inference node
sends a route set and when an inference API tunnel session opens or ends. Each change
that makes a replica routable or takes it out of the routable set is recorded here, with
its moment and its cause: the route set revision, the inference node, the session.

An error report this gateway writes carries the changes of the last fifteen minutes as
its ``timeline.json``, the same file and the same entry shape as the control plane's own
reports, and the control plane merges them with the replica events it stores. So a
report of a request that failed on a replica being removed shows when this gateway
stopped routing to that replica, next to when the replica stopped.

In memory only, bounded by time and by count: the history is evidence for a report
written now, not a record. A restart of the gateway starts it empty, and the route sets
the inference nodes send after the restart fill it again.
"""

from collections import deque
from collections.abc import Callable
from datetime import UTC, datetime, timedelta

from pydantic import BaseModel, ConfigDict

#: How far back a report's timeline reaches: the window of the control plane's own
#: timelines, so both halves of one ``timeline.json`` cover the same span.
ROUTE_CHANGE_WINDOW_SECONDS = 900
#: At most this many changes are kept, however short the window: a node announcing
#: routes in a loop costs the oldest entries, never the gateway's memory.
MAXIMUM_ROUTE_CHANGES = 2000
#: The ``source`` of each entry in a report's ``timeline.json``.
ROUTE_CHANGE_SOURCE = "api-gateway-route"


class RouteChange(BaseModel):
    """One line of a report's ``timeline.json``: when, from where, one sentence."""

    model_config = ConfigDict(extra="forbid", frozen=True, strict=True)

    occurred_at: datetime
    source: str = ROUTE_CHANGE_SOURCE
    summary: str


class RouteChangeHistory:
    """The route changes of the last ``window_seconds``, oldest first."""

    def __init__(
        self,
        *,
        window_seconds: float = ROUTE_CHANGE_WINDOW_SECONDS,
        maximum_changes: int = MAXIMUM_ROUTE_CHANGES,
        clock: Callable[[], datetime] = lambda: datetime.now(UTC),
    ) -> None:
        self._window = timedelta(seconds=window_seconds)
        self._changes: deque[RouteChange] = deque(maxlen=maximum_changes)
        self._clock = clock

    def record(self, summary: str) -> None:
        """Record one change at this moment."""
        now = self._clock()
        self._changes.append(RouteChange(occurred_at=now, summary=summary))
        self._forget_before(now - self._window)

    def recent(self) -> list[RouteChange]:
        """The changes inside the window, oldest first."""
        self._forget_before(self._clock() - self._window)
        return list(self._changes)

    def _forget_before(self, cutoff: datetime) -> None:
        while self._changes and self._changes[0].occurred_at < cutoff:
            self._changes.popleft()
