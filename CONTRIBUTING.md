# Contributing

Thank you for considering a contribution. This repository has unusually
strong quality gates, and they are the shortest description of what a
contribution needs to survive: every change lands with its tests, its gates
green, and its reasoning written down.

## The rules

[`CLAUDE.md`](CLAUDE.md) is the binding contributor rulebook. Read it before
your first change; the rules that most often matter:

- **Error transparency and classification** — an operator reading a failure
  gets the complete actionable reason, never a class name or a swallowed
  exception; expected failures say the next step, defects say that a report
  was generated.
- **Naming consistency** — one concept, one name, everywhere: code, contracts,
  database columns, docs, UI, commit messages. The vocabulary table is in
  `CLAUDE.md`.
- **Current-state documentation** — no document describes a retired component
  or a former design as reference. When a thing is removed, every document
  describing it is rewritten or removed in the same change.
- **No new global lint suppressions without explicit human approval** in the
  conversation that adds them.

## The gates, per component

CI runs all of these on every pull request; run them locally first.

**Control plane backend** (`planes/control/backend/`):

```bash
uv sync --frozen
uv run --frozen --no-sync pytest -q tests/control_plane
bash pyright-gate.sh        # the type-check ratchet: never above baseline
```

**API gateway** (`planes/control/api-gateway/`):

```bash
uv sync --frozen
uv run --frozen --no-sync pytest -q
uv run --frozen --no-sync ruff check api_gateway tests
```

**Control plane frontend** (`planes/control/frontend/`):

```bash
npm ci
npm run lint
npm run test
```

**Inference node lifecycle manager** (`planes/inference/lifecycle-manager/`):

```bash
./dev/go-test.sh            # go test -race over every Go module, in the memory cage
./dev/go-quality.sh         # golangci-lint and govulncheck
```

`[DEVELOPMENT.md](DEVELOPMENT.md)` documents the full layered defense, the
tools behind each gate, and the workflow habits (the pre-commit hook, the
quality scripts) in depth.

## License and Contributor License Agreement

The platform is licensed under the [Business Source License 1.1](LICENSE),
becomes Apache 2.0 two years after each release, and is also sold under
commercial licenses. So that your work can ship under all three, your first
pull request asks you to accept the [Contributor License Agreement](CLA.md):
a bot comments on the pull request, and you reply with the sentence it gives.
You do this once, and it covers every later contribution. You keep the
copyright in your work; the agreement is a license to Onprem Technologies
GmbH, not an assignment. Contributing for your employer? Make sure it allows
you to, as section 4 of the agreement says.

## Pull requests

- One unit of work per PR, described in prose: what changed, why, and what
  the gates said. The repository's commit messages are long on purpose; a
  reader six months from now is the audience.
- Reference the issue (`Reference: #NN`) and close it in the landing commit
  or a closing comment that names what landed.
- Merge or squash: squash when the commits are noise, merge when they are a
  story. A branch of atomic Conventional Commits, each with its reasoning and
  gate results in the body, lands with a merge commit, so `git bisect` and
  `git blame` reach each change. A branch of "wip" and "fix review comment"
  commits is squashed into one commit with a complete message. The merge
  commit is this repository's default.
- If your change adds or changes operator-visible strings: they never contain
  em dashes (enforced by ESLint on the frontend, a gate step on the lifecycle
  manager, and an AST test on the backend).
- If your change touches generated contract bindings: regenerate through
  `contracts/gen/generate.sh` rather than editing the generated files; CI
  verifies they are current.
- If your change touches `contracts/proto/`: only add (new fields, messages,
  enum values) unless the release it lands in is a new major version. A
  breaking change (removing or renumbering a field, changing its type or
  meaning) requires a major release, and the part of the contract the
  software update depends on never breaks at all. Inference nodes of an
  older major then need an update before the control plane can manage them
  again. The rule and its reasons: `docs/architecture/inference-mesh-connectivity.md`
  (Version compatibility).

## Reporting bugs and proposing designs

Open an issue. Bugs get the template's questions answered — the expected
behavior, the actual, and how to see it. Design proposals here start as
documents: `docs/proposals/` holds the pattern, and the significant ones are
argued in an issue before they are built.

## The register

[`docs/proposals/flagged-gaps.md`](docs/proposals/flagged-gaps.md) is the workdown
register: every gap anyone flags lands there in the conversation that flags
it, with its acceptance named. If you find a gap, that is where it goes — an
issue alone is for work that will be scheduled; the register is for the state
of the tree.
