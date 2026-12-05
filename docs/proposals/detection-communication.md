# Detection communication under the design principles

Status: proposed 2026-09-19, awaiting review. This proposal audits the
detection communication, as it stands after this week's landed arcs (the
four-state dependency verdicts, the probe evidence records, the
responsibility surface with its host and containerized grouping, the
glosses), against the three design principles in
`docs/architecture/design-principles.md`, and proposes the improvements the audit
finds. The baseline is strong; the violations that remain are specific and
each has a named fix.

## The audit, principle by principle

### 1. Responsibility grouping beats component taxonomy

Landed: the provider box groups its dependency rows under host and
containerized, and every row carries a one-sentence gloss on hover and in
the details dialog.

Violation: **the grouping is a frontend map from dependency names**, and a
name is not a fact. The DCGM exporter is the canonical proof: one name,
two backends (a pinned container image or a host-installed binary), two
different forms. The map also guesses: a name it does not know defaults
to containerized, which is invention, not rendering.

### 2. The frontend never derives facts

Landed: verdicts, states, reasons, and versions all render from fields
that travel; the wording layer (display names, glosses, state labels) is
the only frontend-owned vocabulary, which the principle allows.

Violation: the same one. The form, host or containerized, is a property of
what the node found, and it is derived on the frontend from a name. It is
the only fact the frontend currently invents.

### 3. The backend provides the full picture

Landed: every expected NVIDIA dependency row always carries its verdict,
the engines check every registered engine detected or not, unusable
devices are reported even when unusable, and the four-state vocabulary
makes absence explicit everywhere it applies.

Violations, two:

- **The provider list itself is not full.** A machine with no NVIDIA
  hardware reports no NVIDIA provider at all, because providers the
  platform cannot host are never instantiated. An operator comparing two
  machines sees a provider on one and nothing on the other, and cannot
  tell "no NVIDIA here" from "the question was never asked". The same
  silence applies to other providers on other platforms.
- **The always-include rule is NVIDIA-only.** The verdict work landed in
  the NVIDIA provider's chain; other providers (Apple's Metal, whatever
  follows) still list only the dependencies they could read, so their
  unreadable rows vanish instead of carrying their reasons.

## The improvements

1. **The form rides the wire.** The dependency record gains a form field,
   host or containerized, filled by the node's detection from what it
   actually found (a host binary or an image tag); the backend passes it
   through untouched; the panel groups by the field and its name map
   retires. Already recorded in the responsibility-surface proposal; this
   is its home in the detection work.
2. **Every provider the platform knows reports, whatever the machine.**
   The node's platform knows its provider set; a provider with no
   hardware on this machine reports a not-applicable entry with the
   platform reason ("no NVIDIA hardware on this machine"), so the row set
   is identical on every machine and only the verdicts differ. The
   provider list becomes the full picture the third principle demands.
3. **The always-include rule becomes every provider's rule.** Every
   provider reports every expected dependency row with its verdict and
   reason, the NVIDIA chain's pattern applied to the rest; no provider's
   rows vanish between machines or between releases.
4. **Evidence completeness as a stated rule.** Every verdict that can
   fail carries its probe evidence: what the node ran and what came back.
   The pattern exists; this proposal states it as a rule for every new
   detection, so the transparency never regresses.
5. **The panel's render rules, restated under the principles.** The panel
   renders the full picture it is sent, groups by the fields that
   traveled (the form), and owns only the wording layer. A later
   enhancement may add a toggle (hide what is not applicable) as a filter
   over data already held; the data itself is always complete.
6. **The doctor keeps parity.** The CLI's provider and dependency lines
   render the same records through the same display maps, so an operator
   on a node that cannot reach the control plane reads the same full
   picture the panel shows.

## Acceptance criteria

1. Two machines with different hardware show the same provider row set
   and the same dependency row sets; only the verdicts and values differ.
2. No detection row appears or disappears between machines, between
   releases, or between healthy and failed prerequisites; verdicts
   change, rows never.
3. The form of every dependency row renders from a wire field, and the
   frontend's name-keyed group map is gone.
4. Every failed or blocked verdict carries its reason and, where a probe
   ran, its evidence; every not-applicable verdict carries its platform
   reason.
5. The wording layer (names, glosses, state labels) remains the only
   frontend-owned vocabulary, and no em dash appears in any of it.
