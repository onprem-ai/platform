#!/usr/bin/env bash
# Set up a fresh development machine: the one command a new machine needs
# before ./dev/run-dev.sh.
#
# System level (root), in the places a developer expects them:
#   - Go at /usr/local/go (Go's official location), go and gofmt linked
#     into /usr/local/bin, which every shell already has on PATH -- no
#     profile edit, no re-login;
#   - through apt (Debian, Ubuntu) or dnf (Rocky, Alma, RHEL, Fedora):
#     Docker with its compose plugin, started and enabled at boot, and the
#     tools the dev scripts and gates call (tmux, curl, lsof, unzip, python3,
#     git, ps, hostname, tar, gzip, jq, openssl, and gcc for the NVML
#     binding's cgo), and Docker's buildx plugin;
#   - the machine's certificate authorities folder,
#     /etc/onprem-ai/trusted-certificate-authorities (empty, owned by root),
#     which the development control plane mounts as an installed one does.
# User level (the human who ran sudo), in each tool's standard place:
#   - uv at ~/.local/bin/uv (Astral's own location); uv provides the Python
#     each project's requires-python names;
#   - fnm at ~/.local/share/fnm, with the Node version .nvmrc pins, and one
#     line in ~/.bashrc that activates fnm (and switches Node on cd);
#   - the projects' dependencies from their lockfiles, installed exactly as
#     the lock pins them (uv sync --frozen for the backend and the API
#     gateway, npm ci for the frontend);
#   - the pinned quality-gate tools (dev/go-quality.sh --lint).
# It ends by proving the result from a fresh login shell.
#
# Usage:
#   sudo dev/setup.sh           install whatever is missing (idempotent)
#   dev/setup.sh --check        report what is missing; changes nothing,
#                               needs no privileges (what an agent runs)
#
# Versions: Go is the go directive in the lifecycle manager's go.mod; uv is
# the version the backend image copies; Node is .nvmrc (the frontend image's
# and CI's major). Every archive this script downloads is verified against
# the SHA-256 pinned below before it is unpacked; Node itself is fetched and
# checksum-verified by fnm. A version bump updates its digests in the same
# change -- the setup CI job (Dev Setup) fails until it does.

set -Eeuo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
GO_MOD="$REPO_ROOT/planes/inference/lifecycle-manager/go.mod"
GO_ROOT="/usr/local/go"
LINK_DIRECTORY="/usr/local/bin"

# The official archive digests (https://go.dev/dl/?mode=json), per
# architecture, for the version go.mod pins.
declare -A GO_SHA256=(
  [linux-amd64]="7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840"
  [linux-arm64]="3392582988a273a87ab5043ee1b2c9c17a2c3c00580bf9326c47a2e0aaaeac92"
)
GO_SHA256_VERSION="1.27.4"

# uv, the version planes/control/backend/Dockerfile copies into the image
# (https://github.com/astral-sh/uv/releases), and fnm
# (https://github.com/Schniz/fnm/releases), with their release digests.
UV_VERSION="0.11.19"
declare -A UV_SHA256=(
  [linux-amd64]="7035608168e106375b36d0c818d537a889c51a8625fe7f8f7cad5e62b947c368"
  [linux-arm64]="83b13ab184a45b7d9a3b0e4b10eaebd50ad41e66cb16dcce8e60aa7be13ae399"
)
declare -A UV_ARCHIVE=(
  [linux-amd64]="uv-x86_64-unknown-linux-gnu"
  [linux-arm64]="uv-aarch64-unknown-linux-gnu"
)
FNM_VERSION="v1.39.0"
declare -A FNM_SHA256=(
  [linux-amd64]="7807664f39d39fc518da1c35ba0181e4b3267603c4b1dedeb4b5fc6ae440a224"
  [linux-arm64]="4eaff58b2c5bf30d0934027572dd0b5bbb60d2a1af309230b53662d4b1d45599"
)
declare -A FNM_ARCHIVE=(
  [linux-amd64]="fnm-linux.zip"
  [linux-arm64]="fnm-arm64.zip"
)
NODE_VERSION_FILE="$REPO_ROOT/.nvmrc"
UV_PROJECTS=(planes/control/backend planes/control/api-gateway)
NPM_PROJECTS=(planes/control/frontend)
# shellcheck disable=SC2016 # written verbatim into ~/.bashrc, expanded there
FNM_BASHRC_BLOCK='
# fnm (Node version manager), added by dev/setup.sh
export PATH="$HOME/.local/share/fnm:$PATH"
eval "$(fnm env --use-on-cd --shell bash)"'

