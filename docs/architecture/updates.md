# Software updates

How the control plane and its inference nodes are updated, and who decides to which
release. The release server decides every update through its update API. The platform's
installed code asks, carries out the one step the answer names, and checks only that the
request matches the answer. The full contract of the API, its decisions (D1 to D16) and
its cold reads are in `docs/proposals/update-api.md`.

The design is the established update-service pattern (the OpenShift update service,
Kubernetes' version skew policy): the installation says what it runs, a service that
can change at any time answers the next step.

## The principle: an update has one defined next step

**An update has one defined next step. Nobody picks a target.**

This is one of the two principles of install and update (`CLAUDE.md`); the other one,
"a program installs itself, and only itself", is in
[installation.md](installation.md). Both are binding for every change to the platform.

What the principle means:

- An installation says what it runs. The release server answers the one release it
  goes to next, or none. There is no second answer to choose from.
- No person and no program names the release of an update: not an operator, not an
  administrator, not an account server, not a test. `onprem-ai-ctl update` takes no
  release, the update request of the API is refused when it names another release than
  the release server does, and an installed control plane is never installed at
  another release.
- A step is never skipped and never chained. After each step the installation asks
  again.

Why it exists: every pair of releases that can follow each other is an update path,
and a path works only when it was tested. A migration, a moved folder or a renamed
file is written for the one release that comes before it. With one defined next step,
the paths that exist are few and known, and each one is tested before its release is
promoted. With a free choice of target, the number of paths grows with every release,
most of them are never run by anybody before a customer runs them, and a failure on
one of them leaves a machine in a state no release expects.

We do not add an option, a field, an environment variable or a hidden command that
names an update's target, also not "only for testing" or "only for support": a path
that exists is a path somebody takes. A machine that no defined step can reach is
uninstalled and installed again.

## Release candidates

A release candidate is tested as the customers will meet its release: **by an update
from the newest promoted release, and by a fresh install.** These are the only two
ways a customer reaches a release, because customers do not install release
candidates.

- **The starting point of every candidate's update test is the newest promoted
  release,** never an earlier candidate of the same release. The update from 5.8.0-rc.3
  to 5.8.0-rc.4 is a path no customer takes: it proves nothing about the release, and
  it is not a supported path.
- **A machine that ran an earlier candidate is not a test machine for the next one.**
  Set it back to the newest promoted release (uninstall with `--remove-data`, install
  that release) and update from there.
- **A candidate's mistake is corrected in the candidate, never on top of it.** Until a
  release is promoted, nothing of it is published to customers, so everything in it
  can still change. A database migration of an earlier candidate that was wrong is
  changed or removed itself. We do not add a second migration that corrects the first:
  customers would run the wrong migration and then its correction, both for nothing,
  only because one of our own machines once ran the wrong one. The same holds for a
  step that moves or renames files: the step is corrected, no second step undoes it.
- **A promoted release is final.** Its migrations and its update steps never change
  after the promotion, because machines of customers have run them. A mistake found
  after the promotion is corrected by a new migration in the next release.

The machine test (`release/e2e/run-machine-e2e.sh`, run by the publish workflow for
every candidate) follows this rule. Its two ways are the two ways a customer reaches
the release:

- **The update** (`update-from-promoted-release`) runs after the candidate is
  published and before it is promoted. The test asks the release server which release
  is the newest promoted one and installs it exactly as published: the release's own
  install script and programs from the release server, its images from the registry
  by the digests in its manifest. The installed control plane asks the real release
  server, in the `rc` channel. The test asserts that the server offers exactly the
  candidate, confirms the offer through the control plane's API, and checks the
  machine afterwards. It builds nothing, redirects nothing and names no target. The
  promote mode of the publish workflow refuses a candidate whose publish run did not
  pass this test.
- **The fresh install** (`fresh-install`) runs on the tree before anything of it is
  published, with builds of the tree on a scratch release server. It also updates
  between those builds, for what only a scratch release server can offer: a release
  with unchanged or changed root programs, and a release that fails and goes back.

We do not test a candidate's update from a release built from the candidate's own
source tree, and we do not point a published release at another release server for it.
A release built from the tree already has the new code's expectations (its data
layout, its keeper, its generated files), so the test passes where a customer's
machine fails (`docs/learnings/261126-data-move-under-the-release-before.md`). A
published control plane takes its update job's image only from the registry that its
own compose file names, so it can take only a published release.

