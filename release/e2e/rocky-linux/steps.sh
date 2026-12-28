# shellcheck shell=bash
# The steps of run-machine-e2e.sh on-rocky-linux-with-podman, sourced by it. Its releases A,
# B and the broken D are built and published on the scratch release server and registry
# of this machine while the Rocky Linux machine starts.
#
# The machine is a virtual machine (KVM, in the container of the Dockerfile beside this
# file) from Rocky Linux's own cloud image, pinned by its digest: SELinux enforcing,
# firewalld on, and Podman as the container engine, with only the steps the install
# guide names for Podman. Everything else runs as an operator does it: the one-line
# install of both planes, the control plane's API, an update of both planes, and an
# update of the control plane to a release that never becomes healthy. The
# machine-specific faults this catches are those of issue #220: an engine socket that
# is not started, files a confined container may not read, a firewalld reload that
# drops the engine's networks, a relabel of the machine that takes labels away, and
# any SELinux denial.
#
#   E2E_ROCKY_IMAGE_DIRECTORY  where the Rocky Linux image is kept between runs
#                              (machine-e2e.yml caches it); default ~/.cache/onprem-ai-e2e
#   E2E_KEEP_MACHINES          1: keep the machine after a failure

ROCKY_IMAGE_NAME=Rocky-10-GenericCloud-Base-10.3-20261112.0.x86_64.qcow2
ROCKY_IMAGE_SHA256=68eae06d402c8b19e7dca06e85bdc43a3476089afa3ee20d93d0d43cf9871e9e
ROCKY_IMAGE_URL="https://dl.rockylinux.org/pub/rocky/10.3/images/x86_64/$ROCKY_IMAGE_NAME"
ROCKY_IMAGE_DIRECTORY="${E2E_ROCKY_IMAGE_DIRECTORY:-$HOME/.cache/onprem-ai-e2e}"
ROCKY_CONTAINER=machine-e2e-rocky-linux
ROCKY_SSH_PORT=2222
ROCKY_KEY="$WORK/rocky-linux/key"
# netavark's own unit, which writes Podman's network entries again after a
# firewalld reload; the keeper enables it.
NETAVARK_RELOAD_UNIT=netavark-firewalld-reload.service

# on_rocky <command>: as the machine's administrator, who may use sudo.
on_rocky() {
  ssh -q -i "$ROCKY_KEY" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o BatchMode=yes \
    -o ConnectTimeout=10 -o ServerAliveInterval=30 -p "$ROCKY_SSH_PORT" administrator@127.0.0.1 "$1"
}

rocky_diagnose() {
  printf '\n---- diagnostics of the Rocky Linux machine ----\n' >&2
  if ! on_rocky true 2>/dev/null; then
    printf 'The machine does not answer over SSH; the end of its console:\n' >&2
    tail -n 60 "$WORK/rocky-linux/console.log" >&2 2>/dev/null || true
    return 0
  fi
  on_rocky 'sudo podman ps --all --format "{{.Names}} {{.Status}}"' >&2 2>&1 || true
  on_rocky 'sudo onprem-ai-ctl status; sudo onprem-ai-ctl doctor' >&2 2>&1 || true
  # shellcheck disable=SC2016 # expanded on the machine
  on_rocky 'for c in $(sudo podman ps --all --format "{{.Names}}"); do
      state="$(sudo podman inspect "$c" --format "{{.State.Status}} {{.State.Health.Status}}")"
      case "$state" in "running healthy" | "running " | "exited ") continue ;; esac
      echo "== $c: $state"; sudo podman logs --tail 40 "$c" 2>&1
    done' >&2 2>&1 || true
  printf '\n---- SELinux denials ----\n' >&2
  on_rocky 'sudo ausearch -m AVC,USER_AVC -ts boot -i 2>/dev/null | grep -v nnp_transition | tail -n 60' >&2 2>&1 || true
  printf '\n---- the newest control plane update ----\n' >&2
  on_rocky "sudo sh -c 'latest=\$(ls -t $DATA_DIRECTORY/state/updates/*.log 2>/dev/null | head -1); [ -n \"\$latest\" ] && tail -n 80 \"\$latest\"; cat $DATA_DIRECTORY/state/update-status.json'" >&2 2>&1 || true
  on_rocky 'sudo journalctl -u onprem-ai-control-plane -u onprem-ai-inference-node -u onprem-ai-container-admission-control --no-pager -n 120' >&2 2>&1 || true
  on_rocky 'sudo firewall-cmd --list-all; systemctl is-active podman.socket netavark-firewalld-reload.service' >&2 2>&1 || true
}

