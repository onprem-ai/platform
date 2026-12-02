# The responsibility surface: host burdens versus packaged components

Status: proposed 2026-09-19, not implemented. The review that shaped it:
the platform's stated purpose is lowering entry barriers, and its audience
is an operator who is halfway familiar with Docker but not with the mixture
of NVIDIA-native thingies, and does not want to read a book. That operator
does not ask "what is CUDA versus the CUDA toolkit"; they ask **"what do I
have to maintain on this machine, and what does the platform take care
of?"** The panel's hardware box must answer that question, and today it
answers a different one (NVIDIA's own taxonomy) with words that serve the
taxonomy, not the operator.

## The operator's mental model, stated plainly

Anything on the host is a burden: it drifts, it needs maintenance, it can
go incompatible with the next update. The ideal topology is everything in
containers, nicely packaged and decoupled. Some things cannot be
containerized, and the panel's job is to make that boundary visible and
stable: **host burdens on one side, packaged components on the other, and
no ambiguity about which is which.**

## The classification, dependency by dependency

| Dependency | Form | The operator-facing sentence |
|---|---|---|
| NVIDIA driver | **host, unavoidable** | the one NVIDIA piece that must live on the machine; everything else can be packaged |
| NVML library | **host, rides with the driver** | the driver's monitoring interface, installed with the driver, never separately |
| NVIDIA container toolkit | **host, installed once beside Docker** | the glue that lets containers use the GPUs; Docker-adjacent, not engine-related |
| CUDA toolkit | **host, optional, avoid when you can** | only needed if GPU engines run outside containers and use the host's CUDA; engines in containers bring their own |
| DCGM exporter | **containerized (a container the node runs)** | the health monitoring container, packaged and versioned as an image; its version is a pin, not an installation |
| engines' CUDA runtimes | **containerized (inside the engine images)** | anchored in the engine-side runtime proposal |

The review's correction is part of this proposal's record: the boundary is
**containerization, not maintainer**. The platform will one day install
host components itself, and a host-form component keeps its burden profile
whoever installs it: machine state, reboots, one version at a time,
entanglement with the operating system. A containerized thing is an
immutable versioned artifact: atomic to swap, side by side, no drift,
decoupled. The single words for the duality are **host** and
**containerized**, and every component files under its form, so a
platform-managed host binary (the metrics forwarder, for example) honestly
joins the host group: its form is the machine's, whatever its maintainer.

The row names change to carry the responsibility, not the taxonomy: the
driver's CUDA version reads as **CUDA driver (the machine's ceiling)** and
a host toolkit reads as **CUDA toolkit (optional on the machine)**, each
with its one-line plain-language gloss in the row's title, and no em dash
in any UI string.

## The design rules the surface follows

1. **Responsibility grouping beats component taxonomy.** The box groups
   its rows into **host** and **containerized**, the form boundary that
   decides the maintenance and modularity profile, so it is seen at a
   glance and never reconstructed from NVIDIA knowledge.
2. **Every row answers "what breaks if I ignore this?"** The gloss is one
   sentence in operator terms: what it is for, who updates it, and what
   stops working when it drifts.
3. **The panel steers toward the low-maintenance topology.** The
   packaged-side rows reassure; the host-side rows name their maintenance
   cadence; the optional host burden (the CUDA toolkit) says explicitly
   when it is needed and that avoiding it is fine.
4. **The verdict vocabulary stays.** The four states (available,
   not-checked, unavailable, not-applicable) and their reasons are the
   how; this proposal is the what and the who.

## What changes concretely (when implemented)

- The provider box's rows group under two single-word headings: **host**
  and **containerized**.
- Row labels carry scope words ("on the machine", "the platform's
  container") and each row's title attribute carries its one-sentence
  gloss.
- The CUDA row splits as reviewed: the driver's ceiling and the host
  toolkit, two rows, two responsibilities.
- The DCGM exporter's row and its info dialog say it is the platform's
  container, so its version never reads as an operator installation.
- The engine-side runtimes join the packaged group when the engine-side runtime record lands.

## The form rides the wire

The first implementation grouped rows by a frontend map from dependency
names; the review corrected it into a design principle (the frontend
never derives facts): the form, host or containerized, is a property of
what the node found, not of the name (the DCGM exporter has a container
backend and a host-binary backend under one name), so the dependency
record gains a form field the node's detection fills and the panel
renders as-is. The frontend's name map retires when the field lands.

## What this proposal deliberately does not do

- It does not rename the contract's stable dependency names (the display
  layer carries responsibility; the wire vocabulary stays stable).
- It does not hide host burdens behind reassurance: the driver is the
  single unavoidable installation and the panel says so, plainly.
- It does not design the engine-side runtime record; that is a
  story of its own, joined here only through the grouping.
