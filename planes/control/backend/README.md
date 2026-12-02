# Control-plane backend

The active development entry point is `control_plane.main:app`. It provides first-run administrator setup, Argon2 password hashing, and signed session cookies. SQLite stores control-plane state.

The Compose `init` service creates persistent secrets and applies Alembic migrations before the backend starts. It never replaces existing secrets. The backend mounts the secret volume read-only.

## Error reports

Every unexpected failure -- an unhandled exception in an HTTP handler, in the management
stream receive loop or in a Socket.IO handler, and any 5xx -- and every failed request the
error trace policy (`docs/architecture/error-trace-policy.md`) writes one for becomes an
**error report**: a row in `error_reports` and an **error report package** in object
storage under `error-reports/<error_report_id>/`, holding the stack trace with its locals,
the last fifteen minutes of the log, a timeline, a state snapshot, this process's own
measurements and the request. The id is in the answer, so an operator can hand the failure
on without understanding the system. The design is `docs/architecture/error-reports.md`.

Capture runs in two stages (`docs/architecture/error-reports.md`, "Capture in two stages"):
the **seed** in this process, small, bounded and guarded, and the **collector** as
`python -m control_plane.error_reports collect <error_report_id>` in a separate process
whose crash cannot reach this one. A collector that fails leaves the row `PARTIAL` with the
complete reason, and the seed is still downloadable.

The collector caps itself at 512 MiB with `RLIMIT_AS`, which limits the *address space* it
may map, not the memory it touches -- so a `MemoryError` in a `PARTIAL` reason means the
collector asked for more address space than that, usually because a package file it was
building grew far past what a package file should be. The seed is unaffected and still
downloadable; read the reason on the row, not the size on disk.

Error reports written on inference nodes arrive as `NodeEvent.error_report` and land in the
same table; their packages travel to the control plane soon after, one per inference node
at a time, and an operator can ask for one with Retrieve from node.

When you add a caller, call `control_plane.error_reports.record_error_report`; it returns
the id at once and never raises. When you add a package file, give it a description in
`collector.PACKAGE_FILE_DESCRIPTIONS`: the detail page shows it verbatim and needs no
frontend change. Redact everything you write through `control_plane.redaction`.