stop_rocky_machine() {
  [[ -z "${ROCKY_START_PID:-}" ]] || kill "$ROCKY_START_PID" 2>/dev/null || true
  [[ -z "${ROCKY_REGISTRY_TUNNEL_PID:-}" ]] || kill "$ROCKY_REGISTRY_TUNNEL_PID" 2>/dev/null || true
  docker rm --force "$ROCKY_CONTAINER" >/dev/null 2>&1 || true
}

# The pinned image, downloaded once and kept; a file with another digest is
# never used.
rocky_image() {
  local image="$ROCKY_IMAGE_DIRECTORY/$ROCKY_IMAGE_NAME"
  mkdir -p "$ROCKY_IMAGE_DIRECTORY"
  if ! printf '%s  %s\n' "$ROCKY_IMAGE_SHA256" "$image" | sha256sum --check --status 2>/dev/null; then
    curl -fsSL --retry 3 -o "$image.part" "$ROCKY_IMAGE_URL" || fail "downloading $ROCKY_IMAGE_URL failed"
    printf '%s  %s\n' "$ROCKY_IMAGE_SHA256" "$image.part" | sha256sum --check --status ||
      fail "$ROCKY_IMAGE_URL does not have the pinned digest $ROCKY_IMAGE_SHA256: $(sha256sum "$image.part")"
    mv "$image.part" "$image"
  fi
  printf '%s' "$image"
}

# start_rocky_machine: boots the machine and prepares it as the install guide
# says for Podman: Podman, the docker command line with Docker's compose
# program, and firewalld on. Its control plane's three ports are this machine's
# 127.0.0.1 ports of the same numbers; they reach the machine's own network
# interface, so they pass its firewall.
start_rocky_machine() {
  local image cpus
  image="$(rocky_image)"
  mkdir -p "$WORK/rocky-linux"
  ssh-keygen -q -t ed25519 -N '' -C machine-e2e -f "$ROCKY_KEY"
  cat >"$WORK/rocky-linux/user-data" <<EOF
#cloud-config
users:
  - name: administrator
    sudo: ALL=(ALL) NOPASSWD:ALL
    ssh_authorized_keys: [$(cat "$ROCKY_KEY.pub")]
EOF
  printf 'instance-id: machine-e2e\nlocal-hostname: rocky-linux\n' >"$WORK/rocky-linux/meta-data"
  chmod a+rwx "$WORK/rocky-linux"
  # 10 GiB of a GitHub runner's 16, which leaves the releases' builds room; qemu
  # takes memory as the machine touches it.
  cpus=$(nproc); ((cpus <= 8)) || cpus=8
  docker build --quiet -t machine-e2e-rocky-linux-vm "$REPO_ROOT/release/e2e/rocky-linux" >/dev/null
  docker run -d --name "$ROCKY_CONTAINER" --device /dev/kvm --security-opt label=disable \
    -p "127.0.0.1:$ROCKY_SSH_PORT:$ROCKY_SSH_PORT" \
    -p "127.0.0.1:$ADMIN_PORT:$ADMIN_PORT" -p "127.0.0.1:$API_PORT:$API_PORT" -p "127.0.0.1:$NODE_CONNECT_PORT:$NODE_CONNECT_PORT" \
    -v "$WORK/rocky-linux:/vm" -v "$image:/base.qcow2:ro" machine-e2e-rocky-linux-vm sh -c "
      set -e
      qemu-img create -q -f qcow2 -F qcow2 -b /base.qcow2 /vm/disk.qcow2 80G
      cloud-localds /vm/seed.iso /vm/user-data /vm/meta-data
      exec qemu-system-x86_64 -enable-kvm -cpu host -smp $cpus -m 10240 -nographic \
        -drive file=/vm/disk.qcow2,if=virtio,cache=unsafe,discard=unmap -drive file=/vm/seed.iso,media=cdrom \
        -netdev user,id=n0,hostfwd=tcp::$ROCKY_SSH_PORT-:22,hostfwd=tcp::$ADMIN_PORT-:$ADMIN_PORT,hostfwd=tcp::$API_PORT-:$API_PORT,hostfwd=tcp::$NODE_CONNECT_PORT-:$NODE_CONNECT_PORT \
        -device virtio-net-pci,netdev=n0 >/vm/console.log 2>&1" >/dev/null
  rocky_answers() { on_rocky true 2>/dev/null; }
  wait_until 300 "the Rocky Linux machine to answer over SSH" rocky_answers
  # shellcheck disable=SC2016 # expanded on the machine
  on_rocky '. /etc/os-release && echo "$PRETTY_NAME"; getenforce'
  [[ "$(on_rocky getenforce)" == Enforcing ]] || fail "SELinux is not enforcing on the Rocky Linux machine, so this test would prove nothing"

  log "The Rocky Linux machine: Podman, the docker command line with Docker's compose program, firewalld on"
  on_rocky 'sudo dnf -y -q install podman firewalld dnf-plugins-core >/dev/null &&
    sudo systemctl enable --now firewalld &&
    sudo dnf config-manager --add-repo https://download.docker.com/linux/rhel/docker-ce.repo >/dev/null &&
    sudo dnf -y -q install docker-ce-cli docker-compose-plugin >/dev/null' ||
    fail "preparing the Rocky Linux machine as the install guide says failed"
  on_rocky 'podman --version; docker --version; docker compose version; firewall-cmd --state; systemctl is-active podman.socket || true'
}

