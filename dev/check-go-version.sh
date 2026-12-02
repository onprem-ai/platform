#!/usr/bin/env bash
# The Go toolchain version is written in several places that must agree: every
# go.mod's go directive (CI's setup-go and dev/setup.sh read the lifecycle
# manager's), dev/setup.sh's digests, contracts/gen/generate.sh, and every
# Dockerfile's golang build image. This check fails naming each place that
# differs from the lifecycle manager's go.mod, so a toolchain update changes all
# of them or the gate stays red. It also compares this machine's installed Go
# with the pin, so an outdated toolchain is named as such before any other gate
# reports its symptoms.
#
#   dev/check-go-version.sh            the repository's places, and this machine
#   dev/check-go-version.sh --repo     the repository's places only (CI)
set -euo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

PIN_FILE=planes/inference/lifecycle-manager/go.mod
wanted="$(sed -n 's/^go \([0-9][0-9.]*\)$/\1/p' "$PIN_FILE")"
[[ -n "$wanted" ]] || { printf 'Error: %s has no "go X.Y.Z" line.\n' "$PIN_FILE" >&2; exit 1; }

problems=()
mismatch() { problems+=("$1 says Go $2, the pin ($PIN_FILE) says $wanted"); }

# Every go.mod's go directive.
while IFS= read -r file; do
  found="$(sed -n 's/^go \([0-9][0-9.]*\)$/\1/p' "$file")"
  [[ "$found" == "$wanted" ]] || mismatch "$file" "${found:-no version}"
done < <(git ls-files '*go.mod')

# dev/setup.sh's digests are for one version.
found="$(sed -n 's/^GO_SHA256_VERSION="\([^"]*\)"$/\1/p' dev/setup.sh)"
[[ "$found" == "$wanted" ]] || mismatch "dev/setup.sh (GO_SHA256_VERSION)" "${found:-no version}"

# The code generator's toolchain.
found="$(sed -n 's/^GO_VERSION="\([^"]*\)"$/\1/p' contracts/gen/generate.sh)"
[[ "$found" == "$wanted" ]] || mismatch "contracts/gen/generate.sh (GO_VERSION)" "${found:-no version}"

# Every Dockerfile's golang build image. The catalog's apps are deploy profiles'
# own images, built on the inference node for a model, not this repository's
# programs: they keep their own toolchain.
while IFS= read -r line; do
  file="${line%%:*}"
  found="$(sed -n 's/.*golang:\([0-9][0-9.]*\)-.*/\1/p' <<<"$line")"
  [[ "$found" == "$wanted" ]] || mismatch "$file (golang image)" "${found:-no version}"
done < <(git grep -n -E 'FROM[^#]*golang:[0-9]' -- '*Dockerfile*' ':!planes/control/backend/tests/fixtures/**')

if ((${#problems[@]})); then
  printf 'Error: the Go version differs between the places that name it:\n' >&2
  printf '  - %s\n' "${problems[@]}" >&2
  printf 'Change every place in one commit (the Dockerfiles with the new image digest, dev/setup.sh with the digests from https://go.dev/dl/?mode=json).\n' >&2
  exit 1
fi
printf 'Go %s in every place that names it.\n' "$wanted"

[[ "${1:-}" == --repo ]] && exit 0
installed="$(go env GOVERSION 2>/dev/null || true)"
if [[ "$installed" != "go$wanted" ]]; then
  printf 'Error: this machine runs %s, and the repository needs Go %s. Run: sudo dev/setup.sh\n' "${installed:-no Go}" "$wanted" >&2
  exit 1
fi
printf 'This machine runs Go %s.\n' "$wanted"
