#!/usr/bin/env bash
# Build one control plane image for one architecture, check that it starts as it
# will run, and optionally push it: the step every release image goes through
# (.github/workflows/publish.yml, images-arch) and the one the pull request check
# runs on an image whose inputs changed (.github/workflows/container-images.yml).
# One script, so the release and the pull request build and check an image the
# same way.
#
# Usage: release/build-image.sh <component> <arch> <reference> [--push]
#
#   component  a name from release/control-plane-images.txt, or one built from
#              this repository in release/built-once-images.txt (its build
#              context and Dockerfile are read from that list)
#   arch       amd64 or arm64; the runner builds its own architecture
#   reference  the tag the image is loaded under (and pushed to, with --push)
#
# Environment:
#   IMAGE_VERSION  the release the image belongs to (5.9.0-rc.1); the backend
#                  and the load generators record it. Default: dev.
#   REVISION       the source revision the backend records. Default: unknown.
#   IMAGE_CACHE    the GitHub Actions layer cache: "read" takes layers from it,
#                  "write" also stores this build's layers in it, empty or unset
#                  uses no cache. The cache needs a docker-container builder and
#                  the runtime variables .github/actions/expose-actions-runtime
#                  exports. A cache can only make a build faster: a missing or
#                  evicted entry rebuilds the layer from its Dockerfile step. The
#                  one layer whose content depends on the day, the images' apk
#                  upgrade, gets the day as ALPINE_PACKAGES_DAY, so a cached
#                  layer never holds the packages of an earlier day.
#
# The image is built into the local Docker (--load), started with a command that
# touches everything it needs, and pushed only after that, so a pushed image is
# one that started.
set -euo pipefail

if (($# < 3 || $# > 4)) || { (($# == 4)) && [[ "$4" != --push ]]; }; then
  echo "Usage: $0 <component> <arch> <reference> [--push]" >&2
  exit 2
fi
component="$1" arch="$2" reference="$3" push="${4:-}"
repository_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repository_root"

# A release image (release/control-plane-images.txt), or an image built once per
# change of a folder of this repository (release/built-once-images.txt, source
# this-repository: the folder is the context). An upstream-source built-once image
# (catalog-git) needs its fetched source and is built by its caller.
spec="$(grep -v '^#' release/control-plane-images.txt | grep -v '^$' | grep "^$component|" || true)"
built_once=false
if [[ -n "$spec" ]]; then
  IFS='|' read -r _ context dockerfile _ <<<"$spec"
elif release/built-once-images.sh components | grep -qxF -- "$component" &&
  [[ "$(release/built-once-images.sh field "$component" source)" == this-repository ]]; then
  built_once=true
  context="$(release/built-once-images.sh field "$component" pin)"
  dockerfile="$(release/built-once-images.sh field "$component" dockerfile)"
else
  echo "::error::$component is neither in release/control-plane-images.txt nor built from this repository in release/built-once-images.txt." >&2
  exit 2
fi

# The backend records its provenance (the ARGs default to "unknown", so a
# release image must get the real values). A built-once image reports its own
# tag as its version (the load generators record it in every benchmark run): it
# is built once, for no particular release.
version="${IMAGE_VERSION:-dev}"
if [[ "$built_once" == true ]]; then
  version="$(release/built-once-images.sh tag "$component")"
fi
build_args=(--build-arg "ALPINE_PACKAGES_DAY=$(date -u +%F)")
case "$component" in
  backend) build_args+=(--build-arg "GIT_SHA=${REVISION:-unknown}" --build-arg "GIT_TAG=v$version") ;;
  load-generator | load-generator-ocr) build_args+=(--build-arg "VERSION=$version") ;;
esac

