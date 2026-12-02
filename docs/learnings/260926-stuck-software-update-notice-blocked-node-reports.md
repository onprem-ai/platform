# One Undeliverable Software Update Notice Blocked a Node's Reports for 15 Hours

> **Issue:** After the inference node `host-a` updated itself from 3.1.0 to
> 3.2.0-rc.4 at 02:31, it never delivered another error report to the control
> plane. It logged the same ERROR line every five seconds (11,076 lines by 17:59)
> and wrote a fresh error report on every reconnect. Those reports joined the same
> blocked queue. The node looked healthy everywhere else: connected, serving,
> answering snapshot requests. No alert fired. An operator found it by reading the
> journal.
>
> **Root Cause:** The node's event outbox accepted a `software-update` notice on
> write but could not read one back. The write path checked a three-kind list. The
> read path (`stampEventSequence`) handled only two payload branches and refused
> the third with "no payload branch set; the outbox carries only error reports and
> replica events". The outbox was one queue delivered strictly in order, so the
> refused notice (event 3, the "update completed, healthy" notice) held every
> event behind it. Each failed round was retried as if it were transient.
>
> **Resolution:** Fix the whole class, not just the case. There is now one
> payload-kind table that writing and reading both use, a write-time check, a
> round-trip test over every kind, and a test that ties the table to the
> contract's sequenced `NodeEvent` branches. An event that can never be delivered
> is set aside with its reason and one error report, and the events behind it
> carry on. Each kind is its own event stream with its own sequence and its own
> `ControlHello` cursor. Retries back off, and a failure is logged once, reminded
> every fifteen minutes, and its recovery logged once. New node metrics and five
> alert rules catch this class of fault.

**Date:** 2026-09-26
**Node observed:** `host-a` (192.168.0.193), control plane at 192.168.0.245
**Software:** lifecycle manager 3.2.0-rc.4, updated from 3.1.0 through the control plane
**Fix:** `internal/nodeevents`, `internal/sequenceddelivery`, `internal/state`
(schema migration `node-event-streams`), the management contract's per-stream
cursors, control-plane migration 0052, `planes/control/alert-rules/inference-node-events.yaml` and `inference-node-service.yaml`

---

## The failure chain

```
the update machinery gains a third event kind (software-update)
  -> the write path's vocabulary and the table CHECK are widened to three
    -> the read path's payload switch still knows two
      -> the "healthy" notice written after the switch is unreadable
        -> the outbox is one ordered queue: every later event waits behind it
          -> the failure is retried every 5 s as if transient, logged every time
            -> every reconnect writes a new error report into the same queue
              -> no metric says the queue stopped moving; no rule watches it
                -> 15 hours, 26 error reports undelivered, found by reading a log
```

Each step looked reasonable on its own. What was missing was the handling for an
event that can never be delivered.

## What the evidence showed

- `journalctl -u onprem-ai-inference-node`: the first ERROR at 02:31:55, two
  seconds after the node restarted into 3.2.0-rc.4. 11,076 identical lines by
  17:59. The operator's restart at 17:42 did not clear it; the streak counter
  started again from 1.
- The node's database (read from a copy): `user_version` 1, so the widening
  migration had run. Rows 1–2 were acknowledged error reports. Row 3 was
  `software-update`, unacknowledged. Rows 4–29 were unacknowledged error reports,
  one pair per reconnect.
- Row 3 decoded to a valid notice: phase `healthy`, "The software update to
  3.2.0-rc.4 completed: the new version is running and healthy". The message was
  well formed, and the control plane had a handler for it. The node never sent it.

## What changed, and why

| Gap | Now |
|---|---|
| Write and read disagreed on the kinds | One table drives both; every kind is round-trip tested; a test fails when a sequenced contract branch has no kind |
| A bad row was written at all | `Append` refuses an event whose payload is not its kind's branch |
| A permanent failure was retried forever | Undeliverable rows are set aside with their reason, reported once, never offered again |
| One bad row held every other kind | One stream per kind, each with its own sequence and `ControlHello` cursor |
| 17,000 log lines for one fault | Growing retry delay; log on start, every 15 minutes, and on recovery; one error report per failure, not per reconnect |
| Nobody noticed | Node metrics per stream (undelivered, oldest age, set-aside, failing), a log-records counter, the process start time; alert rules on each |

We did not adopt a messaging framework. Watermill's outbox forwarder and poison
queue were considered. The transport is fixed to the node's own connection to the
control plane, the control plane owns the cursors, and a poison queue here is one
status column on a table the node already owns. The retry schedule uses
`cenkalti/backoff`.

## The alert that would have caught it

`InferenceNodeEventsDelayed` fires when a connected node's oldest undelivered
event of one kind has waited ten minutes. It would have fired at 02:47.
`InferenceNodeErrorLogRateHigh` (more than five errors a minute for fifteen
minutes) would have fired on the log spam alone at about 03:02, whatever part of
the node produced it.

## Upgrading a node that is stuck this way

No manual step is needed. The `node-event-streams` migration moves the stuck
notice into its own stream, keeping its sequence. The error reports behind it are
delivered on the node's first connection after the upgrade. The notice itself is
now readable and is delivered too.
