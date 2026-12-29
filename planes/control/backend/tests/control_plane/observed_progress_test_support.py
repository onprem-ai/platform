"""An in-memory Redis double for the control plane's Redis caches and buses.

The observed-progress cache is created with ``decode_responses=False``, so this double
stores and returns bytes exactly as ``redis.asyncio`` does; the console log buffer's
Redis Stream operations and the console log bus's Pub/Sub operations follow the same
rule. ``fail_with`` makes every call raise, which is how the tests prove a Redis outage
keeps its complete reason.
"""

import asyncio
import fnmatch

from redis.exceptions import RedisError, ResponseError


def _stream_id_key(entry_id: bytes) -> tuple[int, int]:
    """One Redis stream id as its ``(milliseconds, sequence)`` pair, for numeric order.

    An id that is not ``<ms>-<seq>`` compares as zero-zero, exactly as forgiving as
    this double needs to be for the ids the production code writes.
    """
    try:
        milliseconds, sequence = entry_id.decode("utf-8").split("-", 1)
        return int(milliseconds), int(sequence)
    except (ValueError, UnicodeDecodeError):
        return 0, 0


class FakePipeline:
    """What ``redis.asyncio``'s pipeline does: buffer commands, run them on ``execute``.

    Buffered commands return the pipeline itself rather than a coroutine, exactly as
    ``redis.asyncio.client.Pipeline`` does, so production code that forgets to await
    ``execute`` fails here too.
    """

    def __init__(self, redis: "FakeRedis") -> None:
        self._redis = redis
        self._buffered: list[tuple[str, tuple, dict]] = []

    async def __aenter__(self) -> "FakePipeline":
        return self

    async def __aexit__(self, *_exception) -> bool:
        return False

    def delete(self, *names: str) -> "FakePipeline":
        self._buffered.append(("delete", names, {}))
        return self

    def hset(self, name: str, mapping: dict[str, str]) -> "FakePipeline":
        self._buffered.append(("hset", (name,), {"mapping": mapping}))
        return self

    def expire(self, name: str, seconds: int) -> "FakePipeline":
        self._buffered.append(("expire", (name, seconds), {}))
        return self

    def xadd(
        self,
        name: str,
        fields: dict[str, str],
        id: str | None = None,
        minid: str | None = None,
        maxlen: int | None = None,
        approximate: bool = True,
    ) -> "FakePipeline":
        self._buffered.append(
            (
                "xadd",
                (name, fields),
                {"id": id, "minid": minid, "maxlen": maxlen, "approximate": approximate},
            )
        )
        return self

    def xtrim(self, name: str, maxlen: int, approximate: bool = True) -> "FakePipeline":
        self._buffered.append(("xtrim", (name,), {"maxlen": maxlen, "approximate": approximate}))
        return self

    async def execute(self) -> list:
        self._redis.executed_pipelines.append(
            [command for command, _args, _kwargs in self._buffered]
        )
        self._redis._maybe_fail()
        results = [
            await getattr(self._redis, command)(*args, **kwargs)
            for command, args, kwargs in self._buffered
        ]
        self._buffered.clear()
        return results


class FakePubsub:
    """What ``redis.asyncio``'s pubsub does, for one subscribed channel.

    Real Pub/Sub delivers only what was published while subscribed, so the cursor is
    taken at subscribe time; an empty queue answers ``None`` after yielding, which is
    what the production loops' ``continue`` expects.
    """

    def __init__(self, redis: "FakeRedis") -> None:
        self._redis = redis
        self._channel: str | None = None
        self._cursor = 0

    async def subscribe(self, channel: str) -> None:
        self._redis._maybe_fail()
        self._channel = channel
        self._cursor = len(self._redis.published_messages)

    async def get_message(
        self, ignore_subscribe_messages: bool = True, timeout: float | None = None
    ) -> dict | None:
        self._redis._maybe_fail()
        while self._cursor < len(self._redis.published_messages):
            channel, payload = self._redis.published_messages[self._cursor]
            self._cursor += 1
            if channel == self._channel:
                return {"channel": channel.encode("utf-8"), "data": payload}
        await asyncio.sleep(0.01)
        return None

    async def unsubscribe(self, channel: str) -> None:
        self._channel = None

    async def aclose(self) -> None:
        self._channel = None