# The scratch registry, as the releases built here name it (127.0.0.1:5000), is
# this machine's: the Rocky Linux machine reaches it through a tunnel to the
# same address, and Podman pulls from it over plain HTTP, as Docker does from a
# loopback registry without being told.
connect_rocky_to_the_registry() {
  on_rocky "printf '[[registry]]\nlocation = \"$REGISTRY_HOST\"\ninsecure = true\n' |
    sudo tee /etc/containers/registries.conf.d/50-machine-e2e-scratch-registry.conf >/dev/null"
  ssh -q -N -i "$ROCKY_KEY" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o BatchMode=yes \
    -o ExitOnForwardFailure=yes -o ServerAliveInterval=30 -p "$ROCKY_SSH_PORT" \
    -R "$REGISTRY_HOST:$REGISTRY_HOST" administrator@127.0.0.1 &
  ROCKY_REGISTRY_TUNNEL_PID=$!
  registry_reached() { on_rocky "curl -fsS -o /dev/null http://$REGISTRY_HOST/v2/"; }
  wait_until 30 "the Rocky Linux machine to reach the scratch registry" registry_reached
}

# No container of the control plane is starting or unhealthy, and none that
# ended ended with an error. An update's job is not one of them: its container
# is kept after it ends, with its exit status, as the record of that update.
rocky_containers_healthy() {
  local states
  states="$(on_rocky 'sudo podman ps --all --filter label=com.docker.compose.project=onprem-ai-control-plane --format "{{.Names}} {{.State}} {{.Status}}"')" || return 1
  [[ -n "$states" ]] && ! grep -qE '\((starting|unhealthy)\)' <<<"$states" &&
    ! grep -E ' exited ' <<<"$states" | grep -vqE 'Exited \(0\)'
}

# No SELinux denial since the machine started, but the nnp_transition ones
# documented as harmless (docs/learnings/261120-selinux-nnp-transition-noise-control-plane-keeper.md).
no_selinux_denial() {
  local denials
  denials="$(on_rocky 'sudo ausearch -m AVC,USER_AVC -ts boot -i 2>/dev/null' | grep -E 'avc: +denied' | grep -v nnp_transition || true)"
  [[ -z "$denials" ]] || fail "SELinux denied what $1 did: $(head -c 4000 <<<"$denials")"
}

