# When to close an abandoned console log stream

[Console streams, follows and archives](../../contracts/management.md#console-log-streams)
are implemented. A follow has a lease. A deployment stream can also end when
a node reconnects and reports that the process is gone.

How long should the control plane leave an operation stream open when
the node never reconnects? Decide when to mark it interrupted and whether
to use the same timeout as the operation for software updates, verification
runs and image cleanups. A missing log must never block the operation.
