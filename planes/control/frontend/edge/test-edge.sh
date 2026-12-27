#!/usr/bin/env bash
# The gate for the control plane's edge proxy (planes/control/frontend/edge/).
#
#   planes/control/frontend/edge/test-edge.sh
#
# Runs the edge's real configuration in the exact nginx image the frontend
# Dockerfile pins, on a scratch Docker network, in front of stub services
# answering to the compose names (backend, api-gateway, victoria-metrics,
# inference-node-transport-endpoint), and
# checks from a client container:
#
#   - the image's OpenSSL is 3.5 or newer (X25519MLKEM768 needs it; nginx
#     refuses to start on an older one) and the key exchange is negotiated;
#   - development and production include the same routing file, and both
#     variants pass `nginx -t`;
#   - the inference port terminates TLS for every server name, and none, asks
#     for no client certificate, and routes by path: the inference node
#     transport and the inference API;
#   - every inference node transport upgrade (/inference-node/v1/connect/...)
#     reaches the transport endpoint over HTTP/1.1 with its upgrade headers,
#     without an identity header, with the connection's address; it is not the
#     inference API and not served on the control plane port;
#   - the port for inference nodes alone takes the same connections and no
#     request of the API; once the certificate writer says that inference nodes
#     have that port, the API port refuses their connections, names the port and
#     still serves the API, without a restart of the edge; the edge that keeps a
#     previous shared port open takes both whatever the writer says;
#   - the plain HTTP port serves the API and nothing else: no inference node
#     connection and nothing of the control plane;
#   - no VictoriaMetrics path is reachable;
#   - no service receives an identity header a client sent; X-Forwarded-For is
#     the connection's address;
#   - API_TRUSTED_PROXY_ADDRESSES and
#     ADMIN_TRUSTED_PROXY_ADDRESSES, each for its own port:
#     unset, clients connect directly; set, that port takes the client's
#     address from the PROXY protocol header of a trusted router, refuses a
#     connection without the header, ignores the header from any other
#     address, and leaves the other port as it was; a value that is not an IP
#     address or CIDR network keeps the edge from starting and names the
#     setting; the container's health check passes either way;
#   - the control plane port serves the UI and the control plane's paths, and
#     no path is served on both ports (R3);
#   - each port's lowest TLS version (the certificate writer's
#     edge-tls-policy-*.conf): with the default, TLS 1.2 is accepted with a
#     forward-secret AEAD suite and refused with a CBC one, and a client that
#     can speak TLS 1.3 still negotiates it; with TLS 1.3 only, TLS 1.2 is
#     refused on that port while the other keeps its own; a changed policy
#     reaches the running edge on certificates.ready;
#   - a new certificates.ready makes the running edge reload.
#
# Needs docker and openssl on the machine. Every container, the network and the
# scratch directory are removed on exit.

set -Euo pipefail

EDGE_DIRECTORY="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
FRONTEND_DIRECTORY="$(cd -- "$EDGE_DIRECTORY/.." && pwd)"
CONTROL_PLANE_DIRECTORY="$(cd -- "$FRONTEND_DIRECTORY/.." && pwd)"
SCRATCH="$(mktemp -d)"
RUN_ID="edge-gate-$$"
NETWORK="$RUN_ID"

passed=0
failed=0
pass() { passed=$((passed + 1)); printf 'ok   %s\n' "$1"; }
flunk() { failed=$((failed + 1)); printf 'FAIL %s\n' "$1"; [[ -n "${2:-}" ]] && printf '     %s\n' "$2"; }
fail() { printf 'test-edge: %s\n' "$*" >&2; exit 1; }

cleanup() {
  # Every container this run started carries the run's name prefix, so the
  # cleanup removes them all by that prefix and cannot miss one added later.
  docker ps -aq --filter "name=^$RUN_ID-" | xargs -r docker rm -f >/dev/null 2>&1 || true
  docker network rm "$NETWORK" >/dev/null 2>&1 || true
  rm -rf "$SCRATCH"
}
trap cleanup EXIT

# The containers below read files of this checkout and of the scratch
# directory through bind mounts. On a machine with SELinux enforcing (Rocky
# Linux, RHEL) a container may not read a file labelled for a user's home, so
# every such container runs without its SELinux label; without SELinux the
# option changes nothing. We do not relabel (:z), because that would change
# the label of the developer's own checkout.
MOUNTED=(--security-opt label=disable)

command -v docker >/dev/null || fail "docker is required and is not on PATH."
command -v openssl >/dev/null || fail "openssl is required and is not on PATH."

# --- The image the production edge is built on ---------------------------------
EDGE_IMAGE="$(sed -n 's/^FROM \(nginx:[^ ]*@sha256:[0-9a-f]\{64\}\)$/\1/p' "$FRONTEND_DIRECTORY/Dockerfile")"
if [[ -n "$EDGE_IMAGE" ]]; then
  pass "the frontend image's nginx base is pinned by digest ($EDGE_IMAGE)"
else
  flunk "the frontend image's nginx base is pinned by digest" "no 'FROM nginx:<tag>@sha256:<digest>' line in $FRONTEND_DIRECTORY/Dockerfile"
  printf '\n%d passed, %d failed\n' "$passed" "$failed"
  exit 1
fi
docker image inspect "$EDGE_IMAGE" >/dev/null 2>&1 || docker pull --quiet "$EDGE_IMAGE" >/dev/null ||
  fail "cannot pull $EDGE_IMAGE; check the network and retry."

