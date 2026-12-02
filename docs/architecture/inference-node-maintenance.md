# Inference node maintenance

Maintenance is a temporary state of one inference node: it takes no work, and what ran
on it is stopped. It never changes the desired state. The control plane still wants the
node's replicas; the node holds them stopped and starts them again when maintenance
ends.

- The node owns the state. It keeps it in its own database, so maintenance survives a
  restart and a reboot, and it reports it in every snapshot (`NodeMaintenance` in
  `contracts/proto/onprem_ai/platform/v1/inference_management.proto`).
- Maintenance is requested from the control plane (Servers page, API, MCP) or on the
  node (`onprem-ai-node maintenance start`, `end`, `status`), and each side sees and ends
  what the other started, except a maintenance a software update owns.
- Placing a replica on a node in maintenance is allowed. The control plane records it in
  the desired state, the deploy page notes that the model starts when maintenance ends,
  and the node starts it then. A note, never a refusal.
- A lost connection to the control plane is not a reason for maintenance: a node keeps
  serving without the control plane, deliberately.

## Phases

`accepting_work` -> `entering_maintenance` -> `in_maintenance` -> `accepting_work`

| Phase | Replicas | Replica jobs | Downloads | New work |
|---|---|---|---|---|
| `accepting_work` | run and serve | run | run | starts |
| `entering_maintenance` | keep serving until the grace period ends, then stopped | keep running until they end or the grace period ends, then stopped (CANCELLED) | paused at once; they continue after maintenance | waits |
| `in_maintenance` | stopped | none | paused | waits |

`MAINTENANCE_PHASE_UNSPECIFIED` is a node of a release that does not report maintenance:
it takes work.

The grace period is chosen per request, default 180 seconds (3 minutes). A software
update uses the default; a machine shutdown uses none. When it ends, the node stops what
still runs the way a desired state that drops it does (drain, stop, release the GPUs).

Ending maintenance from `entering_maintenance` or `in_maintenance` returns the node to
`accepting_work`: it starts its desired replicas, continues the paused downloads, and
starts work that waited. A replica job stopped by maintenance is not run again: a job is
a one-time run whose result the operator reads. It ends CANCELLED with the cancellation
code `stopped-for-maintenance`, whose message names the reason and says to start the job
again once maintenance ends (the codes are listed on `InferenceServiceReplicaJob`'s
`cancellation`).

## Reasons and requesters

| Reason | Started by | Ended by |
|---|---|---|
| `operator-requested` | an operator, on the control plane or on the node | an operator, on either side |
| `software-update` | a software update whose method is `in-place-with-maintenance` (`docs/architecture/updates.md`) | the update itself: the new release once it is healthy, the previous one after a rollback, at once when the update fails before the switch; an operator cannot end it early |
| `machine-shutdown` | the machine shutting down | the node's next start |

Who started a maintenance is a `MaintenanceRequester`, named by who acted:
`control_plane_user` (a person through the control plane; the control plane's audit
record of the request names the account and the API key), `node_command_user` (a person
on the machine: the user the command ran as, `SUDO_USER` under sudo) or `node_automatic`
(the node with no command to it). The valid pairs are `operator-requested` with
`control_plane_user` or `node_command_user`, `software-update` with `control_plane_user`,
and `machine-shutdown` with `node_automatic`; the node refuses any other pair as a defect.
The operator's note is free text, cropped at 500 characters and never refused.

A maintenance an operator started earlier stays through a software update: the update
switches in it without a grace period of its own and leaves it in place, so the models
stay stopped until the operator ends it.

### Machine shutdown

The node's service stops for every software update and restart too, and then its
replicas keep running and the next start adopts them. Only a machine shutdown stops them
first. When its service stops, the node asks systemd (`systemctl is-system-running`);
only the answer `stopping` is a machine shutdown, and an answer it cannot read is not
one, so a node never stops its models on a guess. It then stops its replicas and jobs at
once, within 60 seconds, inside systemd's default stop timeout of 90 seconds; the
container runtime still runs then, because the node's unit starts after it and stops
before it. On a machine without systemd the node does not enter this maintenance.

## The control plane

The control plane asks the node over the management stream (`MaintenanceRequest` with
`StartMaintenance` or `EndMaintenance`) and answers with the resulting
`NodeMaintenance` once the node recorded it.

- `POST /api/v1/inference-nodes/start-maintenance` `{inference_node_id, note,
  grace_period_seconds}`. 409 `maintenance-already-started` when the node is entering or
  in maintenance, `maintenance-not-supported` for a node of a release without it.
- `POST /api/v1/inference-nodes/end-maintenance` `{inference_node_id}`. 409
  `maintenance-ended-by-software-update` while an update owns it,
  `maintenance-not-started` when the node accepts work. `end` answers when the node
  takes work again, not when its replicas serve.
- Every 409 carries its code in the header `X-Refusal-Code`.
- The inference node list and the Servers card show the phase with its reason, note,
  who asked and since when, and the grace period counting down. The Start and End
  maintenance actions are always drawn, disabled with the reason when not possible.
  The maintenance badge on a Servers card is drawn only while the node is entering or in
  maintenance, beside the connection badge, as the `Update required` badge is: a
  sanctioned exception to the rule against conditional UI elements.
- Every start and end is an audit record, from either side: the node's own audit records
  reach the control plane with the rest of its audit log.
- The uptime bars count a replica stopped by maintenance as planned, not as an outage.

Maintenance is not an administrative state: an inference node's `administrative_state`
is `active` or `removed` (`docs/architecture/inference-mesh-connectivity.md`).