fail() { printf 'Error: %s\n' "$*" >&2; exit 1; }
log() { printf '\n==> %s\n' "$*"; }
ok() { printf '  ok       %s\n' "$*"; }
missing() { printf '  MISSING  %s\n' "$*"; MISSING_COUNT=$((MISSING_COUNT + 1)); }

MISSING_COUNT=0
MODE="install"
case "${1:-}" in
  "") ;;
  --check) MODE="check" ;;
  -h|--help) sed -n '2,36p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 0 ;;
  *) fail "Unknown option '$1'. Run 'dev/setup.sh --help'." ;;
esac

go_version_wanted() {
  local version
  version="$(awk '$1 == "go" { print $2; exit }' "$GO_MOD")"
  [[ -n "$version" ]] || fail "No go directive found in $GO_MOD."
  printf '%s\n' "$version"
}

platform() {
  local os arch
  os="$(uname -s)"
  arch="$(uname -m)"
  [[ "$os" == "Linux" ]] || fail "dev/setup.sh supports Linux development machines; this is $os. Install Go $(go_version_wanted) from https://go.dev/dl/, Docker, and tmux by hand."
  case "$arch" in
    x86_64|amd64) printf 'linux-amd64\n' ;;
    aarch64|arm64) printf 'linux-arm64\n' ;;
    *) fail "No pinned Go archive for architecture '$arch'." ;;
  esac
}

# The Go this machine resolves from a fresh login shell -- the shell a new
# terminal or agent gets -- not from this script's own environment.
fresh_shell_go_version() {
  env -i HOME="$HOME" bash -lc 'go env GOVERSION' 2>/dev/null || true
}

# Two separate facts, fixed separately: the toolchain itself (a download
# only when it is missing or the wrong version) and the links that put it on
# every shell's PATH (cheap, always ensured).
go_installed() {
  local wanted="$1"
  [[ -x "$GO_ROOT/bin/go" ]] || return 1
  [[ "$("$GO_ROOT/bin/go" env GOVERSION 2>/dev/null)" == "go$wanted" ]] || return 1
}

go_linked() {
  local tool
  for tool in go gofmt; do
    [[ "$(readlink -f "$LINK_DIRECTORY/$tool" 2>/dev/null)" == "$(readlink -f "$GO_ROOT/bin/$tool")" ]] || return 1
  done
}

link_go() {
  if go_linked; then return 0; fi
  ln -sf "$GO_ROOT/bin/go" "$LINK_DIRECTORY/go"
  ln -sf "$GO_ROOT/bin/gofmt" "$LINK_DIRECTORY/gofmt"
  log "Linked go and gofmt into $LINK_DIRECTORY"
}

have() { command -v "$1" >/dev/null 2>&1; }

docker_compose_ready() { have docker && docker compose version >/dev/null 2>&1; }
# ./dev/run-dev.sh builds the control plane's images through Compose, which
# needs BuildKit's buildx plugin (COPY --chmod, TARGETARCH). Ubuntu's docker.io
# only suggests it; Docker's own rpm only recommends it.
docker_buildx_ready() { have docker && docker buildx version >/dev/null 2>&1; }

# Docker access, three separate facts with three separate fixes: the daemon
# runs (setup starts it), the developer is in the docker group (setup adds
# them), and their login session carries that group. The last one only a new
# process tree gives: a process keeps the groups it started with, so a member
# added later is refused by the socket until they log in again. A tmux server
# started before that keeps the old groups for every shell it opens, even
# after a new login attaches to it.
#
# Only where systemd manages Docker can this script start it, so only there
# is a stopped daemon a missing prerequisite. A machine without systemd as its
# init (a container, as in the Dev Setup CI job) starts it its own way, and
# ./dev/run-dev.sh names a daemon that does not answer.
docker_managed_by_systemd() {
  [[ -d /run/systemd/system ]] && systemctl list-unit-files docker.service >/dev/null 2>&1
}

