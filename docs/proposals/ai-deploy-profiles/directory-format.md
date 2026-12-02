# Inference Deployment Profile directory format

Status: proposal. The directory and the marker as the control plane reads them today
are in [`format.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md). This proposal
keeps what is not built: benchmark, conformance, quality and provenance records,
repository scanning from Git, and the search index.

## Summary

An Inference Deployment Profile is a directory containing exactly one recognized marker
file:

```text
ai-deploy.yaml  # preferred default
ai-deploy.yml
ai-deploy.json
```

The directory is the publication and contribution unit. The marker file is the minimum
valid profile. Reserved optional subdirectories hold journal entries, benchmark runs,
runtime build sources, the files the containers read, conformance checks, and legal/provenance
material without turning the main deployment document into an archive.

This follows the useful convention of Heroku's `Procfile` (not “Prodfile”): a repository
does not need registration or a special top-level shape; the presence of a well-known
file identifies a project root.

## Naming decision

The marker filenames are `ai-deploy.yaml`, `ai-deploy.yml` and `ai-deploy.json`
([`format.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md#the-directory)). The shared
`ai-deploy` stem is short enough to type regularly, distinctive enough for
repository-wide discovery, and does not force the marker filename to repeat the formal
object name `InferenceDeploymentProfile`. `ai-deploy.yaml` is the usual one, so it
matches the Compose Specification's preferred `compose.yaml` filename.

## Example repository

A repository may contain one or many profiles at any depth:

```text
profiles/
├── nvidia/
│   └── rtx-pro-6000-blackwell/
│       ├── gemma-4-31b-nvfp4-vllm/
│       │   ├── ai-deploy.yaml
│       │   ├── compose.yaml
│       │   ├── README.md
│       │   ├── journal/
│       │   │   ├── 2026-08-18-initial-bring-up.md
│       │   │   └── 2026-08-23-kv-cache-sweep.md
│       │   ├── benchmarks/
│       │   │   ├── 2026-08-24-concurrency-sweep/
│       │   │   │   ├── benchmark.yaml
│       │   │   │   ├── README.md
│       │   │   │   └── raw/
│       │   │   └── 2026-08-25-long-context/
│       │   │       └── benchmark.yaml
│       │   ├── runtime/
│       │   │   ├── Dockerfile
│       │   │   ├── patches/
│       │   │   └── build.yaml
│       │   ├── assets/
│       │   ├── container-files/
│       │   │   └── chat-template.jinja
│       │   ├── conformance/
│       │   │   └── openai-chat.yaml
│       │   ├── licenses/
│       │   └── provenance/
│       └── qwen3-coder-next-q6kxl-llama-cpp/
│           └── ai-deploy.yaml
└── amd/
    └── ...
```

The layout below the marker is extensible. Unknown directories are preserved by an
importer and ignored unless a namespaced extension declares semantics for them.

## Identity: source revision and deployment

The source revision and deployment identity must not be conflated.

### Source revision

A discovered directory is identified by the immutable tuple:

```text
Git remote + commit SHA + profile root path
```

The proposed canonical source locator is:

```text
git+https://github.com/example/profiles.git@0123456789abcdef...#path=profiles/nvidia/rtx-pro-6000-blackwell/gemma-4-31b-nvfp4-vllm
```

`github/<org>/<repo>#<commit>` is insufficient because one repository can contain many
profile directories. The path is part of identity. GitHub is an important transport and
collaboration surface, but the identity model should remain valid for GitLab, Forgejo,
self-hosted Git, and imported archives.

The control plane stores a local immutable snapshot or tree digest so an indexed revision
remains auditable if the remote repository is rewritten or disappears.

### Profile digest

The importer computes one **profile digest** as SHA-256 over the exact bytes of the
recognized marker file. The digest is stored alongside the imported profile;
it is not written inside the file, which would create a self-reference.

No YAML canonicalization and no recursive directory digest are required. The source
revision already fixes every file in the profile directory. Referenced runtime images,
model artifacts, and external files retain their own digests where their respective
contracts require immutability.

A journal or benchmark addition creates a new Git source revision but leaves the profile
digest unchanged. Changing the main YAML changes the profile digest. Changing a file
under `container-files/` without changing the main YAML leaves the profile digest
unchanged, but the source revision still identifies and protects the exact file.

### Benchmark records

A benchmark or qualification record identifies the profile YAML it measured by profile
digest and is itself identified within the source revision by its profile-relative path
and benchmark ID. It does not need a separate digest.

Git commit history provides sufficient integrity and provenance for benchmark records in
this format. External raw reports may carry a checksum when their storage or transfer
needs one, but that is optional transport integrity rather than benchmark identity.

## Marker file responsibilities

The marker file remains focused on deployment:

- profile metadata and maturity;
- immutable model artifacts;
- immutable runtime artifacts;
- the compose file that runs the containers (`runtime.compose`);
- hardware product selector and software requirements;
- bounded configurations;
- interfaces and capabilities;
- qualification policy; and
- references to benchmark and conformance records that the author chooses to
  summarize or endorse.

The marker should not inline journal prose, raw logs, full benchmark distributions,
Docker build context, SBOMs, or large licenses.

The marker's own layout and rules are in
[`format.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md#the-marker).

## Reserved entries

The entries the control plane reads today (`compose.yaml`, `container-files/`, `api/`,
`smoke-test/`, `licenses/`, `journal/`, `runtime/`, `assets/`) are described in
[`format.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md#the-directory). This
proposal adds these:

### `README.md`

Human-facing overview: what the profile is for, how to reproduce it, known limitations,
and contribution guidance. It is descriptive and cannot override the marker.

### `benchmarks/<benchmark-id>/`

Each child directory is one benchmark run or coherent sweep. It contains a required
`benchmark.yaml` with:

- benchmark schema version and ID;
- profile digest and configuration ID;
- sanitized tested-system snapshot or reference;
- benchmark tool/version and exact workload;
- normalized measurements and units;
- start/end timestamps and outcome; and
- optional locations and checksums for external raw reports.

Optional `README.md` explains interpretation. `raw/` can contain bounded machine output,
but large reports, traces, or request datasets should use Git LFS, OCI, or object storage.
A checksum is optional unless the chosen external storage contract requires it. A scanner
must not parse arbitrary raw files merely to index a benchmark.

Failed and invalid runs may be retained, but `outcome` and failure details are explicit.
An unsuccessful run never disappears behind a generic status.

### `conformance/`

Machine-readable API and capability checks: health requests, OpenAI/Anthropic protocol
fixtures, tool-use checks, expected schemas, or model-specific smoke tests. Checks must
use a declarative safe format. Arbitrary repository code is not executed merely because
it appears here.

Conformance results belong under benchmark/qualification evidence or in an external
attestation; test definitions belong here.

### `quality/`

Optional model-quality and regression evaluation definitions or normalized results.
Quality evidence is separate from serving performance because quantization, templates,
runtime kernels, and speculative decoding can change output quality even when throughput
improves. Large datasets remain external and content-addressed.

### `provenance/`

Build attestations, SBOM references, signatures, source manifests, and verification
metadata. Large OCI-native attestations should normally remain registry referrers and be
linked by digest rather than copied into Git.

### `docs/`

Additional durable documentation that does not fit the chronological journal or concise
README. No file here changes deployment behavior: what the containers read lives under
`container-files/`.

## Directories not standardized initially

Avoid a generic `scripts/` hook with implicit execution semantics. Repositories may keep
helper scripts, notebooks, and analysis tools, but an importer treats them as inert
content. A later specification can standardize isolated build or benchmark execution
after its security and reproducibility contract is defined.

Avoid a `variants/` mechanism in version 1. A directory marker should identify one
independently digestible deployment. Closely related variants can be sibling profile
directories. This makes discovery, contribution review, evidence binding, and deprecation
clearer than inheritance and override chains.

## Repository scanning

An importer walks a pinned source revision, not a moving working tree, and finds every
file named exactly `ai-deploy.yml`, `ai-deploy.yaml`, or `ai-deploy.json`. Candidate files
are grouped by containing directory, which must contain exactly one marker.

Initial rules:

1. Do not follow symlinks outside the checked-out repository or profile root.
2. Ignore `.git` internals and vendor/cache directories according to bounded scanner
   policy, not repository-supplied executable ignore rules.
3. Reject multiple recognized markers in one directory with an actionable error listing
   all conflicting filenames.
4. Reject nested profile roots: after a marker is found, another marker below that root
   is an ownership ambiguity. Profiles should be siblings.
5. Bound repository size, file count, marker size, YAML depth, alias expansion, JSON
   depth, and benchmark summary size.
6. Parse YAML and JSON with duplicate-key rejection and the same strict application
   schema.
7. Never execute repository content during discovery or indexing.
8. Record every invalid profile with its path and complete sanitized validation reason;
   one invalid profile does not erase valid sibling profiles.
9. Resolve Git LFS pointers and submodules only through explicit, bounded importer policy.
   Missing content is reported, never silently treated as an empty file.
10. Store source remote, commit, path, marker filename, profile digest, import time,
    schema version, and validation outcome.
11. Re-indexing the same immutable source revision is idempotent.

Branches and tags are subscription inputs, not identities. A repository subscription may
track `main`; each poll resolves it to a commit and imports a new immutable revision.
The database can expose a “current” projection while retaining prior revisions and their
benchmark bindings.

## Local search index

The control plane should derive searchable metadata rather than query Git on demand.
At minimum, index:

- source locator, commit, profile path, benchmark path/ID, and profile digest;
- author and maturity;
- model identity, format, precision, and capabilities;
- runtime engine and immutable image digest;
- hardware product, count, memory requirement, and match level;
- configuration context/input limits;
- interface protocols;
- qualification outcomes; and
- normalized benchmark metrics keyed by workload and tested system.

PostgreSQL is authoritative. Repository polling or import jobs write durable state;
real-time UI updates use the existing Socket.IO/WebSocket path.

## Contribution workflow

A typical community contribution becomes:

1. Fork or create a Git repository.
2. Add a new profile directory with the marker.
3. Record bring-up work in `journal/`.
4. Build and pin any runtime modification.
5. Run conformance and benchmarks on a resolved hardware product.
6. Commit normalized records and, when useful, raw evidence or external report links.
7. Open a pull request; CI validates schema, paths, digests, licenses, and evidence
   bindings without executing untrusted profile code.
8. A verification workflow may separately reproduce the build/deployment in an isolated
   environment and publish attestations.

A Git commit proves source versioning, not truth. Author reputation, review,
reproduction, signatures, and evidence determine trust.

## Open decisions

1. Whether `benchmark.yaml` stores a sanitized tested-system snapshot directly or always
   references a separate file.
2. Whether endorsed benchmark references are listed in the marker or discovered solely by
   directory scan and profile digest.
3. How repository subscriptions express sparse paths, Git LFS, and submodule policy.
4. Size limits for inline/raw evidence and which external content-addressed transports
   are mandatory.
5. Whether profiles can reference repository-level shared container files in a later
   version without losing self-containment.
6. Which declarative conformance format is safe and expressive enough across workload
   types.
