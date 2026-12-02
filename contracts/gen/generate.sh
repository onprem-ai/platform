#!/usr/bin/env bash
# Generate contract bindings from the canonical Protobuf sources.
#
# The canonical sources live in contracts/proto. This script is the one entry
# point that regenerates the bindings:
#
#   contracts/gen/python   the shared Python modules, plus the committed
#                          copies the wheel-packaging components carry
#   contracts/gen/go       the Go module used by the lifecycle manager
#   known errors           contracts/error-codes/known-errors.yaml, copied byte
#                          for byte into the lifecycle manager and the control
#                          plane backend, which each embed their copy
#
# Usage:
#   contracts/gen/generate.sh go [--check]
#   contracts/gen/generate.sh python [--check]
#   contracts/gen/generate.sh known-errors [--check]
#
# Without --check, bindings are regenerated in place: the shared trees, and
# for Python every committed component copy. With --check, bindings are
# regenerated into a temporary directory and compared with every committed
# copy; any difference fails with the names of the stale files. CI runs
# --check so a half-done regeneration cannot land.
#
# Everything this script runs is version-pinned so regeneration is
# deterministic: the Go toolchain, protoc, both Go plugins, and the Python
# grpcio-tools generator. Tools are provisioned into .dev-runtime/toolchains
# (git-ignored) on first use.

set -Eeuo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
PROTO_DIR="$REPO_ROOT/contracts/proto"
TOOLCHAIN_DIR="$REPO_ROOT/.dev-runtime/toolchains"

GO_VERSION="1.27.4"
PROTOC_VERSION="36.1"
PROTOC_GEN_GO_VERSION="v1.36.12"
PROTOC_GEN_GO_GRPC_VERSION="v1.6.2"
# The Python generator's pin: the single source of truth for the Python
# bindings' generator.
GRPCIO_TOOLS_VERSION="1.83.1"

GO_MODULE_PATH="github.com/onprem-ai/platform/contracts/gen/go"
# The vendored Google ByteStream proto declares an upstream go_package outside
# this module. The M flag below rewrites its import path into this module, in
# its own package directory, mirroring how the Python bindings keep the
# vendored copy inside our namespace instead of depending on an external one.
BYTESTREAM_PROTO="onprem_ai/platform/v1/bytestream.proto"
BYTESTREAM_GO_IMPORT_PATH="$GO_MODULE_PATH/google/bytestream"

PROTOS=(
  "onprem_ai/platform/v1/inference_management.proto"
  "onprem_ai/platform/v1/inference_api_tunnel.proto"
  "$BYTESTREAM_PROTO"
)

# The committed Python binding copies this script owns: the shared tree
# every Python component imports from, and the copies the wheel-packaging
# components (control-plane backend, API gateway) carry. The generated
# files are byte-identical in all of them; the __init__.py files are
# handwritten namespace markers and are not managed here.
PYTHON_GENERATED_FILES=(
  "onprem_ai/platform/v1/inference_management_pb2.py"
  "onprem_ai/platform/v1/inference_management_pb2_grpc.py"
  "onprem_ai/platform/v1/inference_api_tunnel_pb2.py"
  "onprem_ai/platform/v1/inference_api_tunnel_pb2_grpc.py"
  "onprem_ai/platform/v1/bytestream_pb2.py"
  "onprem_ai/platform/v1/bytestream_pb2_grpc.py"
)
PYTHON_COPY_ROOTS=(
  "$REPO_ROOT/contracts/gen/python"
  "$REPO_ROOT/planes/control/backend"
  "$REPO_ROOT/planes/control/api-gateway"
)

