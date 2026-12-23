"""How many different control plane API keys that do not work one address may present.

Guessing a key means presenting one wrong key after the other, so the limit counts
*different* keys that failed, per source address: after
``FAILED_KEY_LIMIT`` of them within ``FAILED_KEY_WINDOW_SECONDS``, a key this
control-plane backend instance does not know yet is refused before it is checked
(HTTP 429), a right one included, or a guess that hits would be told so.

What is not guessing is not slowed down:

- A key that verified here within ``VERIFIED_KEY_MEMORY_SECONDS`` is always checked:
  the agents and scripts behind an address keep working while something else there
  guesses.
- A key that already failed within the window is checked again and gets its own reason:
  a client that repeats one revoked key counts once, however often it asks, and can
  never lock out its neighbours.

The counts live in this instance's memory, on purpose. They are not state anyone reads
later: losing them at a restart gives an address its next ``FAILED_KEY_LIMIT`` guesses,
and with several instances the limit holds for each one, both of which a random key's
length outweighs by far. Redis is a notification bus here and a table would write a row
per guess, which hands the guesser the database.
"""

from __future__ import annotations

import ipaddress
import time
from collections import OrderedDict
from collections.abc import Callable
from math import ceil

#: Different failed keys of one address within the window before new ones are refused.
#: Far above what the clients behind one address get wrong, and 7200 guesses a day
#: against at least 50 random bits.
FAILED_KEY_LIMIT = 50
FAILED_KEY_WINDOW_SECONDS = 600.0
#: How long a key that verified is remembered: longer than an agent's pause between calls.
VERIFIED_KEY_MEMORY_SECONDS = 86400.0
#: The most addresses and verified keys remembered, the longest unused dropped first, so
#: a caller with many addresses cannot grow this process's memory.
MAXIMUM_ADDRESSES = 10_000
MAXIMUM_VERIFIED_KEYS = 10_000


def _counted_address(source_address: str | None) -> str | None:
    """The address a failure counts for: an IPv6 address counts as its /64, the smallest
    network one customer gets, because its owner can use every address in it."""
    if source_address is None:
        return None
    try:
        address = ipaddress.ip_address(source_address)
    except ValueError:
        return source_address
    if isinstance(address, ipaddress.IPv6Address):
        if address.ipv4_mapped is not None:
            return str(address.ipv4_mapped)
        return str(ipaddress.ip_network((int(address), 64), strict=False))
    return str(address)


class FailedKeyLimit:
    """The failed keys per address and the keys that verified, by their digests."""

    def __init__(self, clock: Callable[[], float] = time.monotonic) -> None:
        self._clock = clock
        #: Per address, each failed key's digest and when it first failed, oldest first.
        self._failed: OrderedDict[str | None, OrderedDict[str, float]] = OrderedDict()
        self._verified: OrderedDict[str, float] = OrderedDict()

    def seconds_until_checked(self, source_address: str | None, key_digest: str) -> int | None:
        """None when the key may be checked now; otherwise after how many seconds a new
        key from this address is checked again.

        A key that may be checked is counted as failed from here on, until ``verified``
        or ``not_checked`` takes it back: a burst of guesses sent at once is counted
        before the first answer.
        """
        now = self._clock()
        verified_at = self._verified.get(key_digest)
        if verified_at is not None and now - verified_at < VERIFIED_KEY_MEMORY_SECONDS:
            return None
        address = _counted_address(source_address)
        failed = self._failed.setdefault(address, OrderedDict())
        self._failed.move_to_end(address)
        while len(self._failed) > MAXIMUM_ADDRESSES:
            self._failed.popitem(last=False)
        while failed and now - next(iter(failed.values())) >= FAILED_KEY_WINDOW_SECONDS:
            failed.popitem(last=False)
        if key_digest in failed:
            return None
        if len(failed) >= FAILED_KEY_LIMIT:
            oldest = next(iter(failed.values()))
            return max(1, ceil(oldest + FAILED_KEY_WINDOW_SECONDS - now))
        failed[key_digest] = now
        return None

    def verified(self, source_address: str | None, key_digest: str) -> None:
        """The key works: it is no failure, and it stays checked for a day."""
        self.not_checked(source_address, key_digest)
        self._verified[key_digest] = self._clock()
        self._verified.move_to_end(key_digest)
        while len(self._verified) > MAXIMUM_VERIFIED_KEYS:
            self._verified.popitem(last=False)

    def not_checked(self, source_address: str | None, key_digest: str) -> None:
        """The check itself broke off (the database did not answer): nothing is known
        about the key, so it does not count."""
        failed = self._failed.get(_counted_address(source_address))
        if failed is not None:
            failed.pop(key_digest, None)

    def clear(self) -> None:
        self._failed.clear()
        self._verified.clear()


#: This control-plane backend instance's one limit: the API, the MCP endpoint and git
#: check keys through one function (``auth._verified_control_plane_api_key_user``).
failed_key_limit = FailedKeyLimit()
