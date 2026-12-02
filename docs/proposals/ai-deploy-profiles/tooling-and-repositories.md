# Tooling and repository boundaries

Status: design draft, 2026-09-06.

## Recommendation

Create a separate, public repository for the specification and its reference tooling.
Keep community-authored deployment profiles in one or more separate profile repositories.
Keep product-specific integration code in the consuming product repository.

The boundaries should be:

```text
onprem-ai/ai-deploy-profiles-spec       specification and reference tooling
onprem-ai/awesome-ai-deploy-profiles   curated community profile collection
platform                               control-plane and inference-plane integration
third-party profile repositories       independently published by anyone
```

These repository names are selected. They are deliberately self-explanatory when seen in
a GitHub URL, dependency reference, or search result. The specification repository uses
singular `spec` because it defines one format while containing multiple schemas and
tools. The `awesome-` prefix identifies the profile repository as a curated,
community-driven collection; its description must make clear that it contains actual
profile directories, not merely a list of links.

## Why the specification and tooling deserve their own repository

The format is intended to be usable without this platform. Keeping its contracts in this
product repository would make the format appear product-private and would force external
contributors to navigate unrelated control-plane and inference-plane code.

A dedicated repository provides:

- a neutral, small contribution surface;
- independently versioned schemas and releases;
- one canonical hardware product catalog;
- reusable validation and discovery tools;
- a natural home for an official MCP server and agent skills;
- CI that profile repositories can consume without installing the platform;
- generated bindings and documentation; and
- a place for interoperability work with Hugging Face, ModelPack, KServe, inference
  engines, and hardware vendors.

The specification and its reference implementation should share one repository initially.
Splitting every tool into a separate repository too early would increase release and
contribution overhead without establishing a real ownership boundary.

## Proposed `onprem-ai/ai-deploy-profiles-spec` repository

```text
ai-deploy-profiles-spec/
├── README.md
├── LICENSE
├── spec/
│   ├── profile-directory.md
│   ├── profile-schema.md
│   ├── benchmark-schema.md
│   ├── hardware-products.md
│   └── versions/
├── schemas/
│   ├── v1/
│   │   ├── ai-deploy.schema.json
│   │   ├── benchmark.schema.json
│   │   ├── hardware-product.schema.json
│   │   └── tested-system.schema.json
│   └── catalog.json
├── hardware/
│   ├── products/
│   │   ├── nvidia.yaml
│   │   ├── amd.yaml
│   │   ├── intel.yaml
│   │   └── apple.yaml
│   ├── aliases/
│   │   ├── nvidia-nvml.yaml
│   │   ├── pci.yaml
│   │   └── apple-system-profiler.yaml
│   ├── external-mappings/
│   │   └── huggingface.yaml
│   └── generated/
│       └── huggingface-hardware-map.json
├── src/
│   └── ai_deploy/
│       ├── models/
│       ├── discovery/
│       ├── validation/
│       ├── hardware/
│       ├── indexing/
│       └── redaction/
├── cli/
├── mcp/
├── skills/
│   ├── author-profile/
│   ├── investigate-hardware/
│   ├── record-benchmark/
│   └── review-profile/
├── examples/
├── tests/
└── .github/
    └── workflows/
```

This is a conceptual layout, not a requirement to create all directories in the first
commit.

## Normative examples and conformance fixtures

Yes: the specification repository should ship a small set of complete, distinctive
examples. They serve three purposes simultaneously:

1. teach contributors the format through realistic profiles;
2. define expected renderer behavior across materially different workload shapes; and
3. act as conformance fixtures in validator and renderer tests.

The examples are part of the specification release and must validate in CI. They are not
the growing community catalog; production/community profiles belong in
`onprem-ai/awesome-ai-deploy-profiles`.

Recommended initial set:

