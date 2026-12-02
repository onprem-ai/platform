"""The host RAM ledger: per replica the larger of booking and measured container memory,
a negative free figure for an overbooked node, and the container limit verdict."""

import uuid

from control_plane.host_ram_allocation import (
    ReplicaContainerMemory,
    ReplicaHostRam,
    free_host_ram_after_draft_bytes,
    host_ram_drafted_by_leaving_replicas,
    host_ram_ledger,
    host_ram_warnings,
)
from control_plane.models import InferenceNodeRow

GIB = 1 << 30


def _replica(replica_id: str, allocated: int | None) -> ReplicaHostRam:
    return ReplicaHostRam(
        inference_service_replica_id=replica_id,
        inference_service_id=f"service-{replica_id}",
        host_ram_allocated_bytes=allocated,
    )


def _container(replica_id: str, used: int | None, limit: int | None = None) -> ReplicaContainerMemory:
    return ReplicaContainerMemory(
        inference_service_replica_id=replica_id, memory_used_bytes=used, memory_limit_bytes=limit
    )


def test_free_host_ram_takes_the_larger_of_booking_and_use_per_replica() -> None:
    """A idles below its 24 GiB booking and keeps it; B holds 30 GiB in two containers
    against a 16 GiB booking; C states no booking and holds 2 GiB; D failed and holds
    nothing, but keeps its booking. 61 GiB total - (24 + 30 + 2 + 16) = -11 GiB."""
    ledger = host_ram_ledger(
        memory_total_bytes=61 * GIB,
        replicas=[
            _replica("a", 24 * GIB),
            _replica("b", 16 * GIB),
            _replica("c", None),
            _replica("d", 16 * GIB),
        ],
        containers=[
            _container("a", 8 * GIB, 48 * GIB),
            _container("b", 20 * GIB),
            _container("b", 10 * GIB, 64 * GIB),
            _container("c", 2 * GIB),
        ],
    )
    assert ledger.host_ram_allocated_bytes == 56 * GIB
    assert ledger.container_memory_used_by_replicas_bytes == 40 * GIB
    assert ledger.free_host_ram_bytes == -11 * GIB
    assert ledger.largest_container_memory_limit_bytes == 64 * GIB
    assert ledger.container_memory_limit_above_total_host_ram is True
    by_replica = {booking.inference_service_replica_id: booking for booking in ledger.replica_bookings}
    assert by_replica["b"].container_memory_used_bytes == 30 * GIB
    assert by_replica["b"].container_memory_limit_bytes == 64 * GIB
    assert by_replica["c"].host_ram_allocated_bytes is None
    assert by_replica["d"].container_memory_used_bytes is None
    assert by_replica["d"].container_memory_limit_bytes is None


def test_a_node_without_a_reported_total_has_no_free_figure() -> None:
    ledger = host_ram_ledger(
        memory_total_bytes=None,
        replicas=[_replica("a", 24 * GIB)],
        containers=[_container("a", None, 48 * GIB)],
    )
    assert ledger.free_host_ram_bytes is None
    assert ledger.container_memory_used_by_replicas_bytes is None
    assert ledger.container_memory_limit_above_total_host_ram is False


def test_leaving_replicas_give_back_what_they_hold_before_the_draft_books() -> None:
    """A holds 30 GiB against a 16 GiB booking and leaves: the draft starts 30 GiB in
    credit, so free after the draft is the ledger's free plus 30 GiB. B stays."""
    inference_node_id = uuid.uuid4()
    ledger = host_ram_ledger(
        memory_total_bytes=64 * GIB,
        replicas=[_replica("a", 16 * GIB), _replica("b", 8 * GIB)],
        containers=[_container("a", 30 * GIB)],
    )
    drafted = host_ram_drafted_by_leaving_replicas({inference_node_id: ledger}, {"a"})

    assert drafted == {inference_node_id: -30 * GIB}
    assert free_host_ram_after_draft_bytes(ledger, drafted[inference_node_id]) == 56 * GIB
    assert free_host_ram_after_draft_bytes(None, 0) is None


def test_an_empty_node_has_its_whole_ram_free() -> None:
    ledger = host_ram_ledger(memory_total_bytes=31 * GIB, replicas=[], containers=[])
    assert ledger.free_host_ram_bytes == 31 * GIB
    assert ledger.host_ram_allocated_bytes == 0
    assert ledger.largest_container_memory_limit_bytes is None
    assert ledger.container_memory_limit_above_total_host_ram is False


def _node() -> InferenceNodeRow:
    return InferenceNodeRow(inference_node_id=uuid.uuid4(), hostname="node-a")


def test_the_warnings_name_the_numbers_and_never_refuse() -> None:
    ledger = host_ram_ledger(
        memory_total_bytes=31 * GIB, replicas=[_replica("a", 24 * GIB)], containers=[]
    )
    (short, limit) = host_ram_warnings(
        label="replica 2 on node-a",
        inference_node=_node(),
        host_ram_allocated_bytes=24 * GIB,
        container_memory_limit_bytes=48 * GIB,
        ledger=ledger,
        drafted_host_ram_bytes=0,
    )
    assert short.code == "host-ram-insufficient"
    assert "Cause: 7 GiB free of 31 GiB host RAM; replica 2 on node-a allocates 24 GiB" in short.message
    assert "overbooked by 17 GiB" in short.message
    assert limit.code == "container-memory-limit-above-host-ram"
    assert "Fix:" in limit.message


def test_a_booking_that_fits_and_a_limit_below_the_ram_warn_about_nothing() -> None:
    ledger = host_ram_ledger(memory_total_bytes=64 * GIB, replicas=[], containers=[])
    assert (
        host_ram_warnings(
            label="the replica",
            inference_node=_node(),
            host_ram_allocated_bytes=24 * GIB,
            container_memory_limit_bytes=40 * GIB,
            ledger=ledger,
            drafted_host_ram_bytes=16 * GIB,
        )
        == []
    )


def test_an_unreported_total_is_said_once_and_no_booking_says_nothing() -> None:
    ledger = host_ram_ledger(memory_total_bytes=None, replicas=[], containers=[])
    (unknown,) = host_ram_warnings(
        label="the replica",
        inference_node=_node(),
        host_ram_allocated_bytes=24 * GIB,
        container_memory_limit_bytes=48 * GIB,
        ledger=ledger,
        drafted_host_ram_bytes=0,
    )
    assert unknown.code == "host-ram-size-unreported"
    assert (
        host_ram_warnings(
            label="the replica",
            inference_node=_node(),
            host_ram_allocated_bytes=None,
            container_memory_limit_bytes=None,
            ledger=ledger,
            drafted_host_ram_bytes=0,
        )
        == []
    )
