# Security policy

## Reporting a vulnerability

Use GitHub's **private vulnerability reporting** on this repository
(the *Report a vulnerability* action under the *Security* tab). Reports sent
that way reach the maintainers privately; do not open a public issue for
anything you believe is a vulnerability.

Include what you can of: the component (control plane backend, API gateway,
control plane frontend, inference node lifecycle manager, or the shared
contracts), how to reproduce it, what an attacker gains, and any affected
versions you have seen it in.

## Findings of maintainers and agents

This repository is public: an issue, a pull request, a commit message and a comment
are read by anyone, from the moment they are written. A maintainer, or an agent
working for one, who finds something security relevant in this repository's code
therefore files it as a **draft repository security advisory**, never as an issue:
the *Security* tab, *Advisories*, *New draft security advisory*
(`gh api -X POST repos/<owner>/<repository>/security-advisories`). A draft is visible
to the maintainers only.

- **Security relevant** is anything that lets someone read, change or do more than
  their credential and permissions allow, or a secret that is stored, logged, shown or
  sent where it should not be: a check that is missing or can be bypassed, a
  credential in an error report or a log, an answer given to a caller that did not
  authenticate. When in doubt, it is security relevant.
- A missing hardening measure that nobody can use by itself (no limit on failed
  attempts, a stricter default) is an ordinary issue.
- The fix's pull request, commits and tests say what changed and why it is right now.
  They do not describe how the unfixed state is used. A fix that cannot be written
  without showing that is developed in the advisory's temporary private fork.
- The advisory is published when a release carries the fix ("Vulnerability handling"
  below); until then no public text names the finding.
- Something already written in public by mistake is reported to a maintainer at
  once: editing it does not remove it, its history stays readable.

## How the platform is built for security

`docs/concepts/security-overview.md` is the one description of it: privileges at runtime and
which parts keep root, containers, network exposure, credentials, backups, logs,
vulnerability handling and the supply chain, with what is in place and what is not yet.

## What we consider in scope

- Anything in this repository: the control plane (API, state, panel), the
  inference node software, the shared contracts and their generated bindings,
  and the CI workflows themselves.
- The deployment shapes this repository documents: the control plane with
  its PostgreSQL, object storage, Redis, and VictoriaMetrics; inference nodes
  connected outbound-only.
- The installer: the bootstrap (`release/install.sh`),
  `onprem-ai-node install` in the lifecycle manager, and anything either
  fetches or writes.

Out of scope: the license/distribution service infrastructure that the
installer downloads from, and any third-party dependency's own vulnerability
(follow that project's process; we take the fix through our dependency
updates. CI runs `govulncheck` over every Go module on every change, so
known Go vulnerabilities surface there first).

## Expectations

- We will acknowledge a private report and tell you our assessment.
- Fixes land with a regression test when the vulnerability is in our code,
  and with the analysis in the commit message.
- Please do not disclose publicly before a fix has landed and you have been
  told it is released.

## Vulnerability handling

### Supported releases

Security fixes are made for the latest minor release of the current major
version. When a new minor release is published, the previous minor release
stays supported for 30 days, so there is time to update. A fix ships as a new
release of a supported minor; a deployment on an unsupported release is told to
update to it.

### Patch times

Severity is the CVSS v3.1 base score published with the advisory, adjusted
when the platform's configuration makes the vulnerability more or less severe;
the adjustment and its reason are stated with the fix.

| Severity (CVSS) | Mitigation published | Fixed release |
|---|---|---|
| Critical (9.0 to 10.0) | within 7 days | within 14 days |
| High (7.0 to 8.9) | not separately promised | within 30 days |
| Medium (4.0 to 6.9) | not separately promised | within 90 days, or the next regular release if sooner |
| Low (0.1 to 3.9) | not separately promised | the next regular release |
| Listed in CISA's Known Exploited Vulnerabilities catalog, any severity | within 7 days | within 14 days |

- Days are calendar days.
- The clock starts when we confirm that a supported release is affected. We
  confirm (affected, not affected, or still investigating) within 3 business
  days of an advisory's publication or of a report through the channel above.