# The vendored Envoy external processing protos (contracts/vendored/envoy-ext-proc,
# provenance in its VENDORED.md): the protocol the API gateway speaks to the llm-d
# router's endpoint picker. Not part of this platform's contract, so they live outside
# contracts/proto (the compatibility check judges only our own messages), and only the
# API gateway uses them, so they are generated straight into its tree, with no shared
# copy. Python only: no Go code speaks to the endpoint picker.
ENVOY_EXT_PROC_PROTO_DIR="$REPO_ROOT/contracts/vendored/envoy-ext-proc"
ENVOY_EXT_PROC_PYTHON_ROOT="$REPO_ROOT/planes/control/api-gateway"
ENVOY_EXT_PROC_PACKAGES=(envoy udpa validate xds)

fail() { printf 'Error: %s\n' "$*" >&2; exit 1; }
# Diagnostics go to stderr: ensure_protoc and ensure_go_plugins have their
# stdout captured into variables by command substitution, and a log line on
# stdout would ride along into the value — on a machine provisioning the
# toolchains for the first time, the protoc path variable became
# "==> Downloading pinned protoc 36.1\n<path>", and executing that failed
# with "No such file or directory". Provisions worked only where the
# toolchains already existed, so the log line never fired and the capture
# stayed clean.
log() { printf '\n==> %s\n' "$*" >&2; }

find_go() {
  if command -v go >/dev/null 2>&1; then
    command -v go
    return 0
  fi
  local provisioned="$TOOLCHAIN_DIR/go/bin/go"
  if [[ -x "$provisioned" ]]; then
    printf '%s\n' "$provisioned"
    return 0
  fi
  fail "No Go toolchain found. Install Go $GO_VERSION (https://go.dev/dl/) into PATH, or extract it to $TOOLCHAIN_DIR/go."
}

ensure_protoc() {
  local protoc="$TOOLCHAIN_DIR/protoc/$PROTOC_VERSION/bin/protoc"
  if [[ -x "$protoc" ]]; then
    printf '%s\n' "$protoc"
    return 0
  fi
  command -v curl >/dev/null 2>&1 || fail "curl is required to provision protoc $PROTOC_VERSION."
  command -v unzip >/dev/null 2>&1 || fail "unzip is required to provision protoc $PROTOC_VERSION."
  # protoc release archives carry a platform suffix; pick this machine's.
  local platform
  case "$(uname -s)-$(uname -m)" in
    Linux-x86_64) platform="linux-x86_64" ;;
    Linux-aarch64) platform="linux-aarch_64" ;;
    Darwin-x86_64) platform="osx-x86_64" ;;
    Darwin-arm64) platform="osx-aarch_64" ;;
    *) fail "No protoc $PROTOC_VERSION release archive exists for $(uname -s) $(uname -m); generate the bindings on a supported machine." ;;
  esac
  local directory="$TOOLCHAIN_DIR/protoc/$PROTOC_VERSION"
  local archive
  archive="$(mktemp -d)/protoc.zip"
  mkdir -p "$directory"
  log "Downloading pinned protoc $PROTOC_VERSION for $platform"
  curl -sSL --fail --max-time 300 \
    -o "$archive" \
    "https://github.com/protocolbuffers/protobuf/releases/download/v$PROTOC_VERSION/protoc-$PROTOC_VERSION-$platform.zip" \
    || fail "Could not download protoc $PROTOC_VERSION from https://github.com/protocolbuffers/protobuf/releases/download/v$PROTOC_VERSION/protoc-$PROTOC_VERSION-$platform.zip."
  unzip -oq "$archive" -d "$directory" || fail "Could not extract the protoc $PROTOC_VERSION archive."
  [[ -x "$protoc" ]] || fail "protoc $PROTOC_VERSION was provisioned but $protoc is not executable."
  printf '%s\n' "$protoc"
}