```text
examples/
├── text-generation-vllm/
│   ├── ai-deploy.yaml
│   ├── compose.yaml
│   └── README.md
├── document-ocr-paddleocr-vl/
│   ├── ai-deploy.yaml
│   ├── compose.yaml
│   ├── container-files/
│   ├── journal/
│   └── benchmarks/
├── audio-transcription-vllm/
│   ├── ai-deploy.yaml
│   ├── compose.yaml
│   └── benchmarks/
├── image-generation-flux/
│   ├── ai-deploy.yaml
│   ├── compose.yaml
│   ├── runtime/
│   └── benchmarks/
├── audio-video-generation-ltx/
│   ├── ai-deploy.yaml
│   ├── compose.yaml
│   ├── runtime/
│   └── benchmarks/
└── direct-process-llama-cpp/
    ├── ai-deploy.yaml
    └── README.md
```

The minimum useful release should contain the first four plus the direct-process example.
Lightricks LTX is audio/video generation rather than image generation, so FLUX should
cover text-to-image and LTX should be an additional generative-media example. If the LTX
configuration has not been successfully qualified on its declared hardware, include it
later as an explicit `unsupported`/negative fixture or target hardware on which it has
actually passed; do not present a hypothetical deployment as a successful example.

### Coverage matrix

| Example | What it proves |
| --- | --- |
| Simple vLLM text generation | One image, external weights, OpenAI API, context configurations, GPU memory, ordinary health check |
| PaddleOCR-VL | Two containers, two runtime roles, shared GPU, private endpoint, startup ordering, shared memory, cross-service failure coupling, custom non-OpenAI API |
| Audio transcription | Multipart input, audio dependencies, non-token performance metrics such as real-time factor, language options |
| FLUX image generation | Custom API/runtime image, multiple model components, generated binary output, resolution/steps configurations, long request timeout |
| Lightricks LTX audio/video | Multiple model artifacts, synchronized binary outputs, long-running generation, large memory envelope, unsupported/failed qualification when applicable |
| llama.cpp direct process | Non-container execution branch and GGUF artifact handling |

Every example should be complete enough to validate and render. Avoid fake digests and
`${PLACEHOLDER}` values in normative examples. Where redistributable public artifacts are
too large or gated, use real immutable references while CI performs schema/render tests
without downloading or executing them.

Each example README should state:

- why the example exists and which specification features it covers;
- whether it is illustrative, render-verified, or execution-verified;
- the hardware product on which it was tested, if any;
- commands to validate and render it; and
- known limitations.

CI should maintain a feature-coverage assertion so a schema or renderer feature is not
accepted without at least one example exercising it. Snapshot tests should render each
container example to Compose and Kubernetes; KServe snapshots apply only to examples
whose topology and API fit KServe.

## What belongs in the tooling repository

### Normative specification

- recognized marker filenames;
- directory semantics;
- profile, benchmark, tested-system, and hardware-product schemas;
- identity and matching rules;
- enum and unit vocabularies;
- versioning and compatibility policy;
- required validation and error behavior; and
- security rules for scanning untrusted repositories.

Normative text and schemas must be released together. A schema URL must be immutable per
released version.

### Strict domain models and generated JSON Schema

Use strict Pydantic `BaseModel` classes as the reference models and generate JSON Schema
from them. The generated JSON Schema is committed and checked in CI so editors and tools
do not need Python to validate documents.

There should be one validation behavior, not hand-maintained Python and JSON Schema
interpretations that drift apart. Unknown fields are rejected. Validation errors retain
the complete actionable path and reason while secrets are redacted.

### Reference CLI

A small async-first CLI can expose commands such as:

```text
ai-deploy discover <repo-or-directory>
ai-deploy validate <profile-directory>
ai-deploy inspect <profile-directory>
ai-deploy hardware resolve <inventory.json>
ai-deploy hardware lookup --huggingface GPU NVIDIA "RTX 4090" --memory 24
ai-deploy benchmark validate <benchmark-directory>
ai-deploy index build <repo-or-directory>
```

The CLI is a thin adapter over one reusable library implementation. Product integrations,
the MCP server, and agent skills should call the same library rather than reimplementing
validation and matching.

### Official MCP server

The MCP server should provide bounded read/authoring operations over the same library:

- discover profile directories;
- validate a profile and return complete field-level errors;
- look up and resolve hardware products;
- map a Hugging Face hardware selection to canonical products;
- find profiles for a hardware product;
- explain why a node inventory does or does not match a profile;
- create a profile skeleton; and
- validate benchmark metadata.

