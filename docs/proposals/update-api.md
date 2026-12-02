# The update API: the release server names the next update

Status: proposed. The transition, the update rules and the API's shape are decided
(2026-11-24). The hardware fields beyond the two ranges are designed
later.

## Why

Today the installed code decides where it may update to. The control plane reads the
latest-release pointer (`platform/latest.json`) and offers that release to itself and to
its inference nodes; for the nodes it checks two rule records
(`release/update-paths.json`, `release/update-steps.json`). That locked the update path
in, in four ways (`docs/learnings/261124-update-paths-cover-only-inference-nodes.md`):

- The rule records apply only to inference nodes. The control plane's own update reads
  no rule, so a step such as "5.7.0 goes through 5.7.1 before 5.8.0" cannot be made.
- The reader refuses a whole record for one unknown field or kind, and then every
  inference node update on that control plane stops. A new rule kind needed a new file
  (`update-steps.json` exists only for that reason), and the format could never change
  in place.
- `update_through` never held a rule, so nothing tested it.
- `sudo onprem-ai-ctl update` runs the installed release's program, not the target's,
  and the update job mounts only `/opt`. A release could not prepare a change it did
  not know about.

The cause is the same each time: code that is already installed decides, and it cannot
change. This proposal moves the decision to the release server: the installed code asks
which release comes next, and the release server answers with its current rules.

## Decisions

| | Decision |
|---|---|
| D1 | The release server answers the next update through the update API. No installed code computes an update path. |
| D2 | The update rules are the same for the control plane and the inference nodes, and are the Kubernetes rules (`kubernetes.io/releases/version-skew-policy`), taken over one for one (below). |
| D3 | The release pointers (`platform/latest.json` and its copies) and the update path records (`update-paths.json`, `update-steps.json`) are frozen from 5.7.1 on (below). |
| D4 | 5.7.1 is the transition release: the first release that asks the update API, hands an update over to the target release's program, and mounts the data folder and the administrator's folder into the update job. |
| D5 | The target release's code carries out every update. The installed code only starts it. |
| D6 | One update at a time. The control plane never chains updates by itself; the operator starts each step. |
| D7 | One endpoint for the whole platform, asked by the control plane: the control plane and its inference nodes ship as one release, and the answer covers both, the way the OpenShift update service answers one cluster version for the control plane and its nodes. |
| D8 | Air-gapped installations are designed later: a folder with one subfolder per release, applied one step at a time in order. |
| D9 | The update API's code is not part of the open code repository; its contract is documented in it. |
| D10 | An inference node is updated only by its control plane. `onprem-ai-node update` is removed, no node reads a release pointer or asks the update API, and a node is installed only at the release its control plane names. A broken node is uninstalled and installed again. |
| D11 | The request names each machine by the id it already has, as `machine_id`: a control-plane machine's `control_plane_node_id`, an inference node's `inference_node_id`. It is not the operating system's `/etc/machine-id`. No new installation id. The release server logs every request with its IP address and payload and sees the same ids on every request, so an installation is pseudonymous to it, not anonymous; it never receives the audit records or certificates the ids appear in on the machines. |
| D12 | The service is called the release server everywhere. New code uses that name from 5.7.1 on; the platform's "distribution service" (`DistributionServiceClient`, `DISTRIBUTION_BASE_URL`) and the `license-server` repository are renamed to it later, in a release of its own. |
| D13 | 5.7.0 and older are unsupported once 5.7.1 is released. The frozen files are removed from the release server when no installation that matters still runs 5.7.0 or older; no fixed date. |
| D14 | The platform reaches every service of the release server on `get.onprem.ai`: one FastAPI app already serves them all, and the gateway forwards their paths. |
| D15 | The channel is `channel` in the update API and `software_update_channel` on the control plane (its settings and the Configuration page): `stable`, or a release candidate suffix such as `rc`. |
| D16 | `onprem-ai-ctl update` takes no `--release`, and no command updates an installed control plane to a release of the operator's choosing. The platform's code holds no update rule and compares no releases as older or newer; the configured floor `LIFECYCLE_MANAGER_MINIMUM_SUPPORTED_VERSION` is removed. |

## The update rules (D2)

The control plane:

