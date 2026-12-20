#!/usr/bin/env bash
# Build every control plane release image from this tree, the way the release
# builds them, and push nothing. It catches before a release what only the
# release's own build would otherwise find: a pip pin the upstream index no
# longer serves, an Alpine package that is gone, a base image that is gone, a
# Dockerfile that no longer builds. The list is release/control-plane-images.txt; the release workflow,
# the machine e2e and the compose renderer must name the same set, and this
# script fails naming each one that differs.
#
#   dev/build-control-plane-images.sh              every image
#   dev/build-control-plane-images.sh backend ...  the named components only
set -euo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"
LIST=release/control-plane-images.txt

fail() { printf 'Error: %s\n' "$*" >&2; exit 1; }
command -v docker >/dev/null || fail "docker is required and is not on PATH."
docker buildx version >/dev/null 2>&1 || fail "docker buildx is required (the release builds with it)."

mapfile -t specs < <(grep -v '^#' "$LIST" | grep -v '^$')
components=()
for spec in "${specs[@]}"; do
  components+=("${spec%%|*}")
done
sorted_components="$(printf '%s\n' "${components[@]}" | sort)"

# The other places that name the set agree with the list.
differences=()
# The renderer places this list's images and the built-once images a compose file
# runs (release/built-once-images.txt, not the on-demand ones), which only the publish
# workflow builds.
built_once_in_compose="$(release/built-once-images.sh components --in-compose)"
renderer="$(sed -n 's/^COMPONENTS=(\(.*\))$/\1/p' planes/control/deploy/render-compose.sh | tr ' ' '\n' | sort)"
[[ "$renderer" == "$(printf '%s\n%s\n' "$sorted_components" "$built_once_in_compose" | sort)" ]] ||
  differences+=("planes/control/deploy/render-compose.sh (COMPONENTS)")
# A spec in the e2e script is "component|context|Dockerfile|what decides the
# image's bytes".
named_in() { grep -oE '"[a-z-]+\|[^|"]+\|[^|"]+(\|[^|"]+)?"' "$1" | sed 's/^"\([^|]*\)|.*/\1/' | sort -u; }
# The publish workflow builds the images through release/build-image.sh, which
# reads the lists itself; what must still agree is the start check each image gets
# there (one case label per component): this list's images and the built-once
# images built from a folder of this repository.
built_once_here="$(while IFS= read -r component; do
  [[ "$(release/built-once-images.sh field "$component" source)" == this-repository ]] && printf '%s\n' "$component"
done < <(release/built-once-images.sh components))"
smoke_cases="$(grep -E '^  [a-z| -]+\) smoke=\(' release/build-image.sh | sed 's/).*//' | tr '|' '\n' | tr -d ' ' | sort -u)"
[[ "$smoke_cases" == "$(printf '%s\n%s\n' "$sorted_components" "$built_once_here" | grep -v '^$' | sort -u)" ]] ||
  differences+=("release/build-image.sh (start checks)")
[[ "$(named_in release/e2e/run-machine-e2e.sh)" == "$sorted_components" ]] || differences+=(release/e2e/run-machine-e2e.sh)
if ((${#differences[@]})); then
  printf 'Error: these name another set of control plane images than %s:\n' "$LIST" >&2
  printf '  - %s\n' "${differences[@]}" >&2
  exit 1
fi

wanted=("$@")
built=0
for spec in "${specs[@]}"; do
  IFS='|' read -r component context dockerfile _ <<<"$spec"
  if ((${#wanted[@]})) && [[ ! " ${wanted[*]} " == *" $component "* ]]; then continue; fi
  printf '==> %s\n' "$component"
  log="$(mktemp)"
  if ! docker buildx build --progress=plain --provenance=false --platform linux/amd64 \
      -f "$dockerfile" -t "onprem-ai-image-check/$component:local" "$context" >"$log" 2>&1; then
    # The build's own reason, never only "exit 1": apk and pip name the
    # package they could not resolve a few lines above Docker's summary.
    grep -E 'ERROR|error:|breaks:|unable to|satisfies:|No matching distribution|Could not find' "$log" | tail -n 20 >&2 || true
    tail -n 15 "$log" >&2
    rm -f "$log"
    fail "the $component image does not build from $dockerfile (the lines above say why)."
  fi
  rm -f "$log"
  built=$((built + 1))
  # The backend image's trust: docker exec in it trusts the shared bundle the
  # writer publishes (issue #350).
  if [[ "$component" == backend ]]; then
    docker buildx build --progress=quiet --provenance=false --platform linux/amd64 --load \
      -f "$dockerfile" -t "onprem-ai-image-check/$component:local" "$context" >/dev/null ||
      fail "the backend image builds but cannot be loaded into docker for its trust check."
    planes/control/deploy/test-trusted-certificate-authorities-bundle-image.sh "onprem-ai-image-check/$component:local" ||
      fail "the backend image does not trust the shared bundle (the lines above say why)."
  fi
done
((built > 0)) || fail "no component of $LIST matches: ${wanted[*]}"
printf 'Built %d control plane image(s); every list names the same set.\n' "$built"