## The release server is the single source of truth

Only the release server knows which releases exist, which release candidate was
promoted to which stable release, and what an installation's next step is. Nothing
else knows it, and nothing else may act as if it did:

- **A program does not know whether it was promoted.** A promotion builds nothing: the
  files of the promoted candidate become the files of the stable release, byte for
  byte. So the same program file is the candidate and, later, the stable release, and
  nothing inside it can say which. A program has two versions built in, and neither
  says "this is the stable release":
  - `StableReleaseVersion` (for example `5.9.0`): the stable release this build
    becomes when it is promoted. A stable release and all of its candidates share it.
  - `ReleaseCandidateVersion` (for example `5.9.0-rc.2`): the release candidate this
    program was built as, the exact build. It never changes, also not at the
    promotion. It is empty in a build that is not a release candidate.

  `onprem-ai-ctl version --build` prints both.
- **The repository does not know it either.** A tag, a branch or `VERSION.toml` says
  what was built, not what the release server serves.
- **A machine knows only what it was told.** The release it records as installed is
  the release named by the manifest it was installed or updated with, which the
  release server published.

What follows for every change:

- A question about releases is asked, not computed. "Is there an update?", "Which
  release does a new machine get?" and "Is this candidate the stable release?" go to
  the release server. Installed code holds no list of releases, no rule that compares
  them, and no guess from a version number.
- Two sources never decide the same fact. When a fact about a release is needed in a
  second place, that place reads it from the release server or from a manifest the
  release server published; it does not keep its own copy.

## What more than one release reads is read tolerantly

During an update, programs of two releases work on the same machine, and the release
server answers installations of every release. So some files and messages are written
by one release and read by another:

- the answer of the update API;
- the release manifest (`manifest.json`), which the install script and the programs
  of every release read;
- the installed release's record on the machine (`release.json`), which the program,
  the update job and the control plane's services read;
- the generated files in the data folder, which the release before reads again when
  an update goes back.

The rule for every one of them, and for every new one:

- **A reader ignores what it does not know.** An unknown field, an unknown value of a
  list of kinds, or an unknown line never makes a reader refuse the whole file or
  message. It takes what it knows and leaves the rest.
- **A writer only adds.** A field that exists keeps its name, its type and its meaning.
  A new fact is a new field that older readers do not need.
- **A change that older readers cannot ignore gets a new place,** a new file name or a
  new API version beside the old one, and the old one stays for the releases that read
  it.

Why it exists: installed code cannot change. A reader that refuses unknown fields
freezes the format for as long as one machine still runs that release: the first field
added later stops that machine, in the middle of an update, where it is hardest to
repair. This happened: the control plane's reader of the update path record refused
any unknown field, so one new field would have stopped every inference node update on
every control plane that read it
(`docs/learnings/261124-update-paths-cover-only-inference-nodes.md`).

We do not use a strict reader ("no unknown properties") for anything another release
writes, also not "to catch mistakes early". Strict checks belong to what one program
writes and reads itself, and to the administrator's own input, where the person who
made the mistake reads the refusal.

## Who asks

The control plane asks, for itself and every registered inference node, in one request:

- the Updates page, when it opens (`GET /api/v1/software-updates/inference-nodes`,
  `GET /api/v1/control-plane/software-updates/available` and
  `GET /api/v1/inference-nodes/software-updates/available`);
- an update request, of the control plane
  (`POST /api/v1/control-plane/request-software-update`) or of an inference node
  (`POST /api/v1/inference-nodes/request-software-update`), which asks again before it
  changes anything;
