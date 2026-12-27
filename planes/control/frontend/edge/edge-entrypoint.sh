#!/bin/sh
# The edge proxy's entrypoint, in production (the frontend image) and in
# development (planes/control/compose.yaml mounts this file).
#
#   edge-entrypoint.sh              render the listeners, then
#                                   run nginx, reloaded on new certificates
#   edge-entrypoint.sh <command>    render the listeners, then
#                                   run <command> instead (the gate runs
#                                   `nginx -t` this way)
#
# The listeners (/tmp/edge/inference-port-listen.conf and
# /tmp/edge/control-plane-port-listen.conf, included by nginx.conf) follow their
# own setting: API_TRUSTED_PROXY_ADDRESSES for 443, 444 and 8080 (the API port,
# the port of inference nodes and the API's plain HTTP port) and
# ADMIN_TRUSTED_PROXY_ADDRESSES for 3443 and 3444 (the control plane port, and
# the one before a change of it), the addresses of a shared router that forwards
# connections to that port still encrypted and announces each client's address in
# a PROXY protocol header. One setting per port, because a router may front one
# port and not the other; nginx cannot take the header from some connections of a
# port and not from others.
# 8080 is without `ssl` in both cases:
#   empty (the default)    `listen <port> ssl;`: clients connect directly, and
#                          the client's address is the connection's
#   IP addresses or CIDR   `listen <port> ssl proxy_protocol;`, believing the
#   networks, separated    announced address from those addresses only: every
#   by commas or spaces    connection to that port must then start with a PROXY
#                          protocol header, and the client's address is the one
#                          the router announces
# Only IP addresses and CIDR networks are accepted. `0.0.0.0/0,::/0` trusts
# every address; that is safe only when nothing but the router can reach the
# port, because any client that can would then choose the address the control
# plane records for it.
#
# EDGE_API_PORT_TAKES_INFERENCE_NODES=always makes 443 take inference node
# connections whatever the certificate writer says: the service
# edge-previous-node-connect-port, which keeps the port open that API clients and
# inference nodes shared until every inference node has moved. Without it, the
# writer's edge-api-port-inference-nodes.conf decides.
#
# The certificate writer (python -m control_plane.edge_certificate_writer)
# writes the edge's certificates and keys, the trust bundle and the serials of
# revoked inference node certificates into /var/lib/onprem-ai/edge-certificates
# and renames certificates.ready into place after every change. The compose
# file starts this container only once the writer reports healthy, which it
# does once the first set is written, so nginx always starts with
# certificates. inotifyd reloads nginx on every later rename: a renewed
# certificate, a changed address, a new revocation.
set -eu

CERTIFICATE_DIRECTORY=/var/lib/onprem-ai/edge-certificates
INFERENCE_PORT_LISTEN=/tmp/edge/inference-port-listen.conf
CONTROL_PLANE_PORT_LISTEN=/tmp/edge/control-plane-port-listen.conf
API_PORT_INFERENCE_NODES=/tmp/edge/api-port-inference-nodes.conf
RESOLVER_CONF=/tmp/edge/resolver.conf

# $1 the setting, $2 the value it names that is not an address or a network.
refuse_router_address() {
  printf 'edge: %s names "%s", which is not an IP address or a network in CIDR form (for example 192.0.2.10, 192.0.2.0/24 or 2001:db8::/32). Set it in the .env file beside compose.yaml to the addresses of the shared router in front of that port, separated by commas or spaces, or leave it empty when clients connect to that port directly; then start the stack again with docker compose up -d.\n' "$1" "$2" >&2
  exit 1
}

# A number from 0 to $2, written without leading zeros.
is_number_up_to() {
  case "$1" in ''|*[!0-9]*) return 1 ;; esac
  case "$1" in 0?*) return 1 ;; esac
  [ "${#1}" -le 3 ] && [ "$1" -le "$2" ]
}

is_ipv4_address() {
  case "$1" in *.*.*.*.*) return 1 ;; *.*.*.*) ;; *) return 1 ;; esac
  case "$1" in .*|*.|*..*) return 1 ;; esac
  old_ifs=$IFS
  IFS=.
  # shellcheck disable=SC2086 # the split on dots is the point
  set -- $1
  IFS=$old_ifs
  [ $# -eq 4 ] || return 1
  for octet in "$@"; do
    is_number_up_to "$octet" 255 || return 1
  done
}

is_ipv6_address() {
  case "$1" in *:*) ;; *) return 1 ;; esac
  case "$1" in *[!0-9A-Fa-f:]*) return 1 ;; esac
  case "$1" in *:::*|*::*::*) return 1 ;; esac
  compressed=false
  case "$1" in *::*) compressed=true ;; esac
  # A lone leading or trailing colon is malformed; a double one is the compression.
  case "$1" in :[!:]*|*[!:]:) return 1 ;; esac
  groups=0
  old_ifs=$IFS
  IFS=:
  # shellcheck disable=SC2086 # the split on colons is the point
  set -- $1
  IFS=$old_ifs
  for group in "$@"; do
    [ -z "$group" ] && continue
    [ "${#group}" -le 4 ] || return 1
    groups=$((groups + 1))
  done
  if $compressed; then [ "$groups" -le 7 ]; else [ "$groups" -eq 8 ]; fi
}

