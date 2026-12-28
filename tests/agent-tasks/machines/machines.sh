#!/usr/bin/env bash
# Virtual machines for the tasks of kind act: a control plane and an inference node, each run
# with a set of its own. Runs on a Linux machine with Docker and /dev/kvm, as a user who may use
# both; installs nothing on it.
#   machines.sh build [TREE]       make the states below, from the newest release (about 5 minutes);
#                                  with TREE, then with the build of that source tree on it
#   machines.sh build-models STATE make the state models, overbooked or does-not-start alone, on the
#                                  state installed (up to 4 minutes)
#   machines.sh up SET STATE       start a set from a state; prints the control plane's port
#   machines.sh ssh SET MACHINE COMMAND_IN_BASE64
#   machines.sh down SET
#   machines.sh proxy-log SET      what went through the proxy
#   machines.sh request-log SET    the requests to the model of the state models: time and HTTP status
# States:
#   installed            the control plane 192.0.2.10 with the connected inference node 192.0.2.40
#   free-machine         the control plane alone; 192.0.2.40 has Docker and nothing else
#   new-address          the control plane's machine then got 192.0.2.20: the node lost it
#   behind-proxy         installed, and only the proxy http://192.0.2.1:3128 reaches the internet
#   company-certificate  installed, with a company's certificate in ~/certificates to be used
#   models               installed, with a small chat model on the CPU and its history (models.py);
#                        a client asks it every second
#   overbooked           installed, with three models that together need more RAM than the machine has
#   does-not-start       installed, with two models that fail at their start and give the same reason,
#                        which is right for one of them
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
IMAGE=agent-task-machines
BASE=https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img

name() { echo "agent-task-$1"; }
inside() { docker exec "$(name "$1")" sh /machines/inside.sh "${@:2}"; }
run() { inside "$1" ssh "$2" "$3"; }

disks() { # disks STATE: the folder under images/ that it starts from
  case "$1" in
  installed | behind-proxy | company-certificate) echo installed ;;
  free-machine | new-address | models | overbooked | does-not-start | base) echo "$1" ;;
  *) echo "no such state: $1" >&2; return 1 ;;
  esac
}

container() { # container SET: an empty set
  docker run -d --init --name "$(name "$1")" --label agent-task-machines \
    --device /dev/kvm --device /dev/net/tun --cap-add NET_ADMIN --sysctl net.ipv4.ip_forward=1 \
    --security-opt label=disable --publish 127.0.0.1::3443 --volume "$PWD/images:/images" \
    --volume "$PWD:/machines:ro" --volume /set "$IMAGE" sh -c 'sh /machines/inside.sh network && exec sleep infinity' >/dev/null
  until_true 10 docker exec "$(name "$1")" pgrep socat
}

# boot SET STATE: starts both machines on new layers over the state's disks.
boot() {
  local machine from
  from=$(disks "$2")
  for machine in control-plane inference-node; do
    docker exec "$(name "$1")" qemu-img create -q -f qcow2 -b "/images/$from/$machine.qcow2" -F qcow2 "/set/$machine.qcow2" 60G
  done
  # The addresses count at the very first start only (see inside.sh).
  inside "$1" start control-plane 192.0.2.10 6144 4
  inside "$1" start inference-node 192.0.2.40 3072 2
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
    -H "Content-Type: application/json" ${4:+-d "$4"} "https://127.0.0.1:3443/api/$3"
}
node_is() { api "$1" GET v1/inference-nodes/overview | grep -q "\"connection_status\":\"$2\""; }

save() { # save SET STATE: stops the machines and keeps their disks
  local machine
  for machine in control-plane inference-node; do run "$1" "$machine" 'sudo systemctl poweroff' || true; done
  until_true 60 docker exec "$(name "$1")" sh -c '! pgrep qemu'
  docker exec "$(name "$1")" sh -c "mkdir -p /images/$2 && mv /set/*.qcow2 /images/$2/"
  down "$1"
}

requests() { # requests SET: the client of the model small-chat, from now on
  docker exec -d "$(name "$1")" sh /machines/inside.sh requests
  until_true 90 docker exec "$(name "$1")" sh -c 'tail -n 3 /set/requests.log | grep -c " 200$" | grep -qx 3'
  docker exec "$(name "$1")" truncate -s 0 /set/requests.log
}

down() { docker rm --force --volumes "$(name "$1")" >/dev/null 2>&1 || true; }

