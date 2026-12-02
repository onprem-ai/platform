# The deploy profile format

The deploy profile format (`ai-deploy.yaml`, its directory, its compose file and its
benchmark files) is specified in the deployment catalog's `spec/` folder,
https://github.com/onprem-ai/deployment-catalog/tree/main/spec. The specification is the
source of truth for the format; the control plane is its reference implementation.

| Document | What it holds |
|---|---|
| [`format.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md) | the directory, the marker and its sections, the benchmark files, the rules every field follows, "Generic fields only", where a profile is checked, changing the format |
| [`compose-subset.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/compose-subset.md) | the compose file of a profile: what an inference node runs, ignores and refuses |
| [`versioning.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/versioning.md) | how the format changes without making a catalog's profiles unreadable, and a new version step by step |
| [`examples/model.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/examples/model.md), [`examples/hardware.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/examples/hardware.md), [`examples/runtime.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/examples/runtime.md), [`examples/api.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/examples/api.md) | each section of `ai-deploy.yaml` with examples |
| [`schemas/ai-deploy-profiles/`](https://github.com/onprem-ai/deployment-catalog/tree/main/spec/schemas/ai-deploy-profiles) | the JSON Schemas: the format's definition |

The cards of the official catalog are the complete example profiles.

## The control plane's schema copy

The control plane loads the JSON Schemas from its own copy,
[`planes/control/backend/control_plane/json_schemas/ai-deploy-profiles/`](../../../planes/control/backend/control_plane/json_schemas/ai-deploy-profiles/),
so it validates a profile without reaching the network. The copy is the published
`spec/schemas/ai-deploy-profiles/` byte for byte, every file in both directions.
[`dev/check-spec-schemas.sh`](../../../dev/check-spec-schemas.sh) compares the two trees
and names every file that differs or is missing on one side:

```sh
dev/check-spec-schemas.sh <checkout of onprem-ai/deployment-catalog>
```

CI runs it in the component tests (the `deploy-profile-spec` job) against the catalog's
`main` branch. A schema change therefore lands in the catalog's spec and in this copy
together: a new schema version is published in the spec, and the change that teaches
the control plane to read it adds the same file here.

## What stays here

- [`cold-reads.md`](cold-reads.md): the platform's record of the cold reads behind each
  shape of the format (the method is the `cold-read` skill).
- The implementation: the reading models in
  `planes/control/backend/control_plane/ai_deploy_profiles.py`, the schema validation in
  `control_plane/ai_deploy_schema.py`, the deploy profile checker
  ([`../deploy-profile-checker.md`](../deploy-profile-checker.md)), and the compose
  subset's conformance cases both planes run
  ([`contracts/deployment-plans/compose-subset-conformance.yaml`](../../../contracts/deployment-plans/compose-subset-conformance.yaml)).
- What the format may become: [`docs/proposals/ai-deploy-profiles/`](../../proposals/ai-deploy-profiles/README.md).