docker_group_id() { getent group docker | cut -d: -f3; }

# Membership as the group database records it (what the next login gets).
user_in_docker_group() { id -nG "$1" 2>/dev/null | tr ' ' '\n' | grep -qx docker; }

# The group ids of the developer's shell: this process's own when they run
# --check themselves; under sudo, those of the shell that ran sudo (the
# nearest ancestor whose real and effective user are the developer -- sudo
# itself runs with effective user root, so it is skipped).
developer_session_group_ids() {
  if [[ -z "${SUDO_UID:-}" ]]; then id -G; return 0; fi
  local pid="$PPID" real effective
  while [[ "$pid" -gt 1 && -r "/proc/$pid/status" ]]; do
    read -r real effective < <(awk '/^Uid:/ {print $2, $3}' "/proc/$pid/status")
    if [[ "$real" == "$SUDO_UID" && "$effective" == "$SUDO_UID" ]]; then
      awk '/^Groups:/ {$1 = ""; print}' "/proc/$pid/status"
      return 0
    fi
    pid="$(awk '/^PPid:/ {print $2}' "/proc/$pid/status")"
  done
  return 1
}

# Set when the developer's current shell started before they joined the
# docker group: the machine is ready (./dev/run-dev.sh adds the group itself),
# and the closing note says why a docker command typed there is refused.
RELOGIN_NEEDED=false

docker_access_report() {
  local gid session_groups reason daemon_checked=false
  if docker_managed_by_systemd; then
    if systemctl is-active --quiet docker; then ok "the Docker daemon is running"; daemon_checked=true; else missing "the Docker daemon is running"; fi
  else
    printf '  SKIPPED  the Docker daemon is running (systemd does not manage Docker here; start it your own way)\n'
  fi
  gid="$(docker_group_id)"
  if [[ -z "$gid" ]]; then missing "a docker group on this machine"; return 0; fi
  if user_in_docker_group "$DEVELOPER"; then ok "$DEVELOPER is in the docker group"; else missing "$DEVELOPER is in the docker group"; return 0; fi
  if ! session_groups="$(developer_session_group_ids)"; then
    printf '  UNKNOWN  whether your shell has the docker group (no shell of %s found above sudo); run dev/setup.sh --check as yourself\n' "$DEVELOPER"
    return 0
  fi
  if ! tr ' ' '\n' <<<"$session_groups" | grep -qx "$gid"; then
    # Not a missing prerequisite: ./dev/run-dev.sh continues with the docker
    # group itself (sg docker, as newgrp would). Only a bare docker command
    # typed in this shell is refused, and that is what the note explains.
    ok "$DEVELOPER may use Docker (this shell started before joining the docker group; ./dev/run-dev.sh adds the group itself)"
    RELOGIN_NEEDED=true
    return 0
  fi
  ok "this shell has the docker group"
  # Run as the developer with a daemon that runs, prove it end to end.
  if [[ -z "${SUDO_UID:-}" && "$daemon_checked" == true ]]; then
    if reason="$(docker info 2>&1 >/dev/null)"; then
      ok "docker info answers for $DEVELOPER"
    else
      missing "docker info answers for $DEVELOPER (Docker's reason: $reason)"
    fi
  fi
}

relogin_instructions() {
  printf '\nNote: this shell started before you joined the docker group. ./dev/run-dev.sh handles that by itself,\n'
  printf 'but a docker command you type here is refused until you run "newgrp docker" or log in again.\n'
  printf 'A tmux server started before you joined keeps the old groups for every shell it opens, also after a\n'
  printf 'new login attaches to it: end it with "tmux kill-server" before you log in again.\n'
}

need_root() {
  [[ "$(id -u)" == "0" ]] || fail "Installing needs root: run 'sudo dev/setup.sh'. ('dev/setup.sh --check' reports what is missing without changing anything.)"
}

