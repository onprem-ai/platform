#!/bin/sh
# The edge container's health check: the control plane port answers over TLS.
#
# When TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT is set, that port accepts only
# connections that start with a PROXY protocol header (edge-entrypoint.sh), so
# the check sends one too, from the loopback address the listener believes for
# exactly this purpose. Without the setting, it connects plainly.
set -eu

if [ -n "$(printf '%s' "${TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT:-}" | tr -d ' ,\t\n')" ]; then
  exec curl --fail --silent --insecure --output /dev/null --haproxy-protocol "https://127.0.0.1:3443${1:-/}"
fi
exec curl --fail --silent --insecure --output /dev/null "https://127.0.0.1:3443${1:-/}"