- `onprem-ai-ctl update` on the control plane's machine, and `onprem-ai-ctl update --dry-run [--json]`, which asks the same and changes nothing: the one way a program outside the control plane (an account server, an automation) learns whether an update is available, so it never asks the update API itself;
- a fresh `onprem-ai-ctl install` and `install.sh` with no `--release`, which ask with
  only the machine's operating system and architecture and install the release named
  for a new machine.

An inference node never asks. It is updated only from its control plane, to the release
pinned in its desired state. At install time, `install.sh node` installs the release
`--release` names: the install command from Servers, Add Inference Node names the control
plane's own release. Without `--release`, as the command of a control plane up to 5.7.0
runs it, it installs the release the frozen `platform/latest.json` names (below).

## The request and the answer

`POST https://get.onprem.ai/v1/updates/get-next-update`, on the software release URL
(`--software-release-url`, by default `https://get.onprem.ai`). The request carries:

- `channel`: `stable`, or a release candidate suffix such as `rc`, the choice on the
  Configuration page;
- one `control_planes` entry for each control-plane machine and one `inference_nodes`
  entry for each registered inference node, each with `machine_id` (the platform's
  `control_plane_node_id` or `inference_node_id`), `installed_release`,
  `operating_system` and `architecture`. A control-plane machine's architecture is
  recorded by each control-plane backend instance when it registers
  (`control_plane_backend_instances.architecture`); an inference node's comes from its
  hardware inventory report;
- optionally `compute_devices_range`, the number of GPUs of all inference nodes as a
  range.

The answer names, for each machine, its `next_release` (or null for no step now) and a
`reason` (a stable `code`, an operator `message`, a `details_url`), and for each
inference node its `update_method`:

| `update_method` | What the control plane does |
|---|---|
| `in-place` | Pins the release in the node's desired state; the node switches, and its inference services keep running. |
| `in-place-with-maintenance` | The same, but only with the operator's consent: without `accept_maintenance` the request is refused with HTTP 409, the header `X-Refusal-Code: maintenance-consent-required` and the reason, and nothing changes. With it, the pin carries `enter_maintenance_before_switch`: the node installs the release, enters maintenance (reason `software-update`, the default grace period of 3 minutes), switches once it is in maintenance, and the new release (or the previous one after a rollback) ends it. The Updates page shows the reason before the click (`maintenance_for_update_reason`). |
| `reinstall` | Refuses the update with the release server's reason: uninstall the inference node and install it again with the command from Servers, Add Inference Node; its cached model weights stay. The Updates page shows the reason as the row's `reinstall_reason`, and the Servers card of a node in the `update_required` state names the reinstall instead of the update. |

Readers on both sides are tolerant: a field either side does not know is ignored, so
the contract grows without a new version. A breaking change gets `/v2/` beside `/v1/`.

## The rules

The rules are the release server's code, the same for both parts:

- **The control plane never skips a minor release.** It goes to the newest patch of
  its minor first, then to the newest patch of the next minor, one step per update.
  After each step it asks again; it never chains steps by itself.
- **An inference node goes straight to its control plane's release,** skipping minor
  releases as it needs, and is never newer than its control plane.
- **An inference node is at most 3 minor releases behind its control plane.** The
  window limits the control plane's step, never a node's connection: when a step would
  leave a node further behind, the control plane gets no next release, and the reason
  names the nodes to update first. A node of an older major still connects in the
  `update_required` state (docs/architecture/inference-mesh-connectivity.md, Version
  compatibility).
- **A reinstall is the release server's verdict,** for an installed release no update
  in place can reach.

A new rule or exception (a stop, a block, a release not offered to some hardware) is a
change on the release server. Every installation gets it the next time it asks.

## Carrying out one step

