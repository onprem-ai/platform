# Detection mechanisms research

Every hardware- and software-detection mechanism the inference node runs starts
here, as research, before it is code. A detection is only as robust as the set of
real-world output shapes it has been tested against, so each mechanism collects
its research in one directory and the detection implementation is built from —
and kept honest by — that research.

## The rule

One directory per detection mechanism, named by the mechanism's canonical name
(the same word the provider carries in the contract — `apple-metal`, not "Metal"
or "AppleGPU"):

```
docs/architecture/detection-mechanisms/<mechanism-name>/research.md
```

Every `research.md` carries:

- **The probe**: the exact command(s) or reads the node performs, and why this
  probe and not another.
- **The field inventory**: every spelling of every field the probe must read,
  across the operating-system versions, hardware generations, and locales where
  it varies. Each entry carries a confidence label — `verified-locally` (observed
  on a machine we control, with the OS version recorded),
  `published-source` (a public sample or vendor document, linked), or
  `inferred` (a spelling we expect but have not seen; the parser tolerates it,
  the research does not claim it).
- **The parser rules derived**: the exact accept/reject logic the implementation
  follows, so code review can compare the code against the research line by line.
- **Fixtures**: where the regression fixtures for each inventory entry live
  (the test files that encode every spelling, one fixture per era).
- **Open questions**: shapes we know we have not seen yet.

## The flywheel

The node stores the raw evidence of every detection probe — what it ran and what
came back — and the control plane's detection modal always shows that evidence
to the operator. When a detection answers `not checked` on a machine whose raw
output the research does not list, the operator copies the evidence from the
modal into an issue, the shape lands here as a new inventory entry with its
fixture, and the next release reads it. Detection failures are the research's
supply line, not a dead end for the operator.

## Update duty

Add an inventory entry (with source and fixture) when: a new operating-system
major version ships, a detection returns an unknown verdict on a shape we did
not list, or a published sample shows a spelling we do not yet accept. The
research describes the current state of what the world's machines produce — it
is never finished, only current.
