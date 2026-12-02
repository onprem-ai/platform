#!/usr/bin/env bash
# The shared trust bundle in the built backend image (issue #350): the
# trusted-certificate-authorities-bundle-writer command, run as the release's
# compose file runs it, merges a test certificate authority into the bundle
# volume, and a process started with docker exec in a container that mounts the
# volume read-only trusts a TLS server signed by that authority. The same
# process with SSL_CERT_FILE at the image's public roots alone refuses it, so
# the trust comes from the bundle and from nothing else. This is the case an
# entrypoint cannot cover: docker exec starts no entrypoint, and the image's ENV
# is what points it at the bundle.
#
#   planes/control/deploy/test-trusted-certificate-authorities-bundle-image.sh IMAGE
set -euo pipefail

IMAGE="${1:?Usage: $0 IMAGE (the built backend image)}"
fail() { printf 'Error: %s\n' "$*" >&2; exit 1; }
command -v docker >/dev/null || fail "docker is required and is not on PATH."
command -v openssl >/dev/null || fail "openssl is required and is not on PATH."

SCRATCH="$(mktemp -d)"
RUN_ID="trust-bundle-check-$$"
VOLUME="$RUN_ID-bundle"
NETWORK="$RUN_ID-network"
SERVER="$RUN_ID-server"
CLIENT="$RUN_ID-client"
SERVER_NAME="trust-probe.invalid"
BUNDLE_MOUNT=/var/lib/onprem-ai/trusted-certificate-authorities-bundle
FOLDER_MOUNT=/var/lib/onprem-ai/trusted-certificate-authorities
cleanup() {
  docker rm -f "$SERVER" "$CLIENT" >/dev/null 2>&1 || true
  docker network rm "$NETWORK" >/dev/null 2>&1 || true
  docker volume rm "$VOLUME" >/dev/null 2>&1 || true
  rm -rf "$SCRATCH"
}
trap cleanup EXIT

# A test certificate authority and a server certificate it signed, with names
# no real authority or server has.
mkdir -p "$SCRATCH/folder" "$SCRATCH/server"
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 2 \
  -subj "/CN=___probe___ trust bundle image authority" \
  -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign" \
  -keyout "$SCRATCH/authority.key" -out "$SCRATCH/folder/___probe___-authority.pem" 2>/dev/null
openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -subj "/CN=$SERVER_NAME" -keyout "$SCRATCH/server/server.key" -out "$SCRATCH/server.csr" 2>/dev/null
printf 'subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth\n' "$SERVER_NAME" >"$SCRATCH/server.ext"
openssl x509 -req -in "$SCRATCH/server.csr" -days 2 -extfile "$SCRATCH/server.ext" \
  -CA "$SCRATCH/folder/___probe___-authority.pem" -CAkey "$SCRATCH/authority.key" -CAcreateserial \
  -out "$SCRATCH/server/server.pem" 2>/dev/null
chmod 0755 "$SCRATCH" "$SCRATCH/folder" "$SCRATCH/server"
chmod 0644 "$SCRATCH/folder/"*.pem "$SCRATCH/server/"*

docker volume create "$VOLUME" >/dev/null
docker network create "$NETWORK" >/dev/null
# directory-preparation's step: the volume belongs to the writer's user.
docker run --rm --user 0:0 --network none -v "$VOLUME:$BUNDLE_MOUNT" --entrypoint chown \
  "$IMAGE" 1000:1000 "$BUNDLE_MOUNT"

# The writer, hardened as the release's compose file runs it.
if ! writer_log="$(docker run --rm --user 1000:1000 --network none --read-only --cap-drop ALL \
    --security-opt no-new-privileges:true --security-opt label=disable \
    -e TRUSTED_CERTIFICATE_AUTHORITIES_DIRECTORY="$FOLDER_MOUNT" \
    -v "$SCRATCH/folder:$FOLDER_MOUNT:ro" -v "$VOLUME:$BUNDLE_MOUNT" \
    "$IMAGE" python -m control_plane.trusted_certificate_authorities_bundle 2>&1)"; then
  printf '%s\n' "$writer_log" >&2
  fail "the bundle writer failed in $IMAGE (its output is above)."
fi
grep -q "Trusting 1 certificate authority: ___probe___-authority.pem" <<<"$writer_log" ||
  fail "the writer's log does not name the trusted file: $writer_log"

# A TLS server with the authority's certificate, on the test network only.
docker run -d --name "$SERVER" --network "$NETWORK" --network-alias "$SERVER_NAME" \
  --user 1000:1000 --security-opt label=disable -v "$SCRATCH/server:/server:ro" "$IMAGE" \
  python -c '
import http.server, ssl
server = http.server.HTTPServer(("0.0.0.0", 8443), http.server.SimpleHTTPRequestHandler)
context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
context.load_cert_chain("/server/server.pem", "/server/server.key")
server.socket = context.wrap_socket(server.socket, server_side=True)
server.serve_forever()
' >/dev/null

# A container of the image that mounts the bundle read-only, as every
# control-plane service does; the check runs in it through docker exec.
docker run -d --name "$CLIENT" --network "$NETWORK" --user 1000:1000 --read-only \
  -v "$VOLUME:$BUNDLE_MOUNT:ro" "$IMAGE" python -c 'import time; time.sleep(600)' >/dev/null

probe='
import sys, time, urllib.request, urllib.error, ssl
deadline = time.monotonic() + 30
while True:
    try:
        urllib.request.urlopen("https://'"$SERVER_NAME"':8443/", timeout=5).read()
        print("trusted")
        sys.exit(0)
    except urllib.error.URLError as exc:
        if isinstance(exc.reason, ssl.SSLCertVerificationError):
            print(f"refused: {exc.reason}")
            sys.exit(3)
        if time.monotonic() > deadline:
            print(f"unreachable: {exc.reason}")
            sys.exit(4)
        time.sleep(0.5)
'
if ! answer="$(docker exec "$CLIENT" python -c "$probe" 2>&1)"; then
  fail "docker exec in $IMAGE does not trust the bundle's certificate authority: $answer"
fi
printf 'ok   docker exec trusts a TLS server signed by the bundle'"'"'s certificate authority\n'
set +e
answer="$(docker exec -e SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt "$CLIENT" python -c "$probe" 2>&1)"
code=$?
set -e
[[ $code -eq 3 ]] || fail "with the public roots alone the server must be refused for its certificate (exit 3), got exit $code: $answer"
printf 'ok   the public roots alone refuse it, so the trust comes from the bundle\n'