openssl_line="$(docker run --rm --entrypoint nginx "$EDGE_IMAGE" -V 2>&1 | grep -o 'running with OpenSSL [0-9.]*' || true)"
[[ -n "$openssl_line" ]] || openssl_line="$(docker run --rm --entrypoint nginx "$EDGE_IMAGE" -V 2>&1 | grep -o 'built with OpenSSL [0-9.]*' || true)"
openssl_version="${openssl_line##* }"
if [[ "$openssl_version" =~ ^([0-9]+)\.([0-9]+) ]] &&
   (( BASH_REMATCH[1] > 3 || (BASH_REMATCH[1] == 3 && BASH_REMATCH[2] >= 5) )); then
  pass "the edge image's OpenSSL is 3.5 or newer ($openssl_version)"
else
  flunk "the edge image's OpenSSL is 3.5 or newer" "nginx -V says: '${openssl_line:-nothing}'"
fi

# --- Development and production share the routing file ------------------------
if grep -qx 'COPY edge/nginx.conf /etc/nginx/nginx.conf' "$FRONTEND_DIRECTORY/Dockerfile" &&
   grep -qx 'COPY edge/control-plane-ui.production.conf /etc/nginx/edge/control-plane-ui.conf' "$FRONTEND_DIRECTORY/Dockerfile"; then
  pass "the production image bakes in edge/nginx.conf with the production UI part"
else
  flunk "the production image bakes in edge/nginx.conf with the production UI part"
fi
if grep -q -- '- ./frontend/edge/nginx.conf:/etc/nginx/nginx.conf:ro' "$CONTROL_PLANE_DIRECTORY/compose.yaml" &&
   grep -q -- '- ./frontend/edge/control-plane-ui.development.conf:/etc/nginx/edge/control-plane-ui.conf:ro' "$CONTROL_PLANE_DIRECTORY/compose.yaml"; then
  pass "the development edge mounts the same edge/nginx.conf with the development UI part"
else
  flunk "the development edge mounts the same edge/nginx.conf with the development UI part"
fi
if grep -q "image: \"\\?$EDGE_IMAGE\"\\?\$" "$CONTROL_PLANE_DIRECTORY/compose.yaml"; then
  pass "the development edge runs the production edge's pinned nginx image"
else
  flunk "the development edge runs the production edge's pinned nginx image" "planes/control/compose.yaml must name $EDGE_IMAGE"
fi

# --- A test root and the edge's certificates ------------------------------------
CERTIFICATES="$SCRATCH/edge-certificates"
mkdir -p "$CERTIFICATES" "$SCRATCH/ca"
cd "$SCRATCH/ca"
quiet() { "$@" >/dev/null 2>&1 || fail "the test certificates could not be made: $*"; }
quiet openssl ecparam -name prime256v1 -genkey -noout -out root.key
quiet openssl req -x509 -new -key root.key -subj "/CN=___probe___ edge gate root" -days 2 -out root.crt \
  -addext "basicConstraints=critical,CA:true,pathlen:0" -addext "keyUsage=critical,keyCertSign,cRLSign"
leaf() { # name subject extended-key-usage [subject alternative names] [issuer]
  local issuer="${5:-root}"
  quiet openssl ecparam -name prime256v1 -genkey -noout -out "$1.key"
  quiet openssl req -new -key "$1.key" -subj "$2" -out "$1.csr"
  printf 'basicConstraints=critical,CA:false\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=%s\n%s' \
    "$3" "${4:+subjectAltName=$4}" >"$1.ext"
  quiet openssl x509 -req -in "$1.csr" -CA "$issuer.crt" -CAkey "$issuer.key" -CAcreateserial -days 1 \
    -extfile "$1.ext" -out "$1.crt"
}
leaf edge-control-plane "/CN=onprem.ai edge-control-plane" serverAuth "DNS:edge,DNS:localhost"
leaf edge-inference-api "/CN=onprem.ai edge-inference-api" serverAuth "DNS:edge,DNS:localhost"
leaf edge-inference-api-renewed "/CN=onprem.ai edge-inference-api renewed" serverAuth "DNS:edge,DNS:localhost"
# An inference node certificate: a client presenting one gets no further than
# anyone else on this proxy.
leaf node "/CN=inference node 00000000-0000-4000-8000-000000000001" clientAuth "URI:urn:onprem-ai:inference-node:00000000-0000-4000-8000-000000000001"
for endpoint in edge-control-plane edge-inference-api; do
  cat "$endpoint.crt" root.crt >"$CERTIFICATES/$endpoint.crt"
  cp "$endpoint.key" "$CERTIFICATES/$endpoint.key"
done
: >"$CERTIFICATES/certificates.ready"
# Each port's TLS policy, as the certificate writer renders it: the backend's own
# renderer (control_plane/edge_tls_policy_conf.py, standard library only), run with
# the machine's python3, so the gate checks exactly what production writes and no
# copy of the directives lives here. The module is loaded by its file, never through
# the control_plane package: the package's __init__ imports the backend's own
# dependencies (truststore), which the machine's python3 does not have. The default
# first: TLS 1.2 and 1.3 on both ports.
BACKEND_DIRECTORY="$(cd "$EDGE_DIRECTORY/../../backend" && pwd)"
TLS_POLICY_RENDERER="$BACKEND_DIRECTORY/control_plane/edge_tls_policy_conf.py"
tls_policy() { # 1.2|1.3
  python3 -I -c \
    'import importlib.util, sys
spec = importlib.util.spec_from_file_location("edge_tls_policy_conf", sys.argv[1])
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)
sys.stdout.write(module.edge_tls_policy_conf(sys.argv[2]))' "$TLS_POLICY_RENDERER" "$1"
}
tls_policy 1.2 >"$CERTIFICATES/edge-tls-policy-inference-port.conf" ||
  fail "the backend's TLS policy renderer did not run (python3, control_plane/edge_tls_policy_conf.py)."
