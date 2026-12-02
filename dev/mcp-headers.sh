#!/usr/bin/env bash
# The MCP client header for the development stack's control plane (.mcp.json):
# the control plane API key dev/run-dev.sh writes for agents, as an Authorization
# header in the JSON object an MCP client's headers helper prints. The key never
# enters a committed file. No key yet (the stack is not running, or first setup is
# not done) is said on stderr, and the helper fails, so the client reports why
# instead of connecting without credentials.
set -euo pipefail
REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
KEY_FILE="$REPO_ROOT/.dev-runtime/tmp/control-plane-api-key"
if [[ ! -s "$KEY_FILE" ]]; then
  printf 'No control plane API key at %s: start the development stack with dev/run-dev.sh (after first setup in the browser).\n' "$KEY_FILE" >&2
  exit 1
fi
key="$(tr -d '[:space:]' <"$KEY_FILE")"
printf '{"Authorization": "Bearer %s"}\n' "$key"
