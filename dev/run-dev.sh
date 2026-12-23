#!/usr/bin/env bash
# Persistent, attachable development session for the control plane and inference node.
#
# Usage:
#   ./dev/run-dev.sh
#   ./dev/run-dev.sh --fresh                             (remove all data first: control-plane volumes + node data)
#   ./dev/run-dev.sh --node-replace-running
#   ./dev/run-dev.sh --inference-node-only --control-plane-gateway-address HOST[:PORT]
#   ./dev/run-dev.sh --control-plane-only
#   ./dev/run-dev.sh --status
#   ./dev/run-dev.sh --stop
#   ./dev/run-dev.sh --restart
#
# Ctrl-C stops the complete development session. Ctrl-B, then D detaches while
# leaving it running. A later invocation attaches to the same tmux session.

set -Eeuo pipefail

PROJECT_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)"
SCRIPT_PATH="$PROJECT_ROOT/dev/run-dev.sh"
CONTROL_ENV_FILE="$PROJECT_ROOT/planes/control/.env"
CONTROL_ENV_EXAMPLE="$PROJECT_ROOT/planes/control/.env.example"
CONTROL_COMPOSE_FILE="$PROJECT_ROOT/planes/control/compose.yaml"
# The Alembic revisions the init service applies. The migration watcher
# below watches exactly this directory, so nothing else can trigger a
# migration run.
MIGRATIONS_VERSIONS_DIRECTORY="$PROJECT_ROOT/planes/control/backend/migrations/versions"
LIFECYCLE_MANAGER_DIR="$PROJECT_ROOT/planes/inference/lifecycle-manager"
INFERENCE_ENV_FILE="$PROJECT_ROOT/planes/inference/.env"
DEV_RUNTIME_DIRECTORY="$PROJECT_ROOT/.dev-runtime"
# The inference node's data directory: its SQLite database and registration
# identity, downloaded model weights, error report packages, and vmagent
# state. Losing it costs a re-download and a re-registration, never a record
# anywhere else.
INFERENCE_NODE_DATA_DIRECTORY="$DEV_RUNTIME_DIRECTORY/planes/inference"
# The node listens on Unix sockets inside its data directory, and a socket
# path holds at most 107 characters on Linux (103 on macOS). A checkout in a
# deep folder (a git worktree with a long name) would exceed that, and the node
# would refuse to start. Such a checkout keeps the node data in a short
# directory under the home folder instead, named after the checkout path.
if ((${#INFERENCE_NODE_DATA_DIRECTORY} > 80)); then
  INFERENCE_NODE_DATA_DIRECTORY="$HOME/.onprem-ai-dev/$(printf '%s' "$PROJECT_ROOT" | cksum | awk '{print $1}')/inference"
fi
INFERENCE_NODE_DATABASE_PATH="$INFERENCE_NODE_DATA_DIRECTORY/inference-node.sqlite"
# The inference node's cache directory: what it may lose at any time and
# download again. A development node takes no software updates, so it stays
# nearly empty; the node still checks it can write it at start.
INFERENCE_NODE_CACHE_DIRECTORY="$DEV_RUNTIME_DIRECTORY/planes/inference-cache"
RUNTIME_DIR="$DEV_RUNTIME_DIRECTORY/run-dev"
STATUS_FILE="$RUNTIME_DIR/status.json"
SESSION_LOG="$RUNTIME_DIR/session.log"
STOP_REQUEST_FILE="$RUNTIME_DIR/stop.request"
# The developer's forward proxy for the planes, as Compose reads it: the
# release's installer writes the same two settings into the control plane's
# .env (see take_outbound_proxy_for_the_planes).
OUTBOUND_PROXY_ENV_FILE="$RUNTIME_DIR/outbound-proxy.env"
# The machine's own trust store, as Compose reads it: the folder and file name
# of the operating system's bundle (see name_the_machine_trust_store), as
# onprem-ai-ctl writes them into an installed control plane's .env.
MACHINE_TRUST_STORE_ENV_FILE="$RUNTIME_DIR/machine-trust-store.env"
# The complete output of each migration re-run the watcher below performs.
MIGRATION_RERUN_LOG="$RUNTIME_DIR/migrations-reapply.log"
PROJECT_ID="$(printf '%s' "$PROJECT_ROOT" | cksum | awk '{print $1}')"
TMUX_SESSION_NAME="platform-dev-$PROJECT_ID"
COMPOSE_PROJECT_NAME="platform-dev-$PROJECT_ID"

# The dev stack's seed of the control-plane address for inference nodes: the
# control plane adopts it into its settings row at the row's creation, and never
# reads it again. The dev layout runs the inference node natively on this host, so
# the address is loopback, and every connection the node opens reaches the dev
# edge proxy's inference port there. A deployment sets it the same way to carry a
# first-boot value into the row; afterwards the Configuration page is the one
# place it changes.
export CONTROL_PLANE_ADDRESS="127.0.0.1"

log() { printf '\n==> %s\n' "$*"; }
fail() { printf '\nError: %s\n' "$*" >&2; exit 1; }
# A wrong command line: exit 2, as every command of this repository does for a
# usage error, with the usage below the reason.
usage_error() { printf '\nError: %s Nothing was changed.\n\n' "$*" >&2; print_usage >&2; exit 2; }
require_command() {
  command -v "$1" >/dev/null 2>&1 || fail "Required command '$1' was not found in PATH. Run 'sudo dev/setup.sh' once to set up this machine ('dev/setup.sh --check' shows what is missing), then retry."
}

control_compose() {
  local -a run_env_files=() run_env_file
  for run_env_file in "$OUTBOUND_PROXY_ENV_FILE" "$MACHINE_TRUST_STORE_ENV_FILE"; do
    if [[ -f "$run_env_file" ]]; then
      run_env_files+=(--env-file "$run_env_file")
    fi
  done
  docker compose \
    --project-name "$COMPOSE_PROJECT_NAME" \
    --env-file "$CONTROL_ENV_FILE" \
    "${run_env_files[@]}" \
    -f "$CONTROL_COMPOSE_FILE" \
    "$@"
}

# Every service port the control-plane Compose project publishes on the
# host, as "label|url" pairs. compose.yaml is the source of truth for the
# bindings; the two change together. The edge proxy's two ports are the
# control plane's only ones, as in production; the browser accepts the dev
# root's certificates once it is installed (Configuration, Root CA). Printed the moment the stack starts,
# again once everything is healthy, and on --status, so learning where the
# UI answers never depends on catching a single line before the inference
# node's logs scroll it away.
CONTROL_PLANE_SERVICES=(
  'Control plane port: the UI, the control-plane API and MCP (Vite hot reload behind it)|https://localhost:3443'
  'Inference port: the inference API, and every inference node connection|https://localhost:443'
  'Identity provider for single sign-on (Dex)|http://localhost:5556'
  'Object storage, S3 API (RustFS)|http://localhost:9000'
)

print_control_plane_service_urls() {
  local entry label url width=0
  for entry in "${CONTROL_PLANE_SERVICES[@]}"; do
    label="${entry%%|*}"
    if (( ${#label} > width )); then width=${#label}; fi
  done
  for entry in "${CONTROL_PLANE_SERVICES[@]}"; do
    label="${entry%%|*}"
    url="${entry#*|}"
    printf '  %-*s  %s\n' "$width" "$label" "$url"
  done
}

print_control_plane_service_urls_with_heading() {
  printf 'Control-plane service ports:\n'
  print_control_plane_service_urls
}

# Whether this session started the control-plane Compose project (the
# `mode` the status file records), so the port map is printed only where
# those ports actually exist.
session_started_control_plane() {
  [[ "$(sed -n 's/.*"mode":"\([^"]*\)".*/\1/p' "$STATUS_FILE" 2>/dev/null || true)" == full ]]
}

tmux_session_exists() {
  tmux has-session -t "=$TMUX_SESSION_NAME" 2>/dev/null
}

configure_tmux_session() {
  # Mouse-wheel scrolling enters tmux copy mode. Keep enough history for
  # verbose dependency installation, Compose builds, and service logs.
  tmux set-option -t "$TMUX_SESSION_NAME" mouse on
  tmux set-option -w -t "$TMUX_SESSION_NAME" history-limit 50000
  # A copy of everything the pane prints. A session that dies early takes
  # its pane with it, and with it the only visible reason; the copy lets
  # the launching terminal and `--status` show what the last output was.
  # No `=` exact-match prefix here: it is session-target syntax, and
  # pipe-pane takes a pane target, where it reads as a pane name that
  # cannot exist. The bare session name resolves to its active pane, and
  # the name already carries the project id, so a prefix collision would
  # need a second checkout with the same checksum.
  local quoted_session_log
  printf -v quoted_session_log '%q' "$SESSION_LOG"
  tmux pipe-pane -o -t "$TMUX_SESSION_NAME" "cat >> $quoted_session_log"
}

# The state the status file last recorded; empty when no file exists.
recorded_current_state() {
  sed -n 's/.*"current_state":"\([^"]*\)".*/\1/p' "$STATUS_FILE" 2>/dev/null || true
}

# After an attached client returns: a detach leaves the session alive; an
# ended session means the runner failed or stopped itself, and tmux's bare
# "[exited]" carries no reason. Print the last output here, in the terminal
# the developer can still read. A graceful stop was watched by its operator
# and needs no replay.
report_ended_development_session() {
  if tmux_session_exists; then return 0; fi
  if [[ "$(recorded_current_state)" == stopped ]]; then return 0; fi
  printf '\nThe development session ended unexpectedly. Its last output:\n'
  tail -n 40 "$SESSION_LOG" 2>/dev/null || true
  printf '\nThe complete session log: %s\n' "$SESSION_LOG"
}

write_status() {
  local current_state=$1
  local detail=${2:-}
  local now tmp
  now="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  mkdir -p "$RUNTIME_DIR"
  tmp="$(mktemp "$RUNTIME_DIR/status.XXXXXX.tmp")"
  # All interpolated values except detail are generated locally. Detail is
  # kept to a controlled vocabulary so the file is always valid JSON.
  printf '{"current_state":"%s","launcher_pid":%d,"since":"%s","tmux_session_name":"%s","compose_project_name":"%s","mode":"%s"}\n' \
    "$current_state" "$$" "$now" "$TMUX_SESSION_NAME" "$COMPOSE_PROJECT_NAME" "$detail" >"$tmp"
  chmod 644 "$tmp"
  mv "$tmp" "$STATUS_FILE"
}

print_usage() {
  cat <<'EOF'
Usage:
  ./dev/run-dev.sh
  ./dev/run-dev.sh --fresh                             (remove all data first: control-plane volumes + node data)
  ./dev/run-dev.sh --node-replace-running              (the node stops a running node process it may stop, and names the exact stop command for one it may not -- an installed service under another user)
  ./dev/run-dev.sh --inference-node-only --control-plane-gateway-address HOST[:PORT]
                                                       (the control plane's gateway address the node dials; port 443 when omitted)
  ./dev/run-dev.sh --control-plane-only
  ./dev/run-dev.sh --status
  ./dev/run-dev.sh --stop
  ./dev/run-dev.sh --restart

The lifecycle manager requires the pinned Go toolchain
(planes/inference/lifecycle-manager/go.mod).

Behind a forward proxy, start it with the proxy in the environment, at an
address the containers can reach too (not 127.0.0.1):
  HTTPS_PROXY=http://192.0.2.10:3128 NO_PROXY=10.0.0.0/8 ./dev/run-dev.sh
The control plane and the inference node then connect outside the machine
through it, and trust the certificate authorities in
/etc/onprem-ai/trusted-certificate-authorities/.

While attached, Ctrl-C stops all development services. Ctrl-B, then D detaches
and leaves them running.
EOF
}

print_key_hints() {
  printf '%s\n' \
    'Keys: Mouse wheel scrolls through output; press Q to leave scroll mode.' \
    '      Ctrl-C stops the development session.' \
    '      Ctrl-B, then D detaches and leaves it running.' \
    'Reattach with: ./dev/run-dev.sh'
}

go_binary() {
  if command -v go >/dev/null 2>&1; then
    command -v go
    return 0
  fi
  # PATH (dev/setup.sh links go into /usr/local/bin) is the documented
  # place; a toolchain extracted into the workspace is the fallback.
  local provisioned="$DEV_RUNTIME_DIRECTORY/toolchains/go/bin/go"
  if [[ -x "$provisioned" ]]; then
    printf '%s\n' "$provisioned"
    return 0
  fi
  return 1
}

require_go_toolchain() {
  local go version
  if ! go="$(go_binary)"; then
    fail "The lifecycle manager requires the pinned Go toolchain (see planes/inference/lifecycle-manager/go.mod), but no 'go' command was found. Run 'sudo dev/setup.sh' once to set up this machine ('dev/setup.sh --check' shows what is missing), then retry."
  fi
  if ! version="$("$go" version 2>&1)"; then
    fail "The Go toolchain at '$go' is not usable: $version"
  fi
}

build_lifecycle_manager() {
  local go
  go="$(go_binary)" || fail "The lifecycle manager requires the pinned Go toolchain; see the earlier preflight failure for how to provide it."
  mkdir -p "$RUNTIME_DIR/lifecycle-manager" "$DEV_RUNTIME_DIRECTORY/tmp"
  (cd "$LIFECYCLE_MANAGER_DIR" && TMPDIR="$DEV_RUNTIME_DIRECTORY/tmp" "$go" build -o "$RUNTIME_DIR/lifecycle-manager/onprem-ai-node" ./cmd/onprem-ai-node) ||
    fail "Building the lifecycle manager failed; see the complete compiler output above."
}

# The container engine the dev stack uses: Docker's daemon when it answers,
# otherwise this user's rootless Podman through its Docker-compatible socket
# (the docker command line and its compose plugin drive either). DOCKER_HOST set
# by the developer is used as it is. The Podman socket is started with
# 'systemctl --user start podman.socket' when it is not running: a user service,
# no sudo.
use_rootless_podman_when_docker_is_absent() {
  [[ -z "${DOCKER_HOST:-}" ]] || return 0
  docker info >/dev/null 2>&1 && return 0
  command -v podman >/dev/null 2>&1 || return 0
  local socket="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}/podman/podman.sock"
  if [[ ! -S "$socket" ]] && command -v systemctl >/dev/null 2>&1; then
    systemctl --user start podman.socket >/dev/null 2>&1 || return 0
  fi
  [[ -S "$socket" ]] || return 0
  DOCKER_HOST="unix://$socket" docker info >/dev/null 2>&1 || return 0
  export DOCKER_HOST="unix://$socket"
  log "Docker does not answer; using rootless Podman ($DOCKER_HOST)"
}

# Docker answers, or the refusal names its real cause: a daemon that is not
# running, a user outside the docker group, and a login session that started
# before the user joined it have three different fixes.
require_docker_access() {
  local reason user
  reason="$(docker info 2>&1 >/dev/null)" && return 0
  user="$(id -un)"
  if [[ "$reason" == *"permission denied"* ]]; then
    if id -nG "$user" | tr ' ' '\n' | grep -qx docker; then
      fail "Docker refuses this shell: $user is in the docker group, but this shell started before $user joined it. Run 'newgrp docker' here and retry. For good: log out and log in again; a tmux server started before you joined keeps the old groups for every shell it opens, so end it with 'tmux kill-server' first. Docker's reason: $reason"
    fi
    fail "Docker refuses $user: $user is not in the docker group. Run 'sudo dev/setup.sh' (it adds you), log in again, then retry. Docker's reason: $reason"
  fi
  fail "Docker does not answer, and no rootless Podman socket answers either. Start the Docker daemon ('sudo systemctl enable --now docker', or Docker Desktop), or Podman's ('systemctl --user start podman.socket'), and retry. Docker's reason: $reason"
}

preflight_launcher() {
  require_command tmux
  require_command curl
  require_command lsof
  require_go_toolchain
  if [[ "$start_control_plane" == true ]]; then
    require_command docker
    use_rootless_podman_when_docker_is_absent
    require_docker_access
  fi
  # The port refusals run here, in the terminal the developer launched
  # from, before any tmux session exists: inside the session their message
  # would flash in a pane that dies before it can be read, after the
  # launcher has already claimed the session started. The inference node
  # holds no port of its own to check here: it serves its health endpoint on
  # a Unix socket in its data directory, and its own start check finds a
  # second node (--replace-running stops it or names the next step).
  if [[ "$start_control_plane" == true ]]; then
    refuse_when_published_ports_are_held_by_other_processes
    require_machine_trusted_certificate_authorities_folder
  fi
}

# compose.yaml mounts the machine's certificate authorities folder, as the
# release does. A missing bind source is created by Docker as root and refused
# by Podman, so the launcher refuses first and names the one setup step.
MACHINE_TRUSTED_CERTIFICATE_AUTHORITIES_FOLDER=/etc/onprem-ai/trusted-certificate-authorities
require_machine_trusted_certificate_authorities_folder() {
  [[ -d "$MACHINE_TRUSTED_CERTIFICATE_AUTHORITIES_FOLDER" ]] && return 0
  fail "The development control plane cannot start: the folder $MACHINE_TRUSTED_CERTIFICATE_AUTHORITIES_FOLDER does not exist.
Cause: the control plane reads this machine's own certificate authorities from it, as an installed control plane does.
Fix:   1. Run 'sudo dev/setup.sh' once; it creates the folder (empty, owned by root).
       2. Run ./dev/run-dev.sh again."
}

# The developer's forward proxy, passed into the development session: the tmux
# session starts with the tmux server's environment, not the launcher's, so
# HTTPS_PROXY and NO_PROXY would otherwise be lost. The runner then hands them
# to the planes only (take_outbound_proxy_for_the_planes). The proxy address
# must be reachable from the containers too: a machine address, not 127.0.0.1.
outbound_proxy_session_environment() {
  local name
  for name in HTTPS_PROXY https_proxy NO_PROXY no_proxy; do
    if [[ -n "${!name:-}" ]]; then
      printf '%s\0' -e "$name=${!name}"
    fi
  done
}

# The machine's trust store is the operating system's bundle of certificate
# authorities, with every one the machine's administrator added. The bundle
# writer mounts its folder read-only and trusts it beside the image's roots, as
# an installed control plane does. The first of the bundles Go's crypto/x509
# reads on Linux that is a regular file after its links (the list of
# machineTrustStoreFiles in planes/control/ctl); none on a Mac.
name_the_machine_trust_store() {
  local candidate resolved directory="" file=""
  for candidate in /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt \
      /etc/ssl/ca-bundle.pem /etc/pki/tls/cacert.pem /etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem /etc/ssl/cert.pem; do
    resolved="$(readlink -f "$candidate" 2>/dev/null || true)"
    if [[ -n "$resolved" && -f "$resolved" ]]; then
      directory="$(dirname "$resolved")"
      file="$(basename "$resolved")"
      break
    fi
  done
  if [[ -z "$file" ]]; then
    directory="$DEV_RUNTIME_DIRECTORY/no-machine-trust-store"
    mkdir -p "$directory"
  fi
  mkdir -p "$RUNTIME_DIR"
  printf "MACHINE_TRUST_STORE_DIRECTORY='%s'\nMACHINE_TRUST_STORE_FILE='%s'\n" "$directory" "$file" >"$MACHINE_TRUST_STORE_ENV_FILE"
}

# The proxy is for the planes, as the setting HTTPS_PROXY of an installed
# control plane makes it: Compose reads it from an env file for the services that connect
# outside the machine, and the inference node gets it in its environment. The
# runner's own environment drops it, so docker, go and npm keep their own
# proxy settings (Docker reads its own, as on an installed machine) and never
# send a build or an image pull through the planes' proxy.
OUTBOUND_HTTPS_PROXY=""
OUTBOUND_NO_PROXY=""
take_outbound_proxy_for_the_planes() {
  OUTBOUND_HTTPS_PROXY="${HTTPS_PROXY:-${https_proxy:-}}"
  OUTBOUND_NO_PROXY="${NO_PROXY:-${no_proxy:-}}"
  unset HTTPS_PROXY https_proxy NO_PROXY no_proxy
  if [[ "$OUTBOUND_HTTPS_PROXY$OUTBOUND_NO_PROXY" == *"'"* ]]; then
    fail "HTTPS_PROXY or NO_PROXY holds a single quote, which the control plane's env file cannot carry. Nothing was started.
Fix:   Percent-encode it in the proxy address (%27), then run ./dev/run-dev.sh again."
  fi
  mkdir -p "$RUNTIME_DIR"
  # 0600: a proxy address may hold a user name and password.
  ( umask 077
    printf "HTTPS_PROXY='%s'\nNO_PROXY='%s'\n" "$OUTBOUND_HTTPS_PROXY" "$OUTBOUND_NO_PROXY" >"$OUTBOUND_PROXY_ENV_FILE" )
}

print_status() {
  require_command tmux
  if tmux_session_exists; then
    printf 'Development session is running (tmux session: %s).\n' "$TMUX_SESSION_NAME"
    if [[ -f "$STATUS_FILE" ]]; then
      cat "$STATUS_FILE"
    else
      printf 'Status file has not been written yet; the session is still starting.\n'
    fi
    if session_started_control_plane; then
      print_control_plane_service_urls_with_heading
    fi
    return 0
  fi

  printf 'Development session is stopped.\n'
  [[ ! -f "$STATUS_FILE" ]] || cat "$STATUS_FILE"
  # A failed session leaves its reason in the session log; the status line
  # alone says only that it failed.
  if [[ "$(recorded_current_state)" == failed && -s "$SESSION_LOG" ]]; then
    printf '\nLast output before the failure:\n'
    tail -n 40 "$SESSION_LOG"
    printf '\nThe complete session log: %s\n' "$SESSION_LOG"
  fi
}

request_stop() {
  require_command tmux
  mkdir -p "$RUNTIME_DIR"
  if ! tmux_session_exists; then
    rm -f "$STOP_REQUEST_FILE"
    printf 'Development session is already stopped.\n'
    return 0
  fi

  : >"$STOP_REQUEST_FILE"
  printf 'Stop requested; waiting for graceful shutdown...\n'
  local attempt current_state
  for ((attempt = 1; attempt <= 120; attempt++)); do
    current_state="$(recorded_current_state)"
    if ! tmux_session_exists && [[ "$current_state" == stopped ]]; then
      rm -f "$STOP_REQUEST_FILE"
      printf 'Development session stopped.\n'
      return 0
    fi
    if ! tmux_session_exists && [[ "$current_state" == failed ]]; then
      fail "Development session stopped with a cleanup failure. Status: $(cat "$STATUS_FILE" 2>/dev/null || printf 'unavailable')"
    fi
    sleep 1
  done

  fail "Development session '$TMUX_SESSION_NAME' did not complete graceful shutdown within 120 seconds. Last status: $(cat "$STATUS_FILE" 2>/dev/null || printf 'unavailable')"
}

attach_existing_session() {
  configure_tmux_session
  printf 'Development session is already running; %s.\n' \
    "$([[ -t 0 ]] && printf 'attaching' || printf 'leaving it detached')"
  if [[ ! -t 0 ]]; then
    print_status
    return 0
  fi
  if session_started_control_plane; then
    print_control_plane_service_urls_with_heading
  fi
  print_key_hints
  if [[ -n "${TMUX:-}" ]]; then
    exec tmux switch-client -t "=$TMUX_SESSION_NAME"
  fi
  tmux attach-session -t "=$TMUX_SESSION_NAME"
  report_ended_development_session
}

start_tmux_session() {
  preflight_launcher

  # tmux session creation is the atomic single-owner operation. If another
  # invocation wins the race, attach to its session instead of starting twice.
  local runner_command quoted_script_path quoted_control_plane_gateway_address
  printf -v quoted_script_path '%q' "$SCRIPT_PATH"
  runner_command="$quoted_script_path --run-session"
  if [[ "$start_control_plane" != true ]]; then
    printf -v quoted_control_plane_gateway_address '%q' "$control_plane_gateway_address"
    runner_command+=" --inference-node-only --control-plane-gateway-address $quoted_control_plane_gateway_address"
  fi
  if [[ "$start_inference_node" != true ]]; then
    runner_command+=" --control-plane-only"
  fi
  if [[ "$fresh_start" == true ]]; then
    runner_command+=" --fresh"
  fi
  if [[ "$node_replace_running" == true ]]; then
    runner_command+=" --node-replace-running"
  fi

  mkdir -p "$RUNTIME_DIR"
  rm -f "$STOP_REQUEST_FILE"
  # A fresh session starts with a fresh log: the previous run's copy has
  # served its purpose (shown by report_ended_development_session or
  # --status) and must not masquerade as this run's output.
  : >"$SESSION_LOG"
  local -a session_environment=()
  mapfile -d '' -t session_environment < <(outbound_proxy_session_environment)
  if ! tmux new-session -d "${session_environment[@]}" -s "$TMUX_SESSION_NAME" -c "$PROJECT_ROOT" "$runner_command"; then
    tmux_session_exists || fail "tmux failed to create development session '$TMUX_SESSION_NAME'."
    attach_existing_session
    return
  fi
  configure_tmux_session

  printf 'Started development session %s.\n' "$TMUX_SESSION_NAME"
  if [[ ! -t 0 ]]; then
    printf 'Started detached because no TTY is available. Attach with: ./dev/run-dev.sh\n'
    return 0
  fi
  print_key_hints
  tmux attach-session -t "=$TMUX_SESSION_NAME"
  report_ended_development_session
}

terminate_process_tree() {
  local root_pid=$1 process_state attempt
  kill -TERM "$root_pid" 2>/dev/null || return 0

  for ((attempt = 1; attempt <= 40; attempt++)); do
    process_state="$(ps -p "$root_pid" -o stat= 2>/dev/null | tr -d ' ' || true)"
    if [[ -z "$process_state" || "$process_state" == Z* ]]; then
      wait "$root_pid" 2>/dev/null || true
      return 0
    fi
    sleep 0.25
  done

  kill -KILL "$root_pid" 2>/dev/null || true
  wait "$root_pid" 2>/dev/null || true
  if kill -0 "$root_pid" 2>/dev/null; then
    printf 'Error: process %s remained alive after SIGTERM and SIGKILL.\n' "$root_pid" >&2
    return 1
  fi
}

wait_for_http() {
  local url=$1 attempts=$2 attempt
  shift 2
  for ((attempt = 1; attempt <= attempts; attempt++)); do
    if curl --fail --silent --show-error --max-time 2 "$@" "$url" >/dev/null 2>&1; then
      return 0
    fi
    sleep 2
  done
  return 1
}

# The control plane API key agents investigating this stack use, made the way a
# deployment makes one on its machine (control_plane.recovery api-key create --bypass-sign-in), never in the
# browser: .dev-runtime/tmp/control-plane-api-key, mode 0600, read by
# dev/check-dev-stack.sh. Its scopes are all-of-account and model-catalog:write, a
# privileged permission an agent needs to add and update catalogs. A key that still authenticates and still reaches
# model-catalog:write is reused; otherwise a new one is made for the first active
# administrator 'recovery show-sign-in' lists. A stack
# with no administrator yet (first setup not done) gets none: first setup stays the
# browser's, and the key appears on the next start after it. Never fatal: the
# session runs without a key and the note says why.
CONTROL_PLANE_API_KEY_FILE="$DEV_RUNTIME_DIRECTORY/tmp/control-plane-api-key"
ensure_dev_control_plane_api_key() {
  local existing_key status_output administrator key_name minted_key messages_file
  mkdir -p "$DEV_RUNTIME_DIRECTORY/tmp"
  if [[ -s "$CONTROL_PLANE_API_KEY_FILE" ]]; then
    existing_key="$(<"$CONTROL_PLANE_API_KEY_FILE")"
    if curl --fail --silent --insecure --max-time 5 \
        -H "Authorization: Bearer $existing_key" \
        "https://127.0.0.1:3443/api/auth/me" 2>/dev/null | grep -q '"model-catalog:write"'; then
      log "Reusing the control plane API key in $CONTROL_PLANE_API_KEY_FILE"
      return 0
    fi
    log "The control plane API key in $CONTROL_PLANE_API_KEY_FILE no longer works here (revoked, expired, from another stack, or without model-catalog:write); making a new one"
  fi
  if ! status_output="$(control_compose exec -T backend python -m control_plane.recovery show-sign-in 2>&1)"; then
    printf 'Note: no control plane API key was made for agents: the recovery show-sign-in command failed:\n%s\n' "$status_output" >&2
    return 0
  fi
  administrator="$(printf '%s\n' "$status_output" |
    sed -n '/^Administrators:$/,$ s/^  \(.*\) (\(local\|single sign-on\), active)$/\1/p' | head -n 1)"
  if [[ -z "$administrator" ]]; then
    printf 'Note: no control plane API key for agents yet: this control plane has no administrator. Complete first setup in the browser; the key is written to %s on the next start.\n' "$CONTROL_PLANE_API_KEY_FILE"
    return 0
  fi
  key_name="dev-agent-$(date -u +%Y%m%d-%H%M%S)"
  # The command prints the key on standard output and everything else on standard
  # error: the key file holds the key alone.
  messages_file="$CONTROL_PLANE_API_KEY_FILE.messages"
  if ! minted_key="$(control_compose exec -T backend python -m control_plane.recovery api-key create --bypass-sign-in \
      --username "$administrator" --name "$key_name" \
      --scope all-of-account --scope model-catalog:write 2>"$messages_file")"; then
    printf 'Note: no control plane API key was made for agents: %s\n' "$(<"$messages_file")" >&2
    rm -f "$messages_file"
    return 0
  fi
  cat "$messages_file" >&2
  rm -f "$messages_file"
  if [[ -z "$minted_key" || "$minted_key" == *$'\n'* ]]; then
    printf 'Note: no control plane API key was written for agents: recovery api-key create printed %s lines on standard output, not the key alone.\n' \
      "$(printf '%s' "$minted_key" | grep -c '')" >&2
    return 0
  fi
  ( umask 077; printf '%s\n' "$minted_key" >"$CONTROL_PLANE_API_KEY_FILE.tmp" )
  mv -f "$CONTROL_PLANE_API_KEY_FILE.tmp" "$CONTROL_PLANE_API_KEY_FILE"
  chmod 0600 "$CONTROL_PLANE_API_KEY_FILE"
  log "Wrote a control plane API key acting as '$administrator' ($key_name) to $CONTROL_PLANE_API_KEY_FILE"
}

# The control plane's root certificate, for an MCP client or a script that verifies
# the stack's TLS instead of skipping the check: .dev-runtime/tmp/control-plane-root.pem,
# fetched with the agents' key (GET /api/certificates/ca.crt). A Node-based MCP client
# trusts it through NODE_EXTRA_CA_CERTS (.claude/skills/investigate-deployment). Never
# fatal: without a key or an answer the note says why.
CONTROL_PLANE_ROOT_CERTIFICATE_FILE="$DEV_RUNTIME_DIRECTORY/tmp/control-plane-root.pem"
write_dev_control_plane_root_certificate() {
  local key
  if [[ ! -s "$CONTROL_PLANE_API_KEY_FILE" ]]; then
    return 0
  fi
  key="$(tr -d '[:space:]' <"$CONTROL_PLANE_API_KEY_FILE")"
  if ! curl --fail --silent --show-error --insecure --max-time 10 \
      -H "Authorization: Bearer $key" \
      -o "$CONTROL_PLANE_ROOT_CERTIFICATE_FILE.tmp" \
      "https://127.0.0.1:3443/api/certificates/ca.crt" 2>"$CONTROL_PLANE_ROOT_CERTIFICATE_FILE.err"; then
    printf "Note: the control plane's root certificate was not written for agents: %s\n" \
      "$(<"$CONTROL_PLANE_ROOT_CERTIFICATE_FILE.err")" >&2
    rm -f "$CONTROL_PLANE_ROOT_CERTIFICATE_FILE.tmp" "$CONTROL_PLANE_ROOT_CERTIFICATE_FILE.err"
    return 0
  fi
  rm -f "$CONTROL_PLANE_ROOT_CERTIFICATE_FILE.err"
  mv -f "$CONTROL_PLANE_ROOT_CERTIFICATE_FILE.tmp" "$CONTROL_PLANE_ROOT_CERTIFICATE_FILE"
  log "Wrote the control plane's root certificate to $CONTROL_PLANE_ROOT_CERTIFICATE_FILE"
}

control_plane_published_ports() {
  local entry url
  for entry in "${CONTROL_PLANE_SERVICES[@]}"; do
    url="${entry#*|}"
    url="${url%/}"
    printf '%s\n' "${url##*:}"
  done
}

# A non-Docker process listening on a port the Compose project publishes is
# worse than an occupied one: Compose silently binds only IPv6, every IPv4
# connection on the host (the health checks, the inference node's
# management dial) reaches the squatter instead, and the stack looks up
# while nothing answers. The usual squatter is VS Code's automatic port
# forwarding, which binds every port it sees printed in the integrated
# terminal. Docker's own proxy holding a port from an earlier run is fine —
# Compose reports that conflict itself.
refuse_when_published_ports_are_held_by_other_processes() {
  local published_port listener_lines
  while read -r published_port; do
    # lsof exits 1 when nothing listens (the healthy case), so the || true
    # keeps `set -e` from reading it as a failure.
    listener_lines="$(
      lsof -nP -iTCP:"$published_port" -sTCP:LISTEN 2>/dev/null |
        awk 'NR > 1 && $1 !~ /^(com\.docke|docker-proxy)/ {print}' || true
    )"
    if [[ -n "$listener_lines" ]]; then
      printf "Error: TCP port %s is held by a process other than Docker, so Compose can bind only IPv6 and every IPv4 connection on the host (the startup health checks, the inference node's management dial) reaches that process instead of this stack:\n%s\n" \
        "$published_port" "$listener_lines" >&2
      fail "Stop that process, then run './dev/run-dev.sh' again. The usual holder is VS Code's automatic port forwarding: stop forwarding the port in the Ports panel or set \"remote.autoForwardPorts\": false, then reload the window."
    fi
  done < <(control_plane_published_ports)
}

# Sorted basenames of the migration files. A directory this cannot list —
# gone or unreadable, as during a checkout in flight — fails instead of
# listing empty, so a momentary read failure is never mistaken for
# "every migration was removed" and the watcher skips such a poll. The
# `*.py` filter is deliberate: an editor backup or a __pycache__ directory
# is not a migration change.
migration_file_names() {
  [[ -r "$MIGRATIONS_VERSIONS_DIRECTORY" ]] || return 1
  find "$MIGRATIONS_VERSIONS_DIRECTORY" -mindepth 1 -maxdepth 1 -type f -name '*.py' |
    sed 's|.*/||' | LC_ALL=C sort
}

# Print one variable per line, or nothing at all when it is empty, so `comm`
# compares real listings rather than an empty listing against a blank line.
lines_of() {
  if [[ -n "$1" ]]; then printf '%s\n' "$1"; fi
}

# Why this exists: the dev backend runs with the source mounted (and without
# --reload, on purpose: compose.yaml), so the next backend restart after a git
# pull that adds a migration runs the new code against the old schema, and the
# backend's start-up schema check refuses it until the migration is applied. Migrations ran only at session start (the
# init service), so the developer had to restart the whole session to pick one
# up. This watcher removes that: while the session runs it compares the sorted
# list of migration files every 2 seconds, and when the set changes it
# re-runs the init service rebuilt from the new source -- `run --rm`, not
# `up`, because the session starts init only as part of the whole-project
# `up -d --build`, and only `run` starts a fresh one-off container every
# time. On success it restarts the backend container so it starts against the
# new schema and its start-up schema check passes; on failure it logs the
# init output's tail and the next step, and the session keeps running the
# previous schema. A poll that cannot list the migrations directory at all (a
# checkout in flight) is skipped, never read as "every migration vanished".
# The TERM trap below is what makes the stop path safe: cleanup_session
# kill-s this subshell and waits for it, and bash runs a trapped signal only
# after the command substitution waiting for init finishes, so the stop's
# Compose down never takes PostgreSQL down under a migration in flight; the
# flag the trap sets then skips the backend restart, which a session being
# taken down does not need. The watcher never stops the session and never
# touches the inference node. It polls because dev/setup.sh installs no
# inotifywait.
watch_control_plane_migrations() {
  (
    stop_requested=false
    # The heart of the shutdown path: with this trap set, bash runs it only
    # after the foreground command it is currently waiting for finishes —
    # including a command substitution waiting for init — so the `kill` from
    # cleanup_session, and the SIGINT a Ctrl-C sends to the whole foreground
    # group, cannot drop this subshell while an init container is in flight,
    # and the `wait` in cleanup_session blocks until init ends. Without the
    # trap the default action kills the subshell at once and the init
    # container is orphaned while the stop's Compose down runs.
    trap 'stop_requested=true' INT TERM
    migration_baseline_taken=false
    previous_migration_files=""
    while sleep 2; do
      # A TERM caught while idle lands here within one poll; one caught
      # mid-iteration lands at the post-init check below. Either way
      # cleanup_session is waiting on this subshell and is about to take the
      # Compose project down, so there is nothing left to do.
      if [[ "$stop_requested" == true ]]; then
        exit 0
      fi
      # A listing this poll could not read (the `||` form: it must not kill
      # the watcher under `set -e`): keep the last good listing and retry on
      # the next poll.
      current_migration_files="$(migration_file_names)" || continue
      if [[ -z "$current_migration_files" ]]; then
        # An empty listing cannot be told from a momentary read failure, and
        # this checkout's migrations directory holds revisions in every
        # branch: treat empty as "could not read, skip this poll", so a
        # checkout in flight is never read as "every migration vanished".
        continue
      fi
      if [[ "$migration_baseline_taken" != true ]]; then
        # The first listing read: the session's start already ran init over
        # these files, so remember it as the baseline rather than act on it
        # (a session must not re-run init and restart the backend a moment
        # after starting).
        previous_migration_files="$current_migration_files"
        migration_baseline_taken=true
        continue
      fi
      [[ "$current_migration_files" == "$previous_migration_files" ]] && continue
      added_migration_files="$(comm -13 <(lines_of "$previous_migration_files") <(lines_of "$current_migration_files"))"
      removed_migration_files="$(comm -23 <(lines_of "$previous_migration_files") <(lines_of "$current_migration_files"))"
      previous_migration_files="$current_migration_files"
      # A stop requested while the change was noticed: the session is being
      # taken down, and tearing the database down mid-migration is worse
      # than never re-running at all.
      if [[ -f "$STOP_REQUEST_FILE" ]]; then
        exit 0
      fi
      if [[ -n "$added_migration_files" ]]; then
        log "Migration files added while the session ran: $(printf '%s' "${added_migration_files//$'\n'/, }"). Re-running the control-plane database initialization, then restarting the backend container so it starts against the new schema"
      else
        log "Migration files removed while the session ran: $(printf '%s' "${removed_migration_files//$'\n'/, }"). Re-running the control-plane database initialization, then restarting the backend container so it starts against the new schema"
      fi
      # The command substitution below is what defers the TERM: bash runs the
      # trap only once the substitution finishes waiting for the init
      # container, so a migration in flight always completes or fails on its
      # own before the stop's Compose down runs.
      init_output=""
      set +e
      init_output="$(control_compose run --rm -T --build init 2>&1)"
      init_status=$?
      set -e
      printf '%s\n' "$init_output" >"$MIGRATION_RERUN_LOG"
      if [[ "$stop_requested" == true ]]; then
        # A stop arrived while init ran; it has now finished on its own.
        # Cleanup is taking the containers down, so the backend restart
        # below would restart a container that is about to be destroyed.
        exit 0
      fi
      if ((init_status == 0)); then
        log "The migrations were applied (complete output: $MIGRATION_RERUN_LOG); restarting the backend container against the new schema"
        if control_compose restart backend; then
          log "The backend container restarted; it starts against the new schema and its start-up schema check passes"
        else
          printf 'Error: the migrations were applied, but the backend container could not be restarted; the Compose error is above. The session keeps running until you stop it. Run ./dev/run-dev.sh --restart to start the whole session again.\n' >&2
        fi
      else
        printf 'Error: re-running the control-plane database initialization failed with status %d. Its last output:\n' "$init_status" >&2
        printf '%s\n' "$init_output" | tail -n 20 >&2
        printf 'The session keeps running the previous schema. Fix the migration under planes/control/backend/migrations/versions, or switch this checkout back to a branch without those files: the watcher re-runs the initialization when they change again. The complete output: %s\n' "$MIGRATION_RERUN_LOG" >&2
      fi
    done
  ) &
  migration_watcher_pid=$!
}

# The cleanup trap's state, at SCRIPT scope on purpose: bash destroys a
# function's locals before its EXIT trap runs when the shell exits on a
# failing statement under `set -e` (a Compose failure inside run_session
# being the reproduced case), so a trap that reads a run_session local dies
# on an unbound variable and skips the cleanup entirely — orphaning the
# stop-watcher and leaving the Compose project up. Declaring these here
# keeps the trap readable on every exit path: the failing-statement path,
# the fail()/exit paths, the signal paths, and the return path.
inference_node_pid=""
stop_watcher_pid=""
migration_watcher_pid=""
cleanup_started=false

session_shape() {
  if [[ "$start_control_plane" == true && "$start_inference_node" == true ]]; then
    printf 'full'
  elif [[ "$start_control_plane" == true ]]; then
    printf 'control-plane-only'
  else
    printf 'inference-node-only'
  fi
}

run_session() {
  cleanup_session() {
    local exit_status=$1
    if [[ "$cleanup_started" == true ]]; then
      return
    fi
    cleanup_started=true
    trap - EXIT INT TERM
    write_status "stopping" ""$(session_shape)""
    log "Stopping development services"

    if [[ -n "$stop_watcher_pid" ]]; then
      kill "$stop_watcher_pid" 2>/dev/null || true
      wait "$stop_watcher_pid" 2>/dev/null || true
    fi
    # A re-run the watcher was mid-way through finishes before the Compose
    # down below, because the watcher subshell traps TERM: the kill only
    # makes it exit once the command substitution waiting for init has
    # finished, and the `wait` here blocks until then, so the stop never
    # takes PostgreSQL down under a migration in flight. A watcher killed
    # any other way exits within one 2-second poll.
    if [[ -n "$migration_watcher_pid" ]]; then
      kill "$migration_watcher_pid" 2>/dev/null || true
      wait "$migration_watcher_pid" 2>/dev/null || true
    fi
    local cleanup_failed=false
    if [[ -n "$inference_node_pid" ]] && kill -0 "$inference_node_pid" 2>/dev/null; then
      if ! terminate_process_tree "$inference_node_pid"; then
        cleanup_failed=true
      fi
    fi

    if [[ "$start_control_plane" == true ]]; then
      if ! control_compose down; then
        printf 'Error: Docker Compose failed to stop project %s; see the complete Compose error above.\n' "$COMPOSE_PROJECT_NAME" >&2
        cleanup_failed=true
      fi
    fi

    rm -f "$STOP_REQUEST_FILE"
    if [[ "$cleanup_failed" == true ]]; then
      write_status "failed" ""$(session_shape)""
      exit 1
    fi
    if ((exit_status != 0)); then
      write_status "failed" ""$(session_shape)""
    else
      write_status "stopped" ""$(session_shape)""
    fi
    exit "$exit_status"
  }

  trap 'cleanup_session "$?"' EXIT
  trap 'cleanup_session 0' INT TERM
  preflight_launcher

  if [[ "$start_control_plane" == true && ! -f "$CONTROL_ENV_FILE" ]]; then
    [[ -f "$CONTROL_ENV_EXAMPLE" ]] || fail "Missing control-plane environment template: $CONTROL_ENV_EXAMPLE"
    cp "$CONTROL_ENV_EXAMPLE" "$CONTROL_ENV_FILE"
    log "Created planes/control/.env from .env.example"
  fi
  # A .env copied from an earlier example still names the object storage the
  # control plane no longer runs (Garage); the backend then exits at start.
  if [[ "$start_control_plane" == true ]] && grep -q '^OBJECT_STORAGE_ENDPOINT_URL=http://garage:3900' "$CONTROL_ENV_FILE"; then
    fail "planes/control/.env names Garage (OBJECT_STORAGE_ENDPOINT_URL=http://garage:3900), which the development stack no longer runs. Take the three OBJECT_STORAGE_ lines from planes/control/.env.example: http://object-storage:9000, bucket onprem-ai-control-plane, region us-east-1."
  fi

  if [[ "$start_control_plane" == true ]]; then
    log "Creating any missing control-plane development secrets"
    "$PROJECT_ROOT/planes/control/dev/create-dev-secrets.sh"
  fi

  # Machine-specific identity belongs in the ignored inference-plane .env,
  # never as a shared launcher default that would rename every developer host.
  if [[ -f "$INFERENCE_ENV_FILE" ]]; then
    set -a
    # shellcheck disable=SC1090 -- this path is intentionally machine-local.
    source "$INFERENCE_ENV_FILE"
    set +a
  fi

  mkdir -p "$INFERENCE_NODE_DATA_DIRECTORY" "$INFERENCE_NODE_CACHE_DIRECTORY" "$RUNTIME_DIR"
  # The port-occupancy refusals (the published Compose ports) ran in
  # preflight_launcher above, in the launching terminal where their
  # messages can be read.

  write_status "starting" ""$(session_shape)""
  (
    while true; do
      if [[ -f "$STOP_REQUEST_FILE" ]]; then
        kill -TERM $$ 2>/dev/null || true
        exit 0
      fi
      sleep 0.5
    done
  ) &
  stop_watcher_pid=$!

  # The migration watcher runs beside the stop watcher, for the same
  # lifetime. It acts only when this session owns the control-plane Compose
  # project: an inference-node-only session has no init or backend container
  # to re-run, and must never touch the inference node.
  if [[ "$start_control_plane" == true ]]; then
    watch_control_plane_migrations
  fi

  log "Building the lifecycle manager"
  build_lifecycle_manager

  # The lifecycle manager supervises the pinned vmagent binary. Its home is
  # the inference node's deploy folder (planes/inference/deploy/vmagent/bin/); the node
  # learns the path through VMAGENT_EXECUTABLE.
  local vmagent_target vmagent_path
  case "$(uname -s)-$(uname -m)" in
    Darwin-arm64) vmagent_target="darwin-arm64" ;;
    Linux-x86_64) vmagent_target="linux-amd64" ;;
    Linux-aarch64|Linux-arm64) vmagent_target="linux-arm64" ;;
    *) fail "vmagent is not packaged for $(uname -s)-$(uname -m)." ;;
  esac
  vmagent_path="$PROJECT_ROOT/planes/inference/deploy/vmagent/bin/$vmagent_target/vmagent"
  if [[ ! -x "$vmagent_path" ]]; then
    log "Installing pinned vmagent for $vmagent_target"
    "$PROJECT_ROOT/planes/inference/deploy/vmagent/install.sh" "$vmagent_target"
  fi

  if [[ "$fresh_start" == true ]]; then
    log "Fresh start: removing the control plane's durable state (postgres, redis, object storage, VictoriaMetrics) and the inference nodes' data directories"
    control_compose down -v --remove-orphans >&2 || true
    rm -rf "$INFERENCE_NODE_DATA_DIRECTORY" "$INFERENCE_NODE_CACHE_DIRECTORY"
  fi
  if [[ "$start_control_plane" == true ]]; then
    log "Starting the control plane with Docker Compose"
    control_compose up -d --build
    # The ports are bound the moment the containers start. The health
    # checks below are silent for minutes on a cold start, and the node's
    # logs scroll everything away afterwards — so the map is printed here,
    # not only in the final summary.
    log "Control-plane service ports (the services are becoming healthy)"
    print_control_plane_service_urls
    # Through the edge proxy, the way the browser and the inference node reach it.
    # --insecure: the dev root is not in this machine's trust store; the edge's
    # certificates are checked by the gate planes/control/frontend/edge/test-edge.sh.
    if ! wait_for_http "https://127.0.0.1:3443/api/auth/status" 90 --insecure; then
      control_compose ps >&2 || true
      control_compose logs --tail=200 edge edge-certificate-writer machine-address-detector backend init postgres redis >&2 || true
      fail "The control-plane API did not become healthy at https://127.0.0.1:3443/api/auth/status within 180 seconds."
    fi
    if ! wait_for_http "https://127.0.0.1:3443/" 30 --insecure; then
      control_compose ps >&2 || true
      control_compose logs --tail=200 edge frontend >&2 || true
      fail "The control-plane UI did not become reachable at https://127.0.0.1:3443/ within 60 seconds."
    fi
    ensure_dev_control_plane_api_key
    write_dev_control_plane_root_certificate
  fi

  if [[ "$start_inference_node" != true ]]; then
    write_status "running" "$(session_shape)"
    printf '\nDevelopment session is running (control plane only):\n'
    print_control_plane_service_urls
    printf 'Ctrl-C stops the session. Ctrl-B, then D detaches and leaves it running.\n\n'
    # No node process to wait on: the session runs until the stop request
    # (or the signal paths) — the cleanup trap tears the Compose project down.
    while [[ ! -f "$STOP_REQUEST_FILE" ]]; do
      sleep 5
    done
    return 0
  fi

  local inference_node_display_name
  inference_node_display_name="$(hostname)"
  # A working tree is not a built artifact, so it has no version of its own: the stamp names the
  # declared release (VERSION.toml at the repository root) plus the state of the tree, which is
  # how a dirty checkout reports 3.0.0-dirty rather than claiming to be a release it was never
  # built from. See dev/build-version.sh.
  local inference_node_build_version
  inference_node_build_version="$("$PROJECT_ROOT/dev/build-version.sh" "$PROJECT_ROOT" "$PROJECT_ROOT/VERSION.toml" || true)"
  if [[ -z "$inference_node_build_version" ]]; then
    printf '\nNote: the build version could not be determined, so the inference node reports its installed release version instead.\n' >&2
  fi

  local -a inference_node_environment=(
    "INFERENCE_NODE_DATA_DIRECTORY=$INFERENCE_NODE_DATA_DIRECTORY"
    "INFERENCE_NODE_DATABASE_PATH=$INFERENCE_NODE_DATABASE_PATH"
    "INFERENCE_NODE_CACHE_DIRECTORY=$INFERENCE_NODE_CACHE_DIRECTORY"
    "BOOTSTRAP_CONTROL_PLANE_ADDRESSES=$control_plane_gateway_address"
    "INFERENCE_NODE_DISPLAY_NAME=${INFERENCE_NODE_DISPLAY_NAME:-$inference_node_display_name}"
    "VMAGENT_EXECUTABLE=$vmagent_path"
    # This launcher is the one thing that knows the node runs from a
    # checkout: nothing starts it again after it exits, so it must refuse
    # software updates and restarts from the control plane. The node never
    # infers this, so an installed node can never be mistaken for one.
    "INFERENCE_NODE_DEVELOPMENT_CHECKOUT=1"
  )
  if [[ -n "$inference_node_build_version" ]]; then
    inference_node_environment+=("APP_VERSION=$inference_node_build_version")
  fi
  if [[ -n "$OUTBOUND_HTTPS_PROXY" ]]; then
    inference_node_environment+=("HTTPS_PROXY=$OUTBOUND_HTTPS_PROXY")
  fi
  if [[ -n "$OUTBOUND_NO_PROXY" ]]; then
    inference_node_environment+=("NO_PROXY=$OUTBOUND_NO_PROXY")
  fi

  # A stopped health monitoring container a crashed earlier run left behind:
  # the node removes its own leftover exporter at boot, and this covers a
  # node binary from before that sweep worked. Only a stopped container is
  # removed, so a node that is still running keeps its own.
  local stale_exporter
  stale_exporter="$(docker ps -aq --filter name='^onprem-ai-dcgm-exporter$' --filter status=exited --filter status=created 2>/dev/null || true)"
  if [[ -n "$stale_exporter" ]]; then
    log "Removing the stopped health monitoring container a previous run left (onprem-ai-dcgm-exporter)"
    docker rm -f "$stale_exporter" >/dev/null || printf 'Warning: could not remove the stale container onprem-ai-dcgm-exporter; the node reports why if it cannot start monitoring.\n' >&2
  fi

  # --node-replace-running passes the node's own --replace-running through: the node
  # identifies the running process (dev or installed service), stops what it
  # may stop, and refuses with the exact next step for what it may not (a
  # systemd service under another user). The runner's own port refusal is
  # skipped for that decision -- the node's check names the holder.
  local -a inference_node_arguments=(run)
  if [[ "$node_replace_running" == true ]]; then
    inference_node_arguments+=(--replace-running)
  fi
  # A node that holds no certificate yet joins first, with a join token made on
  # the control plane's machine the way the one-line install of both makes one
  # (control_plane.join_token_local). The node reads the file and deletes it.
  # A node that already joined needs nothing; a dev node joining a control
  # plane this launcher did not start copies the command from Servers, Add
  # Inference Node instead.
  if [[ ! -f "$INFERENCE_NODE_DATA_DIRECTORY/node-identity/inference-node.pem" ]]; then
    if [[ "$start_control_plane" != true ]]; then
      fail "This inference node has not joined a control plane yet. Copy the command from Servers, Add Inference Node in the control plane at $control_plane_gateway_address and run it, or start the whole development session (./dev/run-dev.sh) so this launcher joins it for you."
    fi
    local join_token_file="$DEV_RUNTIME_DIRECTORY/tmp/join-token"
    mkdir -p "$DEV_RUNTIME_DIRECTORY/tmp"
    log "Joining this inference node to the development control plane"
    ( umask 077; control_compose exec -T backend python -m control_plane.join_token_local >"$join_token_file" ) ||
      fail "The development control plane could not make a join token for this inference node; its output is above."
    inference_node_arguments+=(--join-token-file "$join_token_file")
  fi

  env "${inference_node_environment[@]}" TMPDIR="$DEV_RUNTIME_DIRECTORY/tmp" \
    "$RUNTIME_DIR/lifecycle-manager/onprem-ai-node" "${inference_node_arguments[@]}" &
  inference_node_pid=$!

  local inference_node_socket="$INFERENCE_NODE_DATA_DIRECTORY/diagnostics.sock"
  if ! wait_for_http "http://inference-node/healthz" 30 --unix-socket "$inference_node_socket"; then
    if ! kill -0 "$inference_node_pid" 2>/dev/null; then
      wait "$inference_node_pid" || true
      fail "The inference-node process exited before its health endpoint answered on $inference_node_socket. See its complete output above."
    fi
    fail "The inference-node health endpoint did not answer on $inference_node_socket within 60 seconds."
  fi

  write_status "running" ""$(session_shape)""
  printf '\nDevelopment session is running:\n'
  if [[ "$start_control_plane" == true ]]; then
    print_control_plane_service_urls
  fi
  printf '  Inference-node health and status (Unix socket): curl --unix-socket %s http://inference-node/readyz\n\n' "$inference_node_socket"
  printf 'Ctrl-C stops the session. Ctrl-B, then D detaches and leaves it running.\n'

  # The node stops on its own, with status 0, when it must start again to pick
  # up a change: it adopted a previous inference node's identity (the operator
  # confirmed a hardware match on the Servers page). An installed node's
  # service manager starts it again; in the development session this loop is
  # that service manager, so the session survives instead of ending with it.
  local inference_node_exit_status
  while true; do
    set +e
    wait "$inference_node_pid"
    inference_node_exit_status=$?
    set -e
    inference_node_pid=""
    if ((inference_node_exit_status != 0)) || [[ -f "$STOP_REQUEST_FILE" ]]; then
      break
    fi
    log "The inference node stopped so it can start again; starting it again, as its service manager would"
    env "${inference_node_environment[@]}" TMPDIR="$DEV_RUNTIME_DIRECTORY/tmp" \
      "$RUNTIME_DIR/lifecycle-manager/onprem-ai-node" run &
    inference_node_pid=$!
  done
  if ((inference_node_exit_status != 0)); then
    printf 'Error: inference-node process exited with status %d. See its complete output above.\n' "$inference_node_exit_status" >&2
  fi
  return "$inference_node_exit_status"
}

start_control_plane=true
start_inference_node=true
control_plane_gateway_address="127.0.0.1"
node_replace_running=false
action="start"
internal_run_session=false
fresh_start=false
# The command line as given, for reexec_with_docker_group_when_session_lacks_it.
original_arguments=("$@")

while (($# > 0)); do
  case "$1" in
    --run-session) internal_run_session=true; shift ;;
    --inference-node-only) start_control_plane=false; shift ;;
    --control-plane-only) start_inference_node=false; shift ;;
    --node-replace-running) node_replace_running=true; shift ;;
    --control-plane-gateway-address)
      (($# >= 2)) || fail "--control-plane-gateway-address requires HOST[:PORT]"
      control_plane_gateway_address=$2
      shift 2
      ;;
    # Renamed flags are refused, never accepted as a second spelling: the
    # refusal names the new flag, so a script breaks once with the fix in its
    # output (docs/proposals/cli-names.md, rule 3).
    --node-takeover) usage_error "./dev/run-dev.sh no longer takes --node-takeover: use --node-replace-running." ;;
    --control-plane-address|--control-plane-address=*)
      usage_error "./dev/run-dev.sh no longer takes --control-plane-address: use --control-plane-gateway-address HOST[:PORT]." ;;
    --fresh) fresh_start=true; shift ;;
    --stop) action="stop"; shift ;;
    --status) action="status"; shift ;;
    --restart) action="restart"; shift ;;
    --help|-h) print_usage; exit 0 ;;
    *) fail "Unknown argument: $1. Run './dev/run-dev.sh --help' for usage." ;;
  esac
