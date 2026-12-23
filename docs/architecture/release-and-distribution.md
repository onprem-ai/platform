# Release and distribution

How one release of the platform is built, published, promoted and handed out. Which
release a machine installs is in [installation.md](installation.md); how an installed
machine reaches the next release is in [updates.md](updates.md). The commands that open
and preview a release are in `release/README.md`.

## One release, both planes

The control plane and the inference nodes ship as one release with one semantic
version. The declaration is `VERSION.toml` at the repository root; the
`StableReleaseVersion` constant compiled into each program is its copy for the
program's identity, not a second declaration. `release/release.sh` moves the
declaration and the copy together in one version commit, and the release script and the
build both refuse to go on when the two disagree. Nothing derives a version from git
history at build time: a build's identity must not change when it is promoted.

Tags are bare `vX.Y.Z-rc.N` for a release candidate and `vX.Y.Z` for a stable release.
The publish workflow refuses every other tag before anything runs. A program reports
the clean `X.Y.Z`, and the candidate it was built as separately
(`ReleaseCandidateVersion`), because a promoted program is the candidate's own file
and cannot change what it reports ([updates.md](updates.md), "The release server is
the single source of truth").

## What a release contains

| Part | Form | Where |
|---|---|---|
| The inference node (`onprem-ai-node` and the root programs it installs) | a gzip tarball per target, with a `.sha256` sidecar | `platform/components/inference-node/v<release>/` |
| vmagent, the inference node's metrics forwarder | a tarball per target, the pinned upstream binary fetched and verified at build time | `platform/components/vmagent/v<release>/` |
| `onprem-ai-ctl`, the control plane's program | a tarball per target | `platform/components/control-plane-cli/v<release>/` |
| The control plane's compose file | `compose.yaml`, rendered from the image digests by `planes/control/deploy/render-compose.sh` | `platform/components/control-plane/v<release>/` |
| The control plane's images | OCI images | `platform.registry.onprem.ai/platform/control-plane/<component>` |
| Software bills of materials | CycloneDX JSON per archive and image | `platform/components/sbom/v<release>/` |
| The release record | `manifest.json` and its `.sha256` | `platform/releases/v<release>/` |
| The release notes | `notes.md` | `platform/releases/v<release>/` |
| The release's own install scripts | `install.sh` per namespace (`platform`, `node`, `control-plane`), the release written in | `platform/releases/v<release>/<namespace>/` |

The targets are `linux-amd64`, `linux-arm64` and `darwin-arm64`
(`planes/inference/deploy/build.sh`). The Linux targets build with cgo on a native
builder of their architecture for the NVML binding; no NVIDIA userspace is needed on
the builder. `darwin-arm64` is pure Go and cross-compiles. Release builds use
`-trimpath -ldflags "-s -w"`, and the Go build information (the module list with
hashes and the source revision) stays embedded in every binary.

The inference node's software is files over HTTPS, not images: a binary is not a
layered image, and the one-line install must work on a machine with nothing but `curl`.
Images stay where images belong: the control plane's components and the model images.

**The manifest is the binding record.** `manifest.json` names the release (with its
candidate suffix), the clean version, the tag, the source revision, the build time, the
pinned vmagent and Go versions, every file with its component, target, SHA-256 and
size, and every control-plane image with its registry path, tag and digest. One record
answers which inference node build, which vmagent and which images belong together:
first installs, inference node updates and the control plane's update job all read it.
Its own digest is published beside it, so a first install verifies the manifest before
it trusts anything inside it. The compose file references every image by digest only.

The control plane's state components (PostgreSQL, Redis, object storage,
VictoriaMetrics, Alertmanager) run public images pinned by digest in the compose file;
moving a pin is a deliberate change like a lockfile update. Images that change far less
often than the release are built once per change of their source, never once per
release (`release/built-once-images.txt`): a third-party image no upstream publishes,
from a pinned commit with our Dockerfile, and the load generators, from their folder of
this repository. A release names the same digest of each until its source or its
Dockerfile changes. The load generators are on-demand: in the manifest with
`"on_demand": true` and in no compose file, so an inference node pulls one only when a
replica benchmark starts it.

Trust is TLS to the release server plus the SHA-256 of every file against the
manifest. Manifests are not signed.

## The release server

`https://get.onprem.ai` serves the whole tree under `/v1/downloads/<key>`, each
answer a redirect to a presigned storage URL. `https://license.api.onprem.ai` serves
the same files for machines that still store that address, and its publisher API is
the only writer.

