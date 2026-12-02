# GPU partitioning: NVIDIA MIG in deploy profiles and placement

Status: proposed, 2026-10-12. The format is implemented (the profile field,
the hardware catalog's MIG profiles, and their names in the catalog's index, phase 2a
below); nothing reports, places or partitions yet. The open decisions are at the end. Builds on the research in
[`gpu-observability.md`](../architecture/gpu-observability.md), the
deploy profile format ([`ai-deploy-profiles/proposal.md`](ai-deploy-profiles/proposal.md),
which lists "partitioning mode, including a MIG profile" as a profile constraint), the
hardware catalog (`planes/control/backend/hardware-catalog/`), and the drain rules for a
partitioned GPU ([`gpu-drain-semantics.md`](gpu-drain-semantics.md), case S5).

## Problem

One large GPU often runs one small model. An H200 (143 GB) or an RTX PRO 6000 Blackwell
(98 GB) serving a model that needs 20 GB leaves most of the GPU idle, and today the
platform can only hand out whole GPUs. Several small models therefore need several GPUs,
or share one GPU without isolation (one model's memory spike or crash affects the
others).

NVIDIA's Multi-Instance GPU (MIG) splits one GPU into up to seven isolated slices, each
with its own memory and compute, and the driver enforces the boundary. The platform
neither reports nor uses MIG today:

- The contract already reserves the vocabulary (`GpuMode.GPU_MODE_MIG`,
  `GpuRequest.mig_profile`, `GpuAllocation.mig_device_uuid` and `mig_profile`,
  `ComputeDevice.parent_compute_device_id` and `partition_profile`,
  `MigDeviceTelemetry`, `NodeCapabilities.supports_dynamic_mig`); `GPU_MODE_MIG` is
  refused and nothing fills the rest.
- A deploy profile cannot say "this model runs in a 1g.24gb slice".
- Placement cannot put a replica on a slice, and nothing creates or removes slices.

## What MIG is, in the terms this proposal uses

- **MIG mode** is a per-GPU switch. Off, the GPU is one device; on, it holds slices.
  Switching it needs the GPU idle (no process on it) and on some products a GPU reset.
- A **slice** is one GPU instance with one compute instance filling it, named by its
  **MIG profile**: `<compute fraction>g.<memory>gb`, for example `1g.24gb`. Each slice is
  a device of its own with a `MIG-…` UUID; a container is given the slice, never the
  parent GPU.
- Which profiles exist, and how they may be combined, depends on the product:

| Product | MIG profiles | Notes |
|---|---|---|
| NVIDIA H200 (SXM and NVL) | `1g.18gb`, `1g.35gb`, `2g.35gb`, `3g.71gb`, `4g.71gb`, `7g.141gb` | up to 7 slices |
| NVIDIA RTX PRO 6000 Blackwell (all editions) | `1g.24gb`, `2g.48gb`, `4g.96gb` | up to 4 slices; driver R575 or later, a minimum vBIOS, and on the Workstation and Max-Q editions the display mode switched to compute |

- Creating and removing slices needs root (CAP_SYS_ADMIN) on the machine. Changing the
  slices of a GPU already in MIG mode needs only the slices concerned to be idle, not
  the whole GPU.
- Under MIG the driver reports memory per process but no per-process utilization; the
  node reports the slice's own utilization instead (`gpu-observability.md`).

## Decisions

