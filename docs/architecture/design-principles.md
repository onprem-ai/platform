# Design principles

The product and interface principles that survive individual proposals:
each one earned its place in review, and every surface change checks
against this list before it ships. Repository working rules live in
CLAUDE.md; a proposal's own rules live in that proposal; what lands here is
the small set that governs everything, whatever proposal touches it.

## Responsibility grouping beats component taxonomy

When a surface must present a set of things, group them by **who maintains
what and what breaks if it is ignored**, never by the vendor's or the
internal taxonomy of the things themselves. The audience asks "what do I
maintain on this machine, and what does the platform take care of"; a
taxonomy answers a question they did not ask, in words they would have to
learn first. The principle earned its place in the hardware box review
(2026-09-19, `docs/proposals/operator-responsibility-surface.md`): rows
named by NVIDIA's taxonomy hid the maintenance boundary the operator
needed, and a CUDA-versus-toolkit confusion dissolved structurally the
moment the grouping changed to responsibility.

The review's correction, recorded (2026-09-19): the grouping axis is
**containerization, not maintainer**. Who maintains what is the wrong
line, because the platform will one day install host components itself,
and a host-form component keeps its burden profile whoever installs it:
machine state, reboots, one version at a time, entanglement with the
operating system. A containerized thing is an immutable versioned
artifact: atomic to swap, able to run side by side, no drift, decoupled.
Containerized versus not makes a world of difference in maintenance and
modularity, and that is the difference the grouping must show. The single
words for the duality: **host** and **containerized**.

The test: read the group headings aloud. If an operator who knows Docker
but not the vendor's ecosystem cannot say, from the headings alone, which
side carries the machine-state burden and which side is packaged, the
grouping is wrong.

## The frontend never derives facts

The frontend renders what the backend (and the node behind it) reports.
Exactly two things are allowed on the frontend: grouping items by
properties the backend already sent, and mapping properties to
human-friendly vocabulary or explainers, the way internationalization
maps codes to words. Never derived, never extended: if a fact is needed
for rendering, the fact travels on the wire, because a frontend that
reconstructs facts eventually disagrees with the node that measured them.

The principle earned its place the same week as the first (2026-09-19,
the responsibility surface): the host-versus-containerized grouping was
first a frontend map from dependency names, and the DCGM exporter proved
the map wrong in principle, because the same name has two forms by
backend: a pinned container image or a host-installed binary. The form is
a property of what the node found, not of the name, so the form rides the
dependency record and the frontend renders it.

The test: for anything a panel displays, ask "which field carried this?"
If no field carried it, the frontend invented it, and the wire must gain
the field instead.

## The backend provides the full picture

Every expected fact is present in the answer whatever its state:
detected with its value, not detected with its reason, not checked with
the prerequisite that blocked it, not applicable with the platform
reason. Silence is never an answer, because an absent row is
indistinguishable from a broken question, and the operator is left
guessing which one they are looking at. If the full picture is too much
for a view, the frontend may offer a toggle (hide what is not applicable)
over data it already holds; the data itself is always complete.

The principle earned its place with the dependency rows (2026-09-19): the
container-gated rows vanished exactly when the container runtime probe
failed, so the Docker problem deleted its own evidence, and an operator
comparing two nodes saw fewer rows on one and could not know why. The
four-state verdict vocabulary is this principle's first implementation:
every expected row always carries its verdict and its reason.