done

if [[ "$start_control_plane" == false && "$start_inference_node" == false ]]; then
  fail "--inference-node-only and --control-plane-only together start nothing; pass one or neither."
fi
if [[ "$start_inference_node" == false && "$node_replace_running" == true ]]; then
  fail "--node-replace-running serves the development inference node; --control-plane-only starts none, so there is nothing to replace."
fi
if [[ "$start_inference_node" == false && "$control_plane_gateway_address" != "127.0.0.1" ]]; then
  fail "--control-plane-gateway-address serves the development inference node; --control-plane-only starts none, so it accepts no address."
fi
# HOST, or HOST:PORT when the control plane's gateway port is not 443 (an IPv6
# address in brackets: [2001:db8::1] or [2001:db8::1]:3443).
if [[ ! "$control_plane_gateway_address" =~ ^(\[[0-9A-Fa-f:.]+\]|[^]:[]+)(:[0-9]+)?$ ]]; then
  fail "--control-plane-gateway-address must be HOST or HOST:PORT (the control plane's gateway address, port 443 when omitted), got '$control_plane_gateway_address'."
fi
if [[ "$start_control_plane" == true && "$control_plane_gateway_address" != "127.0.0.1" ]]; then
  fail "--control-plane-gateway-address requires --inference-node-only when it is not 127.0.0.1 (the dev control plane's gateway address on this machine)."
