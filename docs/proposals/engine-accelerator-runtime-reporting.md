# Engine-side accelerator runtime reporting

Status: anchored 2026-09-18, not scheduled. This document is the anchor the
GitHub issue points at: the direction is agreed, the design is deliberately
not made yet, because the story is bigger than CUDA and planning it one
provider at a time would build the wrong shape.

## The gap

The Servers page's provider box reports the **host's** dependency stack:
the driver, the NVML library, the CUDA driver version (the host's
compatibility ceiling), the container toolkit, the DCGM exporter. Every
value is per host, one row, whole machine.

What it cannot show is what each **inference engine itself carries**: a
container engine's image bundles its own accelerator runtime (a CUDA
runtime inside the image, possibly several different ones across engines on
one machine), and the host's ceiling number says nothing about them. An
operator running one engine with a CUDA 12 runtime and another with CUDA 13
on the same host sees a single host number today, and the engines' runtimes
are invisible.

## The requirement that makes this a bigger story

The same gap exists for every hardware provider, present and future: CUDA
on NVIDIA, Metal on Apple, ROCm on AMD, whatever comes next. The design
must be **provider-neutral and extendable**: one concept (the accelerator
runtime an engine carries), one contract shape, every provider's runtime
reporting through it. A CUDA-specific field on the engine record would be
the wrong shape; a provider-attributed runtime record is the right one.

## The design questions, parked until this is scheduled

1. **Where the fact lives.** The engine *detection* answers "is this engine
   installed as a host process"; the runtime a container engine carries is
   a property of its **image**, known per replica, not per engine. The
   record probably rides the replica (or the engine's image reference
   resolution), not the engine detection.
2. **How it is read.** Container images carry their runtime's identity in
   their own metadata (labels, environment); reading it must not require
   running the image.
3. **The contract shape.** A provider-attributed runtime record: provider
   name, runtime name, version, the same stable-vocabulary discipline as
   every other record, additive to whatever message carries it.
4. **The panel rendering.** The engine's row or its details dialog shows
   what it carries beside the host's ceiling, never letting one number
   imply the other. No em dashes in any UI string.
5. **Host-installed toolkits.** Whether to also detect a host-installed
   toolkit (distinct from the driver's version, which is what the NVML read
   reports today) depends on whether direct-process GPU engines need it;
   that question lands with the first direct-process GPU engine.

## Relationship to the dependency verdicts

The host-side dependency rows (with their four-state verdicts) stay
exactly as they are: per host, whole machine. This story adds the
engine-side half; it does not reshape the host half.