It must not execute repository Dockerfiles, scripts, benchmark commands, or inference
workloads. Execution remains an explicit local CLI or platform operation with a separate
trust boundary.

### Official agent skills

Skills belong alongside the spec because their prompts and workflows depend on its exact
vocabulary and schema version. Useful initial skills are:

- author a new profile;
- port an existing model launch recipe;
- investigate and resolve a new hardware product;
- keep an optimization journal;
- convert benchmark output into `benchmark.yaml`; and
- review a contribution for reproducibility and secret leakage.

Skills are guidance, not an alternative schema. Generated content must pass the same
validator as human-authored content.

### Hardware product catalog and resolver

The hardware catalog is a versioned data registry in the tooling repository. Avoid
encoding individual products as language enums. Product lists evolve too quickly, and an
enum release would force every consumer to upgrade merely to recognize a new GPU.

Use:

- enums for closed semantic vocabularies such as compute-device kind, memory model,
  match level, and identity confidence;
- stable strings for hardware product IDs; and
- schema-validated catalog data for products, aliases, and external mappings.

Consumers may generate language constants or completion lists from a pinned catalog
release, but unknown future product IDs remain syntactically valid strings. Whether they
are trusted or resolvable is a catalog-validation decision.

## Hardware catalog versioning

The profile schema and hardware catalog have different release cadences. A new product
should not require a new profile schema version.

Publish the hardware catalog independently with:

- a semantic catalog release or immutable Git commit;
- a machine-readable catalog digest;
- provenance for each product and alias;
- added/deprecated/replaced product metadata; and
- deterministic generated indexes.

Profiles reference stable product IDs. An importer records which hardware catalog version
resolved those IDs and node observations. Product IDs are never silently repointed to a
different commercial variant. Corrections that change identity create a new ID and a
replacement relationship; spelling or metadata corrections can update the existing
entry.

The product catalog is reference data. It is not copied into every profile, and a profile
repository does not need to vendor it unless operating offline.

## Hugging Face mapping

### Mapping key

Hugging Face represents owned hardware with:

```json
{
  "sku": ["GPU", "NVIDIA", "RTX 4090"],
  "mem": 24,
  "num": 2
}
```

The mapping key must include all four relevant values:

```text
(type, vendor, model, selected memory)
```

`num` is topology/count owned by the user and maps to the profile's accelerator count;
it is not part of one product's identity.

The selected memory is required because one Hugging Face model entry can list several
memory configurations. Mapping only `GPU/NVIDIA/A100` would incorrectly merge 40 GB and
80 GB products.

### Mapping cardinality

The relationship is not always one-to-one:

- one Hugging Face selection can be too broad and map to several candidate product
  variants;
- multiple Hugging Face names can map to one canonical product;
- a canonical product may have no Hugging Face entry yet; and
- a Hugging Face family entry may be insufficient for qualified matching.

Each mapping therefore has a status:

```text
exact | compatible-family | ambiguous | unsupported
```

Only `exact` mappings may automatically select product-qualified profiles. An ambiguous
mapping presents choices or requests more information; it never guesses.

### Mapping record

```yaml
- huggingface:
    type: GPU
    vendor: NVIDIA
    model: RTX PRO 6000 WS
    memoryGiB: 96
  products:
    - nvidia-rtx-pro-6000-blackwell
  status: exact
  source:
    url: https://github.com/huggingface/huggingface.js/...
    revision: ${PINNED_HUGGINGFACE_REVISION}
  verifiedAt: ${VERIFICATION_DATE}
```

The upstream revision matters because Hugging Face's list changes. The generated mapping
file must be reproducible from a pinned upstream snapshot plus reviewed local mapping
data.

### Making profiles discoverable to Hugging Face users

The tooling can immediately support queries such as:

```text
ai-deploy hardware lookup \
  --huggingface GPU NVIDIA "RTX PRO 6000 WS" --memory 96
```

A public index can expose the same mapping through an API or static generated dataset:

