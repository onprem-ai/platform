# Deploy profile TEST FIXTURES: not the catalog

**Do not add or edit production cards here.** The deploy profiles operators deploy are
authored in the official catalog repository,
https://github.com/onprem-ai/deployment-catalog (GPU directories such as `nvidia-rtx-pro-6000-blackwell/`
at its root). The control plane reads profiles only from git catalogs; this directory
is not shipped in any image and nothing outside `tests/` reads it.

What lives here is a checked-in snapshot the backend tests run against: the checker's
sweep, the deployment plan renderer, the GPU memory rule, the import, and the tests that
name a profile. Tests reach it through `DEPLOY_PROFILE_FIXTURES` in
`tests/control_plane/catalog_test_support.py`. Change a fixture only to keep a test
meaningful, never to publish a model.

One directory under a hardware directory (e.g. `rtx6k/`) is one deploy profile, in the
Inference Deployment Profile format: `ai-deploy.yaml` + `compose.yaml` (+ `api/`,
`container-files/`, `runtime/`, `journal/`, `licenses/`). Strict models in
`control_plane/ai_deploy_profiles.py` are the reference validation.

## Container image references

Container images are declared **once**: in the profile's compose file
(`services[].image`). There is no separate list to keep in sync:
`load_deploy_profile_images()` in `control_plane/catalog.py` reads them and is the
single source of truth the download pipeline and the deploy both use (issue #379).
These conventions apply to every image declared there:

1. **Stable cards are tagged and digest-pinned.** Every image in a card with any
   `stable` hardware entry must use the client-facing
   `repository:tag@sha256:<full-digest>` form:

   ```yaml
   services:
     ocr:
       image: "onpremai/paddleocr-vl:latest-nvidia-gpu-sm120-offline@sha256:6ffc4a3f...be0c4"
   ```

   The full digest is authoritative for transfer, verification, and deployment.
   The tag is retained and published to make the image discoverable through the
   standard registry tag-list API. If no meaningful upstream tag is available,
   use `dig-<first-16-digest-hex-characters>`.

2. **Incomplete stable refs fail CI.**
   `tests/control_plane/test_catalog_sources.py` imports this catalog through the
   path production takes and guards the images `load_deploy_profile_images()`
   returns: stable cards must use the complete tag-plus-full-digest form.
   Experimental, unsupported, and deprecated cards may use tag-only or digest-only
   references while under development.
