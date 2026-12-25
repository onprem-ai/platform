# Deployed profiles: one reference for the files a deploy ran

Status: built (2026-12-25).

Every deploy keeps a copy of its deploy profile's files, the operator's edits included.
The copy outlives the service, its deploy profile and the catalog, and agents and the
pages read it.

## Goals

- G1. One reference names the files a deploy ran, the same in every answer, page and log.
- G2. Those files are readable, with what was edited, after the service is removed.
- G3. A failure links to them, and to the catalog profile at the revision it came from.

## The two references

| Question | Reference | Page address |
|---|---|---|
| What did the catalog hold at a commit? | `model_catalog_id`, `deploy_profile_path`, `model_catalog_revision_id` | `/models/<catalog>/tree/<path>?revision=<commit>`, and `blob` for a file |
| Which files ran? | `deployed_profile_snapshot_digest` (`tree-<sha256>`) | `/deployed-profiles/<digest>` |

- The digest is the tree digest that already names the copy, deployment plans and catalog
  content (`control_plane.tree_digest`). Same files, same digest; one changed byte, another.
  No new id, no new name: records and audit log hold it under this name today.
- `?revision=` is the word the deploy page's address uses. The address without it is
  today's profile, as before. GitHub writes the commit inside the path; here the addresses
  without a commit exist already, and a commit there could be read as a directory.
- An address with a revision opens the files at that commit, read from the catalog's
  repository, and says that it is not the current one. Figures and benchmarks stay on the
  page without a revision.

## The read

`POST /api/v1/inference-services/deployed-profiles/get`, for agents
`inference_services_read`, operation `deployed_profiles_get`. Reads only.

- `deployed_profile` (required): the digest, or the id of an inference service or a
  replica, running or removed. A service that was redeployed: what it ran last.
- `compare_with` (optional): another one, named the same way. The diffs are then from
  that one (`-`) to this one (`+`); without it, from the catalog's version.
- `content_paths` (optional): also answer these files whole.

The answer: `deployed_profile_snapshot_digest`, `edited_at_deploy`, `compared_with`,
`catalog_profile_unavailable_reason` (the original profile or its catalog is removed), one
row per file (`path`, `size_bytes`, `change`: edited, added, removed or null; `diff`), and
`deploys_of_these_files`: when, service, model, catalog, path, revision, `removed`; the
newest 3 and their total. At most 10,000 characters by default; a shortened diff says so.

It replaces `get-running-deploy-profile`, which is gone. The page has reads of its own
beside it, `list-files` (the tree, what changed, the original profile) and `read-file` (one
file whole, with its whole diff): an agent's answer is shortened, a page's is not.

## The page

- The file tree and the open file are the same component as on the deploy profile's page
  (`DeployProfileFileBrowser.vue`). Changed files are marked in the tree; the first one is
  open.
- A switch above the file: **File**, as it ran, and **Changes**, the diff from the
  catalog's version. Both are always there; an unedited file says that it has no changes.
- **The original can be gone.** The page names the profile and the commit it was deployed
  from, and links to it only while its catalog still holds the profile; otherwise it says
  what was removed. The files and the changes stay, because both versions are kept. For a
  deploy older than the kept catalog version, the files stay and **Changes** says why it
  cannot compare.
- The id of a service or replica in the address opens what it ran; the page then puts the
  digest there.

## What changes underneath

- The catalog's version is kept too when the profile was edited, under its own digest, at
  deploy. The diff then never depends on the catalog, which can be removed. For an
  older deploy the read uses the catalog's repository; when that no longer has it,
  `compared_with` is null and says why.
- The audit records of deploy and of added replicas gain the fields they lack:
  `model_catalog_revision_id` on deploy, the snapshot digest and the model on
  set-replicas. Redeploy has them. An older deploy links to the profile without a revision.
- Nothing deletes copies today, and this proposal adds no deletion. They are small: a
  profile directory without weights, stored once per digest.

## Where the reference appears

- Agents: nowhere new. The rows of `replica_events_search`, `logs.list` and
  `inference_services.overview` hold a replica or service id, and the read takes it. A
  digest in each row is 69 characters more for the same call.
- Where an agent stands without it, the text names the read: the skill
  `investigate-failing-model`, `replica_events_search`, `error_reports.detail`, and the
  refusal for a service that is not deployed.