tls_policy 1.2 >"$CERTIFICATES/edge-tls-policy-control-plane-port.conf"
chmod 0755 "$CERTIFICATES"
chmod 0644 "$CERTIFICATES"/*
mkdir -p "$SCRATCH/client" "$SCRATCH/stub"
cp root.crt node.crt node.key "$SCRATCH/client/"
chmod 0755 "$SCRATCH/client" "$SCRATCH/stub"
chmod 0644 "$SCRATCH/client"/*
cd - >/dev/null

# --- Every variant of the configuration passes nginx -t ------------------------
# Through the entrypoint, which renders both ports' listeners first.
nginx_test() { # control-plane-ui-variant inference-port-addresses [control-plane-port-addresses]
  docker run "${MOUNTED[@]}" --rm --network none \
    -e API_TRUSTED_PROXY_ADDRESSES="$2" \
    -e ADMIN_TRUSTED_PROXY_ADDRESSES="${3:-}" \
    -v "$CERTIFICATES:/var/lib/onprem-ai/edge-certificates:ro" \
    -v "$EDGE_DIRECTORY/nginx.conf:/etc/nginx/nginx.conf:ro" \
    -v "$EDGE_DIRECTORY/control-plane-ui.$1.conf:/etc/nginx/edge/control-plane-ui.conf:ro" \
    -v "$EDGE_DIRECTORY/edge-entrypoint.sh:/usr/local/bin/edge-entrypoint.sh:ro" \
    --entrypoint /usr/local/bin/edge-entrypoint.sh "$EDGE_IMAGE" nginx -t 2>&1
}
for variant in production development; do
  if output="$(nginx_test "$variant" "")"; then
    pass "nginx -t accepts the $variant edge"
  else
    flunk "nginx -t accepts the $variant edge" "$output"
  fi
done
if output="$(nginx_test production "192.0.2.10, 198.51.100.0/24 2001:db8::/32" "192.0.2.10")"; then
  pass "nginx -t accepts the edge with both ports behind a shared router"
else
  flunk "nginx -t accepts the edge with both ports behind a shared router" "$output"
fi
for invalid in any '*' 192.0.2.256 192.0.2.0/33 2001:db8::/129 router.example.invalid; do
  for setting in API_TRUSTED_PROXY_ADDRESSES ADMIN_TRUSTED_PROXY_ADDRESSES; do
    if [[ "$setting" == API_TRUSTED_PROXY_ADDRESSES ]]; then
      output="$(nginx_test production "192.0.2.10,$invalid" "")" && accepted=true || accepted=false
    else
      output="$(nginx_test production "" "192.0.2.10,$invalid")" && accepted=true || accepted=false
    fi
    if $accepted; then
      flunk "$setting=192.0.2.10,$invalid keeps the edge from starting" "the entrypoint accepted it: $output"
    elif [[ "$output" == *"$setting names \"$invalid\", which is not an IP address or a network in CIDR form"* ]]; then
      pass "$setting=192.0.2.10,$invalid keeps the edge from starting and names the setting and the value"
    else
      flunk "$setting=192.0.2.10,$invalid keeps the edge from starting and names the setting and the value" "$output"
    fi
  done
done

# --- The stub services ---------------------------------------------------------
# Each says which service answered, the path, the client's address it was
# given, and the inference node identity header it received.
cat >"$SCRATCH/stub/nginx.conf" <<'STUB'
pid /tmp/nginx.pid;
events {}
http {
  access_log off;
  client_max_body_size 0;
  server { listen 8437; location / { return 200 "stub control plane $request_method $uri from $http_x_forwarded_for listener=[$http_x_edge_listener_port]\n"; } }
  server { listen 8450; location / { return 200 "stub api-gateway $request_method $uri from $http_x_forwarded_for identity=[$http_x_inference_node_certificate]\n"; } }
  server { listen 8428; location / { return 200 "stub victoria-metrics $request_method $uri identity=[$http_x_inference_node_certificate]\n"; } }
  # The inference node transport endpoint: answers a WebSocket upgrade with 101
  # (stating what it received) and anything else with 426, as the endpoint does.
  server {
    listen 8460;
    location / {
      if ($http_upgrade != "websocket") { return 426 "stub transport endpoint refuses $request_method $uri: no upgrade\n"; }
      add_header X-Stub-Received "stub transport endpoint $request_method $uri upgrade=[$http_upgrade] connection=[$http_connection] from $http_x_forwarded_for identity=[$http_x_inference_node_certificate]" always;
      return 200 "stub transport endpoint $request_method $uri upgrade=[$http_upgrade] connection=[$http_connection] from $http_x_forwarded_for identity=[$http_x_inference_node_certificate]\n";
    }
  }
}
STUB
chmod 0644 "$SCRATCH/stub/nginx.conf"

docker network create "$NETWORK" >/dev/null || fail "cannot create the scratch Docker network $NETWORK."
# The connection's address is one of this network's: its subnet's first two
# numbers (Docker's 172.x, Podman's 10.89.x), with which a forwarded address
# must start, never the client's forged 203.0.113.9.
NETWORK_PREFIX="$(docker network inspect "$NETWORK" --format '{{range .IPAM.Config}}{{.Subnet}}{{end}}' 2>/dev/null |
  sed -n 's/^\([0-9]*\.[0-9]*\.\).*/\1/p')"
