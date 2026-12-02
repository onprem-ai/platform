# Every Update Restarted the Control Plane a Minute After It Said Healthy

> **Issue:** After an update from the Updates page or the API reported "healthy", the
> control plane stopped serving for about one minute, about 30 seconds later. Measured
> on `platform-a6a1` with the released 5.8.1 (update from 5.8.0): healthy at 14:39:43,
> the keeper's start at 14:40:10, running again at 14:41:04. All 19 containers had new
> ids afterwards. The machine test failed on it by chance of timing, once at step 4
> and once at step 5a, each time with an answer of the API that was not JSON.
>
> **Root Cause:** Two different compose programs bring up the same release, one after
> the other, and they do not give the same container the same configuration digest.
> 1. The update runs in the update job's container, with the compose program of the
>    job's image (version 5.6.0 in release 5.8.1).
> 2. The update replaces `onprem-ai-ctl`. The keeper sees the new program, starts it,
>    and its start ran `docker compose up` again, with the compose program of the
>    machine (2.40.3 on that machine).
> 3. For six services with bind mounts, the machine's compose computed another
>    configuration digest than the job's had written on the containers. compose
>    recreated them, and every service that depends on them.
>
> **Solution:** The keeper's start keeps a control plane that runs. It looks at the
> services first: when every service that runs all the time has its container, running
> and healthy, and no one-shot ended with an error, it brings nothing up
> (`Keeper.runsAlready`). After an interrupted update was closed it always starts,
> because the containers that run then are the other release's.

## What happened

The defect was in every release since the update job and the keeper exist together. It
was seen in the 5.8.0 work as "a one-time recreate of 8 containers at the new keeper's
start" and written down as an open point, not as a defect. Nobody measured how long
the control plane was away, and no test asked the API in that minute, until two
machine test runs did on the same day.

## How it was found

1. Two machine test runs failed in the same window after an update, at different
   steps. A deterministic defect fails at the same step; a race fails where the timing
   falls.
2. The update was run on a real machine with a snapshot of each container's id and
   `com.docker.compose.config-hash` label at "healthy" and 100 seconds later. Every id
   had changed; six digests had changed.
3. The first suspect was the update job's environment (compose substitutes a
   variable of its own process before the env file's). It was wrong: the program gives
   compose a filtered environment since 5.8.0 (`passedEnvironment`).
4. `docker compose version` on the machine and in the job's image gave 2.40.3 and
   5.6.0.

## Lessons

1. **"Healthy" must hold.** A status that says healthy and is followed by a restart is
   a false status. A check of an update measures the time after the status, not only
   the status.
2. **A step that converges state must not run where only "keep running" is meant.**
   `compose up` compares and recreates. The keeper's job at its start is to bring up
   what does not run. Install, apply and update are the commands that change what
   runs.
3. **Two programs of different versions that write the same state will disagree.**
   The job's compose and the machine's compose both label containers. A digest of one
   is not a digest of the other. Do not let the second one judge the first one's work.
4. **An open point that restarts a service is a defect.** "It recreates containers
   once" was accepted because the control plane came back. Write the duration down
   before accepting such a point.
5. **A test that fails at two different steps in the same window is telling the
   truth.** Do not add a wait and do not rerun until it passes.
