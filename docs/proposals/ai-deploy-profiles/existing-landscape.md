# Existing landscape

Research performed 2026-09-06. This is a brief landscape review, not an exhaustive
standards survey.

## Finding

There is no broadly adopted, vendor-neutral descriptor for the complete qualified
combination:

```text
immutable model artifacts
+ immutable inference runtime
+ effective runtime configuration
+ exact hardware and software envelope
+ reproducible performance evidence
```

AMD AIM Profiles and NVIDIA NIM Model Profiles are the closest operational precedents,
but each belongs to one hardware vendor's ecosystem. Open specifications tend to
standardize either model packaging, workload deployment, or benchmark results—not the
relationship among all three.

## Comparison

| Format or product | Model artifacts | Runtime and launch configuration | Exact hardware | Structured performance evidence | Principal gap |
| --- | --- | --- | --- | --- | --- |
| AMD AIM Profiles | Referenced or packaged by the AIM flow | Yes | Accelerator model and count | Optimization target; published profiles are validated, but no general result schema was found | AMD-specific |
| NVIDIA NIM Model Profiles | Profile selects model files or a compiled engine | Yes | GPU type/count and memory matching | Detailed results are published separately | NVIDIA-specific; manifest and result catalog are not an open portable contract |
| Red Hat validated models | Hugging Face, ModelCar, or OCI model artifacts | Minimum vLLM and platform versions; deployment elsewhere | Supported GPU combinations and minimum VRAM | Validation and performance insights exist | Product support matrix rather than a portable profile artifact |
| CNCF ModelPack | Yes; content-addressed OCI model layers | Runtime requirements are a use case, not a complete deployment contract | No exact deployment hardware profile | No | Standardizes model packaging |
| KitOps ModelKit | Models, code, configuration, and other AI project artifacts | Arbitrary code/config can be packaged | No standardized compatibility contract | No standardized result contract | General artifact bundle |
| KServe | Model storage reference | Yes, through InferenceService and ServingRuntime | Generic resources, selectors, and affinity | No | Deployment API rather than qualification catalog |
| MLPerf Inference | Benchmark-defined model and implementation | Reproduction configuration and software system | Very detailed system description | Yes | Benchmark submission, not an ordinary deployable catalog entry |
| Hugging Face model cards | Repository files and revisions | Library metadata and prose examples | Usually prose | Evaluation results can be structured, but not serving performance tied to a deployment | Model documentation and discovery |
| Cog and BentoML | Can package or fetch artifacts | Yes | Usually generic GPU/cloud resource selection | No standard | Build and deployment packaging |
| OCI image/artifact specifications | Content-addressed blobs and relationships | Container images can hold a runtime | OS and CPU architecture only in the standard platform tuple | Referrers can attach evidence, but define no AI evidence schema | Substrate rather than AI deployment semantics |

## Closest precedents

### AMD AIM Profiles

An AIM profile is explicitly described as a self-contained inference workload
configuration answering five questions: model architecture, accelerator, engine,
container image, and optimization target. Its profile vocabulary includes model ID,
engine, accelerator type/model/count, precision, latency or throughput target, engine
arguments, and environment variables. AIM Engine exposes namespace and cluster profile
resources and resolves an AIM service to one profile.

This is the closest public structural precedent for the proposed profile. It does not,
however, establish a cross-vendor hardware identity or a portable benchmark-result
contract.

Sources:

