#!/usr/bin/env bash
# Read release/built-once-images.txt: the images built once per change of their
# source (the list's header says what each field means). Every reader of the list --
# the publish workflow, the pull request check, the machine e2e test, the consistency
# check of dev/build-control-plane-images.sh -- asks this script, so the tag is
# computed in one place.
#
# Usage:
#   built-once-images.sh components [--in-compose | --on-demand]
#       the components, in the list's order; --in-compose only those a compose file
#       runs, --on-demand only those flagged on-demand
#   built-once-images.sh field <component> source|pin|dockerfile|build-arguments|flags
#   built-once-images.sh tag <component> [<repository root>]
#       the image tag: the source's id (an upstream commit, or the git tree id of a
#       folder of this repository at HEAD), then the first 12 hex of the Dockerfile's
#       SHA-256. The repository root defaults to this script's repository; the
#       machine e2e test passes the copy of the tree it builds.
set -euo pipefail

script_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
list="$script_root/release/built-once-images.txt"

lines() { grep -v '^#' "$list" | grep -v '^$'; }

# Refuse an unknown component before any command substitution reads it: an exit
# inside $(...) ends only that subshell.
require_known() {
  lines | cut -d'|' -f1 | grep -qxF -- "$1" ||
    { echo "built-once-images: $1 is not in release/built-once-images.txt" >&2; exit 2; }
}

line_of() { lines | awk -F'|' -v c="$1" '$1 == c'; }

field() {
  local component source pin dockerfile build_arguments flags
  IFS='|' read -r component source pin dockerfile build_arguments flags <<<"$(line_of "$1")"
  case "$2" in
    source) printf '%s\n' "$source" ;;
    pin) printf '%s\n' "$pin" ;;
    dockerfile) printf '%s\n' "$dockerfile" ;;
    build-arguments) printf '%s\n' "$build_arguments" ;;
    flags) printf '%s\n' "$flags" ;;
    *) echo "built-once-images: no field '$2'; the fields are source, pin, dockerfile, build-arguments, flags" >&2; exit 2 ;;
  esac
}

tag() {
  local component="$1" root="${2:-$script_root}" source pin dockerfile id
  source="$(field "$component" source)"
  pin="$(field "$component" pin)"
  dockerfile="$(field "$component" dockerfile)"
  if [[ "$source" == this-repository ]]; then
    id="$(git -C "$root" rev-parse --verify --quiet "HEAD:$pin")" ||
      { echo "built-once-images: $root has no folder $pin at HEAD, the source of $component" >&2; exit 1; }
  else
    [[ "$pin" =~ ^[0-9a-f]{40}$ ]] ||
      { echo "built-once-images: the pin of $component is '$pin', not a full commit id" >&2; exit 1; }
    id="$pin"
  fi
  printf '%s-%s\n' "$id" "$(sha256sum "$root/$dockerfile" | cut -c1-12)"
}

case "${1:-}" in
  components)
    case "${2:-}" in
      "") lines | cut -d'|' -f1 ;;
      --in-compose) lines | awk -F'|' '$6 != "on-demand" {print $1}' ;;
      --on-demand) lines | awk -F'|' '$6 == "on-demand" {print $1}' ;;
      *) echo "Usage: $0 components [--in-compose | --on-demand]" >&2; exit 2 ;;
    esac
    ;;
  field)
    (($# == 3)) || { echo "Usage: $0 field <component> <field>" >&2; exit 2; }
    require_known "$2"
    field "$2" "$3"
    ;;
  tag)
    (($# == 2 || $# == 3)) || { echo "Usage: $0 tag <component> [<repository root>]" >&2; exit 2; }
    require_known "$2"
    tag "$2" "${3:-}"
    ;;
  *)
    echo "Usage: $0 components [--in-compose | --on-demand] | field <component> <field> | tag <component> [<repository root>]" >&2
    exit 2
    ;;
esac
