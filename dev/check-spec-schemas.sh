#!/usr/bin/env bash
# The deploy profile format is specified in the deployment catalog's spec/
# folder (https://github.com/onprem-ai/deployment-catalog/tree/main/spec). The
# control plane loads its own copy of the format's JSON Schemas,
# planes/control/backend/control_plane/json_schemas/ai-deploy-profiles/, and
# that copy is the published schemas byte for byte. This check compares the two
# trees in both directions and fails naming every file that differs, is missing
# from the copy, or is missing from the spec.
#
#   dev/check-spec-schemas.sh <deployment catalog checkout>
#
# The argument is the root of a checkout of onprem-ai/deployment-catalog (or of
# an extract of its spec/ folder). CI checks out the catalog's main branch and
# runs this script.
set -euo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
COPY_RELATIVE=planes/control/backend/control_plane/json_schemas/ai-deploy-profiles
SPEC_RELATIVE=spec/schemas/ai-deploy-profiles

fail() { printf 'Error: %s\n' "$*" >&2; exit 1; }

usage="Usage: dev/check-spec-schemas.sh <deployment catalog checkout>
  Compares the control plane's schema copy ($COPY_RELATIVE) with the catalog's
  $SPEC_RELATIVE, byte for byte and in both directions, in the checkout as it is
  on disk (check out the catalog's main branch first). Reads only; exits 1 on any
  difference. The catalog's spec is the source of truth."
if (($# == 1)) && [[ "$1" == "--help" || "$1" == "-h" ]]; then
  printf '%s\n' "$usage"
  exit 0
fi
(($# == 1)) || fail "Name the deployment catalog checkout.
$usage"
catalog_root="$1"
spec_dir="$catalog_root/$SPEC_RELATIVE"
copy_dir="$REPO_ROOT/$COPY_RELATIVE"
[[ -d "$spec_dir" ]] || fail "$spec_dir does not exist. Pass the root of a checkout of https://github.com/onprem-ai/deployment-catalog."
[[ -d "$copy_dir" ]] || fail "$COPY_RELATIVE does not exist in this repository."

list_files() { (cd -- "$1" && find . -type f -printf '%P\n' | LC_ALL=C sort); }

problems=()
while IFS= read -r path; do
  if [[ ! -f "$copy_dir/$path" ]]; then
    problems+=("$path is in the spec, not in $COPY_RELATIVE")
  elif ! cmp -s "$spec_dir/$path" "$copy_dir/$path"; then
    problems+=("$path differs between the spec and $COPY_RELATIVE")
  fi
done < <(list_files "$spec_dir")
while IFS= read -r path; do
  [[ -f "$spec_dir/$path" ]] || problems+=("$path is in $COPY_RELATIVE, not in the spec")
done < <(list_files "$copy_dir")

if ((${#problems[@]} > 0)); then
  printf 'The control plane'"'"'s schema copy differs from the published spec (%s):\n' "$SPEC_RELATIVE" >&2
  printf '  - %s\n' "${problems[@]}" >&2
  printf 'The catalog spec is the source of truth: publish a schema change there, and copy its files into %s unchanged.\n' "$COPY_RELATIVE" >&2
  exit 1
fi
printf 'The control plane'"'"'s schema copy equals the published spec (%s files).\n' "$(list_files "$spec_dir" | wc -l)"