is_router_address() {
  router_address=${1%/*}
  if [ "$router_address" = "$1" ]; then
    is_ipv4_address "$router_address" || is_ipv6_address "$router_address"
  else
    router_prefix=${1##*/}
    if is_ipv4_address "$router_address"; then
      is_number_up_to "$router_prefix" 32
    else
      is_ipv6_address "$router_address" && is_number_up_to "$router_prefix" 128
    fi
  fi
}

# $1 the listener file, $2 the ports nginx listens on inside the container,
# separated by spaces, PORT:ssl for one with TLS, $3 the setting's name, $4 its
# value.
render_port_listen() {
  mkdir -p "${1%/*}"
  addresses=$(printf '%s' "$4" | tr ',\t\n' '   ')
  set -f
  # shellcheck disable=SC2086 # the split on spaces is the point; globbing is off
  set -- "$1" "$2" "$3" $addresses
  set +f
  listen_file=$1
  listen_ports=$2
  setting=$3
  shift 3
  for configured_address in "$@"; do
    is_router_address "$configured_address" || refuse_router_address "$setting" "$configured_address"
  done
  {
    printf '# Rendered by edge-entrypoint.sh from %s.\n' "$setting"
    if [ $# -eq 0 ]; then
      for listen_port in $listen_ports; do printf 'listen %s;\n' "$(printf '%s' "$listen_port" | tr ':' ' ')"; done
    else
      for listen_port in $listen_ports; do printf 'listen %s proxy_protocol;\n' "$(printf '%s' "$listen_port" | tr ':' ' ')"; done
      for address in "$@"; do
        printf 'set_real_ip_from %s;\n' "$address"
      done
      printf 'real_ip_header proxy_protocol;\n'
      # The container's own health check (edge-healthcheck.sh) connects from
      # inside the container and sends the header itself; its connection comes
      # from the loopback address, which is never a client's.
      printf 'set_real_ip_from 127.0.0.1;\n'
    fi
  } >"$listen_file.new"
  mv "$listen_file.new" "$listen_file"
}

# The DNS server the container engine gave this container, which resolves the
# compose service names: nginx resolves them per request through it
# (nginx.conf). Docker answers at 127.0.0.11, Podman at its network's gateway;
# both write it into /etc/resolv.conf.
render_resolver() {
  # A container with no network has no DNS server, and Podman writes no
  # resolv.conf for it: nothing can be resolved there, so nginx gets the
  # loopback address, which answers nothing (the gate runs nginx -t so).
  if [ ! -e /etc/resolv.conf ]; then
    mkdir -p "${RESOLVER_CONF%/*}"
    printf 'resolver 127.0.0.1 valid=10s ipv6=off;\n' >"$RESOLVER_CONF"
    return
  fi
  resolvers=$(awk '$1 == "nameserver" { printf "%s ", $2 }' /etc/resolv.conf)
  [ -n "$resolvers" ] || {
    printf 'edge: /etc/resolv.conf names no nameserver, so the service names of the stack cannot be resolved. The container engine writes it; check that the edge runs on the stack'"'"'s network.\n' >&2
    exit 1
  }
  mkdir -p "${RESOLVER_CONF%/*}"
  printf 'resolver %svalid=10s ipv6=off;\n' "$resolvers" >"$RESOLVER_CONF.new"
  mv "$RESOLVER_CONF.new" "$RESOLVER_CONF"
}
render_resolver

render_port_listen "$INFERENCE_PORT_LISTEN" "443:ssl 444:ssl 8080" \
  API_TRUSTED_PROXY_ADDRESSES "${API_TRUSTED_PROXY_ADDRESSES:-}"
render_port_listen "$CONTROL_PLANE_PORT_LISTEN" "3443:ssl 3444:ssl" \
  ADMIN_TRUSTED_PROXY_ADDRESSES "${ADMIN_TRUSTED_PROXY_ADDRESSES:-}"

# The pattern makes a missing file no error: a certificate writer that has not
# written it yet (the first start after an update).
if [ "${EDGE_API_PORT_TAKES_INFERENCE_NODES:-}" = always ]; then
  printf '# Port 443 takes inference node connections.\n' >"$API_PORT_INFERENCE_NODES"
else
  printf 'include %s/edge-api-port-inference-nodes*.conf;\n' "$CERTIFICATE_DIRECTORY" >"$API_PORT_INFERENCE_NODES"
fi

if [ $# -gt 0 ]; then
  exec "$@"
fi

[ -f "$CERTIFICATE_DIRECTORY/certificates.ready" ] || {
  printf 'edge: no certificates in %s yet; the certificate writer (edge-certificate-writer) writes them. Its log says why it has not: docker compose logs edge-certificate-writer\n' "$CERTIFICATE_DIRECTORY" >&2
  exit 1
}

# y: a file was moved into the directory (the writer's atomic renames).
inotifyd /usr/local/bin/edge-reload.sh "$CERTIFICATE_DIRECTORY:y" &

exec nginx -g 'daemon off;'
