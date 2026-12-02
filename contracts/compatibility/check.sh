#!/usr/bin/env bash
# The contract compatibility check: the build check of the version compatibility rule
# (docs/architecture/inference-mesh-connectivity.md, Version compatibility). Run it
# through `dev/gates.sh contracts-compatibility`.
#
# Two checks over contracts/proto:
#
# 1. Breaking changes since the last stable release. `buf breaking` compares the tree
#    with contracts/proto at the highest stable release tag (vX.Y.Z, no suffix). A
#    breaking change fails unless VERSION.toml's major version is above that tag's
#    major: a minor or patch release only adds to the contract.
#
#    The category is WIRE_JSON, chosen because it is exactly "minor releases only
#    add": it refuses what changes how the bytes or the protobuf JSON of a message are
#    read (a field removed without reserving its number AND its name, a number reused,
#    a type or label changed, an enum value removed, a field renamed), and permits what
#    neither encoding sees (renaming a message or a file, moving a message between
#    files, a deleted field whose number and name are reserved). Deleting a field whose
#    number and name are reserved is safe on the wire: an older reader skips the
#    unknown number, and the reserved name keeps it from ever meaning something else.
#    WIRE alone would also accept a deleted field whose name is free to be reused,
#    which breaks the protobuf JSON this platform writes and reads across the planes
#    (the error report package's manifest.json is an ErrorReport in the protobuf JSON
#    mapping). FILE and PACKAGE judge source compatibility of the generated code (a
#    deleted field breaks code that names it), which is not what the release promise
#    is about: the two planes ship together, so their sources always match.
#
#    A message renamed in a minor release (message-renames.txt, each line approved by a
#    human) changes neither bytes nor JSON; buf compares field types by their full name,
#    so the copy of the last stable release is compared with each listed message
#    renamed there first.
#
# 2. The part that never breaks, not even in a major release: the hello messages,
#    the connection status reports, the pin-only desired state and the software update
#    notices. Their fields are rendered from the tree (never-breaking.sh) and compared
#    with the checked-in list (never-breaking.txt); ANY difference fails, additions
#    included. How to change the list, and the approval it needs: never-breaking.sh.
#
# buf is pinned by version and by the SHA-256 of each platform's release binary, and
# provisioned into .dev-runtime/toolchains on first use, like protoc in
# contracts/gen/generate.sh. The pinned release is older than 7 days, per the
# supply-chain policy (SECURITY.md).
#
# Usage:
#   contracts/compatibility/check.sh
#   contracts/compatibility/check.sh --proto DIR --against DIR --against-major N \
#       --declared-major N --never-breaking FILE      (the fixture tests)

set -Eeuo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
HERE="$REPO_ROOT/contracts/compatibility"
TOOLCHAIN_DIR="$REPO_ROOT/.dev-runtime/toolchains"
RULE_DOCUMENT="docs/architecture/inference-mesh-connectivity.md (Version compatibility)"

# buf v1.73.0, published 2026-09-11. Each digest is the release's own sha256.txt entry
# for the bare binary of that platform.
BUF_VERSION="1.73.0"
declare -A BUF_SHA256=(
  [Linux-x86_64]="8f2986298ad08f0cc1bf999b9797b7c383adf32d7edf0f73d6f1e1a701baeac1"
  [Linux-aarch64]="902b75267db7f4391e99b7fa0756050e5354234cc0437ef50eee9c788950c7a3"
  [Darwin-x86_64]="ff78d0ebf34180ebfa81d370275851ec630fcb088bf33e213fd723d0fd7444a6"
  [Darwin-arm64]="6e6df0fef4522e4e43dfe7c341873c3f2c29ceb45a9dfa5e0bad5580b8b2022f"
)
BREAKING_CONFIG='{"version":"v1","breaking":{"use":["WIRE_JSON"]}}'

fail() { printf 'Error: %s\n' "$*" >&2; exit 1; }
log() { printf '==> %s\n' "$*" >&2; }

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  else
    shasum -a 256 "$1" | awk '{print $1}'
  fi
}

ensure_buf() {
  local buf="$TOOLCHAIN_DIR/buf/$BUF_VERSION/buf"
  local platform="$(uname -s)-$(uname -m)"
  local expected="${BUF_SHA256[$platform]:-}"
  [[ -n "$expected" ]] || fail "No pinned buf $BUF_VERSION binary exists for $platform; run this check on Linux or macOS (x86_64 or arm64)."
  if [[ -x "$buf" && "$(sha256_of "$buf")" == "$expected" ]]; then
    printf '%s\n' "$buf"
    return 0
  fi
  command -v curl >/dev/null 2>&1 || fail "curl is required to provision buf $BUF_VERSION."
  mkdir -p "$(dirname "$buf")"
  local download
  download="$(mktemp "$(dirname "$buf")/buf.download.XXXXXX")"
  log "Downloading pinned buf $BUF_VERSION for $platform"
  curl -sSL --fail --max-time 300 -o "$download" \
    "https://github.com/bufbuild/buf/releases/download/v$BUF_VERSION/buf-$platform" \
    || { rm -f "$download"; fail "Could not download buf $BUF_VERSION from https://github.com/bufbuild/buf/releases/download/v$BUF_VERSION/buf-$platform."; }
  local actual
  actual="$(sha256_of "$download")"
  if [[ "$actual" != "$expected" ]]; then
    rm -f "$download"
    fail "The downloaded buf $BUF_VERSION for $platform does not match its pinned SHA-256 (want $expected, got $actual); it was not installed."
  fi
  chmod +x "$download"
  mv "$download" "$buf"
  printf '%s\n' "$buf"
}