fi

# A process keeps the groups it started with: a shell from before the
# developer joined the docker group (dev/setup.sh adds them) is refused by the
# Docker socket until a new login, and so is every shell a tmux server started
# before that opens -- the --run-session runner included, since the tmux
# server starts it. The group database already says the developer belongs, so
# this re-runs the script with the docker group, as 'newgrp docker' would,
# without asking anything: sg docker gives the group, the inner sg gives the
# developer's own primary group back, so the files this run creates keep
# their usual group. RUN_DEV_DOCKER_GROUP_REEXEC stops a second attempt; if
# that one is refused too, require_docker_access names the reason.
reexec_with_docker_group_when_session_lacks_it() {
  [[ "$start_control_plane" == true ]] || return 0
  [[ "$internal_run_session" == true || "$action" == start || "$action" == restart ]] || return 0
  [[ -z "${RUN_DEV_DOCKER_GROUP_REEXEC:-}" ]] || return 0
  command -v docker >/dev/null 2>&1 && command -v sg >/dev/null 2>&1 || return 0
  local docker_gid user primary_group reason
  docker_gid="$(getent group docker | cut -d: -f3)"
  [[ -n "$docker_gid" ]] || return 0
  id -G | tr ' ' '\n' | grep -qx "$docker_gid" && return 0
  user="$(id -un)"
  id -nG "$user" | tr ' ' '\n' | grep -qx docker || return 0
  # Only a refusal is a reason to switch: a daemon that does not answer is
  # require_docker_access's to report.
  reason="$(docker info 2>&1 >/dev/null)" && return 0
  [[ "$reason" == *"permission denied"* ]] || return 0
  primary_group="$(id -gn)"
  printf -v RUN_DEV_DOCKER_GROUP_REEXEC '%q ' "$SCRIPT_PATH" "${original_arguments[@]}"
  export RUN_DEV_DOCKER_GROUP_REEXEC
  printf '==> This shell started before %s joined the docker group; continuing with the docker group (as "newgrp docker" would).\n' "$user" >&2
  # shellcheck disable=SC2016 # expanded by the innermost shell, not here
  exec sg docker -c "exec sg $(printf '%q' "$primary_group") -c 'exec bash -c \"\$RUN_DEV_DOCKER_GROUP_REEXEC\"'"
}
reexec_with_docker_group_when_session_lacks_it

if [[ "$internal_run_session" == true ]]; then
  [[ "$action" == start ]] || fail "--run-session cannot be combined with lifecycle actions."
  take_outbound_proxy_for_the_planes
  name_the_machine_trust_store
  run_session
  exit $?
fi

case "$action" in
  status) print_status ;;
  stop) request_stop ;;
  restart)
    request_stop
    start_tmux_session
    ;;
  start)
    require_command tmux
    if tmux_session_exists; then
      attach_existing_session
    else
      start_tmux_session
    fi
    ;;
esac