# One scratch directory for every download, created in main's shell (never
# inside a $(...) subshell, whose EXIT trap would delete it at once) and
# removed on every exit path. Readable by the developer, because the
# user-level installs unpack from it as that user.
SCRATCH_DIRECTORY=""
make_scratch() {
  SCRATCH_DIRECTORY="$(mktemp -d)"
  chmod 755 "$SCRATCH_DIRECTORY"
  trap 'rm -rf "$SCRATCH_DIRECTORY"' EXIT
}

# download_verified URL NAME SHA256: downloads into the scratch directory
# and refuses anything whose digest is not the pinned one. A download that
# fails says so with curl's own reason, never as a digest mismatch.
download_verified() {
  local url="$1" name="$2" digest="$3"
  curl -fsSL --retry 3 -o "$SCRATCH_DIRECTORY/$name" "$url" \
    || fail "Downloading $url failed (curl's reason is above); nothing was installed."
  printf '%s  %s\n' "$digest" "$SCRATCH_DIRECTORY/$name" | sha256sum -c --quiet - \
    || fail "The downloaded $name does not match its pinned SHA-256; nothing was installed."
  chmod 644 "$SCRATCH_DIRECTORY/$name"
  printf '%s\n' "$SCRATCH_DIRECTORY/$name"
}

install_go() {
  local wanted="$1" target="$2" archive
  [[ "$wanted" == "$GO_SHA256_VERSION" ]] || fail "go.mod pins Go $wanted, but dev/setup.sh carries the digests for Go $GO_SHA256_VERSION. Update GO_SHA256 and GO_SHA256_VERSION from https://go.dev/dl/?mode=json in the same change as the go.mod bump."
  log "Downloading Go $wanted ($target)"
  archive="$(download_verified "https://go.dev/dl/go${wanted}.${target}.tar.gz" "go${wanted}.${target}.tar.gz" "${GO_SHA256[$target]}")"
  log "Installing Go $wanted at $GO_ROOT"
  rm -rf "$GO_ROOT"
  tar -C "$(dirname "$GO_ROOT")" -xzf "$archive"
}

# --- User level: everything below runs as the developer, never as root, so
# the files land in their home and their workspace, owned by them. ---

# as_user CMD...: a login shell of the invoking developer, with uv, fnm and
# the linked Go on its PATH (a fresh login shell is exactly what they will
# get). $LINK_DIRECTORY is named explicitly: the PATH sudo hands over is its
# secure_path, which on Red Hat family systems has no /usr/local/bin, and
# their /etc/profile does not add it either.
as_user() {
  sudo -u "$DEVELOPER" -H bash -lc "export PATH=\"\$HOME/.local/bin:\$HOME/.local/share/fnm:$LINK_DIRECTORY:\$PATH\"; $*"
}

user_home() { getent passwd "$1" | cut -d: -f6; }

node_version_wanted() {
  [[ -f "$NODE_VERSION_FILE" ]] || fail "No $NODE_VERSION_FILE: the Node version the frontend needs is pinned there."
  tr -d ' \n' < "$NODE_VERSION_FILE"
}

node_is_installed() {
  local installed=("$1/.local/share/fnm/node-versions/v$2".*)
  [[ -d "${installed[0]}" ]]
}

uv_is_ready() {
  local uv="$1/.local/bin/uv"
  [[ -x "$uv" ]] && [[ "$("$uv" --version 2>/dev/null | awk '{print $2}')" == "$UV_VERSION" ]]
}

fnm_is_ready() {
  local fnm="$1/.local/share/fnm/fnm"
  [[ -x "$fnm" ]] && [[ "$("$fnm" --version 2>/dev/null | awk '{print "v"$2}')" == "$FNM_VERSION" ]]
}