- **The control plane.** The Updates page or `onprem-ai-ctl update` takes the step the
  release server names. `onprem-ai-ctl update` takes no release: it hands the update
  over to the target release's own program, checked against the release manifest, and
  runs it in the update job (`onprem-ai-ctl update-job`, the update job container's
  program), with the install directory, the data folder and, read-only, the
  administrator's folder `/etc/onprem-ai` mounted. When the new release does not become
  healthy, it goes back one step on its own. Three phases have a time limit, each
  on its own clock, so an update step never stays in progress without end: downloading
  the images ends after 60 minutes, saving the database after 30 minutes, and the
  migrations after 30 minutes counted from the end of the save. The installed release
  keeps serving in all three, so a phase that reaches its limit ends the step as
  `failed` before the switch, as an unexpected failure with its own code
  (`image-download-limit-reached`, `database-save-limit-reached`,
  `migration-limit-reached`): the limit is the update job's own, so the operator did not
  cause it. The status carries the unexpected cause, and the control plane writes the
  error report. The status's `detail` holds the complete facts for the report (the limit,
  how long the save and the migrations each took, what the job ended and what it could
  not end, the ended step's complete words), which the operator message crops to stay
  within 1000 characters. The message says that it is not the operator's error, that the
  installed release keeps serving, that starting the update again is safe, and sends the
  operator to the error report whose id the control plane shows beside the failure.
  A command's end does not end what it started: the
  update job kills the container engine's command line at the limit and, for the three
  phase commands only (every other command keeps waiting for its output), gives up on
  its output five seconds later, then ends what is left. At the save limit it ends the
  save's database session; at the migration limit it removes the migration's
  container and ends the migration's database session. Both sessions are found by an
  application name (the save sets its own, the init step sets
  `MIGRATION_APPLICATION_NAME`), ended with `pg_terminate_backend` through the
  database service, and checked gone before the message says so. The message claims
  only what the job checked. A statement that was ended rolls back, because the
  migrations run as one transaction; a migration that had already committed leaves the
  database at the new schema, and starting the update again is safe in both cases.
  When something could not be ended, the failure keeps the reason and names the command
  that does it by hand. Run it again for the next step. The
  update replaces `onprem-ai-ctl`, so the unit that keeps the control plane running
  starts the new program right after it. That start keeps a control plane that runs: it
  brings up only what does not run, and it does not compare the containers with the
  release again (the update job has its own compose program, of another version than
  the machine's; `docs/learnings/261126-every-update-restarted-the-control-plane-a-minute-later.md`).
  The update from the pages and the one run on the machine are one implementation.
  The update job's image (`planes/control/update-job/Dockerfile`) holds only
  `onprem-ai-ctl` with a statically linked docker CLI and compose plugin on a
  distroless base: no shell beside the one program that runs. The
  container-admission-control starts it with every capability dropped but `CHOWN`,
  `DAC_OVERRIDE` and `FOWNER`, the three a root process needs to write root's 0700
  secrets folder and to give a secret a new release adds to the user id that reads it
  (`planes/inference/container-admission-control/updatejob.go`). The install records
  the machine's build target, so the update job, a Linux container also on macOS,
  places the program built for the machine.
- **An installed control plane is never installed at another release.**
  `install.sh --release` chooses the release of a fresh install only, by fetching that
  release's own `onprem-ai-ctl`: each program installs itself, and only itself (the
  release candidate it was built as, or the stable release that candidate was promoted
  to; [installation.md](installation.md)). An install takes up the data folder only with the release that wrote
  it; which folder belongs to whom, and what each promises across releases, is in
  [control-plane-file-layout.md](control-plane-file-layout.md).
- **An inference node** is updated only from its control plane, to the control plane's
  release. A node that no update can reach, or that is broken, is uninstalled and
  installed again with the command from Servers, Add Inference Node; its cached model
  weights stay unless `--remove-data` is given. The only rollback is the automatic one
  of a failed update, back to the release the node ran before it.