[[ -n "$NETWORK_PREFIX" ]] || NETWORK_PREFIX="$(docker network inspect "$NETWORK" --format '{{range .Subnets}}{{.Subnet}}{{end}}' 2>/dev/null |
  sed -n 's/^\([0-9]*\.[0-9]*\.\).*/\1/p')"
[[ -n "$NETWORK_PREFIX" ]] || fail "the scratch network $NETWORK has no IPv4 subnet to compare addresses with."
docker run "${MOUNTED[@]}" -d --name "$RUN_ID-stub" --network "$NETWORK" \
  --network-alias backend --network-alias api-gateway --network-alias victoria-metrics \
  --network-alias inference-node-transport-endpoint \
  -v "$SCRATCH/stub:/stub:ro" --entrypoint nginx "$EDGE_IMAGE" -c /stub/nginx.conf -g 'daemon off;' >/dev/null ||
  fail "the stub services did not start."
start_edge() { # container-name network-alias inference-port-addresses [control-plane-port-addresses] [EDGE_API_PORT_TAKES_INFERENCE_NODES]
  docker run "${MOUNTED[@]}" -d --name "$1" --network "$NETWORK" --network-alias "$2" \
    -e API_TRUSTED_PROXY_ADDRESSES="$3" \
    -e ADMIN_TRUSTED_PROXY_ADDRESSES="${4:-}" \
    -e EDGE_API_PORT_TAKES_INFERENCE_NODES="${5:-}" \
    -v "$CERTIFICATES:/var/lib/onprem-ai/edge-certificates:ro" \
    -v "$EDGE_DIRECTORY/nginx.conf:/etc/nginx/nginx.conf:ro" \
    -v "$EDGE_DIRECTORY/control-plane-ui.production.conf:/etc/nginx/edge/control-plane-ui.conf:ro" \
    -v "$EDGE_DIRECTORY/edge-entrypoint.sh:/usr/local/bin/edge-entrypoint.sh:ro" \
    -v "$EDGE_DIRECTORY/edge-reload.sh:/usr/local/bin/edge-reload.sh:ro" \
    -v "$EDGE_DIRECTORY/edge-healthcheck.sh:/usr/local/bin/edge-healthcheck.sh:ro" \
    --entrypoint /usr/local/bin/edge-entrypoint.sh "$EDGE_IMAGE" >/dev/null ||
    fail "the edge $1 did not start."
}
start_edge "$RUN_ID-edge" edge ""

# A client on the same network, with the image's curl (OpenSSL 3.5, so it offers
# X25519MLKEM768). Prints the body, then the TLS details curl reports.
client() {
  docker run "${MOUNTED[@]}" --rm --network "$NETWORK" -v "$SCRATCH/client:/client:ro" --entrypoint curl "$EDGE_IMAGE" \
    --silent --show-error --max-time 10 "$@" 2>&1
}

# The one sanctioned poll: the edge is another process; it is up once its
# control plane port answers.
# The edge's own health check answers whether 3443 needs the PROXY protocol
# header or not, so it is what this waits for.
wait_for_edge() { # network-alias container-name
  local _attempt
  for _attempt in $(seq 1 50); do
    if docker exec "$2" edge-healthcheck.sh >/dev/null 2>&1; then return 0; fi
    sleep 0.2
  done
  docker logs "$2" >&2
  fail "the edge $2 did not answer on 3443."
}
wait_for_edge edge "$RUN_ID-edge"

expect() { # name expected-substring output
  if [[ "$3" == *"$2"* ]]; then pass "$1"; else flunk "$1" "expected '$2' in: $3"; fi
}
refute() { # name unexpected-substring output
  if [[ "$3" != *"$2"* ]]; then pass "$1"; else flunk "$1" "did not expect '$2' in: $3"; fi
}
address_of() {
  docker inspect -f "{{(index .NetworkSettings.Networks \"$NETWORK\").IPAddress}}" "$1"
}
EDGE_ADDRESS="$(address_of "$RUN_ID-edge")"

# --- The inference port: names and the inference API ----------------------------
expect "an IP address (no SNI) reaches the inference API" "stub api-gateway GET /v1/models" \
  "$(client --cacert /client/root.crt --resolve "localhost:443:$EDGE_ADDRESS" https://localhost/v1/models)"
expect "an IP address with no server name at all reaches the inference API" "stub api-gateway GET /v1/models" \
  "$(client -k "https://$EDGE_ADDRESS/v1/models")"
expect "any server name reaches the inference API" "stub api-gateway POST /v1/chat/completions" \
  "$(client -k --resolve "inference.___probe___.example.invalid:443:$EDGE_ADDRESS" -X POST https://inference.___probe___.example.invalid/v1/chat/completions)"
expect "a request without a client certificate (a browser) reaches the inference API" "stub api-gateway GET /v1/models" \
  "$(client --cacert /client/root.crt https://edge/v1/models)"
expect "the inference API replaces the client's X-Forwarded-For with the connection's address" "from $NETWORK_PREFIX" \
  "$(client -k -H 'X-Forwarded-For: 203.0.113.9' https://edge/v1/models)"
