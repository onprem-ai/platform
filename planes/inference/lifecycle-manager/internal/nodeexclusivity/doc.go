// Package nodeexclusivity enforces the one-inference-node-per-machine rule
// at start: an inference node is the single manager of its machine, and two
// node processes would manage the same GPUs and containers, serve one
// health and status socket and bind the one metrics relay port.
//
// Ensure runs before this node starts any listener. It scans for another
// running inference-node process and refuses, naming the holder completely
// (pid, user, start time, and the systemd unit when one owns it) and the
// next step. With Takeover it stops the other node process instead —
// SIGTERM, a bounded wait, then SIGKILL — re-scans for a systemd revival,
// and only then starts, refusing with the exact operator instruction when
// the stop is refused (another user's process) or the process comes back
// (a systemd service with Restart=always). The diagnostics socket is
// checked next: a process that answers on it is refused and never killed,
// and a socket file nothing answers on (a node that crashed left it) is
// removed. The fixed loopback port is probed last: a port held by a
// process that is not a detected inference node is never killed — the
// refusal names the port and how to find its holder.
//
// Detection is the Linux procfs (cmdline, status, cgroup, stat) behind an
// injected procfs root; the signal path is an injected seam, so tests
// simulate EPERM and revival without real processes. The other operating
// systems get the honest stub: the socket check and the port probe alone,
// and a takeover refusal that says process-scan takeover is Linux-only for
// now.
package nodeexclusivity