```text
Hugging Face hardware selection
    → canonical hardware product ID(s)
    → deployment profiles whose count and memory requirements fit
```

For a user's `hardwareItems`, the index evaluates each item independently and checks its
`num` against profile count. Results retain their claim level:

- tested on this exact canonical product;
- explicitly compatible with this product; or
- inferred to fit from architecture/memory.

This enables a Hugging Face user to find profiles without requiring Hugging Face to adopt
our internal IDs. Useful integration surfaces include:

- a static dataset on the Hugging Face Hub containing the generated profile index;
- a Hugging Face Space that accepts or reads `hardwareItems` and lists matching profiles;
- profile README badges/links for mapped hardware;
- an API endpoint consumed by browser extensions or partner UIs; and
- eventually an upstream contribution if Hugging Face wants to expose external deployment
  profiles.

Do not make upstream Hugging Face integration a prerequisite for the format. The mapping
and public index provide immediate interoperability; first-party UI integration can come
later.

## Profile repositories

The curated `onprem-ai/awesome-ai-deploy-profiles` repository should contain actual
profile directories, review policy, and contribution CI—not the authoritative schema
implementation or hardware catalog. It pins a released validator and hardware catalog
version from `onprem-ai/ai-deploy-profiles-spec`.

Separating it from tooling is useful because:

- profile additions are frequent and content-heavy;
- runtime Dockerfiles and benchmark reports have a different security/review profile;
- schema releases should not be coupled to every new model recipe;
- organizations can publish independent profile repositories; and
- the curated repository can apply stricter acceptance criteria than the open format.

There should be no requirement that a profile live in the curated repository. Any Git
repository with recognized profile directories is importable subject to trust policy.

## Product integration boundary

This platform repository should retain only:

- an adapter around a pinned `onprem-ai/ai-deploy-profiles-spec` library/CLI release;
- durable repository subscription and import jobs;
- PostgreSQL index models and migrations;
- profile-to-desired-state rendering;
- matching against inference-node inventory;
- control-plane APIs and Socket.IO updates; and
- platform-specific policy and trust configuration.

Do not fork schema models, hardware mappings, or resolver logic here. If the platform
needs a format change, change and release `onprem-ai/ai-deploy-profiles-spec`, then update
the pinned dependency.

The control plane imports remote repositories asynchronously. PostgreSQL remains
authoritative for imported metadata and job state; local checkouts are scratch and can be
discarded. The complete sanitized reason for clone, parse, validation, mapping, and index
failures is persisted and exposed.

## Trust and supply-chain boundaries

A repository being on GitHub does not make it trusted. Track independently:

- source repository and immutable commit;
- profile publisher;
- signature/attestation status;
- hardware mapping/catalog revision;
- validation status;
- reproduction/qualification status; and
- local operator trust policy.

The indexer never executes repository content. Build, conformance, and benchmark
execution use separately authorized isolated jobs. Credentials and signed URLs are
redacted from errors, journals, generated reports, and durable state.

## Initial extraction sequence

Do not move code before the format reaches a useful draft. A practical sequence is:

1. Finish two or three representative profile directories in this proposal area.
2. Define strict profile, benchmark, hardware-product, and mapping models here.
3. Exercise mapping against real inference-node inventories and the supplied Hugging Face
   snapshot.
4. Create `onprem-ai/ai-deploy-profiles-spec` and move the normative documents, models,
   schemas, catalog seed, CLI, and tests together.
5. Create `onprem-ai/awesome-ai-deploy-profiles` only when at least a few profiles
   validate under the extracted tool.
6. Add MCP and skills after the validator and vocabulary stabilize enough that they will
   not teach obsolete fields.
7. Integrate this platform through the released library rather than copying the extracted
   implementation back.

## Open decisions

1. Language/package name and release channels for the reference library and CLI.
2. Whether the public profile index is generated in
   `onprem-ai/awesome-ai-deploy-profiles`, a dedicated index service, or both.
3. Hardware catalog governance and the evidence required to approve an exact mapping.
4. Offline distribution format for schemas and the hardware catalog.
5. Whether benchmark/conformance schemas belong in the first repository release or a
   later version.