expect "the inference API never receives an identity header, even with an inference node certificate" "identity=[]" \
  "$(client -k --cert /client/node.crt --key /client/node.key -H 'X-Inference-Node-Certificate: ___probe___forged' https://edge/v1/models)"
expect "the inference API is TLS 1.3 with X25519MLKEM768" "X25519MLKEM768" \
  "$(client -k -v -o /dev/null https://edge/v1/models)"
expect "the inference API speaks HTTP/2" "HTTP/2 200" \
  "$(client -k --http2 -i https://edge/v1/models)"
expect "the control plane's paths are not served on the inference port" "stub api-gateway GET /api/auth/status" \
  "$(client -k https://edge/api/auth/status)"
expect "the inference port asks for no client certificate" "status=200" \
  "$(client -k -v --cert /client/node.crt --key /client/node.key -o /dev/null -w 'status=%{http_code}' https://edge/v1/models)"
refute "the inference port's handshake requests no client certificate" "Request CERT" \
  "$(client -k -v -o /dev/null https://edge/v1/models)"

for other in /inference-node/metrics/api/v1/write /inference-node/metrics/api/v1/query /api/v1/write; do
  refute "$other does not reach VictoriaMetrics" "stub victoria-metrics" \
    "$(client -k --cert /client/node.crt --key /client/node.key -X POST --data x "https://edge$other")"
done

# --- The inference port: the inference node transport ------------------------------
# Every inference node connection is a WebSocket upgrade, passed on to the transport
# endpoint over HTTP/1.1 with the upgrade headers; the node's certificate travels
# inside the connection, so the edge forwards no identity.
upgrade() { # path [curl arguments...]
  local path="$1"; shift
  client --cacert /client/root.crt --http1.1 -i -H 'Connection: Upgrade' -H 'Upgrade: websocket' \
    -H 'Sec-WebSocket-Version: 13' -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' "$@" "https://edge$path"
}
for connection in enrollment management file-transfers inference-api-tunnel metrics; do
  expect "the $connection connection's upgrade reaches the transport endpoint with the upgrade headers" \
    "stub transport endpoint GET /inference-node/v1/connect/$connection upgrade=[websocket] connection=[upgrade]" \
    "$(upgrade "/inference-node/v1/connect/$connection")"
done
expect "an identity header an inference node sends never reaches the transport endpoint" "identity=[]" \
  "$(upgrade /inference-node/v1/connect/management -H 'X-Inference-Node-Certificate: ___probe___forged')"
expect "the transport endpoint receives the connection's address, never the client's X-Forwarded-For" "from $NETWORK_PREFIX" \
  "$(upgrade /inference-node/v1/connect/management -H 'X-Forwarded-For: 203.0.113.9')"
expect "a request without an upgrade is passed on and refused by the transport endpoint" "426" \
  "$(client --cacert /client/root.crt -i https://edge/inference-node/v1/connect/management)"
refute "the inference node transport is not the inference API" "stub api-gateway" \
  "$(upgrade /inference-node/v1/connect/management)"

# --- The port for inference nodes alone --------------------------------------------
# api_port_conf renders edge-api-port-inference-nodes.conf with the backend's own
# renderer, as tls_policy does.
api_port_conf() { # True|False node-connect-port
  python3 -I -c \
    'import importlib.util, sys
spec = importlib.util.spec_from_file_location("edge_node_connections_conf", sys.argv[1])
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)
sys.stdout.write(module.api_port_inference_nodes_conf(sys.argv[2] == "True", int(sys.argv[3])))' \
    "$BACKEND_DIRECTORY/control_plane/edge_node_connections_conf.py" "$1" "$2"
}
deliver() { # file: written like the certificate writer writes it, then certificates.ready
  cat >"$CERTIFICATES/$1.new"
  chmod 0644 "$CERTIFICATES/$1.new"
  mv "$CERTIFICATES/$1.new" "$CERTIFICATES/$1"
  : >"$CERTIFICATES/certificates.ready.new"
  mv "$CERTIFICATES/certificates.ready.new" "$CERTIFICATES/certificates.ready"
}
node_upgrade() { # network-alias port [curl arguments...]
  local alias="$1" port="$2"; shift 2
  client -k --http1.1 -w '\nstatus=%{http_code}' -H 'Connection: Upgrade' -H 'Upgrade: websocket' \
    -H 'Sec-WebSocket-Version: 13' -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' "$@" \
    "https://$alias:$port/inference-node/v1/connect/management"
}
start_edge "$RUN_ID-edge-previous" edge-previous "" "" always
wait_for_edge edge-previous "$RUN_ID-edge-previous"
expect "the port for inference nodes takes an inference node connection" \
  "stub transport endpoint GET /inference-node/v1/connect/management" "$(node_upgrade edge 444)"
expect "the port for inference nodes serves no API and says so" "This is the port for inference nodes." \
  "$(client -k https://edge:444/v1/models)"
refute "the port for inference nodes passes nothing to the API" "stub api-gateway" \
  "$(client -k -X POST https://edge:444/v1/chat/completions)"
api_port_conf False 8444 | deliver edge-api-port-inference-nodes.conf ||
  fail "the backend's renderer did not run (python3, control_plane/edge_node_connections_conf.py)."
# The one sanctioned poll: the edge is another process; it has reloaded once the
# API port refuses the connection.
for _attempt in $(seq 1 50); do
  refused="$(node_upgrade edge 443)"
  [[ "$refused" == *"status=421"* ]] && break
  sleep 0.2