major_of_version_file() {
  local version
  version="$(awk -F'"' '/^version = /{ print $2; exit }' "$REPO_ROOT/VERSION.toml")"
  [[ "$version" =~ ^([0-9]+)\.[0-9]+\.[0-9]+$ ]] || fail "VERSION.toml declares no version X.Y.Z (read '$version')."
  printf '%s\n' "${BASH_REMATCH[1]}"
}

latest_stable_tag() {
  git -C "$REPO_ROOT" tag -l 'v[0-9]*.[0-9]*.[0-9]*' |
    { grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' || true; } |
    sort -V | tail -n 1
}

proto_dir="$REPO_ROOT/contracts/proto"
against_dir=""
against_major=""
declared_major=""
never_breaking_file="$HERE/never-breaking.txt"
# The approved renames apply to the comparison with the last stable release; a test
# names its own with --message-renames (an empty file for none).
message_renames_file=""
while (($# > 0)); do
  case "$1" in
    --proto) proto_dir="$2"; shift 2 ;;
    --against) against_dir="$2"; shift 2 ;;
    --against-major) against_major="$2"; shift 2 ;;
    --declared-major) declared_major="$2"; shift 2 ;;
    --never-breaking) never_breaking_file="$2"; shift 2 ;;
    --message-renames) message_renames_file="$2"; shift 2 ;;
    *) fail "Unknown argument: $1 (see the header of $0)." ;;
  esac
done

buf="$(ensure_buf)"
command -v jq >/dev/null 2>&1 || fail "jq is required to render the part of the contract that never breaks."
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT
status=0

# --- 1. Breaking changes since the last stable release ----------------------------

if [[ -z "$against_dir" ]]; then
  tag="$(latest_stable_tag)"
  declared_major="${declared_major:-$(major_of_version_file)}"
  if [[ -z "$tag" ]]; then
    log "No stable release tag (vX.Y.Z) exists in this checkout, so there is nothing to compare with. (In CI, check that the checkout fetches tags.)"
  else
    against_major="${tag#v}"; against_major="${against_major%%.*}"
    against_dir="$scratch/against"
    mkdir -p "$against_dir"
    git -C "$REPO_ROOT" archive "$tag" contracts/proto | tar -x -C "$against_dir" \
      || fail "Could not read contracts/proto at $tag."
    against_dir="$against_dir/contracts/proto"
    log "Comparing contracts/proto with $tag (major $against_major); VERSION.toml declares major $declared_major"
    message_renames_file="${message_renames_file:-$HERE/message-renames.txt}"
  fi
fi

if [[ -n "$against_dir" ]]; then
  [[ -n "$against_major" && -n "$declared_major" ]] || fail "--against needs --against-major and --declared-major."
  # Rename each approved message in a copy of the last stable release, so the
  # comparison judges everything but the name.
  if [[ -n "$message_renames_file" && -s "$message_renames_file" ]] && grep -qvE '^\s*(#|$)' "$message_renames_file"; then
    renamed_against="$scratch/against-renamed"
    rm -rf "$renamed_against"
    cp -R "$against_dir" "$renamed_against"
    while read -r old_name new_name extra; do
      [[ -z "$old_name" || "$old_name" == \#* ]] && continue
      [[ -n "$new_name" && -z "$extra" ]] || fail "$message_renames_file: a line must be '<old name> <new name>', found '$old_name $new_name $extra'."
      [[ "$old_name" =~ ^[A-Za-z_][A-Za-z0-9_]*$ && "$new_name" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] || fail "$message_renames_file: '$old_name $new_name' are not message names."
      grep -rqE "^message ${old_name} \{" "$renamed_against" || fail "$message_renames_file renames $old_name, which the last stable release does not declare."
      log "Comparing with message $old_name renamed to $new_name (approved in $message_renames_file)"
      find "$renamed_against" -name '*.proto' -exec sed -i -E "s/\b${old_name}\b/${new_name}/g" {} +
    done <"$message_renames_file"
    against_dir="$renamed_against"
  fi
  if breaking_output="$("$buf" breaking "$proto_dir" --against "$against_dir" \
      --config "$BREAKING_CONFIG" --against-config "$BREAKING_CONFIG" 2>&1)"; then
    log "No breaking change since the last stable release."
  elif ((declared_major > against_major)); then
    printf '%s\n' "$breaking_output"
    log "Breaking changes are allowed: this is major release $declared_major, after major $against_major. Its release notes say that older inference nodes need an update after the control plane is updated."
  else
    printf '%s\n' "$breaking_output"
    printf '\nThe contract changed in a way an inference node or control plane of major %s cannot read (above). A minor or patch release only adds to contracts/proto: reserve a removed field'"'"'s number and name, add a new field instead of changing one. A breaking change needs a major release (VERSION.toml). The rule: %s.\n' \
      "$against_major" "$RULE_DOCUMENT" >&2
    status=1
  fi
fi

# --- 2. The part that never breaks --------------------------------------------------

"$buf" build "$proto_dir" --config '{"version":"v1"}' -o "$scratch/image.json" \
  || fail "buf could not build $proto_dir."
"$HERE/never-breaking.sh" "$scratch/image.json" >"$scratch/never-breaking.txt"
if diff -u "$never_breaking_file" "$scratch/never-breaking.txt" >"$scratch/never-breaking.diff"; then
  log "The part of the contract that never breaks is unchanged."
else
  cat "$scratch/never-breaking.diff"
  printf '\nThe part of the contract the software update depends on changed (above): the hello messages, the connection status reports, the pin-only desired state, or the software update notices. It never changes, not even in a major release, because every older inference node must still connect, report, and take its update. Revert the change; how the list changes, with a human'"'"'s approval, is in contracts/compatibility/never-breaking.sh. The rule: %s.\n' \
    "$RULE_DOCUMENT" >&2
  status=1
fi

exit "$status"
