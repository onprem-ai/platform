# Hardware identity and profile matching

Status: design analysis, 2026-09-06. The hardware product catalog it proposes is
implemented in a simpler form, described in
[`docs/architecture/hardware-catalog.md`](../../architecture/hardware-catalog.md): one
product per chip and memory size
(`nvidia-rtx-pro-6000-blackwell` covers the Workstation, Server and Max-Q editions),
resolved by the driver's exact name, with no match levels and no profile selector
beyond the product id. The analysis below is kept for the parts not built: product
splits by edition, PCI identifiers, match levels, and tested-system snapshots.

## Decision summary

Use a small two-layer model:

1. A **hardware product catalog** gives a stable ID to a product variant and provides
   aliases and derived facts such as architecture.
2. An **Inference Deployment Profile selector** states only the observed facts that
   matter for admission: product ID, count, memory model/capacity, and exceptional
   topology or partition requirements.

Do not copy a hardware product's TFLOPS, MSRP, release year, power, architecture, PCI
IDs, and aliases into every deployment profile. Do not match a profile directly against
a raw vendor display name. Resolve an inference node's observations to a product catalog
entry first, retain the observations and resolution confidence, and then evaluate the
small selector.

The Hugging Face representation—`[type, provider, model]`, selected memory, and unit
count—is a good user-facing abstraction and a useful seed taxonomy. It is not precise or
stable enough to be the normative product identity for qualified deployments.

## What the inference plane records today

`NodeHardwareInventory` schema version 2 is sent in every node snapshot and persisted by
the control plane. It contains:

- operating system identity: ID, name, version, build, architecture, kernel, and libc;
- physical/virtual/container system identity from DMI or Apple System Profiler;
- baseboard and firmware identity;
- processor identity; and
- compute devices with kind, vendor, normalized model, raw display name, provider,
  provider-local ID, PCI identity, partition relationship/profile, memory model and
  capacity, access backends, capabilities, and identity provenance/confidence.

The source-of-truth contract is
[`inference_management.proto`](../../../contracts/proto/onprem_ai/platform/v1/inference_management.proto),
and the lifecycle manager's strict domain model is
[`computedevices.go`](../../../planes/inference/lifecycle-manager/internal/domain/computedevices.go).

### Facts currently collected in practice

The schema is more capable than the current providers:

| Provider | Product observation | Instance identity | Memory | Backend/version | PCI IDs | Architecture/capability |
| --- | --- | --- | --- | --- | --- | --- |
| NVIDIA | NVML/`nvidia-smi` name, normalized into `model` | GPU UUID and PCI address | Dedicated capacity | `nvml` or `nvidia-smi`; version is currently empty | Address only; vendor/device/subsystem IDs are empty | Only generic `inference` capability |
| Apple Metal | Metal device name | Metal registry ID | Unified recommended working-set size | `metal`; version is empty | Not applicable | Only generic `inference` capability |
| Host | Linux DMI or Apple System Profiler product data | System/model fields | Host capacity is available as telemetry but not hardware inventory | OS, kernel, libc | Baseboard/DMI rather than PCI enumeration | CPU architecture; instruction-set detail is mostly empty |

The control plane currently uses GPU instance identity and memory capacity to validate a
selected GPU and size its VRAM allocation. It does not yet perform catalog-profile
hardware matching.

### Important identity problems

1. **Instance identity is not product identity.** A GPU UUID and PCI address identify one
   installed device. They must never appear in a reusable deployment profile.
2. **A normalized display name is not a durable product ID.** NVIDIA currently maps names
   containing `rtx-pro-6000-blackwell` or `rtx-6000-blackwell` to one
   `nvidia-rtx-pro-6000-blackwell` ID. That can collapse Workstation, Max-Q, and Server
   Edition products whose power and performance differ.
3. **`exact` currently means exact provider observation, not exact catalog resolution.**
   An NVML name can be observed exactly while still being ambiguous as a commercial
   product variant. Product resolution needs separate provenance and confidence.
4. **The PCI schema is ready, but the NVIDIA provider does not populate PCI product
   IDs.** It records only the bus address.
5. **ROCm, GFX target, topology, and partition discovery are not currently complete.**
   NVIDIA nodes report each GPU's compute capability and the driver and CUDA versions,
   and a deploy checks them against a profile's `hardware.gpu` minimums. A profile
   schema must not pretend the other facts are available for matching until collectors
   provide them.
6. **Host RAM is telemetry rather than immutable inventory.** Capacity should be copied
   into tested-system evidence if host RAM materially affects qualification.

## What the Hugging Face data represents

The supplied `hugging_face_hardware_verified.csv` contains 250 selectable catalog rows.
The public API represents a user's selection as:

```json
{
  "sku": ["GPU", "NVIDIA", "RTX 4090"],
  "mem": 24,
  "num": 2,
  "isPrimary": true
}
```

The underlying Hugging Face tables add approximate TFLOPS, allowed memory options,
MSRP, power, and release year. NVIDIA entries add compute capability and AMD entries add
GFX version.