# One cache entry per image and architecture: the two architectures' layers
# differ, and a scope shared by two images would evict one with the other.
# mode=max keeps the intermediate stages too (the OCR checker's stage, the Go
# build stages), so an unchanged stage is not rebuilt to reach a changed one.
cache_args=()
scope="image-$component-$arch"
case "${IMAGE_CACHE:-}" in
  "") ;;
  read) cache_args=(--cache-from "type=gha,scope=$scope") ;;
  write) cache_args=(--cache-from "type=gha,scope=$scope" --cache-to "type=gha,scope=$scope,mode=max,ignore-error=true") ;;
  *)
    echo "::error::IMAGE_CACHE is '$IMAGE_CACHE'; it is read, write or empty." >&2
    exit 2
    ;;
esac

# The command each image starts with, as it will run: its own user, entrypoint
# and files. A build can succeed and still ship an image its user cannot read (a
# file mode the builder applied differently).
case "$component" in
  backend) smoke=(--entrypoint python "$reference" -c "import control_plane.initialize, control_plane.software_updates.control_plane_updates, uvicorn, sqlalchemy; import control_plane.docs_content as d; d.check_documentation_directory(d.DOCUMENTATION_DIRECTORY); assert len(d.list_docs_groups(d.DOCUMENTATION_DIRECTORY)) == len(d.PUBLISHED_GROUPS); import importlib.metadata as m; print('backend', m.version('onprem-ai-control-plane'))") ;;
  api-gateway) smoke=(--entrypoint python "$reference" -c "import api_gateway.__main__; print('api-gateway')") ;;
  update-sidecar) smoke=(--entrypoint python "$reference" -c "import ast; ast.parse(open('/app/update_sidecar.py').read()); print('update-sidecar')") ;;
  update-job) smoke=(--entrypoint /usr/local/bin/docker "$reference" compose version) ;;
  frontend) smoke=(--entrypoint sh "$reference" -c "test -r /usr/share/nginx/html/index.html && test -r /etc/nginx/nginx.conf && echo frontend") ;;
  # The Go programs' -h prints their flags and exits 2, as Go's flag package
  # does: each is accepted by a flag only it has (smoke_flag below).
  container-admission-control | inference-node-transport-endpoint | machine-address-detector | directory-preparation) smoke=("$reference" -h) ;;
  load-generator) smoke=("$reference" --list-workloads) ;;
  # The checker as the job's user runs it: every test loads, the math tests
  # through the image's own browser.
  load-generator-ocr) smoke=(--entrypoint /opt/ocr-checker/score.py "$reference" --load-only) ;;
  *)
    echo "::error::$component has no start check in release/build-image.sh; add the command that shows it starts as it will run." >&2
    exit 2
    ;;
esac
case "$component" in
  container-admission-control) smoke_flag=-policy ;;
  inference-node-transport-endpoint) smoke_flag=-certificate-directory ;;
  machine-address-detector) smoke_flag=-output-file ;;
  directory-preparation) smoke_flag=-area ;;
  *) smoke_flag="" ;;
esac

echo "Building $reference ($dockerfile, context $context)"
# --provenance=false: a plain image manifest per architecture, no attestation,
# so the index the release joins lists exactly the two images.
docker buildx build --provenance=false --platform "linux/$arch" --load \
  ${build_args[@]+"${build_args[@]}"} ${cache_args[@]+"${cache_args[@]}"} \
  -f "$dockerfile" -t "$reference" "$context"

built_arch="$(docker image inspect --format '{{.Architecture}}' "$reference")"
if [[ "$built_arch" != "$arch" ]]; then
  echo "::error::$reference was built for $built_arch, not $arch." >&2
  exit 1
fi

if ! smoke_output="$(docker run --rm "${smoke[@]}" 2>&1)"; then
  if [[ -z "$smoke_flag" ]] || ! grep -q -- "$smoke_flag" <<<"$smoke_output"; then
    echo "::error::$reference does not start as it will run: $smoke_output" >&2
    exit 1
  fi
fi
echo "$component starts: $(tail -n 1 <<<"$smoke_output")"

if [[ "$push" == --push ]]; then
  docker push "$reference"
fi