- **Versioned paths are immutable.** The publisher refuses to write a published version
  again. The workflow checks first: a version already published from the same source
  revision verifies green and uploads nothing, one published from another revision
  fails.
- **The manifest is uploaded last.** It is the version's completion marker: a visible
  manifest guarantees every file it names.
- **Only the pointers are replaceable,** and only a stable release moves them, after
  its versioned files: the three `install.sh` scripts (`platform/`, `node/`,
  `control-plane/`, the latter two with their mode word set) and the frozen
  `latest.json` ([updates.md](updates.md), "The frozen files"). A candidate replaces no
  pointer; it is reached only by its exact release.
- **No credential is stored.** Each run exchanges a single-use GitHub OIDC token
  (audience `https://license.api.onprem.ai/publisher`) for one upload session of
  presigned URLs, and another for a one-hour registry session. Tokens and URLs are
  masked and never logged or kept. The publisher allows one active session per releases
  root, so every run of the workflow waits in one concurrency group. A failed upload
  re-exchanges with the same Idempotency-Key and resumes; a publish run closes its
  session at the end, whatever the outcome.

## Candidate, publish, promote

A release has one trigger: the merge of its pull request. `main` takes changes only
through pull requests, so the version commit reaches it that way too, and nothing in the
procedure pushes to `main` or needs a tag made by hand.

1. **Open.** `release/release.sh patch|minor|major` runs in a clean checkout at
   `origin/main`. It makes the version commit on the branch `chore/release-vX.Y.Z`
   (the declared release, its copies, and the operator notes file
   `release/notes/X.Y.Z.md` when `--notes-file` gives one), pushes that branch and opens
   the pull request `chore: release vX.Y.Z`. It pushes nothing to `main` and creates no
   tag.
2. **Merge.** A person merges the pull request, with a merge commit or a squash. This
   is the release decision.
3. **Cut.** The push to `main` changes `VERSION.toml` and starts
   `.github/workflows/cut-release-candidate.yml`, which runs
   `release/release.sh cut-release-candidate` on the pushed commit. The script derives
   the candidate number from the existing tags, creates the annotated tag
   `vX.Y.Z-rc.1` on that commit of `main` with the operator notes as its message, and
   pushes it. A tag pushed with a workflow's own token starts no workflow, so the script
   then starts the publish workflow on the tag. The token of this one job may write
   tags and start workflows; it holds nothing else.
4. **Publish.** `.github/workflows/publish.yml` runs for the tag: the quality gates of
   both planes, the target matrix, the images (each scanned by `release/scan-image.sh`),
   the bills of materials, the manifest and the notes, the upload, and a verification
   that reads the published files back. The machine test runs for the candidate
   ([updates.md](updates.md), "Release candidates"). The run is the same whether the
   workflow `cut-release-candidate` started it on the tag or a person pushed the tag.
5. **Promote.** The same workflow, dispatched with the exact candidate tag. Promotion
   only promotes: it builds nothing and tests nothing, because the candidate's publish
   run tested the same commit, and it refuses a candidate whose publish run did not pass
   the update test. It downloads the candidate's files from the public routes, verifies
   each against the candidate's manifest, and publishes the same bytes under the stable
   release. It gives the candidate's images the stable tag in the registry (`crane tag`,
   a registry-side name for the same digest: nothing is rebuilt or copied, and a stable
   tag that already names another image is refused). It moves the pointers, creates the
   annotated stable tag on the candidate's commit and deletes that version's candidate
   tags. It then creates the repository's GitHub release for the stable tag, with the
   stable notes it verified against the published `notes.md`; candidates get none. A
   promotion that failed half way runs again against the same upload session and
   finishes, and keeps a GitHub release that already exists.

A promoted release is byte for byte the candidate that was tested.

**The next candidate of the same release.** A candidate whose publish run failed, or
that needs a correction merged to `main`, gets a successor. Run the workflow
`cut-release-candidate` by hand on `main`
(`gh workflow run cut-release-candidate.yml --ref main`): it cuts `rc.N+1` on the newest
commit of `main` and starts its publish run. Nothing needs cleanup first. To change
the operator notes for it, change `release/notes/X.Y.Z.md` with a pull request before
the run.

What a run of `cut-release-candidate` does with the state it finds:

