"""The time windows an operator can pick for a live chart, and the step each is drawn at.

A live chart channel (the Servers page's usage charts, the APIs page's traffic charts)
offers the same four windows, 3, 5, 10 and 15 minutes, with 5 the default. Each channel
draws each window at its own step, because the step is bounded by how often its source
measures: the API gateway counts in 2-second buckets, an inference node reports every
3 seconds. A longer window takes a coarser step so a chart stays about 90 to 150 bars
wide. The Traffic page uses separate 5, 10 and 15 minute windows with raw request
timings at the gateway's native cadence.

The choices and the default live here, on the backend, and travel in every snapshot:
the page renders the picker from them and never decides which windows exist.
"""

from __future__ import annotations

from pydantic import BaseModel, ConfigDict

_STRICT = ConfigDict(extra="forbid", strict=True, frozen=True)

#: The window a subscription gets when it names none.
DEFAULT_WINDOW_MINUTES = 5


class LiveChartWindow(BaseModel):
    """One window a chart can show: how far back, and how far apart its points are."""

    model_config = _STRICT

    window_minutes: int
    step_seconds: int
    include_token_experience: bool = False


class LiveChartWindowChoices(BaseModel):
    """The windows one channel offers, and the one a subscription naming none gets."""

    model_config = _STRICT

    windows: tuple[LiveChartWindow, ...]
    token_experience: LiveChartWindowChoices | None = None
    default_window_minutes: int = DEFAULT_WINDOW_MINUTES

    @property
    def window_minutes_choices(self) -> list[int]:
        return [window.window_minutes for window in self.windows]

    @property
    def longest(self) -> LiveChartWindow:
        return max(self.windows, key=lambda window: window.window_minutes)

    def find(self, window_minutes: int) -> LiveChartWindow | None:
        """The window of that length, or None when this channel does not offer it."""
        for window in self.windows:
            if window.window_minutes == window_minutes:
                return window
        return None

    def default(self) -> LiveChartWindow:
        window = self.find(self.default_window_minutes)
        if window is None:
            raise RuntimeError(
                f"The default chart window of {self.default_window_minutes} minutes is not "
                f"one of the offered windows {self.window_minutes_choices}"
            )
        return window

    def refusal(self, window_minutes: object) -> str:
        """Why a requested window is not served, with the ones that are."""
        return (
            f"{window_minutes!r} minutes is not a window this chart offers; the windows "
            f"are {self.window_minutes_choices} minutes"
        )