1. **A profile asks for a MIG slice with `nvidia.mig_profile`**, in an `nvidia` section
   of the GPU block beside the fields every vendor shares (`product`, `count`,
   `memory_bytes_per_device`), the way the hardware catalog keeps
   `nvidia.cuda_compute_capability` in a block named for its vendor. A profile for
   another vendor never meets MIG fields. The shape is option 2 of three (the others made a slice its own kind of request, or added a field naming
   what one device is).

   ```yaml
   hardware:
     gpu:
       product: nvidia-rtx-pro-6000-blackwell
       count: 1
       memory_bytes_per_device: 23622320128
       nvidia:
         mig_profile: 1g.24gb
   ```

   The profile declares what the model needs. How and where a replica is placed is
   decided elsewhere (decisions 4 to 6), never in the profile.

   - With `nvidia.mig_profile`, `count` counts slices of that profile and must be 1:
     MIG slices have no link between them, so a model cannot be split across slices.
   - With `nvidia.mig_profile`, `memory_bytes_per_device` is booked per slice and must
     not exceed the slice's memory as the hardware catalog lists it (exact bytes, never
     the size in the slice's name). A profile where it does is invalid, naming both
     numbers.
   - `nvidia.mig_profile` must be a profile the hardware catalog lists for `product`;
     a profile naming another is invalid, naming the ones that exist.
   - Without the `nvidia` section, the profile asks for whole GPUs, as today.
   - The schema's field descriptions state both meanings of `count` and
     `memory_bytes_per_device`, since the field names alone say "GPU" (the cost of this
     shape, accepted).
2. **The hardware catalog lists each product's MIG profiles** in its `nvidia` block,
   `nvidia.mig_profiles`: each one's `name` exactly as the driver lists it,
   `memory_bytes` as the driver reports the slice on a GPU in MIG mode, `compute_slices`
   (the name's `<n>g`, checked against it), and `maximum_per_gpu`. Placement and
   validation read the catalog, never a table in code. A product gets an entry only
   from a measurement on a GPU in MIG mode: no shipped product lists one yet, because
   none of ours has been measured in MIG mode.
3. **The inference node reports MIG as it is.** Per GPU: MIG mode (current and pending
   after a reset), whether it can be switched, and each slice as a compute device with
   its `MIG-…` UUID, its profile, its memory, and the parent GPU
   (`parent_compute_device_id`, `partition_profile`, both reserved already). A GPU that
   supports MIG but misses a prerequisite (vBIOS, display mode) says which, in operator
   words.
4. **The node changes the partitioning itself when a deploy needs it**. The desired state names, per GPU, the slices it should hold; the node
   creates and removes slices to match, through a privileged helper (the service
   account has no CAP_SYS_ADMIN), and reports each step. It never touches a slice a
   replica runs on: a change that would is refused with the replica named. Switching MIG
   mode on or off needs the whole GPU idle; the node does it only when nothing runs on
   the GPU, and otherwise reports what blocks it.
5. **A whole-GPU profile on a GPU in MIG mode is a warning, not a refusal**, when its
   booking fits one slice that is free: the replica runs in the
   slice, and the deploy and the replica say so, naming the slice and that the profile
   was tested on a whole GPU. A whole-GPU profile whose booking fits no slice is refused
   on that GPU, with the GPU's slices named.
6. **Placement treats a slice like a GPU** of its own: one replica per slice, capacity
   the slice's memory, the drain rules of `gpu-drain-semantics.md` case S5 (the replica's
   own memory on its slice, not the parent's total).

## Phases

1. **Report.** The node detects MIG mode, prerequisites and slices and reports them; the
   control plane stores and shows them on the node's GPU card. Nothing changes slices.
2. **Profiles and catalog.**
   - **2a, done: the format.** `hardware.gpu.nvidia.mig_profile` in the profile schema
     (`count` must be 1 with it) and model; `nvidia.mig_profiles` in the hardware
     catalog's format; the profile summary's `gpu_mig_profile`; the catalog's index
     carries each product's MIG profile names (`hardware_products.nvidia_mig_profiles`,
     migration 0095), and the listing warns when a profile
     names a slice its product does not list.
   - **2b: the catalog's values.** The slice sizes of each product, measured on a GPU
     in MIG mode; the check that a profile's booking fits its slice (the sizes are in
     the catalog file, not the index); the profile shown with its slice in the model
     list.
3. **Placement on existing slices.** A MIG profile is placed on a free slice of its
   profile that an operator created by hand; a whole-GPU profile on a GPU in MIG mode
   gets the warning of decision 5. `GPU_MODE_MIG` stops being refused.
4. **The node partitions.** The desired state carries the slices per GPU; the privileged
   helper creates and removes them; placement may ask for a slice that does not exist
   yet on a GPU in MIG mode. Switching MIG mode itself is the last step and needs the
   GPU idle.

## The cold reads

