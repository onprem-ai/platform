#!/usr/bin/env bash
# The base images of the control plane's Alpine images (the backend, the API gateway,
# the update-sidecar, the edge proxy), each pinned as `<name>:<tag>@sha256:<digest>`,
# against the image each tag names today.
#
# A build upgrades the base image's packages, so a base image that stays behind still
# gives a current image; moving the digest takes the base image's own newer content
# (a Python or nginx patch release under the same tag) and keeps the upgrade small.
# An image is taken once it was built 7 days ago or earlier (SECURITY.md,
# supply-chain policy); a younger one waits, and the output names the day it may be
# taken.
#
#   dev/base-image-digests.sh            say which digests would move
#   dev/base-image-digests.sh --update   also write them, into every file that names
#                                        the image (the development edge runs the
#                                        production edge's image)
#
# Exit status: 0 nothing to move, 1 a move is named (and written, with --update),
# 2 the check itself failed. The output is the description of the update's pull request
# (.github/workflows/base-image-digests.yml opens it).
#
# A digest that is not moved keeps building: nothing here has to run before a release.
set -euo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"
fail() { printf 'Error: %s\n' "$*" >&2; exit 2; }
command -v docker >/dev/null || fail "docker is required and is not on PATH."
command -v jq >/dev/null || fail "jq is required and is not on PATH."
update=false
case "${1:-}" in
  "") ;;
  --update) update=true ;;
  *) fail "unknown option $1 (dev/base-image-digests.sh [--update])" ;;
esac
readonly MINIMUM_AGE_DAYS=7
readonly DOCKERFILES=(
  planes/control/backend/Dockerfile
  planes/control/api-gateway/Dockerfile
  planes/control/update-sidecar/Dockerfile
  planes/control/frontend/Dockerfile
)

# The base image of each Dockerfile's last stage, the one the image runs on.
mapfile -t bases < <(for dockerfile in "${DOCKERFILES[@]}"; do
  awk '$1 == "FROM" { base = ""; for (i = 2; i <= NF; i++) if ($i !~ /^--/) { base = $i; break } } END { print base }' "$dockerfile"
done | sort -u)

moves=() waiting=()
for base in "${bases[@]}"; do
  [[ "$base" =~ ^([^@]+)@(sha256:[0-9a-f]{64})$ ]] || fail "a runtime stage is not built on an image pinned by digest (FROM $base)."
  tag="${BASH_REMATCH[1]}"
  inspected="$(docker buildx imagetools inspect "$tag" --format '{{json .}}')" ||
    fail "could not read $tag from its registry (no network, or the tag is gone)."
  digest="$(jq -r '.manifest.digest' <<<"$inspected")"
  built="$(jq -r '(.image["linux/amd64"] // .image).created' <<<"$inspected")"
  [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ && "$built" != null ]] ||
    fail "the registry's answer for $tag names no digest or no build time."
  [[ "$tag@$digest" != "$base" ]] || continue
  takeable_from="$(date -u -d "$built + $MINIMUM_AGE_DAYS days" +%s)"
  if (($(date -u +%s) >= takeable_from)); then
    moves+=("$base|$tag@$digest|${built%%T*}")
  else
    waiting+=("$tag@$digest was built on ${built%%T*} and may be taken from $(date -u -d "@$takeable_from" +%Y-%m-%d)")
  fi
done

if ((${#moves[@]} == 0)); then
  printf 'Nothing to move: every base image is the one its tag names today, or the newer one is younger than %d days.\n' "$MINIMUM_AGE_DAYS"
  ((${#waiting[@]} == 0)) || printf 'Waiting: %s.\n' "${waiting[@]}"
  exit 0
fi

printf 'Base images that move to the image their tag names today, each built %d days ago or earlier:\n\n' "$MINIMUM_AGE_DAYS"
for move in "${moves[@]}"; do
  IFS='|' read -r old new built <<<"$move"
  printf '  %s\n    -> %s (built %s)\n' "$old" "$new" "$built"
  if [[ "$update" == true ]]; then
    git grep -lF "$old" | xargs sed -i "s|$old|$new|g"
  fi
done
((${#waiting[@]} == 0)) || printf '\nWaiting: %s.\n' "${waiting[@]}"
[[ "$update" != true ]] || printf '\nWritten. Run dev/gates.sh control-plane-images and control-plane-edge, then commit.\n'
exit 1
