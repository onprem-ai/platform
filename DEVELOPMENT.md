# Development quality guide

Setting up a new machine? Run `sudo dev/setup.sh` once — the root README's
"A new development machine" section. This guide assumes a machine it has
set up.

Run every local gate with one command, from any shell:

```bash
dev/gates.sh              # every gate, then one pass/fail summary
dev/gates.sh --list       # the gate names
dev/gates.sh backend-pytest frontend-vtsc   # only the named gates
```

It puts uv (`~/.local/bin`), the Node `.nvmrc` pins (resolved through
`fnm exec`, which needs no shell hook), and workspace build caches where
`~/.cache` is not writable on its own process's environment only; your
shell and `~/.bashrc` are untouched. A preflight names any missing tool,
and a gate that could not start is reported as DID NOT RUN, never as a
pass. Each gate's full output is in `.dev-runtime/gates/<gate>.log`. The
per-plane "Run locally" commands below are what it runs; pip-audit and
the coverage badges stay CI-only.

How we measure code quality, per language, and what each gate enforces.
The Go, Python, and frontend gates run in CI (`gate-inference-node`,
`gate-control-plane`); a red gate blocks the release. The shell gate
runs locally only — see Shell (release tooling).

How CI spends its time (issue #465):

- A pull request runs the suites of the planes it changed:
  `dev/ci-changed-areas.sh` maps each changed path to suites, and a path
  it does not know runs every suite. A push to main runs every suite.
- The long suites run in parallel shards that together are always the
  whole suite: the backend's tests in eight (`dev/shard_tests.py`), the
  inference node's race tests in four (`dev/shard-go-packages.sh`).
  Coverage is joined from the shards.
- Every control plane image is built, started and scanned by
  `release/build-image.sh` and `release/scan-image.sh`, one job per image
  and architecture: in the release (`images-arch`, before anything is
  pushed) and on a pull request that changes what an image is made of
  (`container-images.yml`). Main and a twice-weekly schedule keep the
  images' layers in the GitHub Actions cache the release reads.
- The machine e2e tests of the tree (a fresh install, and both planes behind
  an outbound proxy) run on every commit of main. A release candidate
  reuses the run of the commit its tree equals apart from the version lines
  a release bump writes (`release/e2e/machine-e2e-reuse.sh`); it waits for
  that run while it runs, and tests the tree itself only when no run of main
  did.

## Tests

Before adding a test, ask **which mistake in the system would make it fail?**
Exercise the operation and check what its caller observes. A test that repeats
a constant, searches for a spelling in the implementation or fixes a guide's
position cannot tell whether the operation works.

Git history records removals. A deleted route, class or field needs no test
that it stays absent. Keep tests for current requirements such as a migration
dropping a column, a path that must work through a privacy filter, or a guide
that must list every secret the service reads. An independent inventory of
permissions, tables or metrics makes a contract change a deliberate decision.

## Cross-language

| Tool | What it catches | Gate | Goal |
|---|---|---|---|
| SonarQube (local: `http://localhost:9000`, project `platform-local`) | Cognitive complexity, duplication, security hotspots, coverage trends | Manual | Quality gate OK |
| Dependabot | Dependency vulnerability alerts and update PRs | GitHub (per-repository) | Alerts triaged; 7-day rule applied (see SECURITY.md) |
| OpenCodeReview (`ocr scan`, GLM 5.3 on a self-hosted endpoint) | LLM review: logic errors, missed edge cases, design smells pyright cannot see | Manual, pre-merge for significant changes | Review findings addressed or justified |
| contracts/gen --check | Generated bindings drift | CI | Match |
| `contracts-compatibility` (`contracts/compatibility/check.sh`, buf 1.73.0 pinned by binary digest) | A breaking change to `contracts/proto/` since the last stable release tag (buf's `WIRE_JSON` category), unless `VERSION.toml`'s major is above that tag's; any change, additions included, to the part that never breaks (`contracts/compatibility/never-breaking.txt`). Fixture tests in `test-check.sh` | `dev/gates.sh contracts-compatibility`, CI (cross-component job) | 0 findings |

## Go (lifecycle manager, container-admission-control)

| Tool | What it catches | Gate | Goal |
|---|---|---|---|
| `dev/check-go-version.sh` | A Go version that differs between the places that name it: every `go.mod`'s `go` line, `dev/setup.sh`'s digests, `contracts/gen/generate.sh`, every Dockerfile's `golang` image. It also names a machine whose installed Go is not the pin (`sudo dev/setup.sh` fixes it), before any other Go gate reports the symptoms. The pin is the lifecycle manager's `go.mod`; a toolchain update changes every place in one commit | `dev/gates.sh go-version`, first step of `./dev/go-test.sh` and `./dev/go-quality.sh`, CI | 0 differences |
| `go build ./...` | Compile errors in any package, including ones no test reaches; the compiler is the layered defense's first layer | CI, every build | 0 errors |
| `go vet` | Suspicious constructs | CI, every build | 0 findings |
| `go test -race` (through `./dev/go-test.sh`) | Data races, deadlocks; the wrapper also cages every run in a `MemoryMax` scope, so a runaway test is OOM-killed inside its scope instead of strangling the machine (`docs/learnings/260925-host-test-memory-exhaustion-thrash-crash.md`) | `./dev/go-test.sh`, CI (plain `go test`; the runner containers cap themselves) | All pass, no flakes |
| golangci-lint (errcheck, staticcheck, unused, gosec, revive) | Unchecked errors, bugs, dead code, security, naming | `./dev/go-quality.sh`, CI | 0 findings |
| gofmt (through golangci-lint's formatters) | Formatting drift: any file `gofmt -s` would rewrite. Go has one canonical format; editors apply it on save, and this catches the file that was edited elsewhere. Fix with `gofmt -s -w <file>` (the `-s` matches the linter's simplify mode) | `./dev/go-quality.sh`, CI | 0 files |
| production-usage audit | Exported code nothing calls | `./dev/go-quality.sh`, CI | 0 unwired |
| govulncheck (v1.8.0, every Go module) | Known CVEs in the dependency graph, through the call paths the code actually uses; the Go half of the supply-chain policy in `SECURITY.md` (pip-audit is the Python half) | `./dev/go-quality.sh --vuln`, CI | 0 affecting findings |
| `go mod tidy -diff` | Dependency drift: a module moved in or out of `go.mod`/`go.sum` as a build side effect instead of a deliberate act, which the supply-chain policy requires | Local, before handing off | No diff |
| `go vet -tags gpuhost ./tests/gpuhost/` | The manual GPU-host tier compiles: a plain `go test ./...` never compiles it, so the tier can rot silently between its rare real-hardware runs (the suite itself is manual-only, per the lifecycle manager's `tests/README.md`) | Local, with every change that touches the suite | 0 findings |

Run locally: `./dev/go-quality.sh` (scanners + audit over every Go module:
the inference plane's two and the inference node transport in
`contracts/transport/go`), `./dev/go-quality.sh --vuln` (govulncheck over
them), `./dev/go-test.sh` (`go test -race ./...` over every module, every
run inside the wrapper's memory cage; a focused run takes the exact
`go test` arguments, e.g.
`./dev/go-test.sh ./internal/reconciliation/ -run TestPlan`),
`go vet -tags gpuhost ./tests/gpuhost/` whenever
a change touches the manual GPU-host tier, and `go mod tidy -diff` in each
module before handing off.

### Deterministic concurrent tests

A test must establish the ordering it asserts. Repeating it until it passes,
or increasing a sleep, does not establish correctness. The normal gate is one
run of `./dev/go-test.sh`; repetitions are not a release criterion, and
`-race` is never dropped from the gate: it detects the unsynchronized memory
access a supervisor and a reconciler are made of, and it has nothing to do
with timeouts. Run without it locally for fast iteration if you like (the
suite is ~9 s without and ~45-70 s with, because the detector costs 5-7x on
CPU-bound packages), but the gate is `-race`.

The patterns below are the ones the suite uses. A new test that waits for
something picks the first that applies.

**Decide, then run.** A decision the code makes over inputs (a retention
rule, a backoff, an outcome classification) lives in a synchronous component
with no goroutines, channels, locks, or I/O of its own, and is tested with
specified inputs and exact expected outputs. Concurrency lives one layer up
and is tested separately. Example: `internal/processes/output_retention.go`
is a pure policy; its tests run every case as one write, one byte per write,
and uneven writes, and require identical output. The supervisor around it
only takes a mutex and calls it.

**Join, do not poll, when the code owns the completion.** If the component
under test exposes a done channel, a `Wait`/`Join`/`Drain` method, or returns
only after its work completes, the test receives from that and then asserts.
`ReplicaReconciler.WaitForTransitions`, `Child.Wait`, `Writer.Drain`,
`Producer.Finish` are joins; a loop calling `Observe()` until a phase appears
is a poll of a fact the join already establishes. The only real-time bound in
such a test is the failure watchdog around the receive.

**Gate the fake, do not time the real thing.** When the test needs an
operation to be "in flight" or "not yet admitted", the fake blocks on a
channel the test closes, and the test asserts the fact directly: the held
slot count, the child that has not entered, the request that has not
returned. A child that sleeps half a second so the test can observe it
mid-flight is a race with the scheduler. `internal/errorreports`'s
`--child-hold` collector (enter file, release file) and the filetransfers
server's `writeRelease` are the pattern.

**Virtual time for in-memory concurrency.** `testing/synctest` is the default
for anything that is goroutines plus timers plus in-memory transports
(`net.Pipe`, channel-backed fakes). `synctest.Wait()` establishes
quiescence; `synctest.Sleep(d)` advances the bubble's clock exactly. A test
that waits out a real five-second production timeout when the code is
in-memory is spending a real five seconds to establish nothing `synctest`
would not establish in microseconds. Real sockets and real subprocesses are
outside the fake clock and do not belong in a bubble.

**Real adapters: assert the fact, bound only the failure.** Tests that run a
real subprocess, real gRPC on loopback, real SQLite, or real process-group
signals assert observable results (the exit signal was SIGTERM; the PID no
longer exists; the row is gone) after a join, and use
`internal/testwait.Eventually` only for state that genuinely has no
in-process completion signal (a fake control plane's received messages, the
OS process table). `DefaultTimeout` (30 s) is a watchdog that fails the
test; it never establishes that something completed, and it is not chosen
smaller because a machine "should" be fast. Never assert an elapsed-time
upper bound as correctness (`elapsed > 3s` means the machine was busy, not
that the code is wrong); if the fact is a growth rate, measure a ratio in
one process, as `internal/redaction`'s linearity test does.

**Fixtures publish atomically.** A file another process writes is published
by rename (`> file.tmp && mv file.tmp file`), so a reader sees either nothing
or a complete record and never parses a partial one. A readiness handshake
(the child prints `ready` after its setup; the test reads it before acting)
replaces "sleep a little after Start".

**Failing paths release and join.** Every gate a fixture holds is released in
a `t.Cleanup` through a `sync.Once`, and every worker goroutine the test
started is joined in a cleanup registered *after* the resources it uses
(`t.TempDir`, the store, the server), so cleanups run LIFO in the right
order. A `t.Fatal` before the release line must not leave a goroutine parked
on the gate, a SQLite handle open into a removed directory, or a busy loop
running for the rest of the binary. Under `synctest`, a parked goroutine at
bubble exit is a fatal deadlock that kills the whole binary and misattributes
the failure.

**PIDs and other kernel-reused identifiers.** A reaped child's PID may be
handed to a new process before the next line runs; a test that needs "a PID
no process holds" uses one above every supported `pid_max`
(`internal/processgroup`'s `unallocatablePID`), not a reaped one and not a
guess like 999999.

**Negative assertions** follow completed work or a deliberately held barrier.
`testwait.Never` over a quiet window proves absence only within that window
and is the last resort, not the first; after a removal, join the removal.

**Escalate intermittent failures; never patch them.** A test that fails once
in N runs has a root cause in the code or the test. Stop, record the test
name, the complete failure text, the pass count, and what is known versus
unproven, and find the cause. Widening a bound, adding a sleep, weakening an
assertion, or re-running until green are all forbidden; each hides the same
defect a little longer. The three verification failures fixed in the
deterministic-tests change were each a real defect found this way.

`internal/testwait` supports condition-based polling where external state has
no completion signal. Polling gaps and subprocess lifetime fixtures must not
be used as success conditions; no assertion may rely on them having given a
goroutine "enough time".

A component that starts a goroutine owns its shutdown and joins it before
returning from teardown. Give tests a way to observe readiness, completion
and cancellation at the boundary where the work happens. Drive a timer
through its clock and wait for the work triggered by that tick to finish.

## Control plane images

| Tool | What it catches | Gate | Goal |
|---|---|---|---|
| `dev/base-image-digests.sh` | A base image of the control plane's Alpine images that stays behind its tag. The images name no Alpine package with an exact version (Alpine's index keeps only the newest build, so an exact version stops installing when Alpine replaces it): each build runs `apk upgrade`, and the base image is pinned by digest. The script compares each pinned digest with the image its tag names today and names the ones that moved and are 7 days old; `--update` writes them into every file that names the image. A digest that is not moved keeps building | `.github/workflows/base-image-digests.yml`, every week: it opens the update's pull request | The open update is merged |
| `dev/build-control-plane-images.sh` | A release image that no longer builds: a pip pin the upstream index no longer serves, an Alpine package that is gone, a base image that is gone, a Dockerfile error. It builds every image of `release/control-plane-images.txt` as the release does, pushes nothing, and prints the package manager's own reason. It also fails when `publish.yml`, the machine e2e or `render-compose.sh` name another set of images | `dev/gates.sh control-plane-images`, before cutting a release | Every image builds |

## Python (control plane backend, API gateway)

| Tool | What it catches | Gate | Goal |
|---|---|---|---|
| pyright (standard mode) | Type errors: missing attributes, Optional misuse, wrong arguments | `pyright-gate.sh`, CI (before pytest) | 0 errors (hard gate, baseline 0); the gate fails on a toolchain that cannot run (no uv, no error count in pyright's output) instead of counting it as zero |
| pytest | Behavioral: every route, every path | CI | All pass (875+) |
| ruff | Style, banned imports | CI (API gateway; backend adoption pending) | 0 findings |
| `dev/check_python_dependencies.py` | A direct requirement with no import in the owning Python project and no documented indirect use | `dev/gates.sh python-dependencies` and CI | 0 unused requirements |
| pip-audit | Known CVEs and malware in the hash-pinned Python dependencies (backend, API gateway); the Python half of the supply-chain policy in SECURITY.md, beside govulncheck for Go | CI | 0 findings |

The dependency check covers every `pyproject.toml` in the repository. It
checks imports per project and keeps test-only imports out of runtime
requirements. If a distribution has another import name, add the mapping
to `IMPORTS`. For plugins, command-line tools and drivers selected by a
connection string, record the consumer in that project's runtime or
development list in the check.

Run locally with `dev/gates.sh backend-pyright backend-pytest`: it first brings each Python project's environment to its lockfile (`uv sync --frozen`, which also reinstalls the project when a release changed its version), then runs the gate with `uv run --frozen --no-sync`.

## Vue/TypeScript (control plane frontend)

| Tool | What it catches | Gate | Goal |
|---|---|---|---|
| vue-tsc --noEmit | Type errors in .vue and .ts | `vtsc-gate.sh`, CI (before vitest) | Ratchets down against the stored baseline (61 today, zero is the target); the gate fails on any new error and on a toolchain that cannot run |
| eslint | Style, unused vars, Vue best practices | CI | 0 findings |
| vitest | Component and composable behavior | CI | All pass (357+) |

Run locally (from `planes/control/frontend/`): `npm run lint`, `npm run test`, `bash vtsc-gate.sh`.

The typecheck runs the repository's own locked `vue-tsc` (never an npx registry
fallback). The baseline is nonzero because the typecheck was unrunnable for a
long time -- its engine coupled itself to the installed TypeScript's internal
source, and the two locked versions drifted apart -- so every error it would
have reported accumulated unseen. They are real errors: each fix ratchets the
baseline down, no change may add one back, and a toolchain that cannot run
fails the gate rather than counting as zero.

## Shell (release tooling)

| Tool | What it catches | Gate | Goal |
|---|---|---|---|
| `sh -n` / `bash -n` / `dash -n` | Parse errors across the sh dialects the bootstrap must run on (macOS bash 3.2 in POSIX mode, dash, busybox ash) | Local (`test-install.sh`) | All parse |
| shellcheck | POSIX violations, quoting bugs, unsafe constructs | Local (`test-install.sh`; skipped when not installed) | 0 findings |
| The size ceiling | `install.sh` growing past a bootstrap: the install surface belongs in `onprem-ai-node install`, where `go test` covers it | Local (`test-install.sh`) | under 200 lines |
| Helper tests (`test-install.sh`) | The bootstrap's helpers, exercised verbatim from the shipped `install.sh` (sed extraction, never a copy): the URL builder, the digest helper, the pointer reader, the manifest entry selector | Local, after any bootstrap change | All pass |
| The em dash gate | U+2014 in what the release tooling's and the deploy folders' shell scripts render, quoted string literals and here-document bodies, comments exempt; the same rule the panel's ESLint rule, the backend's operator-words test, and the lifecycle manager's em dash gate enforce over their planes | Local (`test-install.sh`, over every `.sh` under `release/`, `planes/inference/deploy/`, `planes/control/deploy/`, `planes/control/update-job/`) | 0 findings |
| The release notes gate (`test-release-notes.sh`) | The renderer the publish workflow and `release.sh` share, against a scratch repository: the grouping, the operator section, the totality check that refuses notes missing or repeating a commit, the tag and stable-range helpers, the operator notes' em dash refusal | Local, after any change to `release-notes.sh` | All pass |
| The release gate (`test-release.sh`) | `release.sh` itself, copied unchanged into a scratch repository with a local bare remote and a stub for `gh`: opening a release (the version commit on its branch, the pull request, nothing on `main`, no tag), cutting (`rc.1` on a merge commit and on a squash commit, `rc.2`, the operator notes in the tag message, nothing cut for a push that declares no new release), and every inconsistent state refused with the fix in its message | Local (`dev/gates.sh release`) and CI (`component-tests.yml`, job `release-script`) | All pass |

Run locally: `./release/test-install.sh`,
`./release/test-release-notes.sh` and `./release/test-release.sh` (from the repo root; unprivileged, and needing nothing beyond the POSIX tools the
bootstrap itself uses, so it runs on a fresh mac or a bare Linux box),
alongside the compatibility contract in
`planes/inference/install-compatibility.md`. The install surface itself
(service account, ownership, configuration, service definitions, health
gate, rollback) is Go and is gated by `./dev/go-test.sh` like the rest of the
lifecycle manager: `internal/installer` replays every catalogued external
command failure against a fake runner, and `cmd/onprem-ai-node/cli_install_test.go`
runs the whole first install against a fake distribution and a fake node.

No shell test framework, deliberately. Each plane above gates with its
native runner (`go test`, pytest, ESLint/vitest) because those languages
ship one; sh ships none, and with the bootstrap under 200 lines the ~60
lines of assert plumbing in `test-install.sh` are the whole test surface.
Re-evaluate if the shell test surface grows (behavioral tests for
`run-dev.sh`, `build.sh`) or if more of these gates are wired into CI.

## Commit messages

Every commit subject is a Conventional Commits index line:

```text
type(scope): lowercase, imperative summary
```

The subject is the line a reader scans first; the body is the document.
Commit messages here are long on purpose (CONTRIBUTING.md, pull
requests): what changed, why, and what the gates said, written for a
reader six months from now. The format above governs the subject; the
body carries the long-form record.

Examples:

```text
feat(catalog): derive replicas from selected GPUs
fix(frontend): make the alert summary counts clickable
refactor(lifecycle-manager): make the READY demotion awaitable
docs: record the commit-message convention
```

| Aspect | Convention |
|---|---|
| Types | `feat`, `fix`, `docs`, `refactor`, `chore`, `test`, `ci`, `perf`, `style`; nothing outside the nine |
| Scope | The most specific area of the tree the change lands in, spelled with the canonical vocabulary (AGENTS.md): `control-plane-backend`, `frontend`, `api-gateway`, `lifecycle-manager`, `container-admission-control`, `packaging`, `vmagent`, `contracts`, `catalog`. One concept, one name: never `backend`, `agent`, or `gateway` as a scope |
| Scope optional | Only for repo-level changes that belong to no area: `chore: release vX.Y.Z`, `docs: ...`, `ci: ...` |
| Subject casing | Lowercase after the colon, imperative present tense ("add", "prevent", "require") |
| Punctuation | No trailing period |
| Length | Under 72 characters |
| Breaking changes | No `!` marker and no `BREAKING CHANGE` footer; the body says what breaks, and the release's operator notes carry the release note (`release.sh --notes-file`, kept as `release/notes/X.Y.Z.md`, written into the candidate tag's message and published in the release's `notes.md`). A breaking change to `contracts/proto/` lands only in a major release (AGENTS.md, version compatibility); the `contracts-compatibility` gate refuses it otherwise |
| Body | The long-form record, present whenever a change has reasoning to record. |
| Merge commits | Git's default merge subject; when to merge and when to squash: `CONTRIBUTING.md` (Pull requests) |
| Releases | `chore: release vX.Y.Z`, scopeless by design |

The naming rule governs scopes as it governs everything else: a scope
that provokes "of what?" is wrong, and a synonym for an existing concept
never lands in a subject line. The vocabulary table in AGENTS.md is
authoritative.

## Data and API design: no invented values

When there is no real value, the field is NULL -- never an invented
placeholder string. A plausible-looking value written where a real one
should be becomes indistinguishable from real data the day someone or
something uses that same string, and no developer reading the store later
can tell the difference. Test values in production-shaped stores are
unmistakably non-real (`___probe___` prefix, an impossible shape). See
AGENTS.md (data integrity) for the full rule.

## Error messages: layout, length and cropping

The rules are in AGENTS.md (error classification); this is how to apply them.

- **Lay the message out for scanning, not reading.** Every operator message has the
  same parts, each on its own line, in this order:

  ```text
  Docker could not reach platform.registry.onprem.ai.
  Cause:   connection reset by peer
           Docker has no proxy. This install uses proxy.example.com:3128.
  Fix:     1. Set Docker's proxy in /etc/systemd/system/docker.service.d/http-proxy.conf
           2. systemctl daemon-reload
           3. systemctl restart docker
           4. Run the install again.
  Report:  er-7f3a21
  ```

  - The first line says what failed, in one short sentence.
  - `Cause:` gives the reason in keywords and keeps the original error text. It is a
    conclusion: name the evidence it rests on, or say that nothing was concluded
    (AGENTS.md, evidence and conclusions are separate).
  - `Fix:` gives numbered steps: one action or one exact command per step, with the
    exact path, flag, command or UI location ("Configuration → Security →
    Certificates"), never a paraphrase.
  - `Report:` names the error report the failure wrote. In the UI it is the report's
    id, a link that opens it. On a command line it is the path of the report's file,
    alone on its line, with `send this file to support` under it: the person or
    agent at the terminal has no page to open, and the one thing to send must not be
    missed.
  - On a command line, `Context:` follows `Report:` in one line: the failure's code,
    its moment in UTC, the program's build, the operating system, the engine commands
    with their versions, the SELinux mode and the user. Most people send the text on
    their screen, not the file, and the line makes that text enough to place the
    failure. The report keeps the same facts in its error context.
  - `Cause:` and `Fix:` are always present. No prose paragraph, no "please", no
    sentence the operator must read twice.
  - The CLI prints the lines as they are. The UI keeps the line breaks
    (`whitespace-pre-line`) and makes the report id a link that opens the report.
  - The rule applies to every new or changed operator message. An existing message
    in prose is changed to this layout when its code is next worked on.

- **Write the operator message to fit 1000 characters.** It says what the system was
  doing, why it stopped and the next step, with where in the UI the fix lives. Name
  only the paths, ids and versions the operator needs to act. No stack trace, no
  internal component names, no sentence said twice. A message that does not fit is
  rewritten shorter, never left for the crop to cut. A gate test renders every
  operator message the code defines with typical values and fails above 1000.
- **The crop is the safety net.** Text that crosses a plane boundary or reaches
  storage (a notice, a reason, an error detail, an error report's message with its
  stack trace) is cropped, never refused: the beginning is kept and the end is
  replaced by a marker naming how long it was, so the failure is still shown and
  reported. Limits: 1000 characters for an operator message, 5000 for an error's
  text with its stack trace. The complete stack trace stays in the error report
  package in object storage, which nothing crops. Each plane has one crop function;
  call it, never slice by hand (the control plane's is `crop_text` in
  `control_plane/error_reports/domain.py`; an error report's message goes through
  `redacted_error_message` there, which redacts and crops it).
- **A log keeps its end.** A log tail is the one text whose crop keeps the end, because
  its newest lines hold the cause: the marker comes first and says how much was left
  out. One function on each plane (`errorreports.LogTail` on the inference node, `crop_log_text`
  on the control plane).
- **Identities keep hard limits.** Ids, codes, names, digests, versions and phases are
  refused when they exceed their limit: an over-long identity is a defect to see, not
  text to shorten.
- **Columns for text are `Text`.** A database column holding operator or error text
  is `Text`, cropped by the code before it is written; a `String(n)` column is for
  identities and vocabulary only. A gate test lists every text-named column and
  field and fails on one that is bounded below the limits or that refuses instead of
  cropping.
- **One function reports a failure.** On the control plane `record_error_report`
  (`control_plane/error_reports/seed.py`) writes the failure's error report and returns
  the report id; the inference node's `internal/errorreports` triggers
  (`RecordUnexpectedException`, `RecordReconciliationFailure` and their siblings) do the
  same, and the API gateway's `report_failure` also writes the log line. On the control
  plane and the inference node the caller logs the failure beside the call.

## Data structures: extend before adding

A new table, series, or key is easy to add and expensive to own: it is migrated,
backed up, documented, and kept consistent with every other place that holds a
related fact, forever. So the order is fixed:

1. **Find the fact.** Search for where the fact, or its closest relative, is already
   recorded: `docs/architecture/data-architecture.md` (where each kind of data lives),
   the models (`control_plane/models.py`), the metric series
   (`docs/architecture/metrics-and-observability.md`), the audit vocabulary
   (`control_plane/audit.py`), the Protobuf contract. A fact written for one reader is
   often exactly what a second reader needs.
2. **Read it where it lives.** If the fact exists, the new feature reads it there --
   even when the existing home is less convenient than a new one would be.
3. **Extend the owner.** If the fact is missing but belongs to a concept that already
   has a home, extend that home within its own rules: a nullable column on the table
   that owns the concept, a value in the closed vocabulary, a label on the series.
   Give a new column the typed native SQL type that fits its value -- a string or
   enum with a check constraint, a boolean, a timestamp, a text array (`TEXT[]`) for
   a list of strings -- never JSON for a value code re-reads and acts on.
   Respect each structure's philosophy: the audit log is write-only history (its JSON
   is never re-read and acted on); VictoriaMetrics is trend and alert history, and a
   written sample may be lost; PostgreSQL is the authoritative record; Redis is never
   authoritative.
4. **Ask.** Only when no existing structure fits: propose the new one in the
   conversation and wait for a yes. The proposal lists each candidate from step 1
   and the specific rule or purpose it would violate.

The review test: does this change store a fact some other structure already stores?
If yes, it is a duplicate, whatever its shape.

The table inventory pins it: `test_table_inventory.py` lists every table with its one
purpose, and a table missing from the list fails CI. The pin does not grant approval;
it makes sure a new table is visible in review and never lands unnoticed.

The example that wrote this rule: the Status page needs to know when an operator
deployed, restarted, or undeployed a model. The `onprem_ai_control_plane_operator_action` series
already records every such action with the model's routing model id, for the smoke
outage rule. The page reads that series; it does not get its own table of the same
actions.

## Fix the base, not the symptom

A fix that is added on top of a wrong decision keeps the decision, and adds code that can
fail too. So before a fix, name the design decision that made the bug possible, and ask
what the code would look like without it.

These are the signs that a fix sits on top of a wrong base:

| The fix needs | Ask instead |
|---|---|
| A flag that remembers how far the code came | Can the step change everything or nothing? |
| A match on another program's text | Can the order make the question unnecessary? |
| A second way back, for one more failure | Can what fails run before the change? |
| A rule that picks one of two contradicting facts | Can the second fact be refused where it is written? |
| The same check in a second place | Can one place own it? |

The example: an update of the control plane could stop after its migrations, and the
previous release refuses a migrated database. The first fix read a log line to learn
whether the migrations had run, and had a way back of its own beside the rollback. The
base was the order: the init step committed in the middle, and steps that can fail came
after it. Now the init step is one transaction, those steps run before it, and the
rollback that already existed is the only way back (`docs/architecture/updates.md`). The
flag, the text match and the second way back are gone.

A better base is not always leaner. When it needs more code than the fix, or reaches far
into other code, say so and let a person decide.

After several fixes, read the whole diff again, not each fix alone. Ask of each addition:
would this exist if we designed it today? The number of product lines the diff adds says
whether the question was asked.

## The Open/Closed Principle: one extension, one edit

The Open/Closed Principle (Meyer, SOLID): code is open for extension,
closed for modification. A hand-maintained registration list breaks the
closed half -- every new thing must edit the central list, so every
extension touches code that already works, and the one forgotten edit
leaves the new thing half-wired, silently. The symptom is Fowler's
*shotgun surgery* (one conceptual change scattered across many places),
and the invisible far-away dependency is *action at a distance*; the
fix's own pattern name is *self-registration*. The test a review can
apply: does adding a thing touch exactly one place, next to the thing's
own code?

In order of preference, by how close each gets to closed-for-modification:

- **Self-registration.** The thing registers itself where its code lives:
  `@socketio_server.event`, `@router.post`, pytest's fixture discovery.
  No central list exists, so there is nothing to forget and nothing to edit.
- **Derivation.** When several views of one set must exist, declare the set
  once and compute the rest from it: one list, not two kept in step.
- **Pinned lists.** Where a hand list is genuinely unavoidable, pin it with
  an exact-set test (`assert SUPPORTED_CHANNELS == {...}`) so the forgotten
  entry fails CI instead of the feature, and refuse the unregistered name
  loudly at runtime -- logged and ignored, never silently.

The live channels are the working example: a snapshot channel is its
builder wearing `@snapshot_channel` (`control_plane/live_channels.py`), an
event-only channel declares itself beside its own emit with
`event_channel`, and `SUPPORTED_CHANNELS` is computed from what registered
-- nothing central to edit, and the exact-set pin still fails a deliberate
change to the inventory.

## UI

The control plane's pages are an operator's instrument panel, not a
report. Two rules keep them readable: nothing hides, and nothing explains
at length inline.

**No conditional elements.** An element that reports a fact about a thing
the panel is already showing stays drawn whatever the fact says: the value
when there is one, an explicit absence marker (`N/A`) when there is not.
An element that appears or vanishes with its data teaches the operator
that the panel sometimes hides facts, and a missing row is
indistinguishable from a fact that does not exist. The absence marker says
why where a reason exists (a hover title or the info dialog), so `N/A`
never reads as a shrug. The marker is presentation only: the payload and
the API carry no value at all when none exists (the no-invented-values
rule above), so a stand-in can never be mistaken for a real one on the
wire. An element is conditional only when the person directing the UI
explicitly asks for it -- never as a default the code falls into. (The one
exception is a whole container whose subject is absent: a replica without a
failure shows no failure box. It never covers a control, a filter, a menu
item, or a button.)

**Loading is a state of its own, never a value.** Until the control plane
has answered, an element shows that it is loading -- a small, subtle
spinner -- and never a fallback value. `N/A`, `Not reported`, `0`, an empty list, "No inference
node is registered", "Up to date", or a disabled button with a reason are
answers; they appear only once the control plane gave that answer. A page
that draws `N/A` and then replaces it with the real value a moment later
has told the operator two different facts, and the first one was false:
they read it, act on it, or start doubting the panel. So:

- Every value the control plane supplies has three states, and the
  template tells them apart: not answered yet (loading), answered with a
  value (the value), answered without one (the absence marker with its
  reason). `row.value ?? 'N/A'` on a value that is still on its way is
  the bug this rule forbids; the state "not answered yet" lives in its own
  variable (`null` before the first answer, an explicit loading flag), and
  the template branches on it before it reaches the `??`.
- A failed read is a fourth state, shown as the failure with its reason
  (see "A reported failure carries its report" below), never as loading
  forever and never as an absence marker.
- A loading indicator is a spinner, nothing more: no "Loading the
  inference nodes..." sentence, no "Please wait", no "Reading...". Text
  makes a wait look like a message to read; a small muted spinner says the
  same thing and gets out of the way. It sits where the answer will
  appear, at the answer's size: a table shows one row spanning its columns
  with a spinner in it, a value shows a spinner in its place, a button
  that depends on the answer is drawn disabled with a spinner.
- One spinner per request. When a page reads several things in parallel,
  each region shows its own spinner and fills in the moment its own
  answer lands, independently of the others; never one combined wait
  (`Promise.all`, one endpoint answering everything) that holds the whole
  page until the slowest read resolves. A slow or failing read then delays
  or fails only its own region. When one backend endpoint answers for
  several independent regions, split it into one read per region.
- A refresh of data that is already shown keeps showing the last answer
  while the new one is read; it does not flash back to loading.
- Tests pin it: before the answer resolves, the element shows its loading
  state and no absence marker.

The reference shape: the /updates page's two tables each read their own
list (`GET /api/v1/software-updates/control-plane-machines` and
`.../inference-nodes`) and each draws one row with a spinner until its own
answer lands, then its rows, absence markers and Update buttons.

**Controls and filters are always drawn, and their options come from the
things they choose among.** A filter lists every thing it can narrow to --
every inference node, from the node inventory -- never only the things that
happen to have data right now, such as the nodes with a firing alert. A
filter built from incidental data vanishes exactly when everything is
healthy and silently drops the healthy choices otherwise. With nothing to
choose among, the control is disabled with an info icon saying why. The
reference shape: the /alerts page's node filter.

**Actions are never hidden, only disabled with their reason.** A button, a
menu item, or any other action the operator can take on a thing stays drawn
whatever that thing's state. When the action is not available, it is
disabled and carries an info icon whose tooltip says why, in operator
words, and what makes it available ("No deployment log for this model: ...
Restart the model to record a new one."). An action that appears and
vanishes teaches the operator to hunt for it, and a missing menu item is
indistinguishable from a feature that does not exist. The reference shape:
the replica actions menu on the /servers page always lists **Deployment
log**, disabled with its reason when the replica has none.

The reference shapes: the /servers page's replica failure box always
draws its `Error report ID:` line (the id linking to the report, `N/A`
when the failure carried none), and `NodeCards.vue`'s hardware dependency
rows carry every expected dependency whatever its verdict -- because a
hidden row once cost a real diagnosis: the container-gated rows
disappeared exactly when the container runtime probe failed, the one
fact the operator most needed to see.

**A reported failure carries its report.** When the control plane wrote an
error report for a failure, every surface that shows the failure carries
the report's id and a way to open it: a toast, a card, a dialog, an inline
error, CLI output, and the API body the surface reads. The API answers
that wrote a report -- a 500, a 409 refusal, a call that reached no route
-- carry `error_report_id` beside their sentence; a failure that wrote no
report (a 422 about the operator's own input, a network error) carries
none, and nothing is invented in its place. A report the operator cannot
reach from where they see the failure is a report they will not send, and
the support conversation starts from nothing. In the frontend the one API
failure toast is `showFailureToast` (`utils/error.ts`): it adds the id and
"Open error report" whenever the answer carried one, and
`failure-toasts-carry-reports.test.ts` refuses a toast built by hand from
`formatApiError`, the shape that drops the id.

**A crash of the page is a report too.** An exception in the page itself (a
render, an event handler, a promise nobody awaited) is caught in one place
(`utils/crashHandlers.ts`: Vue's error handler, the window's `error` and
`unhandledrejection`) and becomes an error report of the plane Browser,
which the page hands to the control plane with the person's session
(`utils/crashReports.ts`, `POST /api/v1/error-reports/submit`). One toast
names its id, and says whether the report was saved; a render loop is one
report with its count and one toast. A routed page whose render fails is
replaced by `PageErrorBoundary.vue`, which shows the failure and the id in
its place while the header and the navigation keep working. A component
that catches its own render errors (`NodeCardErrorBoundary.vue`) does so
to keep its neighbours drawn, never to keep a crash from being reported.

**Compact inline, depth in a dialog.** What a row shows inline is the fact
and its short verdict; the explanation behind it -- why it matters, what
was checked, what to do next -- opens from the info icon beside the value,
in a dialog (`NodeCards.vue`'s engine rows and the container runtime row
open their details this way; a one-sentence gloss may also ride the row's
hover title). A parenthetical that runs past a few words is a row that
has swallowed its own documentation: the panel gets crowded, the
scannable facts drown, and the reader who wants the depth still cannot
get more of it.

Bad -- the whole explanation inline, the row carries a paragraph:

```text
CUDA toolkit: not detected (no CUDA toolkit on this host; container
engines bring their own, so this matters only for direct-process GPU
engines that use the host's CUDA)
```

Good -- the fact inline, the explanation one click away:

```text
CUDA toolkit: not detected (i)
```

where `(i)` is the info icon, opening a dialog whose text is the
explanation: "No CUDA toolkit on this host; container engines bring
their own, so this matters only for direct-process GPU engines that use
the host's CUDA."

**The same for controls: the common ones inline, the deeper ones nested.**
A page shows inline the few controls an operator reaches for every visit;
deeper functionality -- a finer filter, a rarely used action, an
investigation tool -- lives one step away, in a dropdown, a menu or a
dialog, so the page does not crowd as capabilities grow. On a list page
that means the primary filters in the toolbar and the finer ones in a
"More filters" popover whose button carries the count of filters set; on
a card, the row's actions in its actions menu. Nested is not hidden: the
"always drawn" and "disabled with its reason" rules above apply inside a
menu or a dialog exactly as on the page, and a deeper filter that is set
shows on the page (as the count, and in the page's address) so a
narrowed list never looks like the whole one. A link that opens another
page already filtered (a replica's error reports) is the cheapest way to
reach a deep filter and needs no new control on the page at all.

**Accessible by default: WCAG 2.2 level AA.** Every page meets WCAG 2.2 AA
in the light and the dark theme alike. The rules that most often break:

- **Text contrast:** at least 4.5:1 against its background, 3:1 for large
  text (24 px, or 18.7 px bold). Muted text (`text-muted-foreground`) and
  text on a colored notice count too.
- **Contrast of controls and their state (1.4.11):** at least 3:1 for what
  identifies a control and its state, against what is next to it: a field's
  border, a checkbox, a toggle, a focus ring, a chart's bars and lines. A
  field whose border is almost the page's own grey fails this, and the
  operator cannot see where to type. Set it once, in the theme's tokens
  (`--input`, `--border`, `--ring` in `style.css`) and in the shared
  components (`components/ui`), never per page: a fix in one page leaves
  every other page broken.
- **Color is never the only signal (1.4.1):** a state shown by color also
  has a word or an icon (Healthy, Failed, a warning icon), so a
  color-blind operator and a grey-scale screenshot read the same fact. A
  color change with no other meaning is a false signal (a progress bar
  that changes color while it checks, with nothing else changed).
- **Keyboard and focus:** every action works with the keyboard, in a
  sensible order, and the focused element shows a visible ring.
- **Names:** every control has a name a screen reader says: a `<Label>`
  linked to its field, `aria-label` or a `title` on an icon-only button
  (the copy buttons), `alt` text on an image that carries information.
- **No meaning in motion alone:** a spinner has a name for screen readers,
  and nothing flashes more than three times a second.

Check a new color with a contrast checker (any WCAG checker that takes two
colors), against the background it really sits on in both themes.

## The layered defense

The bug that motivated this guide: `user_id` accessed on an object that
doesn't carry it, shipped to production because no layer caught it. Three
layers now prevent its class:

1. **Static types** (pyright, vue-tsc, Go compiler) catch the attribute
   and Optional bugs at commit time.
2. **Tests** catch what types cannot: wrong logic, missed paths
   (misinterpretations are the #1 LLM-generated bug class).
3. **Static analysis + LLM review** (SonarQube, ocr) catch what both miss:
   complexity, duplication, design smells, security hotspots.

A new finding class earns a new linter when it appears twice; not before.

**Suppression discipline:** a new global suppression rule in
`sonar-project.properties` (or any linter's config) requires explicit human
approval. The alternatives come first: fix the finding, or extract the
pattern into a named function with one targeted inline suppression (the
`log_expected_exception` approach). Every suppression carries its reason
in the config; a suppression without a reason is a finding to remove.
