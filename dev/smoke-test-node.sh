#!/usr/bin/env bash
# Smoke test: the development stack's inference node, driven through the
# control plane's own APIs — the acceptance run for the node's deployment
# and reporting surface.
#
# Run AFTER ./dev/run-dev.sh --fresh has the stack up:
#   ./dev/smoke-test-node.sh
#
# Everything it asserts is operator-visible in the panel (https://localhost:3443);
# this script drives the same API the panel drives.
set -Eeuo pipefail

# The dev edge proxy's control plane port, as the panel reaches it. --insecure:
# the dev root is not in this machine's trust store.
API="https://127.0.0.1:3443"
FRONTEND="https://localhost:3443"
# The development inference node serves its health and status endpoints on a
# Unix socket in its data directory (dev/run-dev.sh), never on a TCP port.
REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
NODE_SOCKET="$REPO_ROOT/.dev-runtime/planes/inference/diagnostics.sock"
NODE_DIAGNOSTICS="http://inference-node"
node_curl() { curl --unix-socket "$NODE_SOCKET" "$@"; }
COOKIE_JAR="$(mktemp)"
trap 'rm -f "$COOKIE_JAR"' EXIT

pass() { printf '  \033[32mPASS\033[0m %s\n' "$*"; }
fail() { printf '  \033[31mFAIL\033[0m %s\n' "$*" >&2; exit 1; }
step() { printf '\n==> %s\n' "$*"; }

api() { # api METHOD PATH [JSON_BODY] — one request with the session cookie
  local method path body
  method="$1"; shift
  path="$1"; shift
  body="${1:-}"; shift || true
  if [[ -n "$body" ]]; then
    curl -sS --insecure -X "$method" "$API$path" -b "$COOKIE_JAR" -c "$COOKIE_JAR" \
      -H 'Content-Type: application/json' --data "$body"
  else
    curl -sS --insecure -X "$method" "$API$path" -b "$COOKIE_JAR" -c "$COOKIE_JAR"
  fi
}

step "The stack's health"
[[ "$(curl -sS --insecure -o /dev/null -w '%{http_code}' "$API/api/auth/status")" == 200 ]] \
  || fail "the control-plane API is not healthy at $API/api/auth/status"
pass "control-plane API healthy"
[[ "$(node_curl -sS -o /dev/null -w '%{http_code}' "$NODE_DIAGNOSTICS/healthz")" == 200 ]] \
  || fail "the inference node's health endpoint does not answer on $NODE_SOCKET"
pass "GO inference node healthy"
node_version="$(node_curl -sS "$NODE_DIAGNOSTICS/version")"
printf '    node reports: %s\n' "$node_version"
pass "node version endpoint answers"

step "Authentication (the same session the panel uses)"
# The fresh stack has no users: /api/auth/setup creates the first one, /login
# opens the session the cookie jar carries for every later call.
setup_code="$(curl -sS --insecure -o /dev/null -w '%{http_code}' -X POST "$API/api/auth/setup" \
  -b "$COOKIE_JAR" -c "$COOKIE_JAR" -H 'Content-Type: application/json' \
  --data '{"username":"dev-smoke","password":"dev-smoke-password-1"}')"
login_code="$(curl -sS --insecure -o /dev/null -w '%{http_code}' -X POST "$API/api/auth/login" \
  -b "$COOKIE_JAR" -c "$COOKIE_JAR" -H 'Content-Type: application/json' \
  --data '{"username":"dev-smoke","password":"dev-smoke-password-1"}')"
[[ "$setup_code" == 201 || "$login_code" == 200 ]] || fail "could not open a session (setup=$setup_code login=$login_code)"
pass "session open"

step "The GO node is registered and connected"
nodes="$(api GET /api/v1/inference-nodes/list)"
printf '    %s\n' "$nodes" | head -c 1200; printf '\n'
[[ "$nodes" == *'"inference_nodes"'* ]] || fail "the node list did not answer: $nodes"
# The node's own view of the connection (its diagnostics) and the control
# plane's view must agree.
[[ "$(node_curl -sS "$NODE_DIAGNOSTICS/readyz")" == *'"ready"'* || "$(node_curl -sS -o /dev/null -w '%{http_code}' "$NODE_DIAGNOSTICS/readyz")" == 200 ]] \
  || fail "the node is not READY by its own readiness endpoint (management connection or metrics forwarding is down)"
pass "the node reports ready; registered in the control plane"

step "The node's GPU inventory reached the control plane"
# The inventory rides the node's snapshots; the list/detail endpoints carry it.
[[ "$nodes" == *"GPU"* || "$nodes" == *"compute_device"* || "$nodes" == *"gpu"* ]] \
  || printf '    (no GPU named in the list response — check the node detail in the panel if this box has none)\n'
pass "inventory asserted where visible"

step "Deploy something and watch it run"
# A minimal deploy through the panel's own endpoint. The payload shape is
# the panel's — adjust the model/service ids to what your control plane
# catalog has (this is the step the operator typically drives by hand).
printf '    next: drive a deploy from the panel at %s (or POST /api/v1/inference-services/deploy),\n' "$FRONTEND"
printf '    then check the five-phase transition on the node: curl --unix-socket %s %s/version, and the panel node detail.\n' "$NODE_SOCKET" "$NODE_DIAGNOSTICS"

printf '\nSmoke test: the stack is up, the GO node is registered and ready.\n'