- [AMD AIM Profiles](https://enterprise-ai.docs.amd.com/en/latest/aim-engine/concepts/profiles.html)
- [AMD AIM custom profiles](https://enterprise-ai.docs.amd.com/en/latest/aims/custom_profiles.html)
- [AMD AIM build repository](https://github.com/amd-enterprise-ai/aim-build)

### NVIDIA NIM Model Profiles

A model-specific NIM container includes a model manifest with pre-validated profiles.
A profile identifies a backend, precision, tensor-parallel degree, pipeline-parallel
degree, feature set, and hardware/memory compatibility. At startup NIM chooses one
profile and that choice determines the model files and backend launch configuration.
Hardware-specific profiles are preferred over generic profiles.

NVIDIA publishes separate benchmark tables with GPU model/count, precision, tensor
parallelism, input/output token lengths, concurrency, time to first token, inter-token
latency, and throughput. Together, the manifest and benchmark publications nearly cover
the desired object, but they are not one open, portable descriptor.

Sources:

- [NIM model profiles and selection](https://docs.nvidia.com/nim/large-language-models/latest/deployment/model-profiles-and-selection.html)
- [NIM LLM benchmark results](https://docs.nvidia.com/nim/benchmarking/llm/1.0.0/performance.html)

### Red Hat validated models

Red Hat's support matrix relates model and quantization variants, ModelCar or OCI model
artifacts, minimum vLLM and product versions, minimum VRAM, supported GPU combinations,
and validation status. Red Hat reports using GuideLLM for performance and LM Evaluation
Harness for accuracy.

This is a strong catalog and qualification precedent, but the matrix is product
metadata rather than a portable deployment profile.

Sources:

- [Validated model support matrix](https://docs.redhat.com/en/documentation/red_hat_ai/3/html/validated_models/model-support-matrix_validated-models)
- [Validated model support levels](https://docs.redhat.com/en/documentation/red_hat_ai/3/html/validated_models/about-model-support-levels_validated-models)

## Open foundations

### CNCF ModelPack

ModelPack defines OCI media types and metadata for model weights, weight configuration,
and documentation. Its stated use cases include allowing a serving platform to inspect
format and precision and identify a runtime and required resources. It is a suitable
candidate for immutable model identity and distribution, but the specification does not
define a complete hardware-qualified serving profile or benchmark evidence.

A 2026 ModelPack discussion about standardizing a runtime-oriented Modelfile further
shows that model packaging and runtime configuration remain distinct concerns.

Sources:

- [CNCF ModelPack specification](https://github.com/modelpack/model-spec/blob/main/docs/spec.md)
- [ModelPack Modelfile discussion](https://github.com/modelpack/model-spec/issues/208)

### KitOps ModelKit

ModelKit is an OCI artifact that can bundle models, datasets, code, prompts,
documentation, and configuration. Its selective, content-addressed packaging is useful,
but it intentionally permits general project content and does not standardize exact
hardware compatibility or serving benchmark records.

Source: [ModelKit specification](https://kitops.org/docs/modelkit/spec/)

### KServe

KServe separates reusable `ServingRuntime` resources from model-specific
`InferenceService` resources. It provides a useful deployment target and supports
container configuration, resources, node scheduling, and model storage references. It
does not define immutable model/runtime coupling, exact hardware qualification, or
performance evidence.

Source: [KServe ServingRuntime](https://kserve.github.io/website/docs/concepts/resources/servingruntime)

### MLPerf Inference

MLPerf defines the strongest relevant evidence and system-description conventions. A
submission records accelerators, processors, memory, interconnect, operating system,
frameworks, drivers, implementation, workload scenario, accuracy, and performance.
These conventions should inform the evidence section, but an MLPerf submission is too
heavyweight and benchmark-specific to be the deployment profile itself.

Sources:

- [MLPerf Inference submission guide](https://docs.mlcommons.org/inference/submission/)
- [MLPerf system information](https://docs.mlcommons.org/inference/system-info/)

## Other signals

A new project named [Let's Infer](https://github.com/letsinferlabs/letsinfer) describes
its release unit as an exact checkpoint, hardware capability contract, digest-pinned
runtime, measured serving configuration, and reproducible evidence. It expresses almost
the same goal, but is too new and small to treat as an established format.

Hugging Face model cards, Cog, BentoML, Ollama Modelfiles, and engine-specific
configuration files remain useful inputs. None provides exact cross-vendor hardware
qualification tied to immutable model and runtime identities and comparable serving
measurements.

## Implication for this proposal

The useful path is composition:

- OCI references and digests for immutable artifacts;
- ModelPack-compatible artifacts where available for model weights;
- SPDX expressions for licenses;
- a portable inference runtime description rather than an embedded orchestrator API;
- MLPerf-, GenAI-Perf-, and GuideLLM-inspired evidence semantics;
- OCI referrers for signatures, SBOMs, attestations, and full benchmark reports; and
- optional renderers for KServe, Docker Compose, or the inference-node desired-state
  contract.