This gets three important choices right:

- users choose a recognizable product rather than an abstract architecture;
- memory and count are properties of the owned configuration, not inferred solely from
  the product name; and
- vendor-specific architecture data is catalog enrichment rather than part of the basic
  user selection.

It also demonstrates why the table cannot be adopted unchanged as a qualification
identity:

- `Type` mixes taxonomy levels (`GPU`, `RTX`, `NVIDIA SXM`, `Jetson`, and product
  families);
- vendor spelling is inconsistent (`Intel` and `INTEL`);
- some rows group multiple memory variants under one name;
- some names omit material variants such as PCIe versus SXM, workstation versus server,
  or laptop power configuration;
- fields are intentionally approximate, and the source comments warn that values may be
  inaccurate;
- memory options have compatibility constraints in the source database because existing
  user selections depend on them;
- MSRP, owners, popularity, and theoretical TFLOPS do not establish runtime
  compatibility or measured inference performance; and
- the triplet is a Hugging Face application identifier, not a versioned standards
  namespace with machine-observable aliases.

**Recommendation:** support a Hugging Face cross-reference and reuse the interaction
model, but own a versioned product catalog suitable for deterministic node matching.
Importing their data can bootstrap names, memory options, compute capability/GFX target,
and aliases after verification. It must not silently make an imported product
`validated`. The catalog and generated mappings should live with the independent
specification tooling; see [`tooling-and-repositories.md`](tooling-and-repositories.md).

Sources:

