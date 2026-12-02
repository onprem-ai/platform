// Package processgroup owns the engine executor's process-group
// lifecycle: launch a child in its own process group so it survives its
// parent's death (orphan adoption re-attaches on restart) and a stop
// reaches its descendants; stop it with the SIGTERM→timeout→SIGKILL
// escalation, gated on the child's start identity so a pid the kernel
// reused is never signalled as the engine it once named. The processes
// supervisor (vmagent) keeps its own signal group in
// internal/processes — a deliberate second implementation whose
// supervision lifecycle differs (no identity gate, no group wait), named
// here so no one mistakes this package for a seam it is not.
package processgroup