- A mitigation is a setting, a workaround, or a feature switched off, published
  as a security advisory; the fixed release follows within the time above.

### Components we do not build

The model engine images a deploy profile runs (for example vLLM, SGLang,
llama.cpp server) and the upstream programs the control plane's images carry
(the API gateway's endpoint picker, the update job's Docker command line) are
built by other projects. For them, the patch times count from the day the
upstream project publishes a fixed version. Until then we publish a mitigation
where one exists and state that the fix depends on the upstream project. An
engine fix ships as a model catalog update that pins the fixed image's digest.
Where the fix is in the program's dependencies rather than its own code (an
older Go, an older library), we may build the upstream release from its source
with the fixed dependencies, until a release of the program carries them: the
update job's Docker Compose plugin is built that way today
(`planes/control/update-job/Dockerfile`).

### What a release carries

Every image a release publishes is scanned before the release is assembled
(see the supply-chain policy below), and a release ships with:

- no known critical vulnerability that has a fixed version available, and no
  known high vulnerability whose fixed version has been available for 7 days
  (the supply-chain policy below takes no version younger than that);
- no known vulnerability of any severity in the libraries the web pages run;
- every remaining known vulnerability either without a fixed version yet, or
  accepted for one binary with its reason and an expiry date
  (`.trivyignore.yaml`). The reasons are available to customers on request.

The control plane's images carry no known vulnerability with a severity
rating today on amd64. The arm64 images accept three findings in busybox and
sqlite until Alpine serves their fixes for arm64 (`.trivyignore.yaml`). What a scanner
still reports has no severity: a time zone data update in the Debian base of
the three Go images, and the deprecated `openpgp` package of `golang.org/x/crypto`,
a module the Docker Compose plugin depends on. The scanner reports the module; the
plugin's binary does not contain `openpgp`.

### How customers are told

Every fixed vulnerability is named in the release notes; naming it in the
control plane's update offer too is not in place yet. A critical vulnerability, and one on the Known Exploited
Vulnerabilities list, gets a security advisory when its mitigation is published,
and customers with a support contract are told directly.

## Supply-chain policy

The reference incident: a widely used PyPI package shipped two releases
carrying credential-harvesting malware (installed through a compromised
upstream dependency), and every consumer who auto-updated to the latest
version on day zero ran the malware before any advisory existed. Three
rules, learned from that class:

1. **Dependencies are hash-pinned.** The lockfile (`uv.lock`,
   `package-lock.json`, `go.sum`) records the exact content hash of every
   dependency. A lockfile update is a deliberate act with a reason, never
   a side effect of a build.
2. **No auto-upgrade to fresh releases.** No tool, bot, or script moves
   this repository to a dependency version that was published to its
   registry less than 7 days ago. Update PRs (Dependabot or otherwise)
   for a version younger than that are left open until the clock passes,
   not merged. A freshly published release is the one state no advisory
   database has had time to see. Seven days covers most malicious releases:
   about half are found within a day, and, weighted by downloads, about 94%
   within eight days; most attacks on popular packages stayed open for
   hours to a few days, a few for longer (tj-actions three days, Kong ten).
3. **Security fixes are the explicit exception.** When the version you
   hold is listed in a known advisory and the fix is younger than 7
   days, the 7-day rule loses: a human reads the advisory, reads the
   fix diff, and merges early. A fix for a CRITICAL finding of the
   release's image scan is taken without that review: the scan has
   already named the advisory, and the commit names the finding and the
   version. The rule protects against unknown
   malware; it must not hold a known vulnerability in place.

