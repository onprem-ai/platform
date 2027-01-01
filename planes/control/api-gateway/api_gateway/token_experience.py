"""Per-request measurements in the gateway's existing live traffic window.

Identity is limited to a random request id and the deployed model, service and replica.
No API key, user, prompt, answer or engine error text enters a sample.
Sampling must never delay forwarding a response.
"""
from __future__ import annotations

import asyncio
import time
from copy import copy
from random import getrandbits
from weakref import WeakValueDictionary

from pydantic import BaseModel, ConfigDict

# Bounds per gateway per publication. A burst leaves a visible gap, not a growing queue.
MAX_REQUESTS = 512


class Generation(BaseModel):
    model_config = ConfigDict(strict=True, extra="forbid")

    request_id: str
    routing_model_id: str | None = None
    inference_service_id: str | None = None
    inference_service_replica_id: str | None = None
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


class GenerationCounters:
    """Only scalar observations from the existing usage scan. Never retain event data."""

    def __init__(self, started_at: float) -> None:
        self.request_id = getrandbits(128)  # Local correlation only.
        self.started_at = started_at
        self.started_wall_time = time.time() - (time.perf_counter() - started_at)
        self.first_token_at: float | None = None
        self.ended_at: float | None = None
        self.routing_model_id: str | None = None
        self.inference_service_id: str | None = None
        self.inference_service_replica_id: str | None = None
        self.output_events = 0
        self.output_tokens: int | None = None
        self.http_status: int | None = None
        self.engine_status: int | None = None
        self.failure: str | None = None
        self.outcome = "running"
        self.response_error = False
        self.stream_completed: bool | None = None  # None for a non-streaming response.

    def _failure(self) -> str | None:
        if self.engine_status:
            return f"engine_http_{self.engine_status}"
        if self.failure or self.ended_at is None or (self.http_status or 0) >= 400:
            return self.failure
        if self.response_error:
            return "stream_error" if self.stream_completed is not None else "response_error"
        if self.stream_completed is False and self.outcome == "served":
            return "stream_cut"
        return None

    def _elapsed_ms(self, end: float | None) -> int | None:
        return None if end is None else round((end - self.started_at) * 1000)

    def measurement(self) -> Generation:
        failure = self._failure()
        outcome = self.outcome
        if self.ended_at is not None:
            if outcome in ("aborted", "client_disconnected"):
                outcome = "aborted"
            elif failure or (self.http_status or 0) >= 400:
                outcome = "failed"
        return Generation(
            request_id=f"{self.request_id:032x}",
            routing_model_id=self.routing_model_id,
            inference_service_id=self.inference_service_id,
            inference_service_replica_id=self.inference_service_replica_id,
            started_at_ms=round(self.started_wall_time * 1000),
            first_token_ms=self._elapsed_ms(self.first_token_at),
            duration_ms=self._elapsed_ms(self.ended_at),
            output_events=self.output_events,
            output_tokens=self.output_tokens,
            http_status=self.http_status,
            outcome=outcome,
            failure=failure,
        )


def _encode_batch(
    observed_at_ms: int, samples: list[GenerationCounters], truncated: bool
) -> str:
    return GenerationBatch(
        observed_at_ms=observed_at_ms,
        requests=[sample.measurement() for sample in samples],
        truncated=truncated,
    ).model_dump_json(exclude_none=True)


class GenerationRecorder:
    """Observe open requests without keeping an abandoned iterator alive."""

    def __init__(self) -> None:
        self._running: WeakValueDictionary[int, GenerationCounters] = WeakValueDictionary()
        self._finished: list[GenerationCounters] = []
        self._truncated = False

    def start(self, started_at: float) -> GenerationCounters | None:
        if len(self._running) >= MAX_REQUESTS:
            self._truncated = True
            return None
        sample = GenerationCounters(started_at)
        self._running[sample.request_id] = sample
        return sample

    def finish(self, sample: GenerationCounters) -> None:
        self._running.pop(sample.request_id, None)
        if len(self._finished) < MAX_REQUESTS:
            self._finished.append(sample)
        else:
            self._truncated = True

    async def take(self) -> str:
        """Detach one tick before yielding. Only open requests can still change."""
        observed_at_ms = round(time.time() * 1000)
        samples, self._finished = self._finished, []
        truncated, self._truncated = self._truncated, False
        samples.extend(copy(sample) for sample in self._running.values())
        if not samples:
            return _encode_batch(observed_at_ms, samples, truncated)
        # The publisher awaits one batch at a time, even if encoding falls behind.
        return await asyncio.to_thread(_encode_batch, observed_at_ms, samples, truncated)