ensure_go_plugins() {
  local gobin="$TOOLCHAIN_DIR/gobin"
  mkdir -p "$gobin"
  if [[ ! -x "$gobin/protoc-gen-go" || ! -x "$gobin/protoc-gen-go-grpc" ]]; then
    local go
    go="$(find_go)"
    log "Installing pinned protoc-gen-go $PROTOC_GEN_GO_VERSION and protoc-gen-go-grpc $PROTOC_GEN_GO_GRPC_VERSION"
    # One install per plugin: `go install` with module@version arguments
    # accepts them only from ONE module at ONE version, and the two plugins
    # live in different modules (protobuf and grpc). A single invocation
    # with both fails with "all arguments must refer to packages in the same
    # module at the same version" — the failure the contract-bindings step
    # hit the first time it ever ran on a machine without the plugins
    # already provisioned.
    GOPATH="${GOPATH:-$TOOLCHAIN_DIR/gopath}" \
    GOCACHE="${GOCACHE:-$TOOLCHAIN_DIR/gocache}" \
    GOBIN="$gobin" \
      "$go" install "google.golang.org/protobuf/cmd/protoc-gen-go@$PROTOC_GEN_GO_VERSION" \
      || fail "Could not install the pinned protoc-gen-go $PROTOC_GEN_GO_VERSION. Check network access to proxy.golang.org."
    GOPATH="${GOPATH:-$TOOLCHAIN_DIR/gopath}" \
    GOCACHE="${GOCACHE:-$TOOLCHAIN_DIR/gocache}" \
    GOBIN="$gobin" \
      "$go" install "google.golang.org/grpc/cmd/protoc-gen-go-grpc@$PROTOC_GEN_GO_GRPC_VERSION" \
      || fail "Could not install the pinned protoc-gen-go-grpc $PROTOC_GEN_GO_GRPC_VERSION. Check network access to proxy.golang.org."
  fi
  printf '%s\n' "$gobin"
}

generate_go() {
  local output_directory=$1
  local protoc gobin
  protoc="$(ensure_protoc)"
  gobin="$(ensure_go_plugins)"

  mkdir -p "$output_directory"
  "$protoc" \
    -I "$PROTO_DIR" \
    -I "$TOOLCHAIN_DIR/protoc/$PROTOC_VERSION/include" \
    --plugin="protoc-gen-go=$gobin/protoc-gen-go" \
    --go_out="$output_directory" \
    --go_opt="module=$GO_MODULE_PATH" \
    --go_opt="M$BYTESTREAM_PROTO=$BYTESTREAM_GO_IMPORT_PATH" \
    --plugin="protoc-gen-go-grpc=$gobin/protoc-gen-go-grpc" \
    --go-grpc_out="$output_directory" \
    --go-grpc_opt="module=$GO_MODULE_PATH" \
    --go-grpc_opt="M$BYTESTREAM_PROTO=$BYTESTREAM_GO_IMPORT_PATH" \
    "${PROTOS[@]}" \
    || fail "protoc failed while generating Go bindings."
}

generate_python() {
  local output_directory=$1
  command -v uv >/dev/null 2>&1 \
    || fail "uv is required to generate Python bindings (the pinned grpcio-tools generator is fetched on first use)."
  (cd "$REPO_ROOT" && uv run --no-project --with "grpcio-tools==$GRPCIO_TOOLS_VERSION" \
    python -m grpc_tools.protoc \
    -I "$PROTO_DIR" \
    --python_out="$output_directory" \
    --grpc_python_out="$output_directory" \
    "${PROTOS[@]}") \
    || fail "grpc_tools.protoc failed while generating Python bindings."
}

generate_envoy_ext_proc_python() {
  local output_directory=$1
  local -a protos=()
  local path
  while IFS= read -r path; do
    protos+=("$path")
  done < <(cd "$ENVOY_EXT_PROC_PROTO_DIR" && find "${ENVOY_EXT_PROC_PACKAGES[@]}" -name '*.proto' | sort)
  (cd "$REPO_ROOT" && uv run --no-project --with "grpcio-tools==$GRPCIO_TOOLS_VERSION" \
    python -m grpc_tools.protoc \
    -I "$ENVOY_EXT_PROC_PROTO_DIR" \
    --python_out="$output_directory" \
    --grpc_python_out="$output_directory" \
    "${protos[@]}") \
    || fail "grpc_tools.protoc failed while generating the Envoy external processing Python bindings."
}