- [Hugging Face hardware documentation](https://huggingface.co/docs/hub/main/hardware)
- [Hugging Face hardware source](https://github.com/huggingface/huggingface.js/blob/main/packages/tasks/src/hardware.ts)
- [Hugging Face NVIDIA SKU source](https://github.com/huggingface/huggingface.js/blob/main/packages/tasks/src/hardware-nvidia.ts)
- [Hugging Face AMD SKU source](https://github.com/huggingface/huggingface.js/blob/main/packages/tasks/src/hardware-amd.ts)

## Proposed product catalog

A product entry represents the smallest commercially meaningful variant whose runtime
compatibility or expected performance can differ. It is reference data, not a report of
an installed device.

```yaml
apiVersion: profiles.onprem.ai/v1alpha1
kind: HardwareProduct
metadata:
  name: nvidia-rtx-pro-6000-blackwell-workstation-edition-96gb
spec:
  kind: gpu
  vendor: nvidia
  productName: NVIDIA RTX PRO 6000 Blackwell Workstation Edition
  variant: workstation-edition
  memory:
    model: dedicated
    capacityBytes: 103079215104
  architecture:
    family: blackwell
    vendorId: sm-120
  identifiers:
    pci:
      - vendorId: "10de"
        deviceId: ${VERIFIED_PCI_DEVICE_ID}
        subsystemVendorId: ${OPTIONAL_SUBSYSTEM_VENDOR_ID}
        subsystemDeviceId: ${OPTIONAL_SUBSYSTEM_DEVICE_ID}
  observedNames:
    nvidia:
      - NVIDIA RTX PRO 6000 Blackwell Workstation Edition
  externalIds:
    huggingface:
      type: GPU
      vendor: NVIDIA
      model: RTX PRO 6000 WS
```

The unresolved placeholders above are intentional: PCI IDs must be measured or taken
from an authoritative source before publication.

### Product split rule

Create distinct product IDs when at least one of these can materially affect whether a
profile runs or what benchmark result should be expected:

- compute architecture or enabled feature set;
- physical memory capacity or memory model;
- form factor/interface with a materially different power or bandwidth envelope;
- workstation, server, laptop/mobile, Max-Q, integrated, or partitioned variant;
- firmware-disabled features or export-market variants; or
- topology intrinsic to the sold product, such as a coupled module.

Do not split merely for board-partner cooling, cosmetic design, or factory clock unless
the profile explicitly qualifies and depends on that difference. Such facts belong in
tested-system evidence.

Including memory in the product ID is deliberate. An A100 40 GB and A100 80 GB are not
interchangeable for model admission. The structured memory field remains authoritative;
the suffix makes catalog browsing and debugging unambiguous.

### Minimal normative product fields

Keep only these fields mandatory:

- `metadata.name`: stable namespaced product ID;
- `kind`;
- `vendor`;
- `productName`;
- memory model and capacity when memory is part of the product; and
- at least one resolvable identifier or explicitly documented manual mapping.

Architecture, observed-name aliases, PCI/subsystem IDs, external IDs, form factor, and
product family are optional enrichment. TFLOPS, MSRP, power, year, imagery, and
popularity are presentation metadata and should not enter compatibility decisions.

## Proposed profile selector

For the normal exact-product case, the deployment profile needs only:

```yaml
hardware:
  accelerators:
    product: nvidia-rtx-pro-6000-blackwell-workstation-edition-96gb
    count: 1
    minimumMemoryBytes: 57982058496
```

`minimumMemoryBytes` describes the configuration's measured/admitted allocation need;
the product's physical capacity remains in the product catalog. Repeating vendor,
architecture, compute capability, power, and all aliases here creates inconsistency
without improving specificity.

Optional constraints are added only when they affect this deployment:

```yaml
hardware:
  accelerators:
    product: nvidia-h100-sxm-80gb
    count: 8
    topology:
      peerAccess: required
      interconnect: nvlink
    partition:
      mode: full-device
  host:
    architecture: amd64
    minimumMemoryBytes: 274877906944
```

A capability-based fallback may be useful for an explicitly unqualified generic profile:

```yaml
hardware:
  accelerators:
    vendor: nvidia
    architecture: sm-120
    count: 1
    minimumMemoryBytes: 34359738368
  compatibilityClaim: inferred
```

An exact-product tested profile must not be broadened to every `sm-120` GPU merely
because the engine can probably start there. Publish a separate inferred profile or add
new tested products to an explicit accepted-product list.

## Matching pipeline

```text
provider observations
    ↓
normalized observation (raw values retained)
    ↓
product resolver + versioned hardware product catalog
    ↓
resolved product ID and resolution confidence
    ↓
profile selector evaluation
    ↓
match result: tested | compatible | inferred | no-match | indeterminate
```

### Resolution precedence

1. Vendor/device/subsystem IDs that uniquely identify a product variant.
2. Vendor API product identifiers or part numbers.
3. Exact observed-name alias plus observed memory capacity.
4. System SKU plus integrated-device name and unified memory for SoCs/appliances.
5. Manual mapping approved for a known inference-node product.
6. Architecture/capability inference, which can never produce `tested` by itself.

Conflicting evidence produces `indeterminate`, not a best-effort match. The result must
retain the complete actionable mismatch, for example:

```text
Observed NVIDIA device name matched RTX PRO 6000 Blackwell Workstation Edition, but
its 96 GiB memory and PCI device ID 10de:xxxx did not match any verified identifier in
hardware catalog revision sha256:...; profile admission is indeterminate.
```

### Match levels

- **tested:** the node resolves to the same product variant as a profile tested system,
  and all required material conditions match.
- **compatible:** the product is explicitly listed by the publisher but this exact
  tested-system environment was not used for the attached measurement.
- **inferred:** only capability predicates match.
- **no-match:** an observed fact violates a requirement.
- **indeterminate:** a required fact is missing, ambiguous, or contradictory.

Performance evidence is displayed as measured only for its tested system. A compatible
node may use the profile, but the UI must not imply that it will reproduce the exact
numbers.

## Inventory changes needed

The existing contract is structurally close. Prefer filling its intended fields before
adding many new ones.

### NVIDIA provider

- Populate PCI vendor, device, subsystem vendor, and subsystem device IDs.
- Detect full GPU versus MIG partition and populate parent/profile data.
- Stop collapsing RTX PRO 6000 Blackwell variants into one model ID.
- Treat the raw NVML product name as observed evidence; set catalog resolution
  confidence only after lookup.

### Apple provider

- Resolve the Metal device together with the system model/SKU. `Apple M4 Max` alone does
  not identify GPU core count or installed unified memory configuration.
- Keep recommended working-set size distinct from physical unified-memory capacity.
- Record Metal feature family/version where it affects runtime support.

### Future AMD/Intel providers

- AMD should report PCI identity, exact product, memory, ROCm version, and GFX target.
- Intel should report PCI identity, exact product, memory model/capacity, driver/runtime,
  and architecture capability.

### Host inventory

- Add immutable host memory capacity to hardware inventory rather than relying only on
  telemetry.
- Add processor topology only when a profile actually needs CPU count, NUMA, or memory
  locality.
- Add accelerator peer/interconnect topology before admitting profiles that depend on
  NVLink, Infinity Fabric, or equivalent links.

## Tested-system snapshots

Do not duplicate the complete `NodeHardwareInventory` schema manually in a profile.
Capture a sanitized, immutable tested-system snapshot using the same vocabulary, then
reference it from qualification and evidence records.

A published snapshot must remove node-local identity and private data:

- inference-node ID and hostname;
- GPU UUIDs;
- PCI bus addresses;
- machine serial numbers;
- the SMBIOS product UUID and the board and chassis serials;
- the TPM endorsement key's public half;
- the machine id;
- MAC addresses;
- disk serial numbers; and
- any credentials or signed URLs.

Retain product identifiers, PCI product/subsystem IDs, capacities, topology, versions,
and relevant configuration. This lets the inference plane both match profiles and
produce benchmark evidence without maintaining two unrelated hardware models.

## Consequences

- A buyer can search by the product they recognize.
- A node can match that product from machine observations rather than a user-entered
  label.
- Product metadata is maintained once instead of copied into every profile.
- Profiles remain short while exact qualification remains possible.
- New board variants can be added without changing the profile schema.
- Hardware catalog revision and resolver behavior become part of the trust chain and
  need tests, provenance, and review.
