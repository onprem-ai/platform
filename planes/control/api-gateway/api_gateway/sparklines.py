"""The live traffic window of this gateway, for the APIs page's charts.

The VictoriaMetrics push keeps the durable record, but it is a record of the past: an
ingest interval plus a query plus a channel tick is tens of seconds of staleness, which
an operator watching a deployment's first requests experiences as a chart that refuses
to move. This window is the present: the gateway already counts every request, token and
byte in memory, so it also counts them into fixed 2-second buckets and appends each
bucket to a Redis Stream the moment the bucket closes.

One stream per gateway instance, one entry per closed bucket, the entry id the bucket's
start time. Every append trims the stream by time in the same
command (``XADD ... MINID``), so Redis keeps the window and this process holds only the
open bucket and any closed bucket Redis has not taken yet. An entry is written for every
closed bucket, quiet ones included, so a bucket with no entry means "not measured"
(the gateway was down or could not reach Redis), never zero.

Entries carry raw counts, not rates: a rate is a question a reader asks of the counts
over the interval it charts, and the control plane asks it
(``control_plane/api_gateway_sparklines.py``) for whichever window an operator picked.

Redis here is a cache and nothing else. The counters behind every entry are pushed to
VictoriaMetrics, which remains the long-term record. A gateway that dies takes its
stream with it via the TTL.
"""

from __future__ import annotations

import asyncio
import logging
import time
import uuid
from collections.abc import Callable
from typing import Any

import redis.asyncio as aioredis
from pydantic import BaseModel, ConfigDict
from redis.exceptions import ResponseError

from api_gateway.error_reports import FailureStreak
from api_gateway.token_experience import GenerationRecorder

logger = logging.getLogger("uvicorn.error")

#: The bucket every count lands in. The control plane charts at whole multiples of it.
BUCKET_SECONDS = 2
#: How far back each stream reaches: the longest window the APIs page offers.
WINDOW_SECONDS = 900
#: How long a stream stays readable after its last append. A gateway that stops
#: publishing must not keep feeding charts.
WINDOW_KEY_TTL_SECONDS = 30
#: How long after a bucket boundary the publisher appends the bucket that just closed:
#: long enough that the event loop has run the accounting of requests finishing at the
#: boundary, short enough that the chart does not lag.
PUBLISH_DELAY_AFTER_BOUNDARY_SECONDS = 0.2

WINDOW_KEY_PREFIX = "onprem_ai:api_gateway_sparklines"

#: The aggregate stream entry field, a JSON document of the bucket's counts.
BUCKET_FIELD = "bucket"
GENERATION_FIELD = "generations"

_STRICT = ConfigDict(extra="forbid", strict=True)


class ModelBucketCounts(BaseModel):
    """One model's counts in one bucket."""

    model_config = _STRICT

    requests: int = 0
    tokens: int = 0
    bytes: int = 0


class GatewayBucket(BaseModel):
    """One closed bucket as the stream entry carries it."""

    model_config = _STRICT

    bucket_seconds: int
    #: Every byte this gateway delivered in the bucket, attributed to a model or not.
    gateway_bytes: int = 0
    #: The models that had traffic in the bucket; a quiet model is absent, not zero.
    models: dict[str, ModelBucketCounts] = {}


