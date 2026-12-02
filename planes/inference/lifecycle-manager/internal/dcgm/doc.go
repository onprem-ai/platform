// Package dcgm owns DCGM health monitoring on this inference node: gate 4
// of the NVIDIA detection chain (is DCGM available on this host?) and the
// node-managed DCGM exporter container docs/architecture/hardware-detection.md
// describes — pulled by digest, started with the GPUs attached and
// the node's own counters file bind-mounted read-only (the pinned image's
// default counter set plus the four NVLink error counters, written into the
// node's data directory), scraped for the device-health metrics (XID
// errors, ECC counters, row remapping, power and temperature violations,
// PCIe and NVLink link errors, memory temperature), its health events
// recorded in the audit ledger and as error reports, and stopped at
// shutdown.
//
// DCGM is a health-monitoring sidecar, never a second per-process source:
// the exporter's per-process data, where it exists at all, is the same NVML
// per-process tables this node already reads directly (docs/architecture/
// gpu-observability.md, "Device health: NVML counters and the DCGM
// exporter").
// What DCGM adds is device-level health fields the node's own reads do not
// carry, and that is the only thing this package consumes from it.
//
// The exporter is conditional by design: it is never started unless the
// detection chain reports the NVIDIA driver usable and Docker available, and
// on macOS, AMD, or Docker-less nodes the capability is not_checked or
// not_applicable rather than an error (the non-blocking health gate).
package dcgm
