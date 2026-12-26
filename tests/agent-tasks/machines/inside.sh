#!/bin/sh
# Runs in the container: its network 192.0.2.0/24, and the virtual machines on it.
#   inside.sh network CONTROL_PLANE_ADDRESS
#   inside.sh start NAME ADDRESS MEMORY_MIB CPUS
#   inside.sh ssh ADDRESS COMMAND
# /images holds what every set shares, /set the disks of this one.
set -eu
case "$1" in
network)
  ip link add br0 type bridge
  ip addr add 192.0.2.1/24 dev br0
  ip link set br0 up
  iptables -P FORWARD ACCEPT
  iptables -t nat -A POSTROUTING -s 192.0.2.0/24 ! -d 192.0.2.0/24 -j MASQUERADE
  iptables -t nat -A PREROUTING -i eth0 -p tcp --dport 3443 -j DNAT --to-destination "$2:3443"
  iptables -t nat -A POSTROUTING -d "$2" -p tcp --dport 3443 -j MASQUERADE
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
  exec ssh -q -i /images/key -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
    -o ConnectTimeout=3 "sysadmin@$2" "$3"
  ;;
esac
