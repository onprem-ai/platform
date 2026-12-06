# The Update Path Records Covered Only Inference Nodes, and Their Reader Froze Them

> **Issue:** The first release that needs a step between two releases of the control
> plane (5.7.0 to 5.7.1 to 5.8.0) could not get one. The update path records
> (`release/update-paths.json`, `release/update-steps.json`) apply only to inference
> nodes. The control plane's own update reads no rule, and offers the newest release
> to every control plane.
>
> **Root Cause:** Three facts together. The records were designed for inference nodes
> only, although the control plane updates the same way. Their reader refuses a whole
> record for one unknown kind or field, so no rule for the control plane can be added to
> them while control planes 5.4 to 5.7 read them. And `update_through` was never used:
> `update-steps.json` has held `"rules": []` since it was added, so nothing showed the
> gap.
>
> **Resolution:** No installed code decides an update any more. From 5.7.1 on the
> release server's update API (`POST https://get.onprem.ai/v1/updates/get-next-update`)
> names the next release for the control plane and for each inference node, with the same
> rules for both, and the records are frozen as published
> (`docs/architecture/updates.md`). Found while planning the FHS layout of the control
> plane (`docs/proposals/control-plane-configuration.md`, step 2).

**Date:** 2026-11-24
**Release:** 5.7.0
**Machine:** none; found in design review, before a release used the step
**Fix:** planned for 5.7.1 and 5.8.0

---

## How we found it

The FHS layout moves the control plane's data from `/opt/onprem-ai/control-plane` to
`/var/lib/onprem-ai/control-plane`. Only the target release's own code can do that
move. A 5.7.0 control plane cannot carry out the update to 5.8.0, for two reasons:

- Its update job is created by the running 5.7.0 stack, which mounts only `/opt` into
  the job. The 5.8.0 job would move the data into its own container, where it is lost
  when the job ends.
- `sudo onprem-ai-ctl update` on the machine runs the installed release's program, not
  the target's. The 5.7.0 program does not know the move.

So the machine must go through 5.7.1, which mounts the data folder into the update job
and hands the machine's update over to the target release's program. The plan was to
publish an `update_through` rule. Reading the code showed that no rule can reach the
control plane.

## What we found

| Fact | Where |
|---|---|
| The rules apply to inference nodes. `update_step` and `update_path_refusal` take a node's release. The control plane's own update (`control_plane_updates.py`) calls neither. | `control_plane/software_updates/update_paths.py` in 5.7.0 |
| `update-steps.json`, the record for `update_through`, has never held a rule. | `release/update-steps.json` (`"rules": []` since 7b7fd6c9, 2026-11-15) |
| `update-paths.json` holds four rules, all `reinstall`, all for inference nodes. | `release/update-paths.json` |
| The reader is strict. `UpdatePathRule` and `UpdatePathRecord` forbid extra fields, the kind is a closed `Literal`, and the schema is `Literal[1]`. A record with an unknown kind or field "refuses the request with HTTP 502": every inference node update on that control plane stops. | `update_paths.py` in 5.7.0 |
| New kinds were already moved to a second file for this reason. | `update-steps.json` exists because control planes before 5.4.0 refuse its kinds in `update-paths.json` |

The strictness makes every extension a new file. Adding `"part": "control-plane"` to a
rule stops node updates on every control plane from 5.4 to 5.7. A third file for
control plane rules would work once, and the next extension would need a fourth file.

## Why nobody saw it

- Nothing ever needed a step: no release published a rule, so `update_step` never ran
  with a real rule.
- The records' names do not say "inference node". `update-paths.json` reads as the
  platform's update path, and a person adding the first control plane step expects it
  to apply.
- The control plane rolled back a failed update by itself, so a missing step showed up
  only as a failed update, never as a refused one.

## What we do

The decision moves out of the installed code, to the release server
(`docs/architecture/updates.md`, D1 to D16):

1. **The release server names every update (5.7.1).** The control plane asks
   `POST https://get.onprem.ai/v1/updates/get-next-update` for itself and its inference
   nodes: from the Updates page, before an update request, and from
   `onprem-ai-ctl update` and a fresh install. The answer names one next release per
   machine and, for each inference node, how it gets there (`in-place`,
   `in-place-with-maintenance`, `reinstall`), with a reason. The platform holds no update
   rule and compares no releases as older or newer.
2. **The same rules for both parts.** The control plane never skips a minor release; an
   inference node goes straight to its control plane's release, is never newer, and is at
   most 3 minor releases behind. The rules are the release server's code, so a new rule
   or exception reaches every installation the next time it asks.
3. **The old records are frozen.** `update-paths.json`, `update-steps.json` and the
   pointer `platform/latest.json` stay published as they are for control planes up to
   5.7.0, whose code cannot change. A gate (`release/test-frozen-update-files.sh`) refuses
   a change to the repository's copies; their reader and checker are removed.
4. **The target release carries out the update.** `onprem-ai-ctl update` hands over to
   the target release's program, and the update job gets the data folder
   and the administrator's folder mounted, so a release can prepare a change the release
   before it did not know.
5. **An inference node is updated only from its control plane.** `onprem-ai-node update`
   is removed; a broken node is uninstalled and installed again.

## Lessons

- **A contract that two parts share covers both from the start.** The control plane and
  the inference nodes ship as one release and update the same way. A rule
  mechanism for one part only is half a mechanism, and its name must say so if it stays
  that way.
- **A reader of a published record must accept a newer record.** Fail closed only for
  what the reader does not understand and what that touches. A reader that refuses the
  whole record for one unknown field freezes the format for as long as that reader is
  installed somewhere.
- **A mechanism with no use is not tested.** `update_through` existed for nine days and
  had never run with a real rule. Publish a test rule in an end-to-end test the day the
  mechanism ships.
- **The program that does an update must be the target release's.** The
  installed program cannot know what a newer release needs. The update job already ran
  the target's image; the update on the machine now hands over to the target's program
  too.
