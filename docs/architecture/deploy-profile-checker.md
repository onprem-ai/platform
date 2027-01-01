# The deploy profile checker

The deploy profile checker answers one question about a deploy profile's files: does
this profile meet what the platform needs from it, and what should its author change?
Its answer is a **check report**. Every place that judges a profile runs it: catalog
push and import, the model listing, the deploy page, the deploy, and a route that agents
writing profiles call through MCP. The format it checks is in
the format's specification,
[`format.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md).

The code is `planes/control/backend/control_plane/deploy_profile_checks/`:

| Module | Holds |
|---|---|
| `report.py` | `CheckReport`, `Problem`, `Severity`, `RuleResult` (strict Pydantic models) |
| `registry.py` | the rules in one ordered registry, `check_profile`, `RuleScope`, `DeployContext` |
| `rules/` | one module per area (`marker`, `compose`, `engine`, `hardware`, `catalog_paths`), each with the engine knowledge its rules read |
| `profile_files.py` | `readable_profile`, the one place a marker and a compose file are parsed |
| `listing.py` | the error and warning counts the model listing draws from |
| `routes.py` | `POST /api/v1/model-catalog/deploy-profiles/check` |

The name follows the IDE: a checker runs rules and reports problems (`cargo check`,
`go vet`). It is not a linter, because most of its rules are about whether the profile
runs correctly on its hardware, not about style, and it is not "diagnostics", which
names inference node diagnostics.

## The check report

| Field | Holds |
|---|---|
| `deploy_profile_path` | the profile's path in its catalog; null for loose files |
| `model_catalog_revision_id` | the catalog revision the files were read at; null for files sent to be checked |
| `problems` | every error, warning and hint, in registry order |
| `passed` | every rule that ran and found nothing |
| `not_checked` | every rule that could not run, with the reason |
| `error_report_id` | the error report written when a rule itself failed; null when every rule ran |

A problem carries its `rule_id`, `severity`, `file` (relative to the profile; null for
the profile as a whole), `line` (null when the rule cannot name one), `message` and
`next_step`.

| Severity | Meaning |
|---|---|
| **error** | a deploy of the profile as written cannot work here |
| **warning** | something in the profile is wrong or dangerous, and its author must change it |
| **hint** | nothing is wrong and nothing must change; the reader learns something useful |

A model catalog is read by control planes of many releases. Content this release does
not know (a file format, a field, a label's value, a GPU product) is most likely correct
content of a later release, so it is a hint that names the update, never a warning or an
error, and never a next step that tells the author to change the file
([`versioning.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/versioning.md)).

`passed` and `not_checked` are part of the answer, not debug output: a report with no
problems and many rules in `not_checked` is not a clean result. The rule ids are contract
vocabulary: stable, and never renamed casually.

## The rules

A rule is one function with an id, a title and a scope. It returns the problems it found
(an empty list is a pass), or raises `RuleNotApplicable` with the reason it could not
run. One registry holds every rule, and every caller runs that registry, so a rule
exists once. We do not judge a profile in a second place with its own wording, because
two copies of a rule drift apart in severity and text.

A rule's scope is `profile` (the files alone, judged once per profile) or `replica` (the
profile on the GPUs one replica runs on: `replica.gpu-count`,
`replica.engine-gpu-memory`). Outside a deploy, replica rules run on placeholder GPUs of
the qualified product; a deploy and the deploy page run the profile rules once and the
replica rules once per replica, on the GPUs chosen and the memory each reports. A rule a
check leaves out of scope is listed in `not_checked` with the reason.

