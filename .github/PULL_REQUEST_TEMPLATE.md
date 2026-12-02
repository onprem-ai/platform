<!-- One unit of work per pull request. The description is prose: what
     changed, why, and what the gates said. Reference: #NN -->

## What changes


## Why


## Gates

Run locally, pasted results in the description or the landing commit:

- [ ] Control plane backend: `pytest -q tests/control_plane` and `bash pyright-gate.sh` (at or below baseline)
- [ ] API gateway: `pytest -q` and `ruff check api_gateway tests`
- [ ] Frontend: `npm run lint` and `npm run test`
- [ ] Inference node: `go test -race ./...` and `./dev/go-quality.sh`
- [ ] Not applicable (say which components this change does not touch)

## The rules I kept in mind

- [ ] Operator-visible failures carry the complete actionable reason (no class names, no swallowed exceptions, no internal vocabulary)
- [ ] One concept, one name, everywhere the change touches
- [ ] No new global lint suppressions (targeted inline ones carry their reason)
- [ ] Docs rewritten in the same change if the change makes any of them stale
- [ ] Operator-visible strings contain no em dashes
- [ ] Generated contract bindings regenerated through `contracts/gen/generate.sh`, not edited by hand