install_uv() {
  local target="$1" home archive
  home="$(user_home "$DEVELOPER")"
  if uv_is_ready "$home"; then log "uv $UV_VERSION is already installed at ~/.local/bin/uv"; return 0; fi
  log "Installing uv $UV_VERSION at ~/.local/bin/uv"
  archive="$(download_verified \
    "https://github.com/astral-sh/uv/releases/download/$UV_VERSION/${UV_ARCHIVE[$target]}.tar.gz" \
    "${UV_ARCHIVE[$target]}.tar.gz" "${UV_SHA256[$target]}")"
  as_user "mkdir -p ~/.local/bin && tar -xzf '$archive' -C ~/.local/bin --strip-components=1 '${UV_ARCHIVE[$target]}/uv' '${UV_ARCHIVE[$target]}/uvx'"
}

install_fnm_and_node() {
  local target="$1" node_version home archive
  node_version="$(node_version_wanted)"
  home="$(user_home "$DEVELOPER")"
  if fnm_is_ready "$home"; then
    log "fnm $FNM_VERSION is already installed at ~/.local/share/fnm"
  else
    log "Installing fnm $FNM_VERSION at ~/.local/share/fnm"
    archive="$(download_verified \
      "https://github.com/Schniz/fnm/releases/download/$FNM_VERSION/${FNM_ARCHIVE[$target]}" \
      "${FNM_ARCHIVE[$target]}" "${FNM_SHA256[$target]}")"
    as_user "mkdir -p ~/.local/share/fnm && unzip -o -q '$archive' -d ~/.local/share/fnm && chmod +x ~/.local/share/fnm/fnm"
  fi
  # fnm's documented activation, once; it also makes cd into this
  # repository switch to the .nvmrc version.
  if ! grep -qF "fnm env --use-on-cd" "$home/.bashrc" 2>/dev/null; then
    log "Activating fnm in ~/.bashrc"
    printf '%s\n' "$FNM_BASHRC_BLOCK" | sudo -u "$DEVELOPER" tee -a "$home/.bashrc" >/dev/null
  fi
  if node_is_installed "$home" "$node_version"; then
    log "Node $node_version (from .nvmrc) is already installed with fnm"
  else
    log "Installing Node $node_version with fnm (from .nvmrc)"
    as_user "fnm install '$node_version' >/dev/null"
  fi
  as_user "fnm default '$node_version'"
}

install_dependencies() {
  local project
  for project in "${UV_PROJECTS[@]}"; do
    # --frozen, not --locked: the lock carries the supply-chain pin
    # (exclude-newer, the deliberate act that froze it), and a --locked
    # re-check reads that pin as a removed option and refuses -- the same
    # reason the publish workflow and dev/gates.sh install with --frozen.
    log "Installing $project's dependencies (uv sync --frozen)"
    as_user "cd '$REPO_ROOT/$project' && uv sync --frozen --quiet" \
      || fail "uv sync --frozen failed in $project; the reason is above."
  done
  for project in "${NPM_PROJECTS[@]}"; do
    # Docker creates a bind-mount source as root; a root-owned empty
    # node_modules here would refuse npm ci with EACCES.
    if [[ -d "$REPO_ROOT/$project/node_modules" && "$(stat -c %U "$REPO_ROOT/$project/node_modules")" == "root" ]]; then
      rmdir "$REPO_ROOT/$project/node_modules" 2>/dev/null \
        || fail "$project/node_modules is owned by root and not empty; remove it and rerun."
    fi
    log "Installing $project's dependencies (npm ci)"
    as_user "eval \"\$(fnm env --shell bash)\" && cd '$REPO_ROOT/$project' && fnm use --silent-if-unchanged '$(node_version_wanted)' && npm ci --no-audit --no-fund --loglevel=error" \
      || fail "npm ci failed in $project; the reason is above."
  done
}

