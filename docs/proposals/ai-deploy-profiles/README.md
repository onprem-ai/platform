# AI deployment profiles

Status: research and proposals. The format as the control plane reads it today is
specified in the deployment catalog's [`spec/`](https://github.com/onprem-ai/deployment-catalog/tree/main/spec);
these documents keep the research and what is not built yet.

This directory investigates a portable description for a tested combination of model
artifacts, inference runtime, runtime configuration, hardware, and measured behavior.
The working name for one such description is **Inference Deployment Profile**.

The directory name is the short form `ai-deploy-profiles`, and it leaves room for text,
image, audio, embedding, and other AI inference workloads. The object itself uses the
narrower full name *Inference Deployment Profile*: “AI deployment” alone could also
mean training jobs, applications, retrieval systems, or an entire hosted service.

## Documents

- [`existing-landscape.md`](existing-landscape.md) surveys adjacent standards and
  products, identifies what each one covers, and records the remaining gap.
- [`directory-format.md`](directory-format.md) proposes the Git-native profile directory,
  marker-file discovery, reserved subdirectories, digest boundaries, repository
  scanning, and contribution workflow.
- [`deployment-rendering.md`](deployment-rendering.md) proposes a checked-in, validated
  Compose topology as the source for rendering container profiles to Docker Compose,
  Kubernetes, KServe, and the inference-node desired-state contract.
- [`hardware-identity-and-matching.md`](hardware-identity-and-matching.md) examines the
  inference plane's inventory, the supplied Hugging Face hardware taxonomy, and a
  minimal product-resolution and profile-matching design.
- [`tooling-and-repositories.md`](tooling-and-repositories.md) proposes repository
  boundaries for the specification, schemas, reference library/CLI, hardware catalog,
  Hugging Face mappings, MCP server, agent skills, community profiles, and platform
  integration.
- [`proposal.md`](proposal.md) defines the goals, conceptual model, evidence model,
  discovery behavior and open questions, and records the cold reads behind each shape
  of the format.
- [`hugging_face_hardware_verified.csv`](hugging_face_hardware_verified.csv) is the
  supplied snapshot used to assess Hugging Face's hardware taxonomy; it is research
  input, not normative profile data.

## Problem statement

Given an exact hardware target such as an NVIDIA RTX PRO 6000 Blackwell GPU, an
operator should be able to discover profiles that state:

- the exact, immutable model artifacts to acquire;
- the exact inference runtime and all behavior-affecting configuration;
- the hardware and software conditions under which the profile is supported;
- the resources and model capabilities it exposes;
- measured performance and memory behavior, with enough methodology to interpret or
  reproduce the measurements; and
- the provenance and maturity of those claims.

No broadly adopted, vendor-neutral format found in the initial research describes that
complete unit. Existing standards provide useful building blocks, so the proposal aims
to compose them rather than define another model-file or container format.
