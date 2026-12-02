"""Benchmarking one inference service replica: the load generator as a replica job, its
output read into results and a deploy profile benchmark file
(docs/proposals/replica-benchmark-runs.md)."""

from control_plane.replica_benchmarks.api import router

__all__ = ["router"]