install_apt_packages() {
  local packages=("$@")
  [[ ${#packages[@]} -gt 0 ]] || return 0
  log "Installing with apt: ${packages[*]}"
  # One retry with a fresh index: a mirror mid-sync answers 404 for an
  # archive its index still names, and the second pass usually succeeds.
  local attempt
  for attempt in 1 2; do
    if DEBIAN_FRONTEND=noninteractive apt-get update -qq \
      && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "${packages[@]}"; then
      return 0
    fi
    [[ "$attempt" == 1 ]] && log "apt failed (the reason is above); refreshing the package index and retrying once"
  done
  fail "apt could not install ${packages[*]}; the reason is above. Check this machine's network and apt sources, then rerun 'sudo dev/setup.sh'."
}

# Red Hat family (Rocky, Alma, RHEL, Fedora): Docker comes from Docker's own
# repository (the distribution ships Podman, not Docker), which is added when
# the machine has none.
DOCKER_RPM_REPO_FILE="/etc/yum.repos.d/docker-ce.repo"

add_docker_rpm_repository() {
  if dnf repolist --enabled 2>/dev/null | grep -q '^docker-ce-stable'; then return 0; fi
  local distribution
  # shellcheck disable=SC1091 # the running system's file
  distribution="$(. /etc/os-release && [[ "${ID:-}" == fedora ]] && echo fedora || echo rhel)"
  log "Adding Docker's package repository ($DOCKER_RPM_REPO_FILE)"
  curl -fsSL --retry 3 -o "$DOCKER_RPM_REPO_FILE" "https://download.docker.com/linux/$distribution/docker-ce.repo" \
    || fail "Downloading Docker's repository file failed (curl's reason is above); nothing was installed."
}

install_dnf_packages() {
  local packages=("$@")
  [[ ${#packages[@]} -gt 0 ]] || return 0
  if printf '%s\n' "${packages[@]}" | grep -qx docker-ce; then add_docker_rpm_repository; fi
  log "Installing with dnf: ${packages[*]}"
  # --refresh: a mirror mid-sync answers 404 for a package its cached
  # metadata still names; fresh metadata avoids the stale half.
  dnf install -y -q --refresh "${packages[@]}" \
    || fail "dnf could not install ${packages[*]}; the reason is above. A repository that fails its metadata or signature check stops every install: fix or disable it ('dnf repolist' lists them), then rerun 'sudo dev/setup.sh'."
}

# The system packages, through the machine's own package manager: the names
# differ between the two families, the tools they provide do not.
install_system_packages() {
  local packages=()
  if have apt-get; then
    have curl || packages+=(curl ca-certificates)
    have tmux || packages+=(tmux)
    have lsof || packages+=(lsof)
    have python3 || packages+=(python3)
    have gcc || packages+=(gcc libc6-dev)
    have unzip || packages+=(unzip)
    have git || packages+=(git)
    have ps || packages+=(procps)
    have hostname || packages+=(hostname)
    have tar || packages+=(tar)
    have gzip || packages+=(gzip)
    have jq || packages+=(jq)
    have openssl || packages+=(openssl)
    docker_compose_ready || packages+=(docker.io docker-compose-v2)
    docker_buildx_ready || packages+=(docker-buildx)
    install_apt_packages "${packages[@]}"
  elif have dnf; then
    have curl || packages+=(curl ca-certificates)
    have tmux || packages+=(tmux)
    have lsof || packages+=(lsof)
    have python3 || packages+=(python3)
    have gcc || packages+=(gcc glibc-devel)
    have unzip || packages+=(unzip)
    have git || packages+=(git)
    have ps || packages+=(procps-ng)
    have hostname || packages+=(hostname)
    have tar || packages+=(tar)
    have gzip || packages+=(gzip)
    have jq || packages+=(jq)
    have openssl || packages+=(openssl)
    docker_compose_ready || packages+=(docker-ce docker-ce-cli containerd.io docker-compose-plugin)
    docker_buildx_ready || packages+=(docker-buildx-plugin)
    install_dnf_packages "${packages[@]}"
  else
    have curl && have tmux && have lsof && have python3 && have gcc && have unzip && have git && have ps && have hostname && have tar && have gzip && have jq && have openssl && docker_compose_ready && docker_buildx_ready \
      || fail "This machine has neither apt nor dnf. Install curl, tmux, lsof, python3, gcc, unzip, git, ps (procps), hostname, tar, gzip, jq, openssl, and Docker with its compose and buildx plugins with its package manager, then rerun 'sudo dev/setup.sh'."
  fi
  # A Docker package does not always start its daemon (Docker's own rpm
  # never does); the dev stack needs it running now and after a reboot.
  # A machine without systemd as its init (a container) starts it its own way.
  if [[ -d /run/systemd/system ]] && systemctl list-unit-files docker.service >/dev/null 2>&1 \
    && ! systemctl is-active --quiet docker; then
    log "Starting Docker and enabling it at boot"
    systemctl enable --now docker || fail "systemctl could not start Docker; the reason is above ('journalctl -u docker' has the daemon's own log)."
  fi
}

# The machine's own certificate authorities folder, which the development
# control plane mounts as an installed one does
# (docs/proposals/trusted-certificate-authorities-per-machine.md). Owned by
# root and writable by root only: the planes refuse a folder that group or
# others can write.
MACHINE_TRUSTED_CERTIFICATE_AUTHORITIES_FOLDER=/etc/onprem-ai/trusted-certificate-authorities
machine_trusted_certificate_authorities_folder_problem() {
  local folder="$MACHINE_TRUSTED_CERTIFICATE_AUTHORITIES_FOLDER" mode
  [[ -d "$folder" ]] || { printf 'it does not exist'; return; }
  mode="$(stat -c '%a' "$folder")"
  (( (8#$mode & 8#022) == 0 )) || printf 'group or others can write it (mode %s); the planes refuse it' "$mode"
}
create_machine_trusted_certificate_authorities_folder() {
  [[ -d "$MACHINE_TRUSTED_CERTIFICATE_AUTHORITIES_FOLDER" ]] && return 0
  log "Creating $MACHINE_TRUSTED_CERTIFICATE_AUTHORITIES_FOLDER (empty: put a .pem or .crt file in it to trust your own certificate authority)"
  install -d -m 0755 -o root -g root "$MACHINE_TRUSTED_CERTIFICATE_AUTHORITIES_FOLDER" \
    || fail "install could not create $MACHINE_TRUSTED_CERTIFICATE_AUTHORITIES_FOLDER; the reason is above."
}

report() {
  local wanted="$1" fresh
  log "Development machine check"
  if go_installed "$wanted"; then ok "Go $wanted at $GO_ROOT"; else missing "Go $wanted at $GO_ROOT"; fi
  if go_linked; then ok "go and gofmt linked into $LINK_DIRECTORY"; else missing "go and gofmt linked into $LINK_DIRECTORY"; fi
  fresh="$(fresh_shell_go_version)"
  if [[ "$fresh" == "go$wanted" ]]; then
    ok "a fresh login shell resolves go to go$wanted"
  else
    missing "a fresh login shell resolves go to go$wanted (it resolves: ${fresh:-no go at all})"
  fi
  if docker_compose_ready; then ok "docker with the compose plugin"; else missing "docker with the compose plugin"; fi
  if docker_buildx_ready; then ok "docker with the buildx plugin"; else missing "docker with the buildx plugin"; fi
  docker_access_report
  local folder_problem
  folder_problem="$(machine_trusted_certificate_authorities_folder_problem)"
  if [[ -z "$folder_problem" ]]; then
    ok "$MACHINE_TRUSTED_CERTIFICATE_AUTHORITIES_FOLDER"
  else
    missing "$MACHINE_TRUSTED_CERTIFICATE_AUTHORITIES_FOLDER ($folder_problem)"
  fi
  local tool
  # Every command the dev stack and the quality gates run on this machine
  # that a minimal Ubuntu or Rocky Linux install may lack: git
  # (dev/build-version.sh, the Go version check), ps and hostname
  # (./dev/run-dev.sh), tar and gzip (the toolchain archives), jq and openssl
  # (dev/gates.sh). A command both always ship (coreutils' sha256sum, getent,
  # sg, usermod) is not listed.
  for tool in tmux curl lsof unzip python3 gcc git ps hostname tar gzip jq openssl; do
    if have "$tool"; then ok "$tool"; else missing "$tool"; fi
  done

  # The developer's own tools and the projects' dependencies.
  local home node_version project
  home="$(user_home "$DEVELOPER")"
  node_version="$(node_version_wanted)"
  if uv_is_ready "$home"; then ok "uv $UV_VERSION at ~/.local/bin/uv"; else missing "uv $UV_VERSION at ~/.local/bin/uv"; fi
  if fnm_is_ready "$home"; then ok "fnm $FNM_VERSION at ~/.local/share/fnm"; else missing "fnm $FNM_VERSION at ~/.local/share/fnm"; fi
  if grep -qF "fnm env --use-on-cd" "$home/.bashrc" 2>/dev/null; then ok "fnm activated in ~/.bashrc"; else missing "fnm activated in ~/.bashrc"; fi
  if node_is_installed "$home" "$node_version"; then
    ok "Node $node_version (from .nvmrc) installed with fnm"
  else
    missing "Node $node_version (from .nvmrc) installed with fnm"
  fi
  for project in "${UV_PROJECTS[@]}"; do
    if [[ -x "$REPO_ROOT/$project/.venv/bin/python" ]]; then ok "$project dependencies (.venv)"; else missing "$project dependencies (.venv, uv sync --frozen)"; fi
  done
  for project in "${NPM_PROJECTS[@]}"; do
    if [[ -f "$REPO_ROOT/$project/node_modules/.package-lock.json" ]]; then ok "$project dependencies (node_modules)"; else missing "$project dependencies (node_modules, npm ci)"; fi
  done
}

main() {
  local wanted target
  wanted="$(go_version_wanted)"
  target="$(platform)"
  # The developer the user-level half installs for: whoever ran sudo, or,
  # for --check, whoever runs it.
  DEVELOPER="${SUDO_USER:-$(id -un)}"

  if [[ "$MODE" == "check" ]]; then
    report "$wanted"
    if [[ "$MISSING_COUNT" -gt 0 ]]; then
      printf '\n%d prerequisite(s) missing. Fix: run "sudo dev/setup.sh" (a human step: it installs into /usr/local).\n' "$MISSING_COUNT"
      [[ "$RELOGIN_NEEDED" == true ]] && relogin_instructions
      exit 1
    fi
    printf '\nThis machine is ready: ./dev/run-dev.sh starts the stack.\n'
    [[ "$RELOGIN_NEEDED" == true ]] && relogin_instructions
    return 0
  fi

  need_root
  make_scratch
  install_system_packages

  if go_installed "$wanted"; then
    log "Go $wanted is already installed at $GO_ROOT"
  else
    install_go "$wanted" "$target"
  fi
  link_go
  create_machine_trusted_certificate_authorities_folder

  # Docker without sudo for the human who ran this (the dev stack drives
  # docker as that user); takes effect at their next login, which the final
  # report says when their current shell lacks it.
  if [[ -n "${SUDO_USER:-}" ]] && getent group docker >/dev/null && ! user_in_docker_group "$SUDO_USER"; then
    usermod -aG docker "$SUDO_USER" \
      || fail "usermod could not add $SUDO_USER to the docker group; the reason is above."
    log "Added $SUDO_USER to the docker group (takes effect at the next login)"
  fi

  [[ -n "${SUDO_USER:-}" && "$SUDO_USER" != "root" ]] \
    || fail "Run this as your own user through sudo ('sudo dev/setup.sh'), not from a root shell: uv, fnm, Node, and the dependencies install into your home and workspace."
  install_uv "$target"
  install_fnm_and_node "$target"
  install_dependencies
  log "Provisioning the pinned quality-gate tools (dev/go-quality.sh --lint)"
  as_user "'$REPO_ROOT/dev/go-quality.sh' --lint >/dev/null" \
    || fail "dev/go-quality.sh --lint failed; run it directly to see the complete output."

  report "$wanted"
  if [[ "$MISSING_COUNT" -gt 0 ]]; then
    fail "$MISSING_COUNT prerequisite(s) still missing after setup; see the list above."
  fi
  printf '\nThis machine is ready: ./dev/run-dev.sh starts the stack.\n'
  [[ "$RELOGIN_NEEDED" == true ]] && relogin_instructions
  return 0
}

main