- never skips a minor release: 5.7 goes to 5.8, never to 5.9;
- goes to the newest patch of its current minor first, then to the newest patch of the
  next minor: 5.7.0, then 5.7.1 (the newest 5.7), then 5.8.3 (the newest 5.8);
- across a major version the same: the newest release of major N, then the next one;
- takes no step that would leave one of its inference nodes more than 3 minor releases
  behind it. The answer then names no next release, and its reason says which nodes to
  update first.

The inference nodes:

- are updated only by their control plane (D10), straight to their control plane's
  release, skipping minor releases as they need;
- are never newer than their control plane;
- connect whatever their release, as long as their major is not newer than the control
  plane's: a node with an older major connects in the `update_required` state over the
  part of the contract that never breaks, and is updated from the control plane
  (CLAUDE.md, "version compatibility"). The 3-minor window limits the control plane's
  update, never a node's connection;
- are reinstalled instead of updated in place only when a rule of the release server says
  so for their installed release: today the four `reinstall` rules of
  `update-paths.json`, a node more than one major release behind, a node before 4.4.0
  updating across a major release, and a node with no readable installed release. A node with an older major is updated in place from
  `update_required`, unless such a rule applies.

The order stays: the control plane first, then the nodes.

These rules are the release server's, not the installed code's. A release that needs an
exception (a stop, a block, a release that must not be offered to some hardware) is a
change on the release server, made at any time, and every installation gets it the next
time it asks.

## The transition (D3, D4)

| What | From 5.7.1 on |
|---|---|
| `platform/latest.json`, with its copies `node/latest.json` and `control-plane/latest.json` | Frozen whole on the newest 5.7.x (5.7.1), `suffixedVersions` included: no publish, stable or candidate, writes it again. Control planes up to 5.7.0 find their offer only there, so they offer 5.7.1 to themselves and to their nodes, and never a later release or candidate. It may move to a later 5.7.x if old machines need a fix. |
| `update-paths.json`, `update-steps.json` (under `platform/`, `node/` and `control-plane/`) | Frozen as published. Control planes 5.4 to 5.7.0 still read them for their nodes. Their rules move into the release server's code. |
| Their reader, their checker in the publish workflow, the `update_through` code | Removed from the code, with the publish workflow's calls of the checker. The files stay in the repository only as the record of what is published, and a gate refuses a change to them. |
| The control plane's Updates page and update request, `onprem-ai-ctl update`, `install.sh` | Ask the update API. |
| End of life of the frozen files | Removed from the release server later, when no installation that matters still runs 5.7.0 or older (D13). A machine that still does then finds no update and is installed again. |

An inference node gets its release only from its control plane: as the release pinned in
its desired state, and at install time from the control plane's install command (Servers,
Add Inference Node), which names the release with `--release` from 5.7.1 on. `install.sh`
in node mode installs exactly that release. Without `--release`, as the install command
of a control plane up to 5.7.0 runs it, it reads the frozen pointer and installs 5.7.1:
at most one patch newer than such a control plane, the same major, so it connects. In
node mode, `install.sh` never updates an installed node (`--if-installed update` is
removed): an installed node is uninstalled first. `onprem-ai-node install` without
`--release` reads the frozen pointer the same way. From 5.7.1 on, `onprem-ai-node update` is removed (D10): it read
`platform/latest.json` by itself, which made a second update path that could disagree
with the control plane. Every message and guide that names it names the repair instead. A
node is disposable: what it keeps worth keeping is its cache of model weights and its
pulled images, which `onprem-ai-node uninstall` keeps unless `--remove-data` is given. To
repair a node, uninstall it and run the install command from the control plane; it joins
again with a new join token and finds its cached weights.

5.7.1 also removes what made a release unable to prepare a change it does not know:

- `onprem-ai-ctl update` downloads the target release's program, checks it against the
  release manifest, and hands the update over to it;