- **The outcome of an inference node's update request.** Each request has one stored
  outcome: `healthy`, `failed` or `rolled-back`. It stays empty while the request is
  open, and a request written before outcomes were stored has none and is never shown
  as in progress. The control plane decides the outcome once, in this order:
  1. The node sent a `rolled-back` notice of the request: `rolled-back`.
  2. The node is connected on the requested release and either sent a `healthy` notice
     of the request or has been connected for at least 150 seconds: `healthy`. The
     hello of the new release alone decides nothing, because the node may still roll
     back inside its health window.
  3. The node sent a `failed` notice, no `healthy` notice followed it, and 150 seconds
     passed: `failed`, in the node's words.
  4. 30 minutes passed since the request without an outcome: `failed`, with an error
     report that names the last notice (or that the node sent none).

  A notice belongs to a request when it names the request's id (`software_update_request_id`
  on the pin and on the notice). A notice that names no request belongs to the request
  by time. A notice that names another id never belongs to it; the notice row stores the
  id the node named, as sent. The inference node repeats the id of its pinned release
  in every software update notice, also after its restart, and sends none when it does
  not know one.
  The outcome is written once. For `failed` and `rolled-back` the outcome and the
  withdrawal of the pin are stored together; the error report id and the final message
  follow right after. The control plane sends the node no pin for that release until an
  operator requests an update again. The pin records when the node was told
  (`withdrawal_announced_at`). A background pass, every 5 seconds on one control-plane
  backend instance at a time, decides the open requests and repeats the announcement
  until it succeeded, so the outcome does not wait for the node's next message. A
  failure while the control plane decides an outcome writes an error report and never
  blocks the node's connection.

## What the platform still checks

The platform holds no update rule and compares no releases as older or newer. It checks:

- **The request matches the answer.** An update request names the release the release
  server names now, or it is refused with HTTP 409 and the release it offers instead.
- **One update at a time.** No update starts while one is running. For an inference
  node this holds for its own request: while the node's request has no outcome, a second
  request is refused with HTTP 409 and the header `X-Refusal-Code:
  software-update-already-requested`. A request writes the audit action
  `inference-node.request-software-update`.
- **The settings in effect are in the config file.** An update does not start on a
  machine that has an administrator's setting in effect which
  `/etc/onprem-ai/control-plane/config.env` does not name: the config file is the only
  place of the settings, so the release would run without it. The refusal names each
  setting, the command that prints its line, and the steps (write the line into the
  config file, `sudo onprem-ai-ctl apply`, start the update again). A setting with its
  default value is none, and neither is an edit in the config file that waits for
  `apply` (`SettingsOutsideTheConfigFile`).
- **A target release protects its own data.** Its update job refuses to start when a
  folder it must write is not mounted into it, with the fact and no release name.
- **An answer that cannot be fetched or read** offers no update, to the control plane
  or to an inference node, and stops nothing else. The Updates page, the command and the
  API say what failed (HTTP 502), with the release server's address and its answer or
  the connection error, and the next step.

We do not put an update rule into installed code, because installed code cannot
change: a rule shipped in a release, or a record read by its strict reader, is fixed
for as long as that release runs somewhere, and the first rule it did not foresee cannot
reach it (`docs/learnings/261124-update-paths-cover-only-inference-nodes.md`).

## The frozen files

Control planes up to 5.7.0 decide their updates from published files, and their code
cannot change. The files stay published, frozen, for them:

- `platform/latest.json`, with its copies `node/latest.json` and
  `control-plane/latest.json`: frozen on the newest 5.7.x. Control planes up to 5.7.0
  read it for their offer, so they are offered 5.7.x and never a later release.
  `install.sh node` without `--release` (the install command from Servers, Add Inference
  Node names none) reads it too and installs that 5.7.x. The publish workflow
  writes it only for a 5.7.x release.
- `update-paths.json` and `update-steps.json` (under `platform/`, `node/` and
  `control-plane/`): frozen as published, read by control planes 5.4 to 5.7.0 for their
  inference nodes. The repository keeps `release/update-paths.json` and
  `release/update-steps.json` only as the record of what is published; the gate
  `release/test-frozen-update-files.sh` (run by `dev/gates.sh release-notes`) refuses a
  change to them. The publish workflow writes no update path record.

The frozen files are removed from the release server when no installation that matters
still runs 5.7.0 or older. A machine that still does then finds no update and is
installed again.