The rules, by area (the registry is the complete list, with each rule's title):

| Area | Rule ids |
|---|---|
| marker | `marker.schema`, `marker.schema-major`, `marker.schema-minor`, `marker.unknown-fields`, `marker.unknown-values`, `marker.openapi-files`, `marker.smoke-test-files`, `marker.logo-file`, `marker.section-spacing`, `marker.decisions` |
| weights | `model.weights-downloadable`, `model.weights-file-list`, `model.weights-executable-files` |
| benchmarks | `benchmark.file-schema`, `benchmark.file-of-a-later-release`, `benchmark.series-length`, `benchmark.ocr-answer-converter`, `benchmark.agentic-task-lines`, `benchmark.agentic-task-groups` |
| catalog | `catalog.path-length` |
| hardware | `hardware.gpu-product`, `replica.gpu-count` |
| engine | `engine.gpu-memory-limit`, `engine.prefix-caching`, `engine.start-timeout`, `engine.metrics`, `engine.cached-tokens-reported`, `engine.kv-cache-dtype`, `replica.engine-gpu-memory`, and the GPU memory booking rules (`runtime.*`, `engine.gpu-memory-share-*`, `engine.kv-cache-size-fixed`) |
| compose | `compose.subset`, `compose.ignored-fields`, `compose.gpu-count`, `compose.plan-fields`, `compose.services`, `compose.images-pinned`, `compose.weights-roles`, `compose.container-files`, `compose.shell-in-command`, `compose.upstream-port-in-command`, `compose.container-permissions` |
| API | `api.gateway-upstreams`, `api.passthrough-path-variable` |

The rules call the existing parsers and validators (`parse_compose_profile`,
`validate_profile_document`, the render checks of `deployment_plans`) rather than
re-implementing them; the render rules run a dry render onto placeholder GPUs, so an
author learns at writing time what a deploy would refuse.

### Engine knowledge lives in the code

What each engine can do (which flag limits GPU memory, whether and behind which flag it
reports KV cache usage) lives in the checker's code, one table per question, keyed by
`runtime.engine`, beside the rules that read it (`ENGINE_MEMORY_LIMIT_NEXT_STEP` in
`rules/engine.py`). The inference node's list of the engines' metric
names (`internal/enginemetrics`) is engine knowledge kept the same way. An engine with no table entry gets its engine rules in `not_checked`,
never a guess.

We do not keep this knowledge in a catalog of engines with a format and an import of its
own, because the platform runs a handful of engines that change slowly, and such a
format costs more to build and keep than the tables it would replace. Adding an engine is
a code change with its tests, shipped with a release.

## What refuses a profile

Nothing the checker finds blocks a deploy. The operator decides, and a checker can be
wrong. A deploy renders and sends the plan whatever the report says; when a finding was
right, the inference node's own validation of the compose subset (its safety boundary)
refuses the plan, and the replica says why. Only what cannot be read or cannot be done is
refused, always in the checker's own words:

- **Reading a profile.** `readable_profile` answers the parsed profile, or the reason the
  `marker.schema` or `compose.subset` rule reports. Catalog import lists a profile it
  cannot read as unreadable with that reason, and never hides its sibling profiles; the
  deploy, the profile's document view and the file downloads read the profile through it
  too.
- **A deploy** refuses only what the control plane cannot do: send container files over
  the size limits, pull an image that is not a usable reference, or download weights no
  inference node can acquire, with the messages of `compose.container-files`,
  `compose.images-pinned` and `model.weights-downloadable`.
- **A deployment plan's validation** refuses a service an inference node cannot run, with
  the reasons `compose.services` reports from the same function.

## Who calls it

| Caller | What it does with the report |
|---|---|
| catalog push and its dry run | answers every profile's errors, warnings and hints; refuses only a profile whose files cannot be read |
| catalog import | lists a profile whose files cannot be read as unreadable; the checker's findings never mark a profile invalid |
| model listing and card | a warning marker when the report has errors or warnings, opening the report |
| deploy page and deploy | the report's errors and warnings above the replicas and first in the deploy's answer; information only |
| the check route and MCP | the whole report, hints, passed and not checked included |
| tests | the shipped-fixture sweep (`tests/control_plane/test_deploy_profile_checks.py`) pins every error the fixtures hold |

**The report is computed, never stored.** It is a function of the revision's files
(immutable) and this release's rules: a stored report would go stale with every release
that changes a rule, and would be a second copy of what the files say. The model listing
needs only each profile's error and warning counts; a control-plane backend instance
keeps those in memory, keyed by the catalog, the revision, the profile, the rule set and
the hardware catalog (`listing.py`). That is scratch: losing it costs one recomputation.

A rule that raises is a defect of the checker, not of the profile: the checker writes
one error report, the check report carries its id so the author can send it, and the
other rules still run.

## The check, for agents

```text
POST /api/v1/model-catalog/deploy-profiles/check
```

The request carries either the profile's files (`files`, relative path to UTF-8 text,
and `files_base64` for binary files), bounded like a catalog import, or a catalog profile
(`model_catalog_id` and `deploy_profile_path`), read at the catalog's current revision,
which the report names. The answer is 200 with the report whatever the profile's
findings: an error finding is about the profile, not about the call. It stores nothing
except an error report when a rule itself fails, imports nothing and runs no container.
Through MCP it is an operation of the `model_catalog_read` tool.

An agent writing a profile loops: write the files, check, read each problem's
`next_step`, change, and check again until no error is left and every warning is
understood.