- the update job gets three folders mounted: `/opt/onprem-ai/control-plane` (as before),
  `/var/lib/onprem-ai/control-plane` (read-write) and `/etc/onprem-ai` (read-only: the
  platform never writes the administrator's files).

From 5.7.1 on, a release only has to start the next release's code with everything that
code can reach. The FHS layout of the control plane
(`docs/proposals/control-plane-configuration.md`, step 2) is then 5.8.0.

## The API (D1, D7)

```
POST https://get.onprem.ai/v1/updates/get-next-update
```

- **The host is `get.onprem.ai`,** the same as the downloads: every customer's firewall and
  proxy already allows it, and the one software release URL (`--software-release-url`)
  names it. It is the release server (today the `license-server` repository, one FastAPI
  app), whose gateway forwards `/v1/updates/` for this host. The path follows the
  release server's style, `/v1/<domain>/<method-name>`, like
  `/v1/network/get-address-locations`.
- **`POST` with a JSON body,** although nothing changes: the body is structured and grows
  without new parameters, and a query with a body is common practice. The answer is never
  cached, as it depends on the body.

The control plane asks, with one entry for each machine:

```yaml
channel: stable                              # stable, or a release candidate suffix: rc
control_planes:                              # one entry for each control-plane machine
  - machine_id: 3f6c2a9e-0d4b-4c1e-9a77-1b2c3d4e5f60
    installed_release: 5.7.1
    operating_system: linux
    architecture: amd64
inference_nodes:                             # one entry for each inference node; absent = not known
  - machine_id: 8b1d07c4-5e2f-4a6b-8c9d-0e1f2a3b4c5d
    installed_release: 5.4.2
    operating_system: linux
    architecture: amd64
  - machine_id: c2e95f10-7a3b-4d8e-9f01-2a3b4c5d6e7f
    installed_release: 5.7.1
    operating_system: linux
    architecture: amd64
  - machine_id: 51aa3e7d-1b2c-4d5e-8f90-a1b2c3d4e5f6
    installed_release: 5.3.0
    operating_system: linux
    architecture: arm64
compute_devices_range: 9-16                  # optional; compute_devices: 12 with the detailed setting
```

- **`channel`** is `stable` or a release candidate suffix (D15).
- **`machine_id`** is the machine's id in the platform (D11): `control_plane_node_id` in
  `control_planes`, `inference_node_id` in `inference_nodes`.
- **`installed_release`** is the release the machine runs now, the platform's name for
  that fact (`state/installed-release/`, `InstalledRelease`). For a control-plane machine
  it is the newest `control_plane_version` of its live control-plane backend instances
  (`software_updates/components.py`); for an inference node, its
  `lifecycle_manager_version`.
- **`operating_system` and `architecture`** are the words of the contract
  (`OperatingSystemIdentity`). An inference node's come from its hardware inventory
  report. A control-plane machine's architecture is a new column `architecture` on
  `control_plane_backend_instances`, written when the instance registers; its
  operating system is `linux`, as the control plane runs in Linux containers.
- **A fresh machine:** `install.sh` sends one `control_planes` entry with only
  `operating_system` and `architecture`, and gets the newest release of its channel.
- **`inference_nodes` absent** means not known: `onprem-ai-ctl update` on the machine
  cannot see the inference nodes. The release server then answers the normal step, and
  its reason says that the inference nodes were not checked. An empty list means the
  installation has no inference node. Only registered inference nodes are listed; a node
  removed under Servers is not.
- **`compute_devices_range`** is optional: the number of GPUs of all inference nodes
  together, as a range: 1, 2, 3-4, 5-8, 9-16, 17-32, 33-64, 65-128, 129-256, 257-512,
  513-1024, 1025-2048, more than 2048. With the detailed setting switched on,
  `compute_devices` carries the exact count instead. A field ending in `_range` is always
  a range; a field without the suffix is always exact.

The release server answers for each machine:

```yaml
newest_release: 5.8.3                        # newest on the channel; information only
control_planes:
  - machine_id: 3f6c2a9e-0d4b-4c1e-9a77-1b2c3d4e5f60
    next_release: null                       # no step now
    reason:
      code: inference-nodes-behind
      message: "Update the inference nodes on 5.3.0 and 5.4.2 to 5.7.1 first."
      details_url: null
inference_nodes:
  - machine_id: 8b1d07c4-5e2f-4a6b-8c9d-0e1f2a3b4c5d
    next_release: 5.7.1                      # always the control plane's installed release
    update_method: in-place
    reason: null
  - machine_id: c2e95f10-7a3b-4d8e-9f01-2a3b4c5d6e7f
    next_release: null                       # already on the control plane's release
    update_method: null
    reason: null
  - machine_id: 51aa3e7d-1b2c-4d5e-8f90-a1b2c3d4e5f6
    next_release: 5.7.1
    update_method: reinstall
    reason:
      code: reinstall-required
      message: "Releases before 5.4.0 cannot update in place. Uninstall the inference node and install it again; its cached model weights stay."
      details_url: https://get.onprem.ai/docs/inference-node-installation
```

When the control plane can take a step, its entry is:

```yaml
  - machine_id: 3f6c2a9e-0d4b-4c1e-9a77-1b2c3d4e5f60
    next_release: 5.7.2
    reason:
      code: minor-release-first
      message: "5.7.2 first: a control plane never skips a minor release."
      details_url: https://get.onprem.ai/platform/releases/v5.7.2/notes.md
```

- **`newest_release`** is the newest release on the channel, for the Updates page to
  show. It is not a target.
- **`control_planes[].next_release`** is the release the control plane takes next, or
  null when it takes no step now (newest reached, or an inference node too far behind).
  All control-plane machines of one installation get the same `next_release`. After the
  step, the control plane asks again (D6).
- **`inference_nodes[].next_release`** is the control plane's installed release, or null
  when the node already runs it.
- **`update_method`** says how the node reaches `next_release`, one of three:
  - `in-place`: the control plane pins the release and the node switches; its inference
    services keep running.
  - `in-place-with-maintenance`: the same, but the node goes into maintenance first: its
    inference services stop and start again after the update. The `reason` says why
    (code `maintenance-required`), the Updates page shows it, and the update dialog asks
    the operator's consent (`accept_maintenance`).
  - `reinstall`: the operator uninstalls the node and installs it again; its cached
    model weights stay.

  Null when `next_release` is null.
- **`reason`** is null, or why the answer is not the obvious one. `code` is a stable
  kebab-case code, `message` is operator wording, `details_url` leads to the release
  notes or a guide. The shape is the risk of the OpenShift update service.

The request and the answer are sent as JSON; YAML here is for reading. The release
server logs each request: the client IP address and the full request payload, with the
time and the answer it gave, and keeps these logs for one year. The control plane asks when
the Updates page opens and before an update request.

Every update of an installed control plane takes the step the release server names: the
Updates page, the update request and `onprem-ai-ctl update` alike. `onprem-ai-ctl
update` has no `--release`: no command updates an installation to a release of the
operator's choosing, because that is exactly the path around the update rules this
proposal removes. `install.sh --release X.Y.Z` exists for a fresh install only (and in
node mode, where the control plane's install command fills it in); `install.sh` never
updates an installed control plane. An installation that cannot reach the release
server is offered no update; air-gapped installations are designed later (D8).

What stays in the platform's code is no update rule, only two kinds of check:

- **The request matches the answer.** An update request names the release the release
  server names now, or it is refused; and no update starts while one is running. No
  code compares releases as older or newer.
- **The target release protects its own data (D5).** Its update job refuses to start
  when a folder it must write is not mounted into it, with the fact and no release name.
  This guards against control planes up to 5.7.0, whose installed program still takes
  `--release` and cannot change.

Rules for the contract, so that it is never locked in itself:

- **Versioned path.** `v1` stays stable; a breaking change gets `/v2/` beside it, and
  `v1` keeps answering for installations that use it.
- **Tolerant readers on both sides.** A client ignores a field it does not know, and the
  release server ignores a request field it does not know. Either side may add fields at
  any time. A malformed request gets HTTP 422 with the reason.
- **Fail closed, narrowly.** An answer that cannot be fetched or read means: no update is
  offered, to the control plane or to an inference node, and nothing else stops. It is an expected error: the Updates page, the command
  and the API answer say what failed, `Cause:` (the release server's address and its
  answer or the connection error), `Fix:` (the network or proxy settings, then retry),
  and `Report:` with the error report id; repeats coalesce into one report.

## Later: the hardware in the request

A rule may one day depend on hardware: a release with a problem on one GPU model, one
driver branch or a node with several GPUs. Then each `inference_nodes` entry grows, in
the manner of browsers' User-Agent Client Hints: coarse values by default, exact values
only when the administrator switches them on. A draft:

```yaml
inference_nodes:
  - machine_id: 8b1d07c4-...
    installed_release: 5.7.1
    operating_system: linux
    architecture: amd64
    distribution: {name: ubuntu, version: "26.04"}
    kernel: "7.0"                    # major.minor only
    compute_devices:
      - vendor: nvidia
        model: NVIDIA RTX PRO 6000 Blackwell Server Edition
        driver: "595"                # the branch only
        count_range: 3-4
        link: none                   # none, or {kind: nvlink | xgmi, group_size: N}
```

What is never sent: the license key, hostnames, addresses, the models or deploy profiles
in use, and anything about requests or users.

Rules:

- The Configuration page shows the exact request last sent.
- The administrator can switch off everything optional. The update check still works; a
  rule that would need the hardware then warns ("may affect your inference nodes: check
  X") and the update stays offered, as the rule "warn and hint, never block a
  deployment" asks.
- Statistics beyond the decision (sizes, usage) are not part of this request. If wanted,
  they are a separate, documented report the administrator switches on.

## Plan

In this order; each step needs the ones before it.

1. **The release server.** `get-next-update` with the
   Kubernetes rules and the four published `reinstall` rules as plain code, and the
   gateway forwarding `/v1/updates/`, `/v1/models/`, `/v1/network/` and
   `/v1/entitlement` on `get.onprem.ai`. Live before the first 5.7.1 candidate.
2. **5.7.1, the transition release:**
   1. `onprem-ai-ctl update` hands the update over to the target release's program.
      Built.
   2. The update job gets `/var/lib/onprem-ai/control-plane` and, read-only,
      `/etc/onprem-ai` mounted. Built.
   3. The column `architecture` on `control_plane_backend_instances`, written when an
      instance registers.
   4. The update API client: the control plane's Updates page and update request (its
      own step and each inference node's `next_release` and `update_method`),
      `onprem-ai-ctl update` (its `--release` removed) and `onprem-ai-ctl install`, and
      `install.sh` (with and without an installed release). The release comparisons and
      `LIFECYCLE_MANAGER_MINIMUM_SUPPORTED_VERSION` go (D16). Expected errors with the operator layout and an
      error report. Needs step 1.
   5. The control plane's install command for an inference node names `--release`.
      `install.sh` in node mode loses `--if-installed update`.
   6. `onprem-ai-node update` is removed (D10), with `--rollback`, and every message and
      guide that names it names the repair instead: `internal/updater/root_programs.go`,
      `internal/rootprograms/record.go` and `units.go`, `internal/installer/report.go`;
      `planes/inference/install-compatibility.md`,
      `native-packaging.md`, `lifecycle-manager/README.md`,
      `docs/architecture/inference-node-root-program-updates.md`,
      `inference-node-operations-requirements.md` and the inference node installation
      guide.
   7. The old update path code goes: the reader of `update-paths.json` and
      `update-steps.json`, the `update_through` code, and the rules built into the
      code (more than one major release behind, before 4.4.0 across a major release,
      no readable installed release), which move to the release server. From then on
      the platform holds no update rule: it only acts on the answer. The update path checker
      and its calls in `.github/workflows/publish.yml` go after the promotion of 5.7.1,
      which still runs them. A gate refuses a change to the frozen files.
   8. The publish workflow writes no release pointer and no update path record after the
      promotion of 5.7.1: no `version`, no `suffixedVersions`, and the post-upload
      pointer check goes. The install scripts keep moving with each stable promotion.
   9. The control plane's channel setting is `software_update_channel` (D15).
   10. The documents follow: `docs/architecture/updates.md` describes the update API, `release/README.md` and the inference node installation guide lose the
      pointer and `onprem-ai-node update`, CLAUDE.md ("version compatibility") states the
      3-minor window, and the learning's Resolution points to this proposal.
   11. `machine-e2e` updates across a minor step by the API's answer, for the control
       plane and its nodes, starting from 5.7.1 or later: a 5.7.0 control plane finds
       candidates only in the frozen pointer.
3. **5.8.0:**
   1. The FHS layout of the control plane: the data folder in `/var/lib`, one folder per
      release in `/opt` (`docs/proposals/control-plane-configuration.md`, step 2; branch
      `feat/fhs-layout`, rebased onto 5.7.1).
   2. One host for every service of the release server (D14): `DISTRIBUTION_BASE_URL`,
      `MODEL_STORAGE_API_URL` and `LICENSE_SERVER_ENTITLEMENT_URL` become one setting,
      by default `https://get.onprem.ai`. The old host names keep answering for
      installed releases.
4. **The rename to release server** (D12), everywhere, in a release of its own: it
   touches many files and no behavior.
5. **The post-phase: disposable inference nodes** (below).

## Post-phase: disposable inference nodes

D10 treats an inference node as disposable: a broken node is uninstalled and installed
again. Today that is not yet true, and the documents say the opposite (`CLAUDE.md`: "An
inference node is a single instance that owns its state"; `docs/architecture/
data-architecture.md`: the node's own database is authoritative "for that node"). The
node's SQLite database holds, besides working state, two records that exist nowhere else:

- its audit log (`inference_node_audit_log`), which stays on the node;
- the error report packages that have not reached the control plane yet: the control
  plane retrieves each package by itself soon after its report arrives, so only a
  package written moments before is still only on the node.

A reinstall with `--remove-data` loses both. The post-phase, after the update API,
makes the node disposable in fact:

1. **Error report packages:** the control plane fetches each package as soon as the
   node's error report event arrives (the existing `error-reports/retrieve-package`
   path, started by itself) and keeps it in its object storage. The node's copy is a
   cache until the transfer finished.
2. **Audit log:** each entry reaches the control plane as an event, the way error report
   metadata does. The node's table is the queue until the entry arrived.
3. **Everything else on the node is cache or working state:** the cached file sets (model
   weights, benchmark files) and model images, kept by `onprem-ai-node uninstall` unless
   `--remove-data` is given; the accepted desired state, sent again by the control plane;
   the download state, started again; the node's identity, made again when it joins.
4. **The documents follow in the same change:** `CLAUDE.md` (state placement) and
   `docs/architecture/data-architecture.md` say that an inference node holds caches and
   working state, and the control plane holds every record.

## Open

The release server's rule data and its format are its own and can change at any time;
they are not part of this proposal.

## The cold reads

Run on the files this proposal retires, 2026-11-24: two readers each saw
`update-paths.json` and `update-steps.json` with their content and nothing else. Both
took them as rules for both parts, guessed a different purpose for each file, and would
put a control plane step into `update-steps.json` with invented fields, expecting the
reader to ignore them. The real reader refuses the whole record. The verdict is
"fails", which this proposal answers by retiring the files.

Run on `POST /v1/updates/get-next-update`, 2026-11-24, each reader a fresh agent with only
the request and answer excerpt:

| Excerpt | Reading | Verdict |
|---|---|---|
| First shape: `next` as an object with its own `reason`, `newest`, `inference_nodes[].kind`, no node target | Read-only query; `newest` information only; the control plane takes `next` and asks again. Gaps: the release a node goes to was missing (one reader saw a node already on the control plane's release marked `update` and guessed it goes to `newest`); `kind` was ambiguous (readers guessed `none`, `blocked`, `manual`); two `reason` places | passes with gaps |
| Tasks variant of the first shape | Installs the step, not `newest`; asks again after it; `channel: rc` for candidates; never falls back to a made-up release on a timeout. Gaps: a reinstall's target release; the fresh-install request; whether the call records anything | passes with gaps |
| Final shape (above): `machine_id`, `next_release` on every entry, `update_method`, one `reason` with `code` | Read-only; one step per machine; nodes catch up before the control plane moves; `c2e9` with nulls needs nothing; `reinstall` keeps the cached weights; ask again after each step. Questions: which `update_method` values and reason codes exist; what the release server keeps; what an uninstall deletes | passes with gaps |

The gaps of the first shape are closed in the shape itself: every entry carries
`next_release`, `kind` became `update_method`, and each entry has one `reason`. The final
gaps are closed in the contract text above: `update_method` has exactly three values
(`in-place-with-maintenance` added after the read, for the maintenance an update may
need) and is null with no step; the release server logs each
request's IP address and payload, as the contract says; a reinstall keeps the cached model weights, and the reason's
`message` says so. The reason codes are the release server's and are listed in its API
documentation.