class FakeRedis:
    def __init__(self, *, fail_with: RedisError | None = None) -> None:
        self.hashes: dict[str, dict[bytes, bytes]] = {}
        # One list of (id, fields) per stream key, ids as bytes, ascending.
        self.streams: dict[str, list[tuple[bytes, dict[bytes, bytes]]]] = {}
        self.expirations: dict[str, int] = {}
        # One (channel, payload) pair per published message, payloads as bytes.
        self.published_messages: list[tuple[str, bytes]] = []
        self.closed = False
        # One entry per executed pipeline, listing the commands it carried.
        self.executed_pipelines: list[list[str]] = []
        self._fail_with = fail_with

    def pipeline(self, transaction: bool = True) -> FakePipeline:
        return FakePipeline(self)

    def pubsub(self) -> FakePubsub:
        return FakePubsub(self)

    def _maybe_fail(self) -> None:
        if self._fail_with is not None:
            raise self._fail_with

    async def ping(self) -> bool:
        self._maybe_fail()
        return True

    async def hset(self, name: str, mapping: dict[str, str]) -> int:
        self._maybe_fail()
        stored = self.hashes.setdefault(name, {})
        for field, value in mapping.items():
            stored[field.encode("utf-8")] = value.encode("utf-8")
        return len(mapping)

    async def hgetall(self, name: str) -> dict[bytes, bytes]:
        self._maybe_fail()
        return dict(self.hashes.get(name, {}))

    async def delete(self, *names: str) -> int:
        self._maybe_fail()
        removed = 0
        for name in names:
            removed += 1 if self.hashes.pop(name, None) is not None else 0
            removed += 1 if self.streams.pop(name, None) is not None else 0
            self.expirations.pop(name, None)
        return removed

    async def expire(self, name: str, seconds: int) -> bool:
        self._maybe_fail()
        self.expirations[name] = seconds
        return name in self.hashes or name in self.streams

    async def xadd(
        self,
        name: str,
        fields: dict[str, str],
        id: str | None = None,
        minid: str | None = None,
        maxlen: int | None = None,
        approximate: bool = True,
    ) -> str:
        """Append one entry, with Redis's explicit-id semantics.

        An explicit id must be strictly greater than the stream's last id --
        anything else raises, exactly as Redis raises ("The ID specified in
        XADD must be greater than the last ID"), whether the entry re-sends
        one already present or names something lower: Redis has no
        identical-payload no-op, and this double once pretended it did, which
        is how a buffer promise nobody verified survived its own test. Ids
        compare as Redis compares them, ``(milliseconds, sequence)``
        numerically, not as bytes.
        """
        self._maybe_fail()
        entries = self.streams.setdefault(name, [])
        entry_id = (id or "*").encode("utf-8")
        entry_key = _stream_id_key(entry_id)
        encoded = {
            field.encode("utf-8"): value.encode("utf-8")
            for field, value in fields.items()
        }
        if id is not None and entries and entry_key <= _stream_id_key(
            entries[-1][0]
        ):
            # Redis's own words, which production code recognizes.
            raise ResponseError(
                "The ID specified in XADD is equal or smaller than the target stream top item"
            )
        entries.append((entry_id, encoded))
        if minid is not None:
            # MINID trims every entry with an id lower than the threshold.
            threshold = _stream_id_key(
                (minid if "-" in minid else f"{minid}-0").encode("utf-8")
            )
            entries[:] = [entry for entry in entries if _stream_id_key(entry[0]) >= threshold]
        if maxlen is not None:
            # MAXLEN keeps the newest entries; exact here, as approximate=False asks.
            del entries[: max(0, len(entries) - maxlen)]
        return id or "*"

    async def xrevrange(self, name: str, max: str = "+", min: str = "-", count: int | None = None) -> list:
        """Entries newest first, as ``redis.asyncio`` returns them."""
        entries = list(reversed(await self.xrange(name, min=min, max=max)))
        return entries if count is None else entries[:count]

    async def scan_iter(self, match: str | None = None, _type: str | None = None):
        """Keys filtered by a glob and a type, as Redis's SCAN MATCH ... TYPE filters."""
        self._maybe_fail()
        names = {"stream": set(self.streams), "hash": set(self.hashes)}.get(
            _type or "", set(self.streams) | set(self.hashes)
        )
        for name in sorted(names):
            if match is None or fnmatch.fnmatchcase(name, match):
                yield name

    async def xtrim(self, name: str, maxlen: int, approximate: bool = True) -> int:
        self._maybe_fail()
        entries = self.streams.get(name)
        if entries is None:
            return 0
        removed = max(0, len(entries) - maxlen)
        if removed:
            del entries[:removed]
        return removed

    async def xrange(self, name: str, min: str = "-", max: str = "+") -> list:
        """Entries with ids in [min, max], as ``redis.asyncio`` returns them.

        Ids in this double are ``0-<sequence>`` strings, as the console log buffer
        writes them, and compare numerically as Redis stream ids do.
        """
        self._maybe_fail()
        entries = self.streams.get(name, [])
        min_key = _stream_id_key((min if min != "-" else "0-0").encode("utf-8"))
        max_key = (
            _stream_id_key(max.encode("utf-8"))
            if max != "+"
            else (float("inf"), float("inf"))
        )
        results = []
        for entry_id, fields in entries:
            entry_key = _stream_id_key(entry_id)
            if entry_key < min_key or entry_key > max_key:
                continue
            results.append((entry_id, dict(fields)))
        return results

    async def publish(self, channel: str, message: str | bytes) -> int:
        self._maybe_fail()
        payload = message.encode("utf-8") if isinstance(message, str) else message
        self.published_messages.append((channel, payload))
        return 1

    async def aclose(self) -> None:
        self.closed = True