on_rocky_linux_with_podman() {
  local output

  log "1. install.sh, piped into sudo sh, installs $RELEASE_A for both planes on Rocky Linux with Podman"
  output="$(on_rocky "curl -fsSL $DISTRIBUTION_URL/v1/downloads/platform/install.sh |
    sudo sh -s -- --release $RELEASE_A --software-release-url $DISTRIBUTION_URL ${PORT_OPTIONS[*]}" 2>&1)" ||
    fail "the one-line install of $RELEASE_A on Rocky Linux did not finish: $output"
  printf '%s\n' "$output" | grep '^==>' || true
  first_administrator "$RELEASE_A" rc
  wait_until 180 "the inference node to connect on $RELEASE_A" node_connected_on "$RELEASE_A"
  wait_until 60 "the API to answer on port $API_PORT" api_answers
  [[ "$(on_rocky 'systemctl is-enabled podman.socket')" == enabled ]] ||
    fail "the install did not enable Podman's socket, so the control plane would not start after a reboot"
  output="$(on_rocky 'sudo semanage fcontext -l -C -n')"
  # The folders the control plane's containers read, and those the inference
  # node's containers read: the model weights, the deployment plans, the GPU
  # counters.
  for folder in "$DATA_DIRECTORY/secrets" "$DATA_DIRECTORY/state" "$DATA_DIRECTORY/tls" /etc/onprem-ai/trusted-certificate-authorities \
    /var/lib/onprem-ai/inference-node/{cached-file-sets,deployment-plans,dcgm-exporter}; do
    grep -qE "^${folder//./\\.}\(/\.\*\)\? .*container_file_t" <<<"$output" ||
      fail "the install recorded no SELinux label rule for $folder: $output"
  done
  output="$(on_rocky 'sudo onprem-ai-ctl doctor' 2>&1)" || fail "onprem-ai-ctl doctor finds the install wrong: $output"
  no_selinux_denial "the install"

  log "2. A firewalld reload keeps the ports open and the engine's networks working"
  on_rocky 'sudo firewall-cmd --reload >/dev/null'
  [[ "$(on_rocky "systemctl is-enabled $NETAVARK_RELOAD_UNIT")" == enabled ]] ||
    fail "$NETAVARK_RELOAD_UNIT is not enabled, so a firewalld reload drops the engine's networks"
  wait_until 60 "the API to answer on port $API_PORT after the firewalld reload" api_answers
  wait_until 120 "the inference node to stay connected after the firewalld reload" node_connected_on "$RELEASE_A"

  log "3. A relabel of the machine, then every container restarted by Podman itself"
  on_rocky 'sudo restorecon -R -F /var/lib/onprem-ai /etc/onprem-ai /opt/onprem-ai && sudo podman restart --all >/dev/null'
  wait_until 300 "every container to run healthy after the relabel and the restart" rocky_containers_healthy
  wait_until 60 "the API to answer on port $API_PORT after the relabel" api_answers
  wait_until 180 "the inference node to connect again after the relabel" node_connected_on "$RELEASE_A"
  no_selinux_denial "the relabel and the restart"

  log "4. Both planes update to $RELEASE_B: the update job on Podman, then the inference node"
  publish_pointer "$RELEASE_B"
  take_offered_update "$RELEASE_B"
  update_node "$RELEASE_B"
  wait_until 300 "every container to run healthy on $RELEASE_B" rocky_containers_healthy
  output="$(on_rocky 'sudo onprem-ai-ctl doctor' 2>&1)" || fail "onprem-ai-ctl doctor finds $RELEASE_B wrong: $output"
  no_selinux_denial "the update"

  log "5. The control plane updates to $RELEASE_D, which never becomes healthy after its database update, and goes back to $RELEASE_B"
  publish_pointer "$RELEASE_D"
  take_offered_update "$RELEASE_D" rolled-back "$RELEASE_B"
  output="$(api "$CONTROL_PLANE_URL/api/v1/control-plane/software-updates/status" |
    jq -c --arg id "$LAST_REQUEST_ID" '.attempts[] | select(.control_plane_software_update_request_id == $id)')"
  [[ -n "$(jq -r '.error_report_id // empty' <<<"$output")" ]] || fail "the rolled-back update carries no error report: $output"
  wait_until 300 "every container to run healthy on $RELEASE_B again" rocky_containers_healthy
  wait_until 180 "the inference node to stay connected on $RELEASE_B" node_connected_on "$RELEASE_B"
  no_selinux_denial "the update that went back"

  log "E2E PASSED: on Rocky Linux 10.3 with Podman, SELinux enforcing and firewalld, both planes installed with the one-line install, kept working through a firewalld reload and a relabel of the machine with every container restarted, updated from $RELEASE_A to $RELEASE_B, and a broken $RELEASE_D went back to $RELEASE_B, with no SELinux denial."
}
