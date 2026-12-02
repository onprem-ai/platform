# Hardware catalog

## Scope

This document defines the hardware catalog: how the control plane turns the facts an
inference node reports about its hardware into products, from data rather than code.
Today the catalog knows GPUs. Its format also admits other kinds of hardware.

## Facts and products

An inference node reports what its drivers say: a GPU's name, exactly as the driver
states it (the compute device's `display_name`), its memory, and its CUDA compute
capability. The catalog is where a fact becomes a product: a GPU whose driver name a
catalog product lists *is* that product. Matching is exact string equality: no prefix,
substring, or case folding. A GPU whose name no product lists is an **unknown product**,
never a guess.

## Format

The catalog is a directory of YAML files, `planes/control/backend/hardware-catalog/`, that
ships inside the control plane image (`BUILT_IN_HARDWARE_CATALOG_DIR`). Every file has the
same format: a list of products.

```yaml
hardware_products:
  - hardware_product_id: nvidia-rtx-pro-6000-blackwell
    kind: gpu
    vendor: nvidia
    display_name: NVIDIA RTX PRO 6000 Blackwell
    driver_names:
      - NVIDIA RTX PRO 6000 Blackwell Workstation Edition
      - NVIDIA RTX PRO 6000 Blackwell Server Edition
      - NVIDIA RTX PRO 6000 Blackwell Max-Q Workstation Edition
    memory_bytes: 102641958912   # 97887 MiB, as the driver reports it
    nvidia:
      cuda_compute_capabilities: ["12.0"]
      mig_profiles: []           # measured on a GPU in MIG mode; none measured yet
```

Every entry has three layers:

| Layer | Fields | Rule |
|---|---|---|
| Common to all hardware | `hardware_product_id`, `kind`, `vendor`, `display_name` | Every entry. `hardware_product_id` is unique across every kind. |
| Common to a kind | `gpu`: `driver_names`, `memory_bytes` | Validated per `kind`. Only `gpu` exists today. |
| Vendor block | `nvidia`: `cuda_compute_capabilities` (a list), `mig_profiles` (optional) | Named by the vendor, with its own strict schema. Only the block named by `vendor` may be present; an `nvidia` product must have one. |

A vendor's own facts never become common fields. An NVIDIA CUDA compute capability and an
AMD `gfx` target are not the same kind of thing, and a shared field would say they are;
this is the layout Terraform gives provider arguments and Kubernetes gives vendor
resources (`nvidia.com/gpu`). A fact is stored as its source states it: a CUDA compute
capability is written as the driver prints it (`nvidia-smi --query-gpu=compute_cap`),
quoted (`"12.0"`).

A CUDA compute capability names a GPU architecture, not a version. Code built for one
architecture (`sm_100a`) runs on exactly that one, and family code (`sm_120f`) on the
architectures NVIDIA lists for its family
([CUDA Programming Guide, compute capabilities](https://docs.nvidia.com/cuda/cuda-programming-guide/05-appendices/compute-capabilities.html)).
So it is never compared as "this or higher": a GPU's reported value is checked against
the list its product states, for equality. A deploy profile does not state it at all: it
names the product, and the product's capabilities follow.

`mig_profiles` lists the MIG slices the product offers: each one's `name` as the driver
lists it, `memory_bytes` as the driver reports the slice on a GPU in MIG mode,
`compute_slices` and `maximum_per_gpu`. An entry comes only from a measurement on a GPU in
MIG mode, so a product without one has not been measured yet and may still support MIG
([`gpu-partitioning-mig.md`](../proposals/gpu-partitioning-mig.md)).

`memory_bytes` is the memory the driver reports, not the marketing figure, because an
engine's memory fraction applies to it.

## Import

The control plane validates every file with the strict schema. Each refusal names the
file and the entry, and a product id or a driver name declared twice (in one file or
across files) is refused. It then publishes the directory to object storage under
`hardware-catalog/` and rebuilds its index in PostgreSQL: `hardware_products` (the common
and kind fields, and a vendor's facts in columns prefixed by the vendor, NULL for every
other vendor) and `hardware_product_driver_names`. The files are the document; the rows
are a derived index (`data-architecture.md`).

The import runs at every startup, beside the default model catalog's seeding, and holds
an advisory lock so two control-plane backend instances import one after the other. A
catalog that cannot be imported keeps the index it had and writes an error report: it
ships inside the image, so a failure is a defect.

## Consumers

- **Deploys and placement** resolve every GPU to its product. See
  [`gpu-memory-allocation.md`](gpu-memory-allocation.md) (GPU products).
- **Deploy profiles** name a `kind: gpu` product in `hardware.gpu.product`. The profile
  deploy profile checker checks every profile against the catalog: a product of another
  kind (`hardware.gpu-product`), and an engine memory flag that takes other memory than
  the profile allocates (`replica.engine-gpu-memory`), are warnings in the profile's
  check report. A product the catalog does not list is a hint of the same rule, never a
  warning: the hardware catalog is the release's own, a model catalog is read by control
  planes of many releases, and a profile for a GPU a later release added is correct. The
  hint names the update first and a misspelt name second. The profile stays deployable.
- **Cross-checks:** a connected GPU that resolves to a product but reports another memory
  size (`hardware_product_memory_mismatch`) or a CUDA compute capability its product does
  not list (`hardware_product_nvidia_cuda_compute_capability_mismatch`) is flagged on the
  Servers page and on the deploy page. Planning uses what the GPU reports.
- **MIG:** the checker's `hardware.gpu-product` rule warns about a profile whose
  `hardware.gpu.nvidia.mig_profile` is not one its product lists.

## Growing it

More products go into the same file or into more files in the directory, for example one
file per vendor. A new kind of hardware (a whole system, matched on its firmware's vendor
and product name) is a new `kind` with its own fields. A new vendor's facts get a new
vendor block. The format is the same everywhere, so the catalog can later get a source of
its own, as model catalogs have, without a format change.
