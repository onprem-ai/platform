"""The network ranges a control plane API key works from: its address limit.

A key's ``allowed_source_ranges`` (``control_plane_api_keys.allowed_source_ranges``) is
a list of CIDR ranges in the one spelling ``normalized_source_ranges`` writes; no limit
is NULL, never an empty list and never a range that holds every address. The key
verifier (``control_plane.auth``) asks ``source_address_is_allowed`` on every request,
and the create route asks ``source_ranges_are_within`` so a key with a limit never
makes a key with a wider one.

Pure functions: nothing here reads a request or the database.
"""

import ipaddress

from control_plane.smoke_test_failures import operator_message

#: The most ranges one key's address limit holds.
MAXIMUM_SOURCE_RANGES = 8

_Network = ipaddress.IPv4Network | ipaddress.IPv6Network

#: An IPv4 address written as IPv6 (``::ffff:203.0.113.7``) lies in this range; the
#: IPv4 address is its last 32 bits.
_IPV4_MAPPED_PREFIX_BITS = 96


class SourceRangesRefused(Exception):
    """An address limit that cannot be stored; the message names the entry and the
    rule it breaks, and what to give instead, in operator words."""


def _refusal(cause: str, *fix: str) -> SourceRangesRefused:
    return SourceRangesRefused(
        operator_message(
            "The address limit of the control plane API key was not accepted.",
            [cause],
            list(fix),
        )
    )


def _ipv4_range_of_a_mapped_range(network: _Network) -> _Network:
    """The IPv4 range an IPv4-mapped IPv6 range names (``::ffff:203.0.113.0/120`` is
    ``203.0.113.0/24``); any other range as it is. A request's address is compared as
    IPv4 when it is IPv4-mapped, so the stored range has to be the IPv4 one to match."""
    if not isinstance(network, ipaddress.IPv6Network):
        return network
    if network.prefixlen < _IPV4_MAPPED_PREFIX_BITS:
        return network
    ipv4_address = network.network_address.ipv4_mapped
    if ipv4_address is None:
        return network
    return ipaddress.IPv4Network(
        (int(ipv4_address), network.prefixlen - _IPV4_MAPPED_PREFIX_BITS)
    )


def _range_of_entry(entry: str) -> _Network:
    """One entry as its range, or ``SourceRangesRefused`` naming the entry and the rule."""
    text = entry.strip()
    if "%" in text:
        raise _refusal(
            f"the entry {entry!r} carries a scope id (the part after %), which names a "
            "network interface of one machine, not an address the control plane sees",
            "Give the address without the % part, or the range the agent's requests "
            "come from.",
        )
    try:
        network = ipaddress.ip_network(text, strict=True)
    except ValueError as strict_error:
        try:
            containing_range = ipaddress.ip_network(text, strict=False)
        except ValueError:
            raise _refusal(
                f"the entry {entry!r} is not an IPv4 or IPv6 address or a CIDR range "
                f"({strict_error})",
                "Give each entry as one address (203.0.113.7, 2001:db8::7) or one "
                "CIDR range (203.0.113.0/24, 2001:db8::/64).",
            ) from strict_error
        address = text.split("/", 1)[0]
        raise _refusal(
            f"the entry {entry!r} names an address inside a range, not a range: the "
            "part after the prefix length is not zero",
            f"Give {containing_range} for the whole range, or {address} for the one "
            "address.",
        ) from strict_error
    network = _ipv4_range_of_a_mapped_range(network)
    if network.prefixlen == 0:
        raise _refusal(
            f"the entry {entry!r} holds every address, so it limits nothing",
            "Leave allowed_source_ranges out (null) for a key that works from any "
            "address.",
        )
    return network