done
expect "with a port of their own, the API port refuses inference nodes and names their port, after a reload" \
  "Inference nodes connect to port 8444 of this control plane machine." "$refused"
expect "the refusal is the one a node knows as the wrong port" "status=421" "$refused"
expect "the API port still serves the API then" "stub api-gateway GET /v1/models" \
  "$(client -k https://edge/v1/models)"
expect "the port for inference nodes still takes them then" "stub transport endpoint" "$(node_upgrade edge 444)"
expect "the edge that keeps a previous shared port open still takes inference nodes" \
  "stub transport endpoint" "$(node_upgrade edge-previous 443)"
expect "the edge that keeps a previous shared port open still serves the API" "stub api-gateway GET /v1/models" \
  "$(client -k https://edge-previous/v1/models)"
api_port_conf True 443 | deliver edge-api-port-inference-nodes.conf
for _attempt in $(seq 1 50); do
  taken="$(node_upgrade edge 443)"
  [[ "$taken" == *"stub transport endpoint"* ]] && break
  sleep 0.2
done
expect "back on one shared port, the API port takes inference nodes again" "stub transport endpoint" "$taken"

# --- The plain HTTP port of the API ------------------------------------------------
expect "the plain HTTP port serves the inference API" "stub api-gateway POST /v1/chat/completions" \
  "$(client -X POST http://edge:8080/v1/chat/completions)"
expect "the plain HTTP port replaces the client's X-Forwarded-For with the connection's address" "from $NETWORK_PREFIX" \
  "$(client -H 'X-Forwarded-For: 203.0.113.9' http://edge:8080/v1/models)"
expect "the plain HTTP port passes on no identity header" "identity=[]" \
  "$(client -H 'X-Inference-Node-Certificate: ___probe___forged' http://edge:8080/v1/models)"
expect "the plain HTTP port redirects no client: its key and prompt are sent already" "status=200 location=[]" \
  "$(client -o /dev/null -w 'status=%{http_code} location=[%{redirect_url}]' http://edge:8080/v1/models)"
plain_node="$(client --http1.1 -w '\nstatus=%{http_code}' -H 'Connection: Upgrade' -H 'Upgrade: websocket' \
  -H 'Sec-WebSocket-Version: 13' -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' \
  http://edge:8080/inference-node/v1/connect/management)"
expect "the plain HTTP port refuses an inference node connection and says why" "Inference nodes connect over HTTPS only." "$plain_node"
refute "no inference node connection passes the plain HTTP port" "stub transport endpoint" "$plain_node"
for path in /api/auth/status /mcp /llms.txt /socket.io/ /git/catalogs/x.git; do
  refute "the plain HTTP port serves nothing of the control plane at $path" "stub control plane" \
    "$(client "http://edge:8080$path")"
done

# --- The control plane port -----------------------------------------------------
expect "plain http on the control plane port is redirected to https on the same address and port" \
  "status=301 location=https://edge:3443/servers?x=1" \
  "$(client -o /dev/null -w 'status=%{http_code} location=%{redirect_url}' 'http://edge:3443/servers?x=1')"
expect "a browser that reached the control plane port through another port of the machine stays on that port" \
  "location=https://192.0.2.10:9443/servers?x=1" \
  "$(client -o /dev/null -w 'location=%{redirect_url}' -H 'Host: 192.0.2.10:9443' 'http://edge:3443/servers?x=1')"
expect "the control plane port before a change serves the same site, and the control plane is told" \
  "stub control plane GET /api/auth/status from $NETWORK_PREFIX" "$(client -k https://edge:3444/api/auth/status)"
expect "a request on the port before a change says so, whatever the client claims" "listener=[3444]" \
  "$(client -k -H 'X-Edge-Listener-Port: 3443' https://edge:3444/api/auth/status)"
expect "a request on the control plane port says so" "listener=[3443]" "$(client -k https://edge:3443/api/auth/status)"
expect "the control plane port serves the UI" "nginx" "$(client -k https://edge:3443/)"
expect "the control plane port passes /api/ to the control plane" "stub control plane GET /api/auth/status" \
  "$(client -k https://edge:3443/api/auth/status)"
expect "the control plane port passes /llms.txt to the control plane" "stub control plane GET /llms.txt" \
  "$(client -k https://edge:3443/llms.txt)"
refute "the control plane port passes only exactly /llms.txt to the control plane" "stub control plane" \
  "$(client -k https://edge:3443/llms.txt.bak)"
# The MCP paths: exactly /mcp and /mcp/flat, passed on as they are and answered by
# the control plane (the stub's 200), with no redirect added by the edge. Their
# trailing-slash spellings reach the control plane too, which answers them with a
# 404 naming the right path; nothing else under /mcp/ is the control plane's.
for path in /mcp /mcp/flat /mcp/ /mcp/flat/; do
  answered="$(client -k -X POST -w '\nstatus=%{http_code} location=[%{redirect_url}]' "https://edge:3443$path")"
  expect "the control plane port passes POST $path to the control plane as it is" \
    "stub control plane POST $path from" "$answered"
  expect "the control plane port answers POST $path with the control plane's answer, no redirect" \
    "status=200 location=[]" "$answered"
done
refute "the control plane port does not pass other paths under /mcp/ to the control plane" "stub control plane" \
  "$(client -k https://edge:3443/mcp/anything)"
refute "the control plane port serves the /mcp-access page from the UI, not the control plane" "stub control plane" \
  "$(client -k https://edge:3443/mcp-access)"
