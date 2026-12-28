# Flagged gaps

Record an open problem with the observation that would close it. Remove the
entry when the implementation and its checks cover it.

## Inference node

- [ ] **Windows artifact.** The [packaging requirements](../../planes/inference/native-packaging.md)
  defer Windows support. Track the pieces together so a build alone does
  not count as support.
  1. Pin the Windows build, NVML bindings and signing toolchain.
  2. Install an Authenticode-signed `onprem-ai-inference-node-windows-amd64`
     artifact as a Windows service and verify it starts.
  3. Collect the machine UUID, board and chassis serials, `MachineGuid`,
     physical MAC addresses, disk serials and GPU UUIDs. Verify that
     [the same machine](hardware-fingerprint-reidentification.md) can be
     recognized after switching between Windows and Linux.
  4. Replace the Windows fallback in `internal/nodeexclusivity/scan_other.go`
     with a process scan that names the holder when refusing a second node.
  5. Supply a Windows boot identifier through `BootID()` and verify it
     changes on reboot.
  6. Verify direct-process execution and report container availability
     only when a probe confirms compute device visibility inside the VM.

- [ ] **Progress during a long snapshot.** A node can report “Resolving
  file list” once and then suppress identical observations while the
  control plane expires progress from Redis after 60 seconds. Keep a
  transfer visible during a longer listing. Trace the CohereLabs stall
  through the provider and the model storage channel, then decide whether
  the one-hour limit on lack of progress should be shorter.

- [ ] **Three waits in tests.** Replace the polling loops in
  `tests/gpuhost/e2e_test.go` and `tests/gpuhost/common_test.go` with
  `testwait.Eventually` and a useful failure message. In
  `internal/modelweights/reconciler_test.go` signal that the background
  operation is in flight before asserting. Verify all three with `-race`.

- [ ] **Cache mismatch during redeploy.** Exercise an inconsistent cached
  file set on a second deploy. Reconcile and verify the inventory or
  invalidate it and download a clean copy. On failure the replica status
  must retain the full reason an operator needs to act.

## Control plane and interfaces

- [ ] **Frontend schema drift.** Generate the REST types from the backend
  schema, check the generated artifact in CI and use it in the web app.
  A response field rename without a matching frontend change should fail
  type checking. Cover Socket.IO payloads separately.

- [ ] **Routes without a page.** Review the routes outside the Admin UI
  inventory. Record the agent or script use for each intentional exception
  and remove any route without a consumer. In particular, scripts read
  live channels over HTTP while the web UI subscribes over Socket.IO.

- [ ] **Command routes.** Review the remaining `/api/config/*` operations
  and the auth, docs, gateway, status and version paths outside `/api/v1/`.
  Move applicable operations and their frontend and MCP callers to the
  command naming convention. Document any intentional exception.

- [ ] **MCP operation metadata.** `control_plane/mcp_endpoint.py` infers
  read-only and destructive behavior from HTTP methods and verb lists.
  A new read-only POST can be reported as a write. Declare these properties
  and an operator-facing title on each route and check for missing values.

- [ ] **Inference node audit delivery.** Connect `audit.NewDeliveryStream`
  to the receiver described in [the audit architecture](../architecture/audit-log.md).
  Verify that the control plane can join the actor, revision and machine.