def normalized_source_ranges(entries: list[str]) -> list[str]:
    """The address limit as it is stored: each entry as its CIDR range, in the order
    given, duplicates collapsed.

    An entry is one IPv4 or IPv6 address or one CIDR range; an address becomes its
    range (``/32``, ``/128``), and an IPv4 address or range written as IPv6
    (``::ffff:203.0.113.7``) becomes the IPv4 one. Raises ``SourceRangesRefused`` for
    an empty list (no limit is null, never an empty list), more than
    ``MAXIMUM_SOURCE_RANGES`` entries, an entry that is neither an address nor a range,
    a range with host bits set (``10.0.0.5/24``), a scope id (``fe80::1%eth0``), and a
    range that holds every address (``0.0.0.0/0``, ``::/0``)."""
    if not entries:
        raise _refusal(
            "allowed_source_ranges is an empty list, which would name no address at all",
            "Give at least one address or CIDR range, or leave allowed_source_ranges "
            "out (null) for a key that works from any address.",
        )
    if len(entries) > MAXIMUM_SOURCE_RANGES:
        raise _refusal(
            f"allowed_source_ranges holds {len(entries)} entries; a key takes at most "
            f"{MAXIMUM_SOURCE_RANGES}",
            f"Give at most {MAXIMUM_SOURCE_RANGES} entries: one CIDR range can stand "
            "for many addresses.",
        )
    ranges: list[str] = []
    for entry in entries:
        normalized = str(_range_of_entry(entry))
        if normalized not in ranges:
            ranges.append(normalized)
    return ranges


def _comparable_address(
    source_address: str,
) -> ipaddress.IPv4Address | ipaddress.IPv6Address | None:
    """The address as it is compared with a range: without its scope id, and as IPv4
    when it is an IPv4 address written as IPv6. None for text that is no address."""
    try:
        address = ipaddress.ip_address(source_address.split("%", 1)[0])
    except ValueError:
        return None
    if isinstance(address, ipaddress.IPv6Address):
        ipv4_address = address.ipv4_mapped
        if ipv4_address is not None:
            return ipv4_address
    return address


def source_range_of_address(source_address: str | None) -> str | None:
    """The one range a single address is stored as (``203.0.113.7`` is
    ``203.0.113.7/32``, ``2001:db8::7`` is ``2001:db8::7/128``), the way
    ``normalized_source_ranges`` writes it: an IPv4 address written as IPv6 becomes the
    IPv4 one, a scope id is left out. None for an address that is not known or is no IP
    address."""
    if source_address is None:
        return None
    address = _comparable_address(source_address)
    if address is None:
        return None
    return str(ipaddress.ip_network(address))


def source_address_is_allowed(source_address: str | None, ranges: list[str]) -> bool:
    """Whether a request from ``source_address`` lies inside one of a key's stored
    ``ranges``.

    An address that is not known (None), or that is no IP address, is not allowed: a
    limit that lets an unknown caller through is no limit. An IPv4 address written as
    IPv6 (``::ffff:203.0.113.7``, as a dual-stack listener reports it) matches an IPv4
    range. ``ranges`` are stored ranges (``normalized_source_ranges``); one that does not
    parse is a broken record and raises ``ValueError``."""
    if source_address is None:
        return False
    address = _comparable_address(source_address)
    if address is None:
        return False
    return any(address in ipaddress.ip_network(stored_range) for stored_range in ranges)


def _lies_within(inner: _Network, outer: _Network) -> bool:
    if isinstance(inner, ipaddress.IPv4Network) and isinstance(outer, ipaddress.IPv4Network):
        return inner.subnet_of(outer)
    if isinstance(inner, ipaddress.IPv6Network) and isinstance(outer, ipaddress.IPv6Network):
        return inner.subnet_of(outer)
    return False


def source_ranges_are_within(ranges: list[str], limit: list[str]) -> bool:
    """Whether every one of ``ranges`` lies inside one of ``limit``'s ranges: the rule a
    key with an address limit holds a key it makes to. Both are stored ranges
    (``normalized_source_ranges``). A range spread over two of the limit's ranges is not
    within it: each range has to fit into one."""
    limit_networks = [ipaddress.ip_network(stored_range) for stored_range in limit]
    return all(
        any(_lies_within(ipaddress.ip_network(stored_range), outer) for outer in limit_networks)
        for stored_range in ranges
    )
