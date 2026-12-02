# The 5.8.0 Data Move Failed Four Times on a Real Machine After Green Tests

> **Issue:** The update from 5.7.1 to 5.8.0 moves the control plane's data from
> `/opt/onprem-ai/control-plane` to `/var/lib/onprem-ai/control-plane`. On
> `platform-a6a1` (installed as 5.6.0, then 5.7.1) the candidates rc.1, rc.2 and rc.4
> failed, rc.2 and rc.4 also on the way back. Each time the unit tests, the gates and
> machine-e2e had passed. rc.5 was the first that worked.
>
> **Root Cause:** Four defects. Three of them come from one fact: an update runs half
> under the release before. The release before's keeper, its systemd unit and its lock
> path stay in force until the new program is in place.
> 1. compose required `CONTROL_PLANE_DATA_DIRECTORY`, which no 5.7.x file had (rc.1).
> 2. The lock moved away with the data, so the 5.7.1 keeper took a new lock in `/opt` and
>    started 5.7.1 there during the switch (rc.2).
> 3. Compose does not count a secret file's path when it compares a container with the
>    release. After the move it kept old containers whose secret mounts named `/opt`
>    (rc.2, rc.4).
> 4. After an update through the update job, the 5.8.0 keeper kept 5.7.1's systemd
>    sandbox, which may not write `/var/lib` (found before it failed).
>
> machine-e2e saw none of them: its "previous release" is built from the same tree, so
> its data is already in `/var/lib`, its keeper is the new one, and it has a
> `config.env`.
>
> **Resolution:** The update writes the generated files whole, from one owner per value
> (fix 1). It holds the release before's lock in `/opt` until the update ends (fix 2). It
> recreates every container after a data move, in both directions (fix 3). The keeper writes
> its own unit through `systemd-run` when it finds its data folder read-only (fix 4).
> Each fix has a test that fails without it. rc.5 updated `platform-a6a1` 5.7.1 to 5.8.0-rc.5 in 1.5 minutes,
> with no error report.

**Date:** 2026-11-25 to 2026-11-26
**Release:** 5.8.0 (candidates rc.1 to rc.5)
**Machine:** `platform-a6a1` (Ubuntu 24.04, Docker, Compose 2.40.3), installed as 5.6.0
without `/etc/onprem-ai/control-plane/config.env`, updated to 5.7.1, then to 5.8.0
through the control plane's API
**Fix:** fixes 1 to 4 under "Resolution", and the e2e test of a published candidate's update

---

## What failed, candidate by candidate

| Candidate | What the update said | Cause | Fix |
|---|---|---|---|
| rc.1 | `required variable CONTROL_PLANE_DATA_DIRECTORY is missing a value`; nothing was changed | Before 5.8.0 the update job's own environment gave compose the variable. 5.8.0 filtered the docker command line's environment (to stop a recreate loop), and no 5.7.x `config.generated.env` had the line | fix 1 |
| rc.2 | `Could not find the file / in container ...`, then `control-plane.lock exists in both folders` on the way back | The 5.7.1 keeper's repair round (21:46:42) took a new lock in `/opt`, because the update had moved the lock file to `/var/lib`, and it started 5.7.1 from `/opt`. Also cause 3 below | fixes 2 and 3 |
| rc.3 | not tested | replaced by rc.4: the new tag cancelled its publish run | |
| rc.4 | `Could not find the file / in container ...`, then `bind source path does not exist: /var/lib/.../secrets/postgres_password` while it put the database back | Compose kept `object-storage` and `object-storage-init` (`Running`, never `Recreate`) with secret mounts in `/opt`. On the way back it met the containers of the 5.8.0 attempt with mounts in `/var/lib`. The old keeper did nothing: its first act was at 23:38:14, after the update had ended | fix 3 |
| rc.5 | `The control plane runs 5.8.0-rc.5 (was 5.7.1).` | | |

Cause 4 was found before rc.4 reached the machine. Under 5.7.1's unit
(`ProtectSystem=strict`, `ReadWritePaths=/opt/onprem-ai/control-plane`), a write in
`/var/lib` fails with `Read-only file system`. The update job cannot reach systemd, and the
keeper re-executes the new program in the same process, so the old sandbox stays. Fixed by
fix 4. In rc.5 the keeper logged "The keeper runs under the unit of a release before",
wrote the new unit, and systemd started it again under that unit.

## Lesson 1: an update runs half under the release before

Until the new program is in place, these belong to the release before:

- the keeper process, and with it the paths it knows, including its lock file;
- its systemd unit and sandbox, which the update job cannot change;
- the containers it created, with their mounts.

Whatever the update moves must stay valid for that keeper: the lock stays where it looks.
Whatever the new program finds at its first start may still be the release before's: the
unit, the containers, the generated files. Ask both questions of every change to the
layout.

## Lesson 2: compose does not compare secret file paths

```sh
mkdir -p a/secrets && echo s > a/secrets/key
# compose.yaml: a service with `secrets: [key]` (file: secrets/key) and a `configs`
# entry with inline `content:`
docker compose -p probe --project-directory a up    # works
mv a b
docker compose -p probe --project-directory b up    # Could not find the file / in container ...
docker compose -p probe --project-directory b up --force-recreate   # works
```

The container keeps its mount of `a/secrets/key`. The error names neither the secret nor the
missing path. After any move of the project directory, or of the files it mounts,
recreate the containers (`engine.Stack.Recreating`).

## Lesson 3: an e2e test is only as old as its previous release

machine-e2e built release A from the same tree as B. So A already kept its data in
`/var/lib`, had the new keeper and the new unit, and its first install had written
`config.env`. Not one of the four causes could occur there. The e2e passed for every
candidate. Only a real machine that was installed with a real older release found them.

The e2e tests a published candidate's update from the newest promoted release,
installed as published (`docs/architecture/updates.md`, "Release candidates"). It
does not cover a machine that came from a release before that one: test a change to the
layout or the update also on a machine installed with the oldest supported release,
without a `config.env`, through the API.

## Lesson 4: follow the evidence, not the first explanation

The rc.2 error `Could not find the file /` came while the old keeper interfered, so it was
blamed on that race. With the race fixed, rc.4 gave the same error, and the keeper's record
showed it idle during the start. The actual cause showed up only when it was reproduced
with a minimal compose project on the machine. Reproduce an error before you count it as
explained.

A second point on pace: a full machine-e2e run takes about an hour, and the publish
workflow runs it for every candidate anyway. Waiting for an extra e2e run before each merge
cost an hour per round. A real-machine test right after the publish found more.
