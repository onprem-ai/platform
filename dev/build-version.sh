#!/usr/bin/env bash
# The version a source checkout reports as its own build identity.
#
# Usage: dev/build-version.sh REPOSITORY_DIRECTORY RELEASE_FILE
#
# RELEASE_FILE is the file declaring the release as a TOML `version = "<version>"`
# entry. The repository's declared release lives in VERSION.toml at its root —
# package-neutral, owned by the repository rather than any one component — so
# no caller needs to reach into a component's own metadata for it.
#
# A built artifact never needs this: the lifecycle manager compiles its release
# identity in (the StableReleaseVersion constant in internal/version/version.go) and the
# control plane reads its own from its installed distribution metadata. A
# working tree is not an artifact, so the development runner asks for this
# instead of letting the node report a release version it was not built from.
#
# Four states, all distinguishable on the Servers page:
#   tagged commit, clean tree     v3.0.0 committed -> "3.0.0"
#   tagged commit, dirty tree     -> "3.0.0-dirty"
#   untagged commit, clean tree   -> "3.0.0-716559a"   (the commit is the only thing that names it)
#   untagged commit, dirty tree   -> "3.0.0-dirty"     (uncommitted work outranks the commit)
# With no git metadata at all (a source export) the declared release version is reported unchanged.
#
# Only a release tag — `v`-prefixed, the kind VERSION.toml's comment names —
# counts as the build's version. A tag earns that role by naming a release;
# any other tag sitting on the commit (a historical marker) never becomes a
# build's version, because a version string that names a different thing is
# a lie on the Servers page.

set -Eeuo pipefail

REPOSITORY_DIRECTORY="${1:-}"
RELEASE_FILE="${2:-}"

[[ -n "$REPOSITORY_DIRECTORY" && -n "$RELEASE_FILE" ]] || {
  printf 'Usage: %s REPOSITORY_DIRECTORY RELEASE_FILE\n' "$0" >&2
  exit 2
}
[[ -f "$RELEASE_FILE" ]] || {
  printf 'Error: the release file declaring the version was not found at %s\n' "$RELEASE_FILE" >&2
  exit 1
}
release_version="$(awk -F'"' '/^version = /{ print $2; exit }' "$RELEASE_FILE")"
[[ -n "$release_version" ]] || {
  printf 'Error: no version = "<version>" entry in %s\n' "$RELEASE_FILE" >&2
  exit 1
}

if ! git -C "$REPOSITORY_DIRECTORY" rev-parse --git-dir >/dev/null 2>&1; then
  printf '%s\n' "$release_version"
  exit 0
fi

dirty_suffix=""
if [[ -n "$(git -C "$REPOSITORY_DIRECTORY" status --porcelain)" ]]; then
  dirty_suffix="-dirty"
fi

exact_tag="$(git -C "$REPOSITORY_DIRECTORY" describe --tags --exact-match --match 'v*' 2>/dev/null || true)"
if [[ -n "$exact_tag" ]]; then
  printf '%s%s\n' "${exact_tag#v}" "$dirty_suffix"
  exit 0
fi

if [[ -n "$dirty_suffix" ]]; then
  printf '%s%s\n' "$release_version" "$dirty_suffix"
else
  printf '%s-%s\n' "$release_version" "$(git -C "$REPOSITORY_DIRECTORY" rev-parse --short HEAD)"
fi
