#!/usr/bin/env bash
# Install the pinned trivy for this runner's architecture into <directory> and
# print the binary's path. The tarball is verified against the SHA-256 its
# publisher lists for it (trivy_0.75.0_checksums.txt, published 2026-10-01, past
# the supply-chain rule's waiting time; SECURITY.md) before it is unpacked. A
# binary already in <directory> (a cache hit keyed on this version) is used as
# it is: the cache key names exactly this pinned version.
#
# Usage: release/install-trivy.sh <directory>
set -euo pipefail

version=0.75.0
directory="$1"
case "$(uname -m)" in
  x86_64) asset=Linux-64bit sha256=c6e65abddb348e25f10549df887045629cf28cc72453cd1c63acb717316b3f3f ;;
  aarch64) asset=Linux-ARM64 sha256=a1ee9f6ffb7d112b64ff726a2a0717c21175c1114361391f4a132956751a13b3 ;;
  *)
    echo "::error::no pinned trivy for the $(uname -m) architecture." >&2
    exit 1
    ;;
esac
if [[ ! -x "$directory/trivy" ]]; then
  mkdir -p "$directory"
  archive="$directory/trivy.tar.gz"
  curl -fsSL -o "$archive" \
    "https://github.com/aquasecurity/trivy/releases/download/v$version/trivy_${version}_$asset.tar.gz"
  echo "$sha256  $archive" | sha256sum -c - >&2
  tar -xzf "$archive" -C "$directory" trivy
  rm -f "$archive"
fi
echo "$directory/trivy"