class SparklineRecorder:
    """The open bucket and the closed ones not yet in Redis, fed by the request
    accounting as it counts."""

    def __init__(
        self,
        *,
        bucket_seconds: int = BUCKET_SECONDS,
        clock: Callable[[], float] = time.time,
    ) -> None:
        self._bucket_seconds = bucket_seconds
        self._clock = clock
        self._buckets: dict[int, GatewayBucket] = {}
        self.generations: GenerationRecorder | None = None

    @property
    def bucket_seconds(self) -> int:
        return self._bucket_seconds

    # A request that matched no route has an empty routing model id: its bytes count
    # toward the gateway's total, and it has no model entry -- it is not a model an
    # operator deployed, and a chart keyed by an empty name would be a chart of nothing.

    def record_request(self, *, routing_model_id: str) -> None:
        if routing_model_id:
            self._model_counts(routing_model_id).requests += 1

    def record_tokens(self, *, routing_model_id: str, tokens: int) -> None:
        if tokens > 0 and routing_model_id:
            self._model_counts(routing_model_id).tokens += tokens

    def record_bytes(self, *, routing_model_id: str, byte_count: int) -> None:
        if byte_count <= 0:
            return
        self._current_bucket().gateway_bytes += byte_count
        if routing_model_id:
            self._model_counts(routing_model_id).bytes += byte_count

    def current_bucket_index(self) -> int:
        return int(self._clock() // self._bucket_seconds)

    def _current_bucket(self) -> GatewayBucket:
        index = self.current_bucket_index()
        bucket = self._buckets.get(index)
        if bucket is None:
            bucket = GatewayBucket(bucket_seconds=self._bucket_seconds)
            self._buckets[index] = bucket
        return bucket

    def _model_counts(self, routing_model_id: str) -> ModelBucketCounts:
        bucket = self._current_bucket()
        counts = bucket.models.get(routing_model_id)
        if counts is None:
            counts = ModelBucketCounts()
            bucket.models[routing_model_id] = counts
        return counts

    def closed_buckets(self, *, since_index: int | None) -> list[tuple[int, GatewayBucket]]:
        """Every closed bucket from ``since_index`` (the first not yet published) up to
        the open one, oldest first, quiet ones included; older than the window, none.

        ``since_index`` None (nothing published yet by this process) starts at the
        oldest bucket counted, so a gateway's first entry is its first traffic or the
        bucket before the open one, whichever is older."""
        now_index = self.current_bucket_index()
        oldest_kept = now_index - WINDOW_SECONDS // self._bucket_seconds
        # Buckets that left the window are dropped whether Redis took them or not, so
        # a long Redis outage costs chart points, never unbounded memory.
        self.forget_through(oldest_kept - 1)
        if since_index is None:
            since_index = min([*self._buckets, now_index - 1])
        since_index = max(since_index, oldest_kept)
        return [
            (index, self._buckets.get(index) or GatewayBucket(bucket_seconds=self._bucket_seconds))
            for index in range(since_index, now_index)
        ]

    def forget_through(self, index: int) -> None:
        """Drop the buckets up to ``index``: Redis holds them now, or they left the
        window."""
        for bucket_index in [each for each in self._buckets if each <= index]:
            del self._buckets[bucket_index]


class SparklinePublisher:
    """Appends each closed bucket to this gateway's stream, until cancelled.

    One stream per gateway instance; the control plane sums instances, so two gateways
    are two streams and not a lost update. A failed append is logged and retried with
    the next bucket: the closed buckets stay in memory until Redis takes them (bounded
    by the window), and VictoriaMetrics remains the durable record either way.
    """

    def __init__(
        self,
        *,
        recorder: SparklineRecorder,
        redis_url: str,
        instance_id: str | None = None,
        redis_client: Any | None = None,
    ) -> None:
        self._recorder = recorder
        self._redis_url = redis_url
        self._instance_id = instance_id or f"gateway-{uuid.uuid4()}"
        self._owns_client = redis_client is None
        self._redis_client = redis_client or aioredis.from_url(redis_url)
        self._generations = GenerationRecorder()
        recorder.generations = self._generations
        self._generation_failures = FailureStreak(
            domain="traffic-window", operation="encode the token experience measurements"
        )
        #: The next bucket index to append; None until this process appended one.
        self._next_index: int | None = None
        self._publish_failures = 0
        self._failure_streak = FailureStreak(
            domain="traffic-window", operation="append to the live traffic window in Redis"
        )

    @property
    def window_key(self) -> str:
        return f"{WINDOW_KEY_PREFIX}:{self._instance_id}"

    async def publish_once(self) -> bool:
        """Append every closed bucket not yet in Redis. True on success; a failure is
        counted and logged, and the buckets wait for the next attempt."""
        buckets = self._recorder.closed_buckets(since_index=self._next_index)
        if not buckets:
            return True
        bucket_milliseconds = self._recorder.bucket_seconds * 1000
        newest_index = buckets[-1][0]
        # Keep request detail separate so the aggregate reader need not parse it.
        # Sample once even after an outage, never backfill lost observations.
        try:
            generations = await self._generations.take()
        except Exception as error:  # noqa: BLE001 -- report the cause and preserve aggregate counts
            self._generation_failures.failed(
                f"Encoding token experience measurements failed ({type(error).__name__}): "
                f"{error}. Publishing aggregate counts only for this interval.",
                error,
            )
            generations = None
        else:
            self._generation_failures.succeeded()
        minimum_id = str(newest_index * bucket_milliseconds - WINDOW_SECONDS * 1000)
        try:
            async with self._redis_client.pipeline(transaction=True) as pipeline:
                for index, bucket in buckets:
                    fields = {BUCKET_FIELD: bucket.model_dump_json()}
                    if index == newest_index and generations is not None:
                        fields[GENERATION_FIELD] = generations
                    pipeline.xadd(
                        self.window_key,
                        fields,
                        id=f"{index * bucket_milliseconds}-0",
                        minid=minimum_id,
                    )
                pipeline.expire(self.window_key, WINDOW_KEY_TTL_SECONDS)
                await pipeline.execute()
        except ResponseError as error:
            if "equal or smaller than the target stream top item" not in str(error):
                return self._failed(error)
            # The stream already holds a bucket at or after these (this instance id
            # restarted within the stream's TTL, or the clock stepped back): Redis
            # refuses to reorder the window, and these buckets are left out of it.
            logger.warning(
                "The API gateway traffic window at %s already holds buckets at or after "
                "%s; the %d buckets before that are left out of it: %s",
                self.window_key,
                buckets[0][0] * self._recorder.bucket_seconds,
                len(buckets),
                error,
            )
        except Exception as error:  # noqa: BLE001 -- the reason is preserved verbatim below
            return self._failed(error)
        self._next_index = newest_index + 1
        self._recorder.forget_through(newest_index)
        self._failure_streak.succeeded()
        return True

    def _failed(self, error: Exception) -> bool:
        self._publish_failures += 1
        message = (
            f"Appending to the API gateway traffic window in Redis failed "
            f"({type(error).__name__}): {error} -- the closed buckets stay in memory and the "
            "next bucket retries; VictoriaMetrics remains the durable record"
        )
        self._failure_streak.failed(message, error)
        return False

    async def run(self) -> None:
        """Append each bucket just after it closes, until cancelled."""
        bucket_seconds = self._recorder.bucket_seconds
        while True:
            now = time.time()
            next_boundary = (now // bucket_seconds + 1) * bucket_seconds
            await asyncio.sleep(next_boundary + PUBLISH_DELAY_AFTER_BOUNDARY_SECONDS - now)
            await self.publish_once()

    async def aclose(self) -> None:
        if self._recorder.generations is self._generations:
            self._recorder.generations = None
        if self._owns_client:
            await self._redis_client.aclose()