| State of `main` and the tags | Started by the push | Started by hand |
|---|---|---|
| The declared release is ahead of the newest stable tag, and has no candidate | cuts `rc.1` | cuts `rc.1` |
| The declared release has candidates | cuts nothing, ends green, names the run by hand | cuts `rc.N+1` |
| The declared release is promoted (its stable tag exists) | cuts nothing, ends green: the push declared no new release | fails: there is no candidate left to cut; open the next release |
| The declared release is older than the newest stable tag | fails: `VERSION.toml` was edited outside a release | fails, the same |
| `VERSION.toml` and one of its copies disagree | fails, and names the copy | fails, the same |
| The operator notes file is refused (an em dash) | fails, and names the file | fails, the same |
| The run is not on `main` | does not occur | fails before anything is read |

A run that fails cuts nothing, and its message names the next command.

| Never by hand | Why |
|---|---|
| creating or pushing a `vX.Y.Z` tag | only the promote mode creates stable tags |
| creating a `vX.Y.Z-rc.N` tag | the workflow `cut-release-candidate` creates it, with the candidate number and the operator notes from one place. A candidate tag that a person pushes is still published, so the publisher never depends on that workflow; it is not part of the procedure |
| pushing a version commit to `main` | `main` takes it through the release's pull request, and its merge is the release decision |
| creating a GitHub release | only the promote mode creates one, for a stable tag, with the notes it published |
| publishing a version a second time | versioned paths are immutable |
| rebuilding for the stable release | promotion publishes the tested bytes; digests never change |
| editing `VERSION.toml` or `StableReleaseVersion` | the release script owns the version commit |

## Release notes

The release notes are generated, never hand-maintained: there is no changelog file. Git
(the tags and the commits) is the one archive of the past, and a hand-kept copy would
only repeat it.

`release/release-notes.sh` renders `notes.md` in two sections:

- **Operator notes**: what breaks and what to do after updating, in operator words. It
  is the one part a person writes, once per release: the file `release/notes/X.Y.Z.md`,
  which `release.sh --notes-file` adds to the version commit, so the notes are reviewed
  in the release's pull request. The cut writes the file into the annotated message of
  the candidate tag, where the publish workflow reads it. A later candidate reads the
  file again; without a file it inherits the previous candidate's section. Promotion
  carries the section into the stable tag, and a release with nothing to say to an
  operator has no file and no section.
- **Commits**: every commit of the range, grouped by commit type; a merge commit or a
  subject that is not an index line goes under "Other commits". The renderer checks the
  rendered hashes against the range and refuses notes that miss, repeat or add a commit,
  and the publish fails with it: notes that silently drop a commit are notes that lie.

A candidate's range starts at the previous tag of any kind. The stable notes are
rendered again at promotion over everything since the previous stable release, with the
renderer of the workflow's own revision. Both jobs fetch their tag again by its ref
after checkout, because the checkout turns the tag that started the run into a
lightweight one and would lose the operator section; the renderer refuses a lightweight
tag. The publish verification compares the published `notes.md` byte for byte with the
render. The gate is `release/test-release-notes.sh`; the gate of the opening and the
cut is `release/test-release.sh`.

## The control plane's deployment

The control plane is a compose project (`planes/control/deploy/compose.template.yaml`)
in `/opt/onprem-ai/control-plane` on Linux and `/Users/Shared/onprem-ai/control-plane`
on a Mac, where Docker Desktop shares `/Users` with its containers and not `/opt`. It
needs no GPU, so it runs wherever the container engine runs. Its folders, settings and
secrets are in [control-plane-file-layout.md](control-plane-file-layout.md).

- **The init step migrates once.** A one-shot `init` service, the backend image with its
  own command (`control_plane/initialize.py`), brings the database to head before any
  control-plane backend instance starts. A PostgreSQL advisory lock serializes two init
  steps started at once. A database migrated by a newer release is refused with both
  versions and left as it is. A failed migration stops the start with the complete
  reason in the init log, and during an update the previous backend keeps serving.
- **An update runs from outside the stack it replaces.** An update started on the
  Updates page goes from the control plane to the `update-sidecar` service
  (`planes/control/update-sidecar/`), which holds no container engine socket and no
  secret and publishes no port. The sidecar fetches the target release's manifest,
  checks it against the digest the control plane verified, and asks
  `container-admission-control` (in its `control-plane` policy, the one service that
  holds the engine's socket) to start the update job by the digest that manifest names.
  Create, start and read an update job is all that policy allows. The update job is not
  a compose service, so recreating the stack never stops an update in flight, and a
  compromised sidecar can start only an official update job, never an arbitrary
  container. The cost, accepted for a stack that starts and stops with one command: the
  trigger is a container with narrowed engine power, where a host service listening on
  nothing would have none. `onprem-ai-ctl update` on the machine runs the same update
  job without the sidecar, and stays the way for a stack that no longer runs.