- Pages: a failed replica and a deploy on the Status page link to the deploy profile at its
  commit and to the files as deployed. The Deployments page and an audit record link to the
  files.

## Permissions

`inference-services:read`, as the running profile today. Profile files hold no secrets:
env files are not a part of a profile.

## Not in this proposal

- Deploying a saved copy again, or saving one of a removed service into a catalog.
- Short digests in addresses.

## The agent runs

Qwen4 35B (opencode), Haiku 5.5 and Sonnet 5.6 on a live stack, each question twice: what
was edited in the deploy that failed (service removed), what differs between two removed
deploys, does the running model run its profile unedited.

| | Right | Median characters read: Qwen4, Haiku, Sonnet |
|---|---|---|
| Before the read | 9 of 18 | 137,313 / 27,645 / 82,867 |
| With it | 18 of 18 | 57,654 / 20,411 / 59,488 |
| After the changes below | 18 of 18 | 33,833 / 23,542 / 26,151 |

Before it, Qwen4 ran into the limit of 5 minutes in 3 of 4 runs on removed services. A
fourth question that no change was made for, two other removed deploys, was then right in
6 of 6.

What the first runs changed:

- `content_paths: ["*"]` is gone: Sonnet used it to read one file, 53,000 characters.
- `replica_events_search` takes `query`, words of the model or profile. Without it agents
  read every event of the hour, up to 37,000 characters, to find one replica.
- Qwen4 found the read only after 100 seconds, from the audit log. The error report and
  the refusal for a removed service now name it: 26 seconds.

Left as it is: an agent that guesses `inference_service_id` as the argument is refused
with the arguments there are, and is right on the next call.

## The cold reads

Qwen4 35B, Haiku 5.5, Sonnet 5.6 and Opus 5.6, each a fresh agent shown only the excerpt.
A reply that was no JSON is not counted.

**Where it belongs.** Asked openly which operation shows the files of a removed service,
12 of 12 named one in `inference_services_read`, none in `model_catalog_read`.

**The name.** Three jobs for it (read the files of a removed service, its edits, compare
two deploys), beside the tools' real operations:

| Candidate | Its own jobs |
|---|---|
| none: today's operations | 3 of 24, spread over 10 operations |
| `inference_services` `deployed_profiles_get` | 20 of 24 |
| `inference_services` `get_deployed_profile` | 14 of 21 |
| `model_catalog` `deploy_profiles_deployed_files` | 18 of 21 |
| `model_catalog` `deployed_profiles_get` | 17 of 24 |
| `model_catalog` `saved_profiles_get` | 11 of 18 |
| `model_catalog` `deploy_profiles_get_by_digest` | 11 of 21 |

Without `get_running_deploy_profile` beside it, `deployed_profiles_get` kept 20 of 24, and
6 of 8 used it for a running service too: one read is enough.

**The field.** `deployed_profile_snapshot_digest`, `deployed_profile_digest`,
`deployed_files_digest` and `deployed_profile_id` were each read right by 8 of 8 (the
files as deployed, same files same value, holds when the catalog changes). So the name in
use stays. `deploy_profile_digest`, the catalog's version, was unclear to 5 of 8: no
answer shows it.

| Excerpt | Reading | Verdict and change |
|---|---|---|
| The read with three optional ids, "give one of the three" | Correct, but Haiku filled all three, with placeholders for those it did not know. Four of eight asked which side of the diff is which, four about secrets | Fails. One argument takes any of the three; `-` and `+` are said |
| The read as above | 12 of 12 wrote correct arguments for four jobs, knew what `deploys_of_these_files` lists and that nothing changes. Two asked about secrets in the files, one how long copies are kept | Passes with one gap: the description says that profiles hold none and that copies are kept |
| The answer with `original_profile_unavailable_reason` | Removed: 16 of 16. Null as "still in the catalog": 3 of 8 | Fails |
| The answer with `catalog_profile_unavailable_reason` | Removed: 16 of 16. Null: 6 of 8. Most asked which catalog version the diff is from, and why `content` is null | Passes with gaps: the description says all three. Read again: removed 24 of 24, null 11 of 11 |
| The page addresses, with `?revision=` | 8 of 8: today's, the commit's, the deployed files; which ones are permanent | Passes |
| The same with the commit inside the path, and `?deployed=` | 8 of 8 | Passes; not chosen, see "The two references" |