expect "the control plane port serves the /mcp-access page from the UI" "<html" \
  "$(client -k https://edge:3443/mcp-access)"
expect "the control plane port passes /socket.io/ to the control plane" "stub control plane GET /socket.io/" \
  "$(client -k 'https://edge:3443/socket.io/?EIO=4&transport=polling')"
expect "the inference API's paths are not served on the control plane port" "<html" \
  "$(client -k https://edge:3443/v1/models)"
expect "the inference nodes' paths are not served on the control plane port" "<html" \
  "$(client -k -X POST https://edge:3443/inference-node/metrics/api/v1/write)"
refute "the inference node transport is not served on the control plane port" "stub transport endpoint" \
  "$(client -k --http1.1 -H 'Connection: Upgrade' -H 'Upgrade: websocket' https://edge:3443/inference-node/v1/connect/management)"
expect "the control plane port presents its own certificate" "CN=onprem.ai edge-control-plane" \
  "$(client -k -v -o /dev/null https://edge:3443/)"

# --- Each port's lowest TLS version ----------------------------------------------
# The default (TLS 1.2 and 1.3): a TLS 1.2 client connects with a forward-secret
# AEAD suite, a CBC suite is refused, and a TLS 1.3 client still gets TLS 1.3.
for url in https://edge/ https://edge:3443/; do
  tls12="$(client -k -v --tlsv1.2 --tls-max 1.2 -o /dev/null "$url" 2>&1)"
  expect "TLS 1.2 is accepted at $url by default" "TLSv1.2 /" "$tls12"
  expect "TLS 1.2 at $url negotiates a forward-secret AEAD suite" "ECDHE-ECDSA-AES" "$tls12"
  if client -k --tlsv1.2 --tls-max 1.2 --ciphers ECDHE-ECDSA-AES128-SHA256 -o /dev/null "$url" >/dev/null; then
    flunk "a TLS 1.2 CBC suite is refused at $url"
  else
    pass "a TLS 1.2 CBC suite is refused at $url"
  fi
  expect "a TLS 1.3 client still negotiates TLS 1.3 at $url" "TLSv1.3 /" \
    "$(client -k -v -o /dev/null "$url" 2>&1)"
done

# TLS 1.3 only on the control plane port: the certificate writer's new file and
# certificates.ready reach the running edge; the inference port keeps its own.
tls_policy 1.3 >"$CERTIFICATES/edge-tls-policy-control-plane-port.conf.new"
chmod 0644 "$CERTIFICATES/edge-tls-policy-control-plane-port.conf.new"
mv "$CERTIFICATES/edge-tls-policy-control-plane-port.conf.new" "$CERTIFICATES/edge-tls-policy-control-plane-port.conf"
: >"$CERTIFICATES/certificates.ready.new"
mv "$CERTIFICATES/certificates.ready.new" "$CERTIFICATES/certificates.ready"
# The one sanctioned poll: the edge is another process; it has reloaded once the
# control plane port refuses TLS 1.2.
refused=false
for _attempt in $(seq 1 50); do
  if ! client -k --tlsv1.2 --tls-max 1.2 -o /dev/null https://edge:3443/ >/dev/null; then refused=true; break; fi
  sleep 0.2
done
if $refused; then
  pass "TLS 1.3 only on the control plane port refuses TLS 1.2 there, after a reload"
else
  flunk "TLS 1.3 only on the control plane port refuses TLS 1.2 there, after a reload" "$(docker logs --tail 20 "$RUN_ID-edge" 2>&1)"
fi
expect "the inference port keeps its own minimum (TLS 1.2 still accepted)" "TLSv1.2 /" \
  "$(client -k -v --tlsv1.2 --tls-max 1.2 -o /dev/null https://edge/ 2>&1)"
expect "TLS 1.3 still works on the control plane port" "TLSv1.3 /" \
  "$(client -k -v -o /dev/null https://edge:3443/ 2>&1)"
# Back to the default for the rest of the gate.
tls_policy 1.2 >"$CERTIFICATES/edge-tls-policy-control-plane-port.conf.new"
chmod 0644 "$CERTIFICATES/edge-tls-policy-control-plane-port.conf.new"
mv "$CERTIFICATES/edge-tls-policy-control-plane-port.conf.new" "$CERTIFICATES/edge-tls-policy-control-plane-port.conf"
: >"$CERTIFICATES/certificates.ready.new"
mv "$CERTIFICATES/certificates.ready.new" "$CERTIFICATES/certificates.ready"
for _attempt in $(seq 1 50); do
  if client -k --tlsv1.2 --tls-max 1.2 -o /dev/null https://edge:3443/ >/dev/null; then break; fi
  sleep 0.2
done

# --- Behind a shared router, one setting per port --------------------------------
# The client containers run on the scratch network, so trusting its subnet
# trusts them as the router. edge-router trusts it on the inference port only,
# edge-router-both on both ports, edge-router-control-plane on the control plane
# port only; edge-other-router trusts an address nothing here has.
SUBNET="$(docker network inspect -f '{{(index .IPAM.Config 0).Subnet}}' "$NETWORK")"
start_edge "$RUN_ID-edge-router" edge-router "$SUBNET" ""
start_edge "$RUN_ID-edge-router-both" edge-router-both "$SUBNET" "$SUBNET"
start_edge "$RUN_ID-edge-router-control-plane" edge-router-control-plane "" "$SUBNET"
start_edge "$RUN_ID-edge-other-router" edge-other-router "192.0.2.1" "192.0.2.1"
wait_for_edge edge-router "$RUN_ID-edge-router"
wait_for_edge edge-router-both "$RUN_ID-edge-router-both"
wait_for_edge edge-router-control-plane "$RUN_ID-edge-router-control-plane"
wait_for_edge edge-other-router "$RUN_ID-edge-other-router"
behind_router() { # network-alias url-after-the-alias [curl arguments...]
  local alias="$1" rest="$2"; shift 2
  client -k --http2 --haproxy-protocol --haproxy-clientip 203.0.113.7 "$@" "https://$alias$rest"
}

