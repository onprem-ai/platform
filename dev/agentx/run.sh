#!/usr/bin/env bash
# One agent experience run: a fresh Claude Code agent works the operator tasks in
# tasks/ through the platform's MCP endpoint only, then answers verdict.md. Every
# request, answer and measurement is written to the run's folder.
#
# Run it as a user whose Claude Code was installed fresh for this purpose (no
# plugins, hooks, memory or CLAUDE.md of its own), from any folder:
#
#   dev/agentx/run.sh --api-key-file <file> --ca-file <root certificate> \
#     --platform-commit <commit> --out <folder>
#
# The agent gets no built-in tool (no shell, no files, no web), only the endpoint.
set -euo pipefail

HARNESS_DIRECTORY="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
CLAUDE_CODE_VERSION="2.1.346"
model="claude-opus-5-5"
endpoint="https://127.0.0.1:3443/mcp"
api_key_file=""
ca_file=""
platform_commit=""
out=""

fail() { printf 'Error: %s\n' "$*" >&2; exit 1; }
while [[ $# -gt 0 ]]; do
  case "$1" in
    --model) model="$2"; shift 2 ;;
    --endpoint) endpoint="$2"; shift 2 ;;
    --api-key-file) api_key_file="$2"; shift 2 ;;
    --ca-file) ca_file="$2"; shift 2 ;;
    --platform-commit) platform_commit="$2"; shift 2 ;;
    --out) out="$2"; shift 2 ;;
    *) fail "unknown argument: $1" ;;
  esac
done
[[ -r "$api_key_file" ]] || fail "--api-key-file names no readable file: the control plane API key the agent uses"
[[ -r "$ca_file" ]] || fail "--ca-file names no readable file: the control plane's root certificate"
[[ -n "$platform_commit" ]] || fail "--platform-commit is required: the commit the control plane runs"
[[ -n "$out" ]] || fail "--out is required: the folder this run writes"

claude_version="$(claude --version | awk '{print $1}')"
[[ "$claude_version" == "$CLAUDE_CODE_VERSION" ]] ||
  fail "Claude Code is $claude_version; this protocol pins $CLAUDE_CODE_VERSION (curl -fsSL https://claude.ai/install.sh | bash -s $CLAUDE_CODE_VERSION)"

mkdir -p "$out"
out="$(cd -- "$out" && pwd)"
export PLATFORM_MCP_API_KEY="$(<"$api_key_file")"
export NODE_EXTRA_CA_CERTS="$ca_file"
export DISABLE_AUTOUPDATER=1

# The endpoint, as the agent's MCP client reads it. The key stays in the environment,
# so this file holds no secret and is published with the run.
cat >"$out/mcp-config.json" <<JSON
{"mcpServers": {"platform": {"type": "http", "url": "$endpoint",
  "headers": {"Authorization": "Bearer \${PLATFORM_MCP_API_KEY}"}}}}
JSON

# The platform's own answer to initialize: its name and version, for the record.
curl -sS --cacert "$ca_file" "$endpoint" \
  -H "Authorization: Bearer $PLATFORM_MCP_API_KEY" -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"agentx-run","version":"1"}}}' \
  >"$out/initialize.json"

session_id="$(python3 -c 'import uuid; print(uuid.uuid4())')"
started_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
workspace="$(mktemp -d)"
cp "$HARNESS_DIRECTORY/verdict.md" "$out/verdict-question.md"
mkdir -p "$out/tasks"
cp "$HARNESS_DIRECTORY"/tasks/*.md "$out/tasks/"

agent() {
  # One turn of the same session, in an empty folder, with the endpoint as its only tool.
  (cd "$workspace" && claude -p "$@" \
    --model "$model" \
    --setting-sources "" \
    --strict-mcp-config --mcp-config "$out/mcp-config.json" \
    --tools "" --allowedTools "mcp__platform" \
    --disable-slash-commands \
    --output-format stream-json --verbose)
}

first=1
for task in "$HARNESS_DIRECTORY"/tasks/*.md; do
  name="$(basename "$task" .md)"
  if ((first)); then
    agent --session-id "$session_id" "$(<"$task")" >"$out/$name.jsonl"
    first=0
  else
    agent --resume "$session_id" "$(<"$task")" >"$out/$name.jsonl"
  fi
done
agent --resume "$session_id" "$(<"$HARNESS_DIRECTORY/verdict.md")" >"$out/verdict.jsonl"

cat >"$out/run.json" <<JSON
{"started_at": "$started_at", "finished_at": "$(date -u +%Y-%m-%dT%H:%M:%SZ)",
 "model": "$model", "claude_code_version": "$claude_version",
 "platform_commit": "$platform_commit", "endpoint": "$endpoint",
 "session_id": "$session_id"}
JSON
rm -rf "$workspace"
python3 "$HARNESS_DIRECTORY/measure.py" "$out"
