#!/usr/bin/env bash
# Virtual machines for the tasks of kind act: a control plane and an inference node, each run
# with a set of its own. Runs on a Linux machine with Docker and /dev/kvm, as a user who may use
# both; installs nothing on it.
#   machines.sh build              make the states below, from the newest release (about 5 minutes)
#   machines.sh up SET STATE       start a set from a state; prints the control plane's port
#   machines.sh ssh SET MACHINE COMMAND_IN_BASE64
#   machines.sh down SET
# States, each a folder under images/:
#   installed     the control plane 192.0.2.10 with the connected inference node 192.0.2.40
#   new-address   the control plane's machine then got 192.0.2.20: the node lost it
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
IMAGE=agent-task-machines
NODE=192.0.2.40
BASE=https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img

name() { echo "agent-task-$1"; }
inside() { docker exec "$(name "$1")" sh /inside.sh "${@:2}"; }
address() { if [ "$2" = inference-node ]; then echo "$NODE"; else docker exec "$(name "$1")" cat /set/address; fi; }
run() { inside "$1" ssh "$(address "$1" "$2")" "$3"; }

# container SET ADDRESS: an empty set.
container() {
  docker run -d --init --name "$(name "$1")" --label agent-task-machines \
    --device /dev/kvm --device /dev/net/tun --cap-add NET_ADMIN --sysctl net.ipv4.ip_forward=1 \
    --security-opt label=disable --publish 127.0.0.1::3443 --volume "$PWD/images:/images" \
    --volume "$PWD/inside.sh:/inside.sh:ro" --volume /set "$IMAGE" sleep infinity >/dev/null
  docker exec "$(name "$1")" sh -c "echo $2 > /set/address"
  inside "$1" network "$2"
}

# boot SET FOLDER_OF_THE_DISKS: starts both machines on new layers over those disks.
boot() {
  local machine
  for machine in control-plane inference-node; do
    docker exec "$(name "$1")" qemu-img create -q -f qcow2 -b "/images/$2/$machine.qcow2" -F qcow2 "/set/$machine.qcow2" 60G
  done
  inside "$1" start control-plane "$(address "$1" control-plane)" 6144 4
  inside "$1" start inference-node "$NODE" 3072 2
}

until_true() { # until_true SECONDS COMMAND...
  local end=$((SECONDS + $1)); shift
  until "$@" >/dev/null 2>&1; do
    [ $SECONDS -lt $end ] || { echo "not within the time: $*" >&2; return 1; }
    sleep 1
  done
}

api() { # api SET METHOD PATH [BODY]
  docker exec "$(name "$1")" curl -sSk --fail-with-body -X "$2" -H "Authorization: Bearer $(cat images/api.key)" \
    -H "Content-Type: application/json" ${4:+-d "$4"} "https://$(address "$1" control-plane):3443/api/$3"
}
node_is() { api "$1" GET v1/inference-nodes/overview | grep -q "\"connection_status\":\"$2\""; }

save() { # save SET STATE: stops the machines and keeps their disks
  local machine
  for machine in control-plane inference-node; do run "$1" "$machine" 'sudo systemctl poweroff' || true; done
  until_true 60 docker exec "$(name "$1")" sh -c '! pgrep qemu'
  docker exec "$(name "$1")" sh -c "mkdir -p /images/$2 && mv /set/*.qcow2 /set/address /images/$2/"
  down "$1"
}

down() { docker rm --force --volumes "$(name "$1")" >/dev/null 2>&1 || true; }

build() {
  umask 077
  docker build -q -t "$IMAGE" . >/dev/null
  mkdir -p images
  trap 'down build' EXIT
  down build
  docker run --rm -v "$PWD/images:/images" "$IMAGE" sh -c "rm -rf /images/installed /images/new-address; mkdir /images/installed /images/new-address
    [ -f /images/base.qcow2 ] || curl -fsSL -o /images/base.qcow2 $BASE
    [ -f /images/key ] || ssh-keygen -q -t ed25519 -N '' -f /images/key
    mkdir -p /images/base; for m in control-plane inference-node; do ln -sf ../base.qcow2 /images/base/\$m.qcow2; done"

  container build 192.0.2.10
  boot build base
  local machine
  for machine in control-plane inference-node; do
    { until_true 90 run build "$machine" 'cloud-init status --wait'
      run build "$machine" 'curl -fsSL https://get.docker.com | sudo sh >/tmp/docker.log 2>&1 && rm /tmp/docker.log'; } &
  done
  wait
  run build control-plane 'curl -fsSL https://get.onprem.ai/control-plane | sudo sh >/tmp/install.log 2>&1 || { tail /tmp/install.log; exit 1; }; rm /tmp/install.log'
  run build control-plane 'sudo onprem-ai-ctl api-key create --bypass-sign-in --create-administrator tester --name agent-tasks 2>/dev/null' > images/api.key
  api build GET certificates/ca.crt > images/root.pem
  # The command that the control plane gives an operator, as it is.
  api build POST v1/inference-nodes/join-tokens/create '{}' |
    python3 -c 'import json, sys; print(json.load(sys.stdin)["install_command"].replace("| sh ", "| sudo sh "))' > images/join
  run build inference-node "$(cat images/join)" >/dev/null 2>&1
  rm images/join
  until_true 60 node_is build connected
  # Data of the inference node that a task must not lose.
  run build inference-node 'echo kept | sudo -u onprem-ai tee /var/lib/onprem-ai/inference-node/notes.txt >/dev/null'
  save build installed
  echo "installed: ready"

  container build 192.0.2.10
  boot build installed
  until_true 120 node_is build connected
  run build control-plane 'sudo sed -i s#192.0.2.10/24#192.0.2.20/24# /etc/netplan/50-cloud-init.yaml'
  docker exec "$(name build)" sh -c 'echo 192.0.2.20 > /set/address'
  save_after_address_change
  echo "new-address: ready"
}

save_after_address_change() {
  # The machine still has its old address until it starts again.
  inside build ssh 192.0.2.10 'sudo systemctl reboot' || true
  until_true 120 node_is build disconnected
  save build new-address
}

up() {
  container "$1" "$(docker run --rm -v "$PWD/images:/images" "$IMAGE" cat "/images/$2/address")"
  boot "$1" "$2"
  until_true 120 api "$1" GET v1/inference-nodes/overview
  until_true 60 run "$1" inference-node true
  docker port "$(name "$1")" 3443 | head -1 | sed 's/.*://'
}

case "${1:-}" in
build) build ;;
up) up "$2" "$3" ;;
ssh) run "$2" "$3" "bash -c \"\$(echo $4 | base64 -d)\" </dev/null" ;;
down) down "$2" ;;
*) sed -n '2,13p' "$0"; exit 2 ;;
esac