| Excerpt | Reading | Verdict |
|---|---|---|
| The profile's `hardware.gpu` block with `count: 1`, `memory_bytes_per_device` and `nvidia.mig_profile: 1g.24gb` | Correct that it asks for one `1g.24gb` slice and why it sits under `nvidia`. Could not tell: whether `count` counts GPUs or slices ("one slice on each of N GPUs" read as plausible); whether "device" in `memory_bytes_per_device` is the GPU or the slice, and what happens when the booking exceeds the slice; what happens on a GPU with no slices or other slices (refuse, partition, or fall back), and that partitioning on its own could reset the GPU; what a profile without the section does on a GPU in MIG mode; whether the slice name is checked against the product. | **Fails.** The unit of `count` and of `memory_bytes_per_device` changes silently with a field elsewhere in the block, and the behaviour on a mismatch is invisible. The shape must change before phase 2; options under "Open questions". |
| The same block with the schema's field descriptions (chosen shape, option 2) | Correct: one `1g.24gb` slice, not a whole GPU; `count: 1` is one slice; the booking is on the slice; the slice's name is a label and the catalog's bytes decide; a profile without `nvidia` needs whole GPUs. Asked whether the catalog lists the slice for the product and with how many bytes; whether the profile may run on a whole GPU or another product; whether the booking includes the engine's cache. Noted that "device" in `memory_bytes_per_device` names the slice, and that `count: 2` could read as two slices for one model. | **Passes with gaps.** The gaps about placement belong to decisions 4 to 6, not to the profile. The schema closes the rest: `count` other than 1 is refused with `mig_profile`; the slice's bytes come from the catalog; the booking's meaning is unchanged from whole-GPU profiles. The word "device" naming a slice is the cost of this shape, accepted. |
| The hardware catalog's `nvidia.mig_profiles` entry with the file's comment | Correct on every field (the name as `nvidia-smi` prints it, the measured bytes rather than the name's 24 GB, compute slices, how many fit), and that the entry describes the product and changes nothing on a GPU. Asked which driver gave the measurement, whether the list must be complete, whether `maximum_per_gpu` assumes one profile on the whole GPU; noted a missing list could read as "no MIG". | **Passes with gaps**, closed in the comment and the model: `maximum_per_gpu` is counted with every slice of that profile; a product without the list has not been measured in MIG mode and may still support MIG. The driver of a measurement goes into the commit that adds it. |
| The catalog's `nvidia.cuda_compute_capabilities: ["12.0"]` with its comment, and the `hardware_products` table with `nvidia_cuda_compute_capabilities TEXT[]` and `nvidia_mig_profiles TEXT[]` | Correct: the capabilities as the driver prints them, compared for equality; `nvidia_mig_profiles` holds slice names; a list because one product can report several. Asked what NULL versus an empty array means, where a model's required capability lives, and whether the format is enforced in the table; noted that plain (non-`a`) code runs on a higher minor of the same major, so equality can refuse a working pair. | **Passes with gaps.** The table is rebuilt from validated catalog files only, never written otherwise, so the format is enforced at import, not by a constraint. NULL means "not an NVIDIA product"; an empty `nvidia_mig_profiles` means "no MIG profile measured". A model's capability is not stored: the profile names the product. Equality is deliberately strict: the catalog's engines ship `a` and `f` kernels, which do not cross architectures, and a list on the product names every architecture the product reports. |

## Open questions

- **Several slice sizes on one GPU** (for example `4g.96gb` plus two `1g.24gb` on an RTX
  PRO 6000): MIG allows some mixes and not others, by placement on the GPU's memory.
  The first version could allow only uniform layouts (every slice of one profile), which
  is simpler to plan; mixes later.
- **Who may switch MIG mode**: automatically (decision 4) or only after an operator
  allows it per GPU, since switching can need a GPU reset that interrupts anything else
  on that GPU's machine that uses it.
- **Engines inside a slice**: vLLM and others size themselves to the device they see;
  whether every engine the catalog uses reads a slice's memory correctly needs a test on
  real MIG hardware, which we do not have running yet (our RTX PRO 6000 misses a
  prerequisite; `gpu-observability.md`).