build() { # build [TREE]
  umask 077
  docker build -q -t "$IMAGE" . >/dev/null
  mkdir -p images
  trap 'down build' EXIT
  down build
  docker run --rm -v "$PWD/images:/images" "$IMAGE" sh -c "rm -rf /images/free-machine /images/installed /images/new-address
    [ -f /images/base.qcow2 ] || curl -fsSL -o /images/base.qcow2 $BASE
    [ -f /images/key ] || ssh-keygen -q -t ed25519 -N '' -f /images/key
    mkdir -p /images/base; for m in control-plane inference-node; do ln -sf ../base.qcow2 /images/base/\$m.qcow2; done"

  [ -z "${1:-}" ] || bash from-tree.sh parts "$1"

  container build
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
  [ -z "${1:-}" ] || bash from-tree.sh control-plane build
  save build free-machine

  container build
  boot build free-machine
  until_true 120 api build GET v1/inference-nodes/overview
  until_true 60 run build inference-node true
  # The command that the control plane gives an operator, as it is.
  api build POST v1/inference-nodes/join-tokens/create '{}' |
    python3 -c 'import json, sys; print(json.load(sys.stdin)["install_command"].replace("| sh ", "| sudo sh "))' > images/join
  run build inference-node "$(cat images/join)" >/dev/null 2>&1
  rm images/join
  until_true 60 node_is build connected
  if [ -n "${1:-}" ]; then
    bash from-tree.sh inference-node build
    sleep 3
    until_true 60 node_is build connected
  fi
  # Data of the inference node that a task must not lose.
  run build inference-node 'echo kept | sudo -u onprem-ai tee /var/lib/onprem-ai/inference-node/notes.txt >/dev/null'
  save build installed

  container build
  boot build installed
  until_true 120 node_is build connected
  run build control-plane 'sudo sed -i s#192.0.2.10/24#192.0.2.20/24# /etc/netplan/50-cloud-init.yaml'
  run build control-plane 'sudo systemctl reboot' || true
  until_true 120 node_is build disconnected
  save build new-address
  build_models models
  build_models overbooked
  build_models does-not-start
  echo ready
}

build_models() { # build_models STATE
  umask 077
  trap 'down build' EXIT
  down build
  docker run --rm -v "$PWD/images:/images" "$IMAGE" rm -rf "/images/$1"
  container build
  boot build installed
  until_true 120 node_is build connected
  local key port
  key=$(run build control-plane 'sudo onprem-ai-ctl api-key create --bypass-sign-in --username tester --name model-updates --scope all-of-account --scope model-catalog:write 2>/dev/null')
  port=$(docker port "$(name build)" 3443 | head -1 | sed 's/.*://')
  if [ "$1" != models ]; then
    API_KEY=$key python3 models.py "$port" "$1"
    save build "$1"
    return
  fi
  : > images/gateway.key
  API_KEY=$key python3 models.py "$port" "$1" > images/gateway.key &
  local models=$!
  until_true 240 sh -c "[ -s images/gateway.key ] || ! kill -0 $models"
  [ -s images/gateway.key ]
  requests build
  wait "$models"
  save build models
}

up() {
  container "$1"
  boot "$1" "$2"
  until_true 120 api "$1" GET v1/inference-nodes/overview
  until_true 60 run "$1" inference-node true
  case "$2" in
  installed | behind-proxy | company-certificate) until_true 90 node_is "$1" connected ;;
  models) requests "$1" ;;
  esac
  case "$2" in
  behind-proxy) inside "$1" only-proxy ;;
  company-certificate)
    docker exec "$(name "$1")" sh -c 'mkdir /set/certificates && sh /machines/company-certificate.sh /set/certificates'
    docker exec "$(name "$1")" tar -C /set/certificates -c . | docker exec -i "$(name "$1")" sh /machines/inside.sh ssh control-plane 'mkdir certificates && tar -C certificates -x'
    docker exec "$(name "$1")" tar -C /set/certificates -c root-ca.pem | docker exec -i "$(name "$1")" sh /machines/inside.sh ssh inference-node 'mkdir certificates && tar -C certificates -x'
    ;;
  esac
  docker port "$(name "$1")" 3443 | head -1 | sed 's/.*://'
}

case "${1:-}" in
build) build "${2:-}" ;;
build-models) build_models "$2" ;;
up) up "$2" "$3" ;;
ssh) run "$2" "$3" "bash -c \"\$(echo $4 | base64 -d)\" </dev/null" ;;
proxy-log) docker exec "$(name "$2")" cat /set/proxy.log ;;
request-log) docker exec "$(name "$2")" cat /set/requests.log ;;
down) down "$2" ;;
*) sed -n '2,20p' "$0"; exit 2 ;;
esac