Operating system packages are the one place where the 7-day rule does not
apply, and the reason is the distribution, not convenience. Every base image
is pinned by digest. The control plane's Alpine images (the backend, the API
gateway, the update-sidecar, the edge proxy) name no package with an exact
version: Alpine's index keeps only the newest build of each package, so an
exact version stops installing on the day Alpine replaces it, and every image
that names it stops building, on every branch, until a person moves the pin.
Each build upgrades the base image's packages instead (`apk upgrade`) and adds
what the image needs by name; the backend adds git, for git model catalogs. An
image therefore holds the builds Alpine served on the day it was built, a fix
published that day included. Alpine's packages are built by the distribution
from its own reviewed build recipes, not uploaded by their authors, which is
the difference from a language registry that rule 2 exists for. What a release
ships is decided once: the release builds each image once, scans it, and
publishes that image by digest. A base image digest moves as a deliberate
change: `dev/base-image-digests.sh --update` moves each one to the image its
tag names once that image is 7 days old, and a weekly workflow
(`.github/workflows/base-image-digests.yml`) opens the pull request, which a
person merges. The three Python images remove the base image's own pip, which
nothing in them runs. `test_python_base_images.py` keeps the three on one base
digest and every package free of an exact version.

The images a release publishes are scanned before the release is assembled
(Trivy, in the publish workflow, `release/scan-image.sh`), and the scan and the
7-day rule agree on one clock. A HIGH finding fails the release once its fixed
version has been published for 7 days: that is the first day rule 2 lets it be
taken. Until then the scan names it as waiting, with the day it starts to
fail, and does not fail: a gate must not demand what the policy forbids. The
date is read where the version was published (PyPI, the Go module proxy,
Debian's snapshot archive). A CRITICAL finding fails the release at once,
whatever the age of its fix; so does a finding whose fix has no publication
date the scan can read, which includes every Alpine package: a build already
holds Alpine's newest, so such a finding means the image must be built again.
Taking a CRITICAL finding's fix inside the 7 days (a newer base image, package
or copied binary) is the security exception above, and the change's commit
names the finding and the version. A finding no fixed version can be taken for
is listed in `.trivyignore.yaml`, for the one binary it concerns, with its
reason and an expiry date after which it fails the release again; a person
approves each entry, because it ships a known vulnerability, and an entry is
renewed only with a new reason.

Model engine images, the container images a deploy profile runs, are named
by digest (`<repository>:<tag>@sha256:<digest>`), and every shipped and
every stable profile pins each one. A profile that is not stable may name an
image by its tag only: each inference node then looks the tag up at its
first pull, keeps the digest it got until the image is removed from that
node, and reports it, so what runs is always a recorded digest even when the
profile named a tag. Two nodes, or one node before and after removing the
image, may therefore run different images of one tag; the deploy profile
checker reports every tag-only image (a warning, an error on a stable
profile) so it is never a silent choice.

Enforcement: pip-audit (both Python components), govulncheck (every Go
module: the inference node's lifecycle manager, the Container admission control, and
the generated contract bindings) and npm audit (the libraries the control
plane's web pages run, and the build that produces them: `npm audit
--omit=dev --audit-level=high`) run in CI on every change; a listed
dependency fails the build. The badge on the README states the last green
run's finding.

The target is no known advisory of any severity in what reaches a customer
(the web pages' libraries and the build that produces them) and none above low
in the development tools; CI enforces the high and critical half. A finding
that remains is listed here with its reason. Today there is one: four advisories
for `orjson` 3.13.0 (PYSEC-2026-4403 to PYSEC-2026-4406: memory corruption in
`orjson.dumps()` and `orjson.loads()`, and object keys exchanged through hash
collisions), which no orjson release fixes yet. The control plane backend holds
orjson because the DevOps agent's libraries require it, and no control plane code
calls it unless an operator switches on LangSmith tracing. The backend's scan
accepts the four until 2026-12-27 and fails on them again after that day
(`planes/control/backend/pip-audit-gate.sh`, with the complete reason).

A fix a dependency's own release does not carry yet is taken with an npm
override in the frontend's `package.json` (`overrides`), naming the parent it
applies to, never globally. Each override is checked like a version change: the
version at least 7 days old, and the production build compared byte for byte
with the build before it. It is removed when a release of the parent carries the
fix. Today: `@tailwindcss/typography` (0.5.20 is its latest release) pins
`postcss-selector-parser` 6.0.10, below 7.1.6 (GHSA-rj75-hqrm-r3gf), and the
override moves it to 7.1.6; the plugin's output is byte-identical.
