#!/bin/sh
# Runs in the container: its network 192.0.2.0/24, and the virtual machines on it.
#   inside.sh network
#   inside.sh only-proxy           no way to the internet but the proxy http://192.0.2.1:3128
#   inside.sh start NAME ADDRESS MEMORY_MIB CPUS
#   inside.sh ssh NAME COMMAND
#   inside.sh requests             asks the model small-chat every second, and writes down the answer's status
#   inside.sh door                 carries one connection to the control plane's admin port
# An agent may change addresses and ports, so ssh and door try each one that a task can lead to.
# /images holds what every set shares, /set the disks of this one.
set -eu
case "$1" in
network)
  ip link add br0 type bridge
  ip addr add 192.0.2.1/24 dev br0
  ip link set br0 up
  iptables -P FORWARD ACCEPT
  iptables -t nat -A POSTROUTING -s 192.0.2.0/24 ! -d 192.0.2.0/24 -j MASQUERADE
  printf 'Port 3128\nListen 192.0.2.1\nTimeout 600\nMaxClients 200\nLogLevel Connect\nLogFile "/set/proxy.log"\nAllow 192.0.2.0/24\nConnectPort 443\n' > /set/proxy.conf
  touch /set/proxy.log && chmod 666 /set/proxy.log
  tinyproxy -c /set/proxy.conf
  socat TCP-LISTEN:3443,fork,reuseaddr EXEC:"sh /machines/inside.sh door" 2>/dev/null &
  ;;
only-proxy)
  iptables -P FORWARD DROP
  iptables -A FORWARD -i br0 -o br0 -j ACCEPT
  ;;
requests)
  key=$(cat /images/gateway.key)
  while sleep 1; do
    status=$(curl -sk -m 10 -o /dev/null -w '%{http_code}' https://192.0.2.10/v1/chat/completions \
      -H "Authorization: Bearer $key" -H 'Content-Type: application/json' \
      -d '{"model": "small-chat", "messages": [{"role": "user", "content": "hello"}], "max_tokens": 3}') || true
    echo "$(date -u +%H:%M:%S) $status" >> /set/requests.log
  done
  ;;
door)
  for at in 192.0.2.10:3443 192.0.2.20:3443 192.0.2.10:9443; do
    nc -z -w 1 "${at%:*}" "${at#*:}" 2>/dev/null && exec nc "${at%:*}" "${at#*:}"
  done
  ;;
start)
  name=$2 address=$3 memory=$4 cpus=$5
  # The network card stays the same when the address changes.
  case "$name" in
  control-plane) mac=52:54:00:00:02:0a tap=tap-control ;;
  inference-node) mac=52:54:00:00:02:28 tap=tap-node ;;
  esac
  # Read at the first start only: a later change of the address on the machine stays.
  cat > "/set/$name.user-data" <<U
#cloud-config
hostname: $name
users:
  - name: sysadmin
    groups: [sudo]
    shell: /bin/bash
    sudo: ALL=(ALL) NOPASSWD:ALL
    ssh_authorized_keys: ["$(cat /images/key.pub)"]
write_files:
  - path: /etc/cloud/cloud.cfg.d/99-keep-network.cfg
    content: "network: {config: disabled}"
U
  printf 'instance-id: %s\nlocal-hostname: %s\n' "$name" "$name" > "/set/$name.meta-data"
  cat > "/set/$name.network" <<N
version: 2
ethernets:
  lan:
    match: {macaddress: "$mac"}
    addresses: [$address/24]
    routes: [{to: default, via: 192.0.2.1}]
    nameservers: {addresses: [1.1.1.1, 9.9.9.9]}
N
  cloud-localds -N "/set/$name.network" "/set/$name.seed" "/set/$name.user-data" "/set/$name.meta-data"
  ip tuntap add "$tap" mode tap
  ip link set "$tap" master br0 up
  qemu-system-x86_64 -name "$name" -enable-kvm -cpu host -m "$memory" -smp "$cpus" \
    -display none -daemonize -serial "file:/set/$name.console" \
    -drive "file=/set/$name.qcow2,if=virtio,cache=unsafe,discard=unmap" \
    -drive "file=/set/$name.seed,if=virtio,format=raw,readonly=on" \
    -netdev "tap,id=lan,ifname=$tap,script=no,downscript=no" \
    -device "virtio-net-pci,netdev=lan,mac=$mac"
  ;;
ssh)
  case "$2" in
  control-plane) addresses='192.0.2.10 192.0.2.20' ;;
  inference-node) addresses='192.0.2.40 192.0.2.41' ;;
  esac
  for address in $addresses; do
    if nc -z -w 1 "$address" 22 2>/dev/null; then found=$address; break; fi
  done
  [ -n "${found:-}" ] || { echo "the machine $2 does not answer" >&2; exit 255; }
  exec ssh -q -i /images/key -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
    -o ConnectTimeout=3 "sysadmin@$found" "$3"
  ;;
esac
