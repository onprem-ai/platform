"""The address limit of a control plane API key: what is stored, what is refused with
which words, which address lies inside it, and which limit lies inside another."""

import pytest

from control_plane.source_ranges import (
    MAXIMUM_SOURCE_RANGES,
    SourceRangesRefused,
    normalized_source_ranges,
    source_address_is_allowed,
    source_ranges_are_within,
)
from tests.control_plane.operator_message_support import assert_is_operator_layout


def _refusal_of(entries: list[str]) -> str:
    with pytest.raises(SourceRangesRefused) as refused:
        normalized_source_ranges(entries)
    message = str(refused.value)
    assert_is_operator_layout(message)
    return message


def test_an_address_is_stored_as_its_range() -> None:
    assert normalized_source_ranges(["203.0.113.7", "2001:db8::7"]) == [
        "203.0.113.7/32",
        "2001:db8::7/128",
    ]


def test_a_range_is_stored_as_it_is_in_the_order_given() -> None:
    assert normalized_source_ranges(["2001:db8::/64", "10.0.0.0/8", "192.0.2.0/24"]) == [
        "2001:db8::/64",
        "10.0.0.0/8",
        "192.0.2.0/24",
    ]


def test_duplicates_collapse_whichever_way_they_are_spelled() -> None:
    assert normalized_source_ranges(
        ["203.0.113.7", "203.0.113.7/32", " 203.0.113.7 ", "2001:DB8::7", "2001:db8::7/128"]
    ) == ["203.0.113.7/32", "2001:db8::7/128"]


def test_an_ipv4_address_written_as_ipv6_is_stored_as_the_ipv4_range() -> None:
    assert normalized_source_ranges(["::ffff:203.0.113.7", "::ffff:203.0.113.0/120"]) == [
        "203.0.113.7/32",
        "203.0.113.0/24",
    ]


def test_an_empty_list_is_refused_with_the_way_to_say_no_limit() -> None:
    message = _refusal_of([])

    assert "empty list" in message
    assert "leave allowed_source_ranges out (null)" in message


def test_more_entries_than_the_maximum_are_refused_with_the_count() -> None:
    entries = [f"203.0.113.{host}" for host in range(MAXIMUM_SOURCE_RANGES + 1)]

    message = _refusal_of(entries)

    assert f"holds {MAXIMUM_SOURCE_RANGES + 1} entries" in message
    assert f"at most {MAXIMUM_SOURCE_RANGES}" in message
    assert len(normalized_source_ranges(entries[:MAXIMUM_SOURCE_RANGES])) == MAXIMUM_SOURCE_RANGES


@pytest.mark.parametrize("catch_all", ["0.0.0.0/0", "::/0", "::ffff:0.0.0.0/96"])
def test_a_range_that_holds_every_address_is_refused_with_the_hint(catch_all: str) -> None:
    message = _refusal_of(["203.0.113.7", catch_all])

    assert repr(catch_all) in message
    assert "holds every address" in message
    assert "Leave allowed_source_ranges out (null)" in message


def test_a_range_with_host_bits_set_is_refused_with_the_range_it_probably_means() -> None:
    message = _refusal_of(["10.0.0.5/24"])

    assert "'10.0.0.5/24'" in message
    assert "Give 10.0.0.0/24 for the whole range, or 10.0.0.5 for the one address." in message

    assert "2001:db8::/64" in _refusal_of(["2001:db8::1/64"])


def test_a_scope_id_is_refused() -> None:
    message = _refusal_of(["fe80::1%eth0"])

    assert "'fe80::1%eth0'" in message
    assert "scope id" in message


@pytest.mark.parametrize(
    "entry", ["", "not-an-address", "203.0.113", "203.0.113.7/33", "example.com", "10.0.0.0/8/8"]
)
def test_an_entry_that_is_no_address_and_no_range_is_refused_by_name(entry: str) -> None:
    message = _refusal_of([entry])

    assert repr(entry) in message
    assert "is not an IPv4 or IPv6 address or a CIDR range" in message
    assert "203.0.113.0/24" in message


def test_an_address_inside_a_range_is_allowed_and_one_outside_is_not() -> None:
    ranges = ["203.0.113.0/24", "2001:db8::7/128"]

    assert source_address_is_allowed("203.0.113.7", ranges) is True
    assert source_address_is_allowed("2001:db8::7", ranges) is True
    assert source_address_is_allowed("203.0.114.7", ranges) is False
    assert source_address_is_allowed("2001:db8::8", ranges) is False


def test_an_unknown_address_is_not_allowed() -> None:
    assert source_address_is_allowed(None, ["203.0.113.0/24"]) is False
    assert source_address_is_allowed("not-an-address", ["203.0.113.0/24"]) is False


def test_an_ipv4_mapped_address_matches_an_ipv4_range() -> None:
    assert source_address_is_allowed("::ffff:203.0.113.7", ["203.0.113.7/32"]) is True
    assert source_address_is_allowed("::ffff:203.0.113.8", ["203.0.113.7/32"]) is False
    # A plain IPv6 address never matches an IPv4 range, and the other way round.
    assert source_address_is_allowed("2001:db8::7", ["203.0.113.0/24"]) is False
    assert source_address_is_allowed("203.0.113.7", ["2001:db8::/32"]) is False


def test_a_scope_id_on_the_request_address_does_not_change_the_address() -> None:
    assert source_address_is_allowed("fe80::1%eth0", ["fe80::/64"]) is True


def test_a_stored_range_that_does_not_parse_is_not_passed_over() -> None:
    with pytest.raises(ValueError):
        source_address_is_allowed("203.0.113.7", ["not-a-range"])


def test_ranges_within_a_limit() -> None:
    limit = ["203.0.113.0/24", "2001:db8::/64"]

    assert source_ranges_are_within(["203.0.113.7/32"], limit) is True
    assert source_ranges_are_within(["203.0.113.0/24", "2001:db8::7/128"], limit) is True
    # One range outside is enough.
    assert source_ranges_are_within(["203.0.113.7/32", "198.51.100.7/32"], limit) is False
    # Wider than the limit's range.
    assert source_ranges_are_within(["203.0.112.0/23"], limit) is False
    # The other address family.
    assert source_ranges_are_within(["2001:db9::/64"], limit) is False
    assert source_ranges_are_within(["10.0.0.0/8"], ["2001:db8::/64"]) is False


def test_a_range_spread_over_two_of_the_limits_ranges_is_not_within_it() -> None:
    assert (
        source_ranges_are_within(["203.0.112.0/23"], ["203.0.112.0/24", "203.0.113.0/24"])
        is False
    )
