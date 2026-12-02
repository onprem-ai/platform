# Inference Deployment Profile proposal

Status: the parts that are built are specified in the deployment catalog's
[`spec/`](https://github.com/onprem-ai/deployment-catalog/tree/main/spec);
this proposal keeps the goals, the research and what is not built yet.

## Summary

An **Inference Deployment Profile** describes one reproducible and qualified way to
serve immutable model artifacts with an immutable inference runtime on a precisely
described hardware and software target. It can carry measured evidence for that exact
combination.

The publication unit is a Git-friendly directory containing exactly one of
`ai-deploy.yaml`, `ai-deploy.yml`, or `ai-deploy.json`. `ai-deploy.yaml` is the preferred
default so it pairs naturally with `compose.yaml`. The marker is the minimum valid
profile; optional
reserved subdirectories contain journal notes, benchmark runs, runtime build sources,
the files the containers read, conformance checks, quality evaluations, licenses, and provenance.
See [`directory-format.md`](directory-format.md).

A profile is not a model card, container image, Kubernetes resource, benchmark suite,
or live deployment. It relates those objects.

## Terminology

- **Model artifact:** immutable weights and associated tokenizer, configuration,
  templates, adapters, or processors required by the workload.
- **Inference runtime:** the immutable executable environment that serves the model,
  normally an OCI image plus its entry point and arguments.
- **Hardware requirement:** a predicate used to decide whether a target may run the
  profile.
- **Tested system:** the concrete system on which verification or measurement ran.
- **Evidence:** a result produced by a named procedure against one immutable profile.
- **Inference Deployment Profile:** the complete relationship among the preceding
  objects.

Use *profile* only for this complete object. Resource alternatives such as 32K and 128K
context are **configurations** within a profile, not hardware profiles or model profiles.

## Goals

1. Discover deployable options by exact GPU model, GPU count, model, capability,
   precision, runtime, maturity, or measured service objective.
2. Make every behavior-affecting artifact and setting immutable or explicitly bounded.
3. Separate a tested fact from an inferred compatibility claim.
4. Make performance numbers interpretable and reproducible.
5. Remain independent of Kubernetes, KServe, Docker Compose, and this repository's
   control plane.
6. Support text generation, embeddings, reranking, vision, audio, and generative media
   without reducing every workload to token metrics.
7. Permit small human-authored YAML while defining a strict machine-validated schema.
8. Allow the profile and its evidence to be signed and distributed through OCI.

## Non-goals

- Defining a new weight serialization format.
- Defining a new container format or registry protocol.
- Replacing model cards, SBOMs, or licenses.
- Describing training jobs or arbitrary AI applications.
- Standardizing an inference API beyond declaring supported protocols and features.
- Treating unverified compatibility as measured support.
- Embedding unrestricted Kubernetes, Compose, or shell configuration as the portable
  contract.

## Identity and immutability

Two identifiers are retained:

- source revision: Git remote + commit SHA + profile root path; and
- profile digest: SHA-256 over the exact bytes of the recognized marker file.

The profile digest is computed by the importer and is not embedded in the marker. No
YAML/JSON canonicalization or recursive directory digest is required. A benchmark or qualification
record is identified by its path/ID within the source revision and records the profile
digest it measured; it does not have its own digest. Journal and benchmark additions
change the source revision but not the profile digest. A change to a file under
`container-files/` is identified by the source revision even when the main YAML remains
unchanged.

The effective experimental key is:

```text
model artifact digest(s)
× runtime artifact digest(s)
× normalized launch configuration
× hardware and software tested system
× workload and benchmark procedure
```

Human-friendly tags may move. Digests may not. A stable profile must therefore use:

- model artifact digests, or an immutable repository revision plus file digests;
- `repository:tag@sha256:digest` for every OCI image;
- versioned schema and benchmark procedure identifiers; and
- explicit defaults rather than relying on a runtime image's changing external state.

## The marker and its fields

The marker, its sections and the rules every field follows are described in
[`format.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md); the JSON Schema is the
one definition of a valid marker. Fields this proposal may still add to the header:
superseded/successor profile references, searchable labels and a profile license.

Maturity needs normative qualification criteria before interoperability claims can be
made. Until then it is author-scoped: `validated` means validated by the named
author, not universally certified.

## Model artifacts

A profile contains one or more model artifacts. This supports a main model, draft model,
adapters, multimodal projectors, or other independently acquired components.

Each artifact must declare:

- a role;
- an immutable source;
- a digest or immutable revision and file manifest;
- format and precision/quantization where meaningful;
- unpacked size;
- license expression and provenance.

Preferred source order:

1. ModelPack-compatible OCI artifact by digest;
2. another OCI model artifact by digest;
3. immutable Hugging Face revision with a bounded file manifest and hashes;
4. another content-addressed source with equivalent integrity.

A repository name and filenames without an immutable revision are insufficient for a
stable profile.

## Runtime and deployment topology

The `runtime` section, the compose file and the files the containers read are described
in [`format.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md) and
[`compose-subset.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/compose-subset.md).
Rendering the same compose file to Kubernetes, KServe and plain Docker Compose with
generated overrides is not built; [`deployment-rendering.md`](deployment-rendering.md)
proposes it.

## Hardware and software requirements

Requirements are admission predicates, not proof of testing. The `hardware` section as
it is today is in
[`examples/hardware.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/examples/hardware.md).

`product` references a versioned hardware product catalog. That catalog owns the vendor,
human name, memory configuration, architecture, machine-observable identifiers, and
aliases. Profiles must not repeat all of that reference data. Optional profile
constraints cover only material deployment requirements:

- partitioning: one NVIDIA MIG slice instead of whole GPUs, `gpu.nvidia.mig_profile`
  ([`examples/hardware.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/examples/hardware.md));
- required topology and peer interconnect;
- host CPU architecture and exceptional CPU constraints;
- minimum host RAM and storage;
- operating system family/architecture;
- minimum/maximum driver, CUDA, ROCm, or other runtime versions; and
- required runtime features.

A capability selector using vendor, architecture, and minimum memory is allowed for an
explicitly `inferred` generic profile. It must not be presented as equivalent to an
exact-product tested profile.

A portable product catalog should prefer stable machine identifiers such as PCI vendor,
device, and subsystem IDs where those distinguish variants. Marketing names remain
necessary for human discovery but must not be the only identity. Requirements may need
boolean composition for explicitly equivalent products, but the initial schema should
start with one product or a short accepted-product list rather than a general expression
language.

See [`hardware-identity-and-matching.md`](hardware-identity-and-matching.md) for the
inference-plane inventory analysis, Hugging Face taxonomy assessment, product split
rules, match levels, and required collector improvements.

## Configurations

A profile can expose bounded configuration choices whose resource and performance
consequences are known. Examples include 32K versus 128K context, latency versus
throughput tuning, or one versus four concurrent sequences.

Each configuration should define:

- stable configuration ID and description;
- argument/environment overrides;
- context or input limits;
- requested device memory, host memory, CPU, storage, and shared memory;
- parallelism and batching policy;
- default and permitted operator overrides; and
- evidence applicable to that exact configuration.

An arbitrary argument escape hatch would invalidate evidence. Any permitted override
must be typed and must say whether applying it preserves qualification, invalidates only
performance evidence, or makes the resulting deployment unqualified.

## Tested systems and qualification

The proposal deliberately separates:

- `requirements`: where the profile is allowed to run;
- `testedSystems`: exact systems observed by a test;
- `qualification`: checks performed and their outcomes; and
- `evidence`: measured values.

A tested system records the material hardware and software environment:

- exact GPU identity, count, memory, firmware, clocks/power mode where material;
- CPU, RAM, storage, and interconnect where material;
- operating system and kernel;
- driver and CUDA/ROCm versions;
- container runtime;
- runtime image digest and model artifact digest, even if also present elsewhere; and
- collection tool/version and timestamp.

Compatibility derived from architecture or memory alone must be marked `inferred`, not
`tested`.

Qualification records should cover independently:

- acquisition and integrity verification;
- successful startup/readiness;
- API conformance and advertised capabilities;
- minimum context/input envelope;
- quality or accuracy regression checks;
- stability/soak testing; and
- performance measurement.

Each result includes procedure identity/version, timestamp, outcome, complete sanitized
failure detail when unsuccessful, and a reference to full logs or attestations.

## Performance evidence

A scalar such as `tps_decode: 40` is not independently meaningful. Every measurement
must bind to:

- profile and configuration identity;
- tested-system identity;
- benchmark tool and version;
- workload kind and dataset/generator;
- warm-up and run duration/count;
- request arrival mode or target rate;
- concurrency;
- input and output distributions, not only averages;
- sampling and cache policy where relevant;
- measured metric, unit, statistic, and sample count; and
- timestamp and evidence artifact reference.

Text-generation metrics should include, where available:

- time to first token;
- inter-token latency;
- end-to-end latency;
- input, output, and total token throughput;
- requests per second;
- error rate;
- peak and steady device memory; and
- power/energy when measured.

Latency needs distribution statistics such as p50, p90, p95, and p99. Throughput must
say whether it is per replica, per device, or aggregate. Other workload kinds define
appropriate metrics—for example images/second, audio real-time factor, or embedding
requests/second.

Large raw reports should not bloat the profile. Keep normalized summary measurements in
the document and attach full result bundles as content-addressed OCI referrers or URLs
with digests.

## Discovery

A registry or catalog should index normalized fields rather than infer them from names.
Example queries include:

```text
hardware.product = "NVIDIA RTX PRO 6000 Blackwell Workstation Edition"
model.family = "gemma-4"
model.quantization = "nvfp4"
runtime.engine = "vllm"
configuration.contextLength >= 131072
qualification.level = "tested"
evidence.textGeneration.outputTokensPerSecond.p50 >= 35
```

Discovery results must preserve claim scope. A measurement from one tested system cannot
be silently attached to every system satisfying broad minimum requirements.

## Distribution and trust

The initial source form can remain YAML in Git. The distributable form should be an OCI
artifact containing the canonical profile document. OCI referrers can attach:

- signatures and publisher attestations;
- SBOMs and vulnerability reports for runtime images;
- model licenses and provenance;
- complete benchmark result bundles; and
- qualification logs.

The profile should reference external artifacts by digest even when referrers are used,
so copying it between registries does not change its semantic identity.

## Generic fields only

The rule is part of the format: [`format.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md#generic-fields-only).

## Validation rules for evidence

The rules the schema enforces today are in
[`format.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md#rules-every-field-follows).
Evidence, when it is added, follows these too:

- Reject evidence without profile configuration, tested system, procedure, and workload
  references.
- Reject successful qualification without a timestamp and procedure version.
- Preserve complete actionable validation failures while redacting credentials, bearer
  tokens, license keys, and signed URLs.

## Phased plan

The control plane parses, validates and deploys profiles today (the built-in catalog is
written in the format). What remains:

### Evidence pipeline

- Produce normalized benchmark summaries and content-addressed full reports.
- Record tested-system inventory automatically.
- Sign profile and qualification artifacts.

### Portable distribution

- Define an OCI artifact media type and canonical representation.
- Publish profiles and referrer artifacts to an OCI registry.
- Investigate alignment or contribution with ModelPack and relevant vendor profile
  ecosystems before presenting the format as an external standard.

## Repository and tooling ownership

The normative specification, strict models, generated JSON Schemas, reference validator
and CLI, hardware product catalog, Hugging Face mappings, official MCP server, and agent
skills should move together into the independent public
`onprem-ai/ai-deploy-profiles-spec` repository once the draft is exercised here. Actual
curated community profile directories should live in
`onprem-ai/awesome-ai-deploy-profiles`, while profiles remain publishable from any Git
repository. This platform should consume a pinned tooling release and retain only
import/index, desired-state rendering, and product integration code.

See [`tooling-and-repositories.md`](tooling-and-repositories.md) for the proposed layout,
hardware catalog release model, Hugging Face lookup behavior, trust boundaries, and
extraction sequence.

## The cold reads

The cold reads behind each shape of the format are in
[`cold-reads.md`](../../architecture/ai-deploy-profiles/cold-reads.md).

## Open questions

1. Should a profile cover exactly one hardware requirement set, or permit several
   equivalent tested targets?
2. Is each context/tuning configuration a child object or an independent profile?
3. Should the initial versioned hardware product catalog be maintained in this
   repository, and what review process promotes an observed alias or imported Hugging
   Face row into a trusted product mapping?
4. Which benchmark workload schema can be shared with GenAI-Perf, GuideLLM, and MLPerf
   without importing their complete submission models?
5. How are quality regressions represented for quantized or engine-compiled artifacts?
6. Should artifact acquisition remain a separate concern, or should the runtime contract
   include a standard logical mount convention?
7. What qualification criteria distinguish `validated` from `stable`?
8. Should the public API group be project-neutral before the first implementation?