# Every generated file of the vendored Envoy protos, relative to a root.
envoy_ext_proc_generated_files() {
  local root=$1
  (cd "$root" && find "${ENVOY_EXT_PROC_PACKAGES[@]}" -type f -name '*_pb2*.py' 2>/dev/null | sort)
}

compare_envoy_ext_proc_python() {
  local fresh_directory=$1
  local -a differences=()
  local path
  while IFS= read -r path; do
    if [[ ! -f "$ENVOY_EXT_PROC_PYTHON_ROOT/$path" ]]; then
      differences+=("$ENVOY_EXT_PROC_PYTHON_ROOT/$path (missing from the committed bindings)")
    elif ! cmp -s "$ENVOY_EXT_PROC_PYTHON_ROOT/$path" "$fresh_directory/$path"; then
      differences+=("$ENVOY_EXT_PROC_PYTHON_ROOT/$path (differs)")
    fi
  done < <(envoy_ext_proc_generated_files "$fresh_directory")
  while IFS= read -r path; do
    [[ -f "$fresh_directory/$path" ]] \
      || differences+=("$ENVOY_EXT_PROC_PYTHON_ROOT/$path (no vendored proto generates it)")
  done < <(envoy_ext_proc_generated_files "$ENVOY_EXT_PROC_PYTHON_ROOT")
  if ((${#differences[@]} > 0)); then
    printf 'Error: the committed Envoy external processing Python bindings are stale:\n' >&2
    printf '  %s\n' "${differences[@]}" >&2
    printf 'Regenerate them with contracts/gen/generate.sh python and commit the result.\n' >&2
    exit 1
  fi
}

regenerate_envoy_ext_proc_python() {
  local package
  for package in "${ENVOY_EXT_PROC_PACKAGES[@]}"; do
    # Only this script writes these trees; a binding whose proto left the vendored set
    # must not stay behind.
    if [[ -d "$ENVOY_EXT_PROC_PYTHON_ROOT/$package" ]]; then
      find "$ENVOY_EXT_PROC_PYTHON_ROOT/$package" -type f -name '*_pb2*.py' -delete
    fi
  done
  generate_envoy_ext_proc_python "$ENVOY_EXT_PROC_PYTHON_ROOT"
}

compare_generated() {
  local language=$1 expected_directory=$2 actual_directory=$3
  local -a differences=()
  local path
  while IFS= read -r path; do
    [[ -e "$expected_directory/$path" ]] || differences+=("$path (missing from the committed bindings)")
    [[ -f "$expected_directory/$path" ]] && \
      ! cmp -s "$expected_directory/$path" "$actual_directory/$path" && \
      differences+=("$path (differs)")
  done < <(cd "$actual_directory" && find . -type f -name '*.pb.go' -o -type f -name '*_pb2.py' | sort)
  if ((${#differences[@]} > 0)); then
    printf 'Error: the committed %s bindings are stale:\n' "$language" >&2
    printf '  %s\n' "${differences[@]}" >&2
    printf 'Regenerate them with contracts/gen/generate.sh %s and commit the result.\n' "$language" >&2
    exit 1
  fi
}

sync_python_component_copies() {
  local shared_root="${PYTHON_COPY_ROOTS[0]}"
  local root path
  for root in "${PYTHON_COPY_ROOTS[@]:1}"; do
    for path in "${PYTHON_GENERATED_FILES[@]}"; do
      mkdir -p "$root/$(dirname "$path")"
      cp "$shared_root/$path" "$root/$path" \
        || fail "Could not copy $shared_root/$path to $root/$path."
    done
  done
}

compare_generated_python_copies() {
  local fresh_directory=$1
  local root path
  local -a differences=()
  for root in "${PYTHON_COPY_ROOTS[@]}"; do
    for path in "${PYTHON_GENERATED_FILES[@]}"; do
      if [[ ! -f "$root/$path" ]]; then
        differences+=("$root/$path (missing from the committed copies)")
      elif ! cmp -s "$root/$path" "$fresh_directory/$path"; then
        differences+=("$root/$path (differs)")
      fi
    done
  done
  if ((${#differences[@]} > 0)); then
    printf 'Error: the committed Python bindings are stale:\n' >&2
    printf '  %s\n' "${differences[@]}" >&2
    printf 'Regenerate them with contracts/gen/generate.sh python and commit the result.\n' >&2
    exit 1
  fi
}

# The known errors (docs/architecture/error-reports.md): one
# canonical file, and the copies each plane embeds. A copy is the file byte for
# byte, so --check is a comparison and no tool is needed.
KNOWN_ERRORS_SOURCE="$REPO_ROOT/contracts/error-codes/known-errors.yaml"
KNOWN_ERRORS_COPIES=(
  "$REPO_ROOT/planes/inference/lifecycle-manager/internal/knownerrors/known-errors.yaml"
  "$REPO_ROOT/planes/control/backend/control_plane/known_errors.yaml"
)

sync_known_errors() {
  local copy
  for copy in "${KNOWN_ERRORS_COPIES[@]}"; do
    mkdir -p "$(dirname -- "$copy")"
    cp "$KNOWN_ERRORS_SOURCE" "$copy"
  done
}

check_known_errors() {
  local copy stale=()
  for copy in "${KNOWN_ERRORS_COPIES[@]}"; do
    if ! cmp -s "$KNOWN_ERRORS_SOURCE" "$copy"; then
      stale+=("${copy#"$REPO_ROOT"/}")
    fi
  done
  if ((${#stale[@]} > 0)); then
    fail "These copies of contracts/error-codes/known-errors.yaml differ from it: ${stale[*]}. Run: contracts/gen/generate.sh known-errors"
  fi
}

language=""
check_only=false
while (($# > 0)); do
  case "$1" in
    go) language="go"; shift ;;
    python) language="python"; shift ;;
    known-errors) language="known-errors"; shift ;;
    --check) check_only=true; shift ;;
    *) fail "Unknown argument: $1. Usage: contracts/gen/generate.sh {go|python|known-errors} [--check]." ;;
  esac
done
[[ -n "$language" ]] || fail "Choose a target: contracts/gen/generate.sh {go|python|known-errors} [--check]."

if [[ "$language" == known-errors ]]; then
  if [[ "$check_only" == true ]]; then
    check_known_errors
    log "Every copy of contracts/error-codes/known-errors.yaml matches it."
  else
    sync_known_errors
    log "contracts/error-codes/known-errors.yaml copied into the lifecycle manager and the control plane backend."
  fi
  exit 0
fi

if [[ "$language" == go ]]; then
  if [[ "$check_only" == true ]]; then
    temporary_directory="$(mktemp -d)"
    trap 'rm -rf "$temporary_directory"' EXIT
    generate_go "$temporary_directory"
    compare_generated go "$REPO_ROOT/contracts/gen/go" "$temporary_directory"
    log "Committed Go bindings match a fresh pinned protoc run."
  else
    generate_go "$REPO_ROOT/contracts/gen/go"
    log "Go bindings regenerated under contracts/gen/go."
  fi
else
  if [[ "$check_only" == true ]]; then
    temporary_directory="$(mktemp -d)"
    trap 'rm -rf "$temporary_directory"' EXIT
    generate_python "$temporary_directory"
    compare_generated_python_copies "$temporary_directory"
    mkdir -p "$temporary_directory/envoy-ext-proc"
    generate_envoy_ext_proc_python "$temporary_directory/envoy-ext-proc"
    compare_envoy_ext_proc_python "$temporary_directory/envoy-ext-proc"
    log "Every committed Python binding copy matches a fresh pinned grpcio-tools run."
  else
    generate_python "$REPO_ROOT/contracts/gen/python"
    sync_python_component_copies
    regenerate_envoy_ext_proc_python
    log "Python bindings regenerated under contracts/gen/python and synced to every committed component copy; the Envoy external processing bindings regenerated under planes/control/api-gateway."
  fi
fi
