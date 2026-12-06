#!/usr/bin/env bash
# The gate for the frozen update files (docs/architecture/updates.md, "The frozen files"):
# release/update-paths.json and release/update-steps.json are the record of
# what is published on the release server for control planes up to 5.7.0, and
# they never change. From 5.7.1 on the release server's update API decides
# every update; a rule goes there, never into these files.
#
#   ./test-frozen-update-files.sh
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
status=0
while read -r expected name; do
  actual="$(sha256sum "$SCRIPT_DIR/$name" | cut -d' ' -f1)"
  if [[ "$actual" != "$expected" ]]; then
    printf 'not ok: release/%s changed (sha256 %s, frozen as %s). It is frozen as published: a new update rule belongs in the release server'"'"'s update API (license-server), never in this file.\n' "$name" "$actual" "$expected"
    status=1
  fi
done <<'FROZEN'
ee62c21ff661e9b9439ac14e63bafb78774a5a184113257d1351050c9d12f368 update-paths.json
5bcfaa8e8b961a8e48501da1b1ef39839e98a16eaca42f194a45d1b1eea69037 update-steps.json
FROZEN
[[ "$status" == 0 ]] && printf 'ok: the frozen update files are unchanged\n'
exit "$status"