# The inference port.
expect "behind a trusted router, the inference API sees the address the router announces" \
  "from 203.0.113.7 " "$(behind_router edge-router /v1/models)"
expect "behind a trusted router, the transport endpoint sees the address the router announces" \
  "from 203.0.113.7" "$(client -k --http1.1 --haproxy-protocol --haproxy-clientip 203.0.113.7 -i -H 'Connection: Upgrade' \
    -H 'Upgrade: websocket' -H 'Sec-WebSocket-Version: 13' -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' \
    https://edge-router/inference-node/v1/connect/management)"
expect "behind a trusted router, the port for inference nodes sees the address the router announces" \
  "from 203.0.113.7" "$(node_upgrade edge-router 444 --haproxy-protocol --haproxy-clientip 203.0.113.7)"
expect "behind a trusted router, the plain HTTP port sees the address the router announces" \
  "from 203.0.113.7 " "$(client --haproxy-protocol --haproxy-clientip 203.0.113.7 http://edge-router:8080/v1/models)"
if client -k -o /dev/null https://edge-router/v1/models >/dev/null; then
  flunk "behind a trusted router, a connection to the inference port without the PROXY protocol header is refused"
else
  pass "behind a trusted router, a connection to the inference port without the PROXY protocol header is refused"
fi
expect "with the inference port alone behind the router, the control plane port takes no PROXY protocol header" \
  "stub control plane GET /api/auth/status" "$(client -k https://edge-router:3443/api/auth/status)"

# The control plane port.
control_plane_behind_router="$(behind_router edge-router-both :3443/api/auth/status)"
expect "behind a trusted router, the control plane port answers through the PROXY protocol header" \
  "stub control plane GET /api/auth/status" "$control_plane_behind_router"
expect "behind a trusted router, the control plane sees the address the router announces" \
  "from 203.0.113.7" "$control_plane_behind_router"
if client -k -o /dev/null https://edge-router-both:3443/api/auth/status >/dev/null; then
  flunk "behind a trusted router, a connection to the control plane port without the PROXY protocol header is refused"
else
  pass "behind a trusted router, a connection to the control plane port without the PROXY protocol header is refused"
fi
expect "with both ports behind the router, the inference port sees the address the router announces too" \
  "from 203.0.113.7 " "$(behind_router edge-router-both /v1/models)"
expect "with the control plane port alone behind the router, the inference port takes no PROXY protocol header" \
  "stub api-gateway GET /v1/models" "$(client -k https://edge-router-control-plane/v1/models)"
expect "with the control plane port alone behind the router, the control plane port answers through the header" \
  "stub control plane GET /api/auth/status" "$(behind_router edge-router-control-plane :3443/api/auth/status)"
if docker exec "$RUN_ID-edge-router-both" edge-healthcheck.sh /api/auth/status; then
  pass "the edge's health check passes while the control plane port requires the PROXY protocol header"
else
  flunk "the edge's health check passes while the control plane port requires the PROXY protocol header" "$(docker logs --tail 20 "$RUN_ID-edge-router-both" 2>&1)"
fi

# A header from an address that is not the router.
from_other="$(behind_router edge-other-router /v1/models)"
expect "a PROXY protocol header from an address that is not the router is accepted" "stub api-gateway GET /v1/models" "$from_other"
refute "a PROXY protocol header from an address that is not the router does not choose the client's address" \
  "from 203.0.113.7 " "$from_other"

# --- A new certificates.ready reloads the running edge ------------------------------
cp "$SCRATCH/ca/edge-inference-api-renewed.crt" "$CERTIFICATES/edge-inference-api.crt.new"
cat "$SCRATCH/ca/root.crt" >>"$CERTIFICATES/edge-inference-api.crt.new"
cp "$SCRATCH/ca/edge-inference-api-renewed.key" "$CERTIFICATES/edge-inference-api.key.new"
chmod 0644 "$CERTIFICATES"/*.new
mv "$CERTIFICATES/edge-inference-api.crt.new" "$CERTIFICATES/edge-inference-api.crt"
mv "$CERTIFICATES/edge-inference-api.key.new" "$CERTIFICATES/edge-inference-api.key"
: >"$CERTIFICATES/certificates.ready.new"
mv "$CERTIFICATES/certificates.ready.new" "$CERTIFICATES/certificates.ready"
reloaded=false
for _attempt in $(seq 1 50); do
  if [[ "$(client -k -v -o /dev/null https://edge/)" == *"CN=onprem.ai edge-inference-api renewed"* ]]; then reloaded=true; break; fi
  sleep 0.2
done
if $reloaded; then
  pass "a new certificates.ready makes the running edge serve the new certificate"
else
  flunk "a new certificates.ready makes the running edge serve the new certificate" "$(docker logs --tail 20 "$RUN_ID-edge" 2>&1)"
fi

printf '\n%d passed, %d failed\n' "$passed" "$failed"
[[ "$failed" -eq 0 ]]
