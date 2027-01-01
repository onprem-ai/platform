"""Per-request measurements in the gateway's existing live traffic window.

The only identifier is a random local correlation id. No API key, user, prompt, answer
or engine error text enters a sample. Sampling must never delay forwarding a response.
"""
from __future__ import annotations

import time
import uuid
from weakref import WeakValueDictionary

from pydantic import BaseModel, ConfigDict, Field

# Bounds per gateway per publication. A burst leaves a visible gap, not a growing queue.
MAX_REQUESTS = 512


class Generation(BaseModel):
    model_config = ConfigDict(strict=True, extra="forbid")

    request_id: str = Field(default_factory=lambda: uuid.uuid4().hex)
    routing_model_id: str | None = None
    started_at_ms: int
    first_token_ms: int | None = None  # duration, measured on the monotonic clock
    duration_ms: int | None = None
    output_events: int = 0  # cumulative, for the chart's brightness, never token usage
    output_tokens: int | None = None
    http_status: int | None = None
    outcome: str = "running"
    failure: str | None = None


class GenerationBatch(BaseModel):
    model_config = ConfigDict(strict=True, extra="forbid")

    observed_at_ms: int
    requests: list[Generation]
    truncated: bool


class GenerationRecorder:
    """Observe open requests without keeping an abandoned iterator alive."""

    def __init__(self) -> None:
        self._running: WeakValueDictionary[str, Generation] = WeakValueDictionary()
        self._finished: list[Generation] = []
        self._truncated = False

    def start(self, started_at: float) -> Generation | None:
        if len(self._running) >= MAX_REQUESTS:
            self._truncated = True
            return None
        started = time.time() - (time.perf_counter() - started_at)
        sample = Generation(started_at_ms=round(started * 1000))
        self._running[sample.request_id] = sample
        return sample

    def finish(self, sample: Generation) -> None:
        self._running.pop(sample.request_id, None)
        if len(self._finished) < MAX_REQUESTS:
            self._finished.append(sample)
        else:
            self._truncated = True

    def take(self) -> str:
        """Freeze one sample at publication, including requests still waiting."""
        batch = GenerationBatch(
            observed_at_ms=round(time.time() * 1000),
            requests=[*self._finished, *self._running.values()],
            truncated=self._truncated,
        )
        self._finished.clear()
        self._truncated = False
        return batch.model_dump_json(exclude_none=True)
