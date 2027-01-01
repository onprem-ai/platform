#!/usr/bin/env bash
# The gate for render-compose.sh: it renders what a release needs and refuses
# every input that would publish a file that is not what it claims.
#
#   planes/control/deploy/test-render-compose.sh
#
# Needs bash and jq; docker compose, when present, additionally validates each
# rendering (the renderer says so when it is absent).

set -Euo pipefail

DEPLOY_DIRECTORY="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
RENDER="$DEPLOY_DIRECTORY/render-compose.sh"
SCRATCH="$(mktemp -d)"
trap 'rm -rf "$SCRATCH"' EXIT

passed=0
failed=0
pass() { passed=$((passed + 1)); printf 'ok   %s\n' "$1"; }
flunk() { failed=$((failed + 1)); printf 'FAIL %s\n' "$1"; [[ -n "${2:-}" ]] && printf '     %s\n' "$2"; }

digest() { printf 'sha256:%064d' "$1"; }

write_images() {
  local file="$1"; shift
  jq -n --arg b "$(digest 1)" --arg f "$(digest 2)" --arg a "$(digest 3)" --arg g "$(digest 4)" \
    --arg s "$(digest 5)" --arg p "$(digest 6)" --arg j "$(digest 7)" --arg t "$(digest 8)" --arg m "$(digest 9)" \
    --arg d "$(digest 10)" --arg w "$(digest 11)" '[
    {component: "backend", reference: "platform.registry.onprem.ai/platform/control-plane/backend:v9.9.9-rc.1", digest: $b},
    {component: "frontend", reference: "platform.registry.onprem.ai/platform/control-plane/frontend:v9.9.9-rc.1", digest: $f},
    {component: "api-gateway", reference: "platform.registry.onprem.ai/platform/control-plane/api-gateway:v9.9.9-rc.1", digest: $a},
    {component: "update-sidecar", reference: "platform.registry.onprem.ai/platform/control-plane/update-sidecar:v9.9.9-rc.1", digest: $s},
    {component: "container-admission-control", reference: "platform.registry.onprem.ai/platform/control-plane/container-admission-control:v9.9.9-rc.1", digest: $p},
    {component: "update-job", reference: "platform.registry.onprem.ai/platform/control-plane/update-job:v9.9.9-rc.1", digest: $j},
    {component: "inference-node-transport-endpoint", reference: "platform.registry.onprem.ai/platform/control-plane/inference-node-transport-endpoint:v9.9.9-rc.1", digest: $t},
    {component: "machine-address-detector", reference: "registry.example.invalid:5000/platform/control-plane/machine-address-detector:v9.9.9-rc.1", digest: $m},
    {component: "directory-preparation", reference: "platform.registry.onprem.ai/platform/control-plane/directory-preparation:v9.9.9-rc.1", digest: $d},
    {component: "catalog-git", reference: "platform.registry.onprem.ai/platform/control-plane/catalog-git:80e9a20b29e29aefd16a4dae6f8e274cce85cca5", digest: $w}
  ]' >"$file"
}

refuses() {
  local name="$1" images="$2" expected="$3" output
  if output="$("$RENDER" --images "$images" --output "$SCRATCH/refused.yaml" 2>&1)"; then
    flunk "$name" "rendered, but it must refuse"
  elif [[ "$output" != *"$expected"* ]]; then
    flunk "$name" "refused without naming '$expected': $output"
  elif [[ -e "$SCRATCH/refused.yaml" ]]; then
    flunk "$name" "refused but left an output file behind"
  else
    pass "$name"
  fi
}

# --- A good list renders -------------------------------------------------------
write_images "$SCRATCH/images.json"
if output="$("$RENDER" --images "$SCRATCH/images.json" --output "$SCRATCH/compose.yaml" 2>&1)"; then
  pass "a complete image list renders"
else
  flunk "a complete image list renders" "$output"
fi
rendered="$SCRATCH/compose.yaml"

if grep -q "platform.registry.onprem.ai/platform/control-plane/backend@$(digest 1)\"" "$rendered" &&
   grep -q "platform.registry.onprem.ai/platform/control-plane/frontend@$(digest 2)\"" "$rendered" &&
   grep -q "platform.registry.onprem.ai/platform/control-plane/api-gateway@$(digest 3)\"" "$rendered"; then
  pass "control-plane images are referenced by repository@digest"
else
  flunk "control-plane images are referenced by repository@digest"
fi

if grep -q "platform.registry.onprem.ai/platform/control-plane/update-sidecar@$(digest 5)\"" "$rendered" &&
   grep -q "platform.registry.onprem.ai/platform/control-plane/container-admission-control@$(digest 6)\"" "$rendered"; then
  pass "the updater's services run by digest"
else
  flunk "the updater's services run by digest"
fi

# The update-job is no compose service: the file names only its repository,
# the one the container-admission-control accepts, and never its digest.
if grep -q -- '- "platform.registry.onprem.ai/platform/control-plane/update-job"$' "$rendered" &&
   ! grep -q "$(digest 7)" "$rendered"; then
  pass "the update-job is named by repository only, for the proxy"
else
  flunk "the update-job is named by repository only, for the proxy"
fi

if grep -q "platform.registry.onprem.ai/platform/control-plane/catalog-git@$(digest 11)\"" "$rendered"; then
  pass "the catalog git server runs by repository@digest"
else
  flunk "the catalog git server runs by repository@digest"
fi

if grep -q "registry.example.invalid:5000/platform/control-plane/machine-address-detector@$(digest 9)\"" "$rendered"; then
  pass "a registry host with a port keeps its port and loses only the tag"
else
  flunk "a registry host with a port keeps its port and loses only the tag"
fi

if grep -q "v9.9.9-rc.1" "$rendered"; then
  flunk "the rendering carries no release tag (it must be identical for candidate and stable)"
else
  pass "the rendering carries no release tag (it must be identical for candidate and stable)"
fi

# Rendering the stable tag's list gives the same bytes: promotion copies the file.
sed 's/v9.9.9-rc.1/v9.9.9/g' "$SCRATCH/images.json" >"$SCRATCH/stable-images.json"
"$RENDER" --images "$SCRATCH/stable-images.json" --output "$SCRATCH/stable.yaml" >/dev/null 2>&1
if cmp -s "$rendered" "$SCRATCH/stable.yaml"; then
  pass "the candidate's and the stable release's renderings are byte-identical"
else
  flunk "the candidate's and the stable release's renderings are byte-identical"
fi

if grep -q '@@' "$rendered"; then
  flunk "no placeholder is left"
else
  pass "no placeholder is left"
fi

# Every alert rule file is mounted and inlined.
rule_count="$(find "$DEPLOY_DIRECTORY/../alert-rules" -maxdepth 1 -name '*.yaml' | wc -l)"
mounted="$(grep -c 'target: /etc/vmalert/rules/' "$rendered")"
if [[ "$rule_count" -gt 0 && "$mounted" == "$rule_count" ]]; then
  pass "every alert rule file is mounted into vmalert ($rule_count)"
else
  flunk "every alert rule file is mounted into vmalert" "files: $rule_count, mounted: $mounted"
fi

# Alertmanager reads the configuration the backend writes (alert notifications,
# docs/architecture/metrics-and-observability.md): from the shared volume, as uid 1000, after
# directory-preparation gave the volume to uid 1000 and after the backend wrote it;
# no inlined config.
alertmanager_block="$(awk '/^  vmalertmanager:/ { inside = 1; print; next } inside && /^  [a-z]/ { exit } inside { print }' "$rendered")"
backend_block="$(awk '/^  backend:/ { inside = 1; print; next } inside && /^  [a-z]/ { exit } inside { print }' "$rendered")"
if [[ "$alertmanager_block" == *'--config.file=/etc/alertmanager/generated/alertmanager.yaml'* &&
  "$alertmanager_block" == *'user: "1000:1000"'* &&
  "$alertmanager_block" == *'alertmanager-config:/etc/alertmanager/generated:ro'* &&
  "$alertmanager_block" == *'directory-preparation:'* &&
  "$alertmanager_block" != *'configs:'* &&
  "$backend_block" == *'alertmanager-config:/etc/alertmanager/generated'* &&
  "$backend_block" == *'ALERTMANAGER_CONFIG_DIRECTORY: /etc/alertmanager/generated'* &&
  "$backend_block" == *'directory-preparation:'* ]]; then
  pass "Alertmanager reads the configuration the backend writes, as uid 1000"
else
  flunk "Alertmanager reads the configuration the backend writes, as uid 1000" "$alertmanager_block"
fi

# A literal $ in an inlined file reaches the container as one $ (compose reads $$).
# shellcheck disable=SC2016 # the patterns match a literal $ in the file, not a shell expansion
if grep -q '{{ \$\$labels' "$rendered" && ! grep -qE '[^$]\{\{ \$labels' "$rendered"; then
  pass "a \$ in an inlined configuration file is escaped for compose"
else
  flunk "a \$ in an inlined configuration file is escaped for compose"
fi

# The API gateway never receives the database owner's credentials: no
# backend.generated.env (it carries DATABASE_URL), its own read-only role's
# password as a secret, and a database URL without credentials. Its one
# env_file is machine-identity.generated.env, the machine's identity.
api_gateway_block="$(awk '/^  api-gateway:/ { inside = 1; print; next } inside && /^  [a-z]/ { exit } inside { print }' "$rendered")"
if [[ -n "$api_gateway_block" ]] &&
   ! grep -q 'backend.generated.env' <<<"$api_gateway_block" &&
   grep -qFx '    env_file: machine-identity.generated.env' <<<"$api_gateway_block" &&
   grep -q 'API_GATEWAY_DATABASE_URL: postgresql://postgres:5432/onprem_ai$' <<<"$api_gateway_block" &&
   grep -q -- '- api_gateway_database_password' <<<"$api_gateway_block" &&
   ! grep -q 'DATABASE_URL: .*@' <<<"$api_gateway_block"; then
  pass "the API gateway gets its own read-only database role, never the owner's credentials"
else
  flunk "the API gateway gets its own read-only database role, never the owner's credentials" "$api_gateway_block"
fi

# The installer's certificate files: the directory, read-only, in the certificate
# writer (which imports them) and the control plane (which imports them when an
# administrator chooses Installer files), and nowhere else.
tls_mounts="$(awk '/^  [a-z-]+:$/ { service = $1 } /\/tls:\/var\/lib\/onprem-ai\/provisioned-certificate:ro$/ { print service }' "$rendered" | sort | tr '\n' ' ')"
if [[ "$tls_mounts" == "backend: edge-certificate-writer: " ]]; then
  pass "the installer's certificate directory is mounted read-only into the writer and the control plane only"
else
  flunk "the installer's certificate directory is mounted read-only into the writer and the control plane only" "mounted by: $tls_mounts"
fi

# The services behind the edge hold no certificate and no join token: the edge
# terminates TLS for every inference node connection and forwards plain HTTP/2.
# Neither compose file carries a volume or a variable for them.
CONTROL_PLANE_COMPOSE="$DEPLOY_DIRECTORY/../compose.yaml"
compose_label() { if [[ "$1" == "$rendered" ]]; then printf "the release's compose file"; else printf "the development compose file"; fi; }
for compose_file in "$rendered" "$CONTROL_PLANE_COMPOSE"; do
  leftovers="$(grep -nE 'join-tokens|api-gateway-certificate|CONTROL_PLANE_ENROLLMENT_ADDRESS|CONTROL_PLANE_MANAGEMENT_ADDRESS|CONTROL_PLANE_COMPONENT_JOIN_TOKEN_DIRECTORY|INFERENCE_API_TUNNEL_CERTIFICATE_DIRECTORY|GRPC_SSL_CIPHER_SUITES|API_GATEWAY_TUNNEL_URL' "$compose_file" || true)"
  if [[ -z "$leftovers" ]]; then
    pass "$(compose_label "$compose_file") mounts no join token or gateway certificate volume and sets none of their variables"
  else
    flunk "$(compose_label "$compose_file") mounts no join token or gateway certificate volume and sets none of their variables" "$leftovers"
  fi
done
# The backend, the edge certificate writer and the API gateway name one
# machine: machine-identity.generated.env in the release, the same default in
# development.
backend_development="$(awk '/^  backend:/ { inside = 1; print; next } inside && /^  [a-z]/ { exit } inside { print }' "$CONTROL_PLANE_COMPOSE")"
backend_node_id="$(grep -o 'CONTROL_PLANE_NODE_ID: .*' <<<"$backend_development" || true)"
for service in backend edge-certificate-writer api-gateway; do
  service_rendered="$(awk "/^  $service:/ { inside = 1; print; next } inside && /^  [a-z]/ { exit } inside { print }" "$rendered")"
  service_development="$(awk "/^  $service:/ { inside = 1; print; next } inside && /^  [a-z]/ { exit } inside { print }" "$CONTROL_PLANE_COMPOSE")"
  if grep -qE '^(    env_file:|      -) machine-identity.generated.env$' <<<"$service_rendered" &&
     [[ -n "$backend_node_id" ]] && grep -qF "$backend_node_id" <<<"$service_development"; then
    pass "$service knows its machine's id as the backend does, in both compose files"
  else
    flunk "$service knows its machine's id as the backend does, in both compose files" "$service_development"
  fi
done
init_block="$(awk '/^  init:/ { inside = 1; print; next } inside && /^  [a-z]/ { exit } inside { print }' "$rendered")"
if [[ -n "$init_block" ]] &&
   [[ "$(awk '/^    volumes:$/ { inside = 1; next } inside && /^      - / { print; next } inside { exit }' <<<"$init_block")" == "      - *trusted-certificate-authorities-bundle-mount" ]]; then
  pass "the init step mounts the shared trust bundle and no other volume"
else
  flunk "the init step mounts the shared trust bundle and no other volume" "$init_block"
fi

# The shared router switch, one per port: the edge reads
# API_TRUSTED_PROXY_ADDRESSES and ADMIN_TRUSTED_PROXY_ADDRESSES
# from .env, empty when unset, in production and in development alike, and its
# health check sends the PROXY protocol header itself when the control plane
# port requires one.
for compose_file in "$rendered" "$CONTROL_PLANE_COMPOSE"; do
  edge_block="$(awk '/^  edge:/ { inside = 1; print; next } inside && /^  [a-z]/ { exit } inside { print }' "$compose_file")"
  # shellcheck disable=SC2016 # a literal compose interpolation, not a shell expansion
  if grep -q 'API_TRUSTED_PROXY_ADDRESSES: ${API_TRUSTED_PROXY_ADDRESSES:-}$' <<<"$edge_block" &&
     grep -q 'ADMIN_TRUSTED_PROXY_ADDRESSES: ${ADMIN_TRUSTED_PROXY_ADDRESSES:-}$' <<<"$edge_block" &&
     grep -q '"edge-healthcheck.sh"' <<<"$edge_block" &&
     ! grep -q 'EDGE_TRUSTED_ROUTER_ADDRESSES' "$compose_file"; then
    pass "the edge in $(compose_label "$compose_file") takes one trusted proxy setting per port from .env, empty by default"
  else
    flunk "the edge in $(compose_label "$compose_file") takes one trusted proxy setting per port from .env, empty by default" "$edge_block"
  fi
done

# The install rewrites .env on every run and keeps the machine's own values (the
# shared routers' addresses, the update job's extra hosts, and a v4.0.0 machine's
# EDGE_TRUSTED_ROUTER_ADDRESSES moved to API_TRUSTED_PROXY_ADDRESSES):
# onprem-ai-ctl's own tests check it (planes/control/ctl/internal/controlplane,
# TestARepairKeepsEverySecretTheSettingsAndTheMachinesOwnValues).

# The single sign-on client secret is declared by the release itself and mounted
# into the control plane only, so no machine needs a compose.override.yaml that
# names a service to provide it.
oidc_secret_mounts="$(awk '/^  [a-z-]+:$/ { service = $1 } /^      - oidc_client_secret$/ { print service }' "$rendered" | sort | tr '\n' ' ')"
if grep -q '^  oidc_client_secret:$' "$rendered" &&
   grep -q '^    file: secrets/oidc_client_secret$' "$rendered" &&
   [[ "$oidc_secret_mounts" == "backend: " ]]; then
  pass "the single sign-on client secret is declared by the release and mounted into the control plane only"
else
  flunk "the single sign-on client secret is declared by the release and mounted into the control plane only" "mounted by: $oidc_secret_mounts"
fi

# The provided control plane API key's digest file is declared the same way, and
# mounted into the control plane only.
api_key_digest_mounts="$(awk '/^  [a-z-]+:$/ { service = $1 } /^      - control_plane_api_key_digest$/ { print service }' "$rendered" | sort | tr '\n' ' ')"
if grep -q '^  control_plane_api_key_digest:$' "$rendered" &&
   grep -q '^    file: secrets/control_plane_api_key_digest$' "$rendered" &&
   [[ "$api_key_digest_mounts" == "backend: " ]]; then
  pass "the provided control plane API key's digest file is declared by the release and mounted into the control plane only"
else
  flunk "the provided control plane API key's digest file is declared by the release and mounted into the control plane only" "mounted by: $api_key_digest_mounts"
fi

# The API gateway's control plane API key reaches the gateway only, and its digest
# the control plane only: the key never sits in the control plane, and the gateway
# never holds what checks it.
gateway_key_mounts="$(awk '/^  [a-z-]+:$/ { service = $1 } /^      - api_gateway_outbound_control_plane_api_key$/ { print service }' "$rendered" | sort | tr '\n' ' ')"
gateway_digest_mounts="$(awk '/^  [a-z-]+:$/ { service = $1 } /^      - api_gateway_control_plane_api_key_digest$/ { print service }' "$rendered" | sort | tr '\n' ' ')"
if grep -q '^    file: secrets/api_gateway_outbound_control_plane_api_key$' "$rendered" &&
   grep -q '^    file: secrets/api_gateway_control_plane_api_key_digest$' "$rendered" &&
   [[ "$gateway_key_mounts" == "api-gateway: " ]] &&
   [[ "$gateway_digest_mounts" == "backend: " ]]; then
  pass "the API gateway's key is mounted into the gateway only, and its digest into the control plane only"
else
  flunk "the API gateway's key is mounted into the gateway only, and its digest into the control plane only" "key: $gateway_key_mounts digest: $gateway_digest_mounts"
fi

# The shared trust bundle: one writer, hardened, with no network
# and no secret, reads the install directory's folder and writes the bundle
# volume after directory-preparation. Every service that runs the backend, API
# gateway or update-sidecar image points its TLS variables at the bundle, so
# each mounts it read-only and starts only after the writer exited cleanly.
# Only the writer and the control plane, for its Certificates card, mount the
# folder itself; the API gateway waits for no control plane step.
writer_block="$(awk '/^  trusted-certificate-authorities-bundle-writer:/ { inside = 1; print; next } inside && /^  [a-z]/ { exit } inside { print }' "$rendered")"
if grep -qF '    command: ["python", "-m", "control_plane.trusted_certificate_authorities_bundle"]' <<<"$writer_block" &&
   grep -qF '    image: *control-plane-image' <<<"$writer_block" &&
   grep -q '^    user: "1000:1000"$' <<<"$writer_block" &&
   grep -q '^    network_mode: none$' <<<"$writer_block" &&
   grep -q '^    read_only: true$' <<<"$writer_block" &&
   grep -q '^    cap_drop: \[ALL\]$' <<<"$writer_block" &&
   grep -q '^    security_opt: \["no-new-privileges:true", "label=disable"\]$' <<<"$writer_block" &&
   grep -q '^    restart: "no"$' <<<"$writer_block" &&
   grep -q '^      - trusted-certificate-authorities-bundle:/var/lib/onprem-ai/trusted-certificate-authorities-bundle$' <<<"$writer_block" &&
   [[ "$(awk '/^    depends_on:$/ { inside = 1; next } inside && /^      [a-z-]+:$/ { print $1 } inside && /^    [a-z]/ { exit }' <<<"$writer_block")" == "directory-preparation:" ]] &&
   ! grep -qE '^    (ports|expose|secrets|env_file|cap_add|privileged):' <<<"$writer_block"; then
  pass "the bundle writer runs once, hardened, with no network and no secret, after directory-preparation only"
else
  flunk "the bundle writer runs once, hardened, with no network and no secret, after directory-preparation only" "$writer_block"
fi
bundle_images_services="$(awk '
  /^services:[[:space:]]*$/ { in_services = 1; next }
  in_services && /^[a-z]/ { in_services = 0 }
  in_services && /^  [a-z-]+:$/ { service = $1; sub(":", "", service) }
  in_services && (/^    image: \*control-plane-image$/ || /^    image: "[^"]*\/control-plane\/(api-gateway|update-sidecar)@sha256:[0-9a-f]+"$/) { print service }
' "$rendered" | grep -vx trusted-certificate-authorities-bundle-writer | sort | tr '\n' ' ')"
bundle_missing=""
for service in $bundle_images_services; do
  block="$(awk -v s="  $service:" '$0 == s { inside = 1; next } inside && /^  [a-z]/ { exit } inside { print }' "$rendered")"
  if ! grep -q '^      - \*trusted-certificate-authorities-bundle-mount$' <<<"$block" ||
     ! grep -q 'condition: service_completed_successfully' <<<"$(grep -A1 '^      trusted-certificate-authorities-bundle-writer:$' <<<"$block")"; then
    bundle_missing+="$service "
  fi
done
if [[ "$bundle_images_services" == "api-gateway backend edge-certificate-writer init object-storage-copy update-sidecar " && -z "$bundle_missing" ]]; then
  pass "every service of the three images mounts the shared trust bundle read-only after the writer completed"
else
  flunk "every service of the three images mounts the shared trust bundle read-only after the writer completed" \
    "services: $bundle_images_services; missing the mount or the wait: $bundle_missing"
fi
if grep -qx '  x-trusted-certificate-authorities-bundle-mount: &trusted-certificate-authorities-bundle-mount trusted-certificate-authorities-bundle:/var/lib/onprem-ai/trusted-certificate-authorities-bundle:ro' <<<"  $(grep '^x-trusted-certificate-authorities-bundle-mount:' "$rendered")" &&
   grep -q '^  trusted-certificate-authorities-bundle:$' <<<"$(awk '/^volumes:/ { inside = 1; next } inside && /^[a-z]/ { exit } inside { print }' "$rendered")"; then
  pass "the shared trust bundle is one named volume, mounted read-only by its readers"
else
  flunk "the shared trust bundle is one named volume, mounted read-only by its readers"
fi
# The machine's one trusted-certificate-authorities folder
# (docs/architecture/certificate-management.md): the path
# .env names (onprem-ai-ctl writes it from the operating system), else
# Linux's fixed path; never a folder in the install directory.
folder_source='${TRUSTED_CERTIFICATE_AUTHORITIES_DIRECTORY:-/etc/onprem-ai/trusted-certificate-authorities}'
folder_mounts="$(awk -v line="      - $folder_source:/var/lib/onprem-ai/trusted-certificate-authorities:ro" '/^  [a-z-]+:$/ { service = $1 } $0 == line { print service }' "$rendered" | sort | tr '\n' ' ')"
folder_variables="$(awk '/^  [a-z-]+:$/ { service = $1 } /^      TRUSTED_CERTIFICATE_AUTHORITIES_DIRECTORY: \/var\/lib\/onprem-ai\/trusted-certificate-authorities$/ { print service }' "$rendered" | sort | tr '\n' ' ')"
if [[ "$folder_mounts" == "backend: trusted-certificate-authorities-bundle-writer: " &&
      "$folder_variables" == "backend: trusted-certificate-authorities-bundle-writer: " ]] &&
   ! grep -q 'CONTROL_PLANE_INSTALL_DIRECTORY:-/opt/onprem-ai/control-plane}/trusted-certificate-authorities' "$rendered"; then
  pass "only the bundle writer and the control plane read the machine's certificate authorities folder, read-only"
else
  flunk "only the bundle writer and the control plane read the machine's certificate authorities folder, read-only" \
    "mounts: $folder_mounts; variables: $folder_variables"
fi
if grep -qxF "      - $folder_source:/prepared/trusted-certificate-authorities" <<<"$(awk '/^  directory-preparation:/ { inside = 1; next } inside && /^  [a-z]/ { exit } inside { print }' "$rendered")" &&
   grep -qxF '/prepared/trusted-certificate-authorities 0:0 0755 container_file_t' "$DEPLOY_DIRECTORY/directory-preparation.list"; then
  pass "directory-preparation keeps the machine's certificate authorities folder root's, 0755, readable by containers"
else
  flunk "directory-preparation keeps the machine's certificate authorities folder root's, 0755, readable by containers"
fi
gateway_waits="$(awk '/^  api-gateway:/ { inside = 1; next } inside && /^  [a-z]/ { exit } inside && /^    depends_on:$/ { deps = 1; next } deps && /^      [a-z-]+:$/ { print $1 } deps && /^    [a-z]/ { deps = 0 }' "$rendered" | sort | tr '\n' ' ')"
if [[ "$gateway_waits" == "init: redis: trusted-certificate-authorities-bundle-writer: " ]]; then
  pass "the API gateway waits for the init step, Redis and the shared trust bundle, never for the control plane"
else
  flunk "the API gateway waits for the init step, Redis and the shared trust bundle, never for the control plane" "waits for: $gateway_waits"
fi
# The init step migrates the database and creates the API gateway's database
# role: a service that connects to the database and starts before init
# finished meets a schema or a role that is not there yet, and exits. A service
# connects when it reads settings.env (its DATABASE_URL), or names a database
# setting (a variable with DATABASE in its name, or a PG* variable), a
# postgres:// address or the database's port. It waits only with
# condition: service_completed_successfully (the short form "- init" waits
# for the start alone). Comments are not read. The rule applies to the
# deployed compose file and to the development stack's.
database_services_not_waiting() {
  awk '
  /^[[:space:]]*#/ { next }
  /^services:[[:space:]]*$/ { in_services = 1; next }
  in_services && /^[^[:space:]]/ { report(); service = ""; in_services = 0 }
  !in_services { next }
  /^  [A-Za-z0-9][A-Za-z0-9._-]*:[[:space:]]*$/ {
    report(); service = $1; sub(/:$/, "", service); connects = 0; waits = 0; deps = 0; init_entry = 0; next
  }
  /backend\.generated\.env|postgres(ql)?(\+[a-z]+)?:\/\/|:5432|[A-Z_]*DATABASE[A-Z_]*[:=]|(^|[^A-Z_])PG(HOST|PORT|DATABASE|USER|PASSWORD|PASSFILE|SERVICE)[A-Z_]*[:=]/ { connects = 1 }
  /^    depends_on:/ { deps = 1; next }
  deps && /^    [^ ]/ { deps = 0 }
  deps && /^      [^ ]/ { init_entry = ($0 ~ /^      init:[[:space:]]*$/) }
  deps && init_entry && /^        condition:[[:space:]]*service_completed_successfully[[:space:]]*$/ { waits = 1 }
  function report() { if (service != "" && service != "init" && service != "postgres" && connects && !waits) printf "%s ", service }
  END { report() }' "$1"
}
for compose_file in "$rendered" "$CONTROL_PLANE_COMPOSE"; do
  not_waiting="$(database_services_not_waiting "$compose_file")"
  if [[ -z "$not_waiting" ]]; then
    pass "$(compose_label "$compose_file"): every service that connects to the database waits for the init step"
  else
    flunk "$(compose_label "$compose_file"): every service that connects to the database waits for the init step" "not waiting: $not_waiting"
  fi
done
# The rule itself, on small files: each case a mistake would take.
init_rule_case() { # name, compose file text, the services the rule must name
  local file got
  file="$(mktemp)"
  printf '%s\n' "$2" >"$file"
  got="$(database_services_not_waiting "$file")"
  rm -f "$file"
  if [[ "$got" == "$3" ]]; then
    pass "the init rule: $1"
  else
    flunk "the init rule: $1" "named: '$got', want: '$3'"
  fi
}
init_rule_case "a wait for init's start alone is no wait" 'services:
  init:
    image: x
  api-gateway:
    environment:
      API_GATEWAY_DATABASE_URL: postgresql://postgres:5432/onprem_ai
    depends_on:
      init:
        condition: service_started' "api-gateway "
init_rule_case "the short form waits for the start alone" 'services:
  api-gateway:
    env_file: backend.generated.env
    depends_on:
      - init' "api-gateway "
init_rule_case "a service name with digits, dots and underscores" 'services:
  worker_2.db:
    environment:
      PGHOST: postgres' "worker_2.db "
init_rule_case "a database address in a variable" 'services:
  reporter:
    environment:
      REPORTER_DATABASE_ADDRESS: "${REPORTER_DB}"' "reporter "
init_rule_case "a comment that names backend.generated.env connects nothing" 'services:
  edge:
    # Unlike init, this reads no backend.generated.env.
    image: x' ""
init_rule_case "a service that waits for init to finish" 'services:
  backend:
    env_file: backend.generated.env
    depends_on:
      redis:
        condition: service_healthy
      init:
        condition: service_completed_successfully' ""
init_rule_case "init and the database itself are not asked to wait" 'services:
  postgres:
    environment:
      POSTGRES_DATABASE: onprem_ai
  init:
    env_file: backend.generated.env' ""

# The operator's forward proxy: HTTPS_PROXY, HTTP_PROXY, NO_PROXY
# and ALL_PROXY of the administrator's config file, which onprem-ai-ctl
# writes into config.generated.env. One block carries the eight spellings of
# the four settings (the libraries the images hold read either case); the
# services that
# connect outside the machine take it, with the shared trust bundle that holds
# the certificate authority of a proxy that inspects TLS; the
# container-admission-control, which connects nowhere itself, takes only the
# two variables it hands to the update-job it creates (updatejob.go writes the
# job's container description); no other service carries a proxy setting, so
# nothing can send the stack's internal traffic to the operator's proxy. A new
# service must be added to one of the two lists below. NO_PROXY is the operator's
# exceptions plus the loopback addresses and every service of this compose
# file, written once in that block. Every rendering here happens with no .env
# beside the compose file: with no proxy saved, HTTPS_PROXY resolves to the
# block's empty default, and docker compose, when present, accepts the file.
proxy_block="$(awk '/^x-outbound-proxy-environment:/ { inside = 1; print; next } inside && /^[^ #]/ { exit } inside { print }' "$rendered")"
no_proxy_addresses="localhost,127.0.0.1,::1$(awk '
  /^services:[[:space:]]*$/ { in_services = 1; next }
  in_services && /^[a-z]/ { exit }
  in_services && /^  [A-Za-z0-9_.-]+:[[:space:]]*$/ { sub(/:$/, "", $1); printf ",%s", $1 }
' "$rendered")"
if [[ "$(grep -cE '^  [A-Za-z_]+:' <<<"$proxy_block")" -eq 8 ]] &&
   grep -qFx '  HTTPS_PROXY: &outbound-proxy-url ${HTTPS_PROXY:-}' <<<"$proxy_block" &&
   grep -qFx '  https_proxy: *outbound-proxy-url' <<<"$proxy_block" &&
   grep -qFx '  HTTP_PROXY: &outbound-plain-proxy-url ${HTTP_PROXY:-}' <<<"$proxy_block" &&
   grep -qFx '  http_proxy: *outbound-plain-proxy-url' <<<"$proxy_block" &&
   grep -qFx '  ALL_PROXY: &outbound-all-proxy-url ${ALL_PROXY:-}' <<<"$proxy_block" &&
   grep -qFx '  all_proxy: *outbound-all-proxy-url' <<<"$proxy_block" &&
   grep -qFx "  NO_PROXY: &outbound-no-proxy \${NO_PROXY:-},${no_proxy_addresses}" <<<"$proxy_block" &&
   grep -qFx '  no_proxy: *outbound-no-proxy' <<<"$proxy_block"; then
  pass "one block carries the eight spellings of the proxy settings, HTTPS_PROXY empty when no proxy is saved, NO_PROXY the operator's list plus the loopback and every service of the file"
else
  flunk "one block carries the eight spellings of the proxy settings, HTTPS_PROXY empty when no proxy is saved, NO_PROXY the operator's list plus the loopback and every service of the file" \
    "expected NO_PROXY entries: ${no_proxy_addresses}; block: $proxy_block"
fi
# The services that connect outside the machine.
connects_outside="api-gateway backend catalog-git update-sidecar vmalertmanager"
# The services that never do, and why. container-admission-control holds the
# proxy for the update-job (checked below).
internal_only="
  postgres                    the control plane's database
  redis                       the control plane's notification bus
  object-storage              the control plane's object storage
  object-storage-init         reaches object-storage
  garage                      the earlier object storage, read once
  object-storage-copy         reaches garage and object-storage
  victoria-metrics            receives samples and scrapes this stack
  vmalert                     reaches victoria-metrics and vmalertmanager
  directory-preparation       has no network
  trusted-certificate-authorities-bundle-writer   reads the machine's folder
  init                        reaches PostgreSQL and object-storage
  container-admission-control reaches the container engine's socket
  machine-address-detector    sends nothing
  edge-certificate-writer     reaches PostgreSQL
  inference-node-transport-endpoint   reaches the services of this stack
  edge                        reaches the services of this stack
  edge-node-connect-port   reaches the services of this stack
  edge-previous-node-connect-port   reaches the services of this stack
  edge-api-http-port       reaches the services of this stack
  edge-previous-admin-port   reaches the services of this stack
"
every_service="$(tr ',' '\n' <<<"${no_proxy_addresses#localhost,127.0.0.1,::1,}" | sort)"
listed_services="$({ tr ' ' '\n' <<<"$connects_outside"; awk 'NF { print $1 }' <<<"$internal_only"; } | sort)"
if [[ "$every_service" == "$listed_services" ]]; then
  pass "every service is listed as connecting outside the machine or as internal only"
else
  flunk "every service is listed as connecting outside the machine or as internal only" "$(diff <(echo "$listed_services") <(echo "$every_service") || true)"
fi
service_block() { awk -v service="  $1:" '$0 == service { inside = 1; next } inside && /^  [a-z]/ { exit } inside && /^[a-z]/ { exit } inside { print }' "$rendered"; }
for service in $connects_outside; do
  if grep -qE '^      <<: \*outbound-proxy-environment$|^        - \*outbound-proxy-environment$' <<<"$(service_block "$service")" &&
     grep -qFx '      - *trusted-certificate-authorities-bundle-mount' <<<"$(service_block "$service")" &&
     grep -qFx '      trusted-certificate-authorities-bundle-writer:' <<<"$(service_block "$service")"; then
    pass "$service has the proxy settings and the machine's certificate authorities"
  else
    flunk "$service has the proxy settings and the machine's certificate authorities" "$(service_block "$service")"
  fi
done
if grep -qF '      GIT_SSL_CAINFO: &trusted-certificate-authorities-bundle-file /var/lib/onprem-ai/trusted-certificate-authorities-bundle/ca-bundle.pem' <<<"$(service_block catalog-git)" &&
   grep -qFx '      SSL_CERT_FILE: *trusted-certificate-authorities-bundle-file' <<<"$(service_block vmalertmanager)"; then
  pass "catalog-git and vmalertmanager, whose images are not ours, read the trust bundle"
else
  flunk "catalog-git and vmalertmanager, whose images are not ours, read the trust bundle"
fi
for service in $(awk 'NF { print $1 }' <<<"$internal_only"); do
  [[ "$service" != container-admission-control ]] || continue
  if grep -qE 'HTTPS_PROXY|https_proxy|NO_PROXY|no_proxy|outbound-proxy' <<<"$(service_block "$service")"; then
    flunk "$service, which connects nowhere outside, carries no proxy setting" "$(service_block "$service")"
  else
    pass "$service, which connects nowhere outside, carries no proxy setting"
  fi
done
admission_proxy_block="$(awk '/^  container-admission-control:/ { inside = 1; print; next } inside && /^  [a-z]/ { exit } inside { print }' "$rendered" | grep -E '^      (HTTPS_PROXY|https_proxy|NO_PROXY|no_proxy):' | tr '\n' ' ')"
if [[ "$admission_proxy_block" == '      HTTPS_PROXY: *outbound-proxy-url       NO_PROXY: *outbound-no-proxy ' ]]; then
  pass "the container-admission-control holds only the two proxy variables the update-job reads, from the same block"
else
  flunk "the container-admission-control holds only the two proxy variables the update-job reads, from the same block" "variables: $admission_proxy_block"
fi

# The machine's addresses: detected on the machine by the one service with the
# machine's network, hardened, and read from its volume by the backend and the
# certificate writer, in production and in development alike. No installer-time
# variable carries them.
for compose_file in "$rendered" "$CONTROL_PLANE_COMPOSE"; do
  detector_block="$(awk '/^  machine-address-detector:/ { inside = 1; print; next } inside && /^  [a-z]/ { exit } inside { print }' "$compose_file")"
  host_network_services="$(awk '/^  [a-z-]+:$/ { service = $1 } /^    network_mode: "?host"?$/ { print service }' "$compose_file" | sort | tr '\n' ' ')"
  readers="$(awk '/^  [a-z-]+:$/ { service = $1 } /^      - machine-addresses:\/var\/lib\/onprem-ai\/machine-addresses:ro$/ { print service }' "$compose_file" | sort | tr '\n' ' ')"
  file_readers="$(awk '/^  [a-z-]+:$/ { service = $1 } /^      MACHINE_ADDRESSES_FILE: \/var\/lib\/onprem-ai\/machine-addresses\/machine-addresses.json$/ { print service }' "$compose_file" | sort | tr '\n' ' ')"
  if [[ "$host_network_services" == "machine-address-detector: " ]] &&
     grep -q '^    network_mode: host$' <<<"$detector_block" &&
     grep -q '^    user: "1000:1000"$' <<<"$detector_block" &&
     grep -q '^    read_only: true$' <<<"$detector_block" &&
     grep -q '^    cap_drop: \[ALL\]$' <<<"$detector_block" &&
     grep -q '^    security_opt: \["no-new-privileges:true"\]$' <<<"$detector_block" &&
     grep -q '^      - machine-addresses:/var/lib/onprem-ai/machine-addresses$' <<<"$detector_block" &&
     grep -q '"/machine-address-detector", "-health"' <<<"$detector_block" &&
     ! grep -qE '^    (ports|expose|secrets|env_file):' <<<"$detector_block" &&
     [[ "$readers" == "backend: edge-certificate-writer: " && "$file_readers" == "backend: edge-certificate-writer: " ]] &&
     grep -q '^  machine-addresses:$' "$compose_file" &&
     ! grep -qE 'CONTROL_PLANE_MACHINE_ADDRESSES|DEV_MACHINE_ADDRESSES' "$compose_file"; then
    pass "$(compose_label "$compose_file") detects the machine's addresses in the hardened host network service, read only by the control plane and the certificate writer"
  else
    flunk "$(compose_label "$compose_file") detects the machine's addresses in the hardened host network service, read only by the control plane and the certificate writer" \
      "host network: $host_network_services; volume readers: $readers; file readers: $file_readers; detector: $detector_block"
  fi
done

# --- Refusals -------------------------------------------------------------------
jq 'map(select(.component != "frontend"))' "$SCRATCH/images.json" >"$SCRATCH/missing.json"
refuses "a missing component is refused" "$SCRATCH/missing.json" "0 entries for 'frontend'"

jq '. + [.[0]]' "$SCRATCH/images.json" >"$SCRATCH/twice.json"
refuses "a component listed twice is refused" "$SCRATCH/twice.json" "2 entries for 'backend'"

jq '. + [{component: "___probe___unknown", reference: "r/x:t", digest: "sha256:'"$(printf '%064d' 5)"'"}]' \
  "$SCRATCH/images.json" >"$SCRATCH/unknown.json"
refuses "an unknown component is refused" "$SCRATCH/unknown.json" "names the component '___probe___unknown'"

jq '(.[] | select(.component == "backend") | .digest) = "latest"' "$SCRATCH/images.json" >"$SCRATCH/bad-digest.json"
refuses "a digest that is not sha256 is refused" "$SCRATCH/bad-digest.json" "is 'latest', not sha256"

# An on-demand image is in the release's list but never in the compose file.
jq '. + [{component: "load-generator", reference: "r/platform/control-plane/load-generator:v9.9.9-rc.1", digest: "sha256:'"$(printf 'd%063d' 6)"'", on_demand: true}]' \
  "$SCRATCH/images.json" >"$SCRATCH/on-demand.json"
if "$RENDER" --images "$SCRATCH/on-demand.json" --output "$SCRATCH/on-demand.yaml" >/dev/null 2>&1 &&
   "$RENDER" --images "$SCRATCH/images.json" --output "$SCRATCH/without-on-demand.yaml" >/dev/null 2>&1 &&
   ! grep -q "load-generator\|$(printf 'd%063d' 6)" "$SCRATCH/on-demand.yaml" &&
   cmp -s "$SCRATCH/on-demand.yaml" "$SCRATCH/without-on-demand.yaml"; then
  pass "an on-demand image is left out of the compose file"
else
  flunk "an on-demand image is left out of the compose file" "the rendering differs or names it"
fi

printf '{"component": "backend"}' >"$SCRATCH/not-array.json"
refuses "an image list that is not an array is refused" "$SCRATCH/not-array.json" "is not a JSON array"

# Published ports: the edge proxy's, on their variables, and nothing else
# (docs/architecture/network-requirements.md, R2).
published="$(awk '/^  [a-z-]+:$/ { service = $1 } /^    ports:$/ { in_ports = 1; next }
  in_ports && /^      - / { print service " " $2; next } { in_ports = 0 }' "$rendered")"
expected_published='edge: "${API_HTTPS_PORT:-443}:443"
edge: "${ADMIN_HTTPS_PORT:-3443}:3443"
edge-node-connect-port: "${NODE_CONNECT_HTTPS_PORT:-444}:444"
edge-previous-node-connect-port: "${PREVIOUS_NODE_CONNECT_HTTPS_PORT:-443}:${PREVIOUS_NODE_CONNECT_PORT_LISTENER:-443}"
edge-api-http-port: "${API_HTTP_PORT:-80}:8080"
edge-previous-admin-port: "${PREVIOUS_ADMIN_HTTPS_PORT:-3443}:3444"'
if [[ "$published" == "$expected_published" ]]; then
  pass "only the edge proxy publishes: the API port, the control plane port, the two optional ports of inference nodes, the API's optional plain HTTP port and the control plane port before a change"
else
  flunk "only the edge proxy publishes: the API port, the control plane port, the two optional ports of inference nodes, the API's optional plain HTTP port and the control plane port before a change" "published: $published"
fi
# The optional services run only while their variable is set, and carry the
# edge's own settings, so a port behaves the same whichever of them publishes it.
for pair in "edge-node-connect-port NODE_CONNECT_HTTPS_PORT" "edge-previous-node-connect-port PREVIOUS_NODE_CONNECT_PORT_LISTENER" \
  "edge-api-http-port API_HTTP_PORT" "edge-previous-admin-port PREVIOUS_ADMIN_HTTPS_PORT"; do
  service="${pair% *}" variable="${pair#* }"
  service_text="$(awk -v name="  $service:" '$0 == name { inside = 1; next } inside && /^  [a-z]|^[a-z]/ { exit } inside' "$rendered")"
  edge_text="$(awk '$0 == "  edge:" { inside = 1; next } inside && /^  [a-z]|^[a-z]/ { exit } inside' "$rendered")"
  if grep -qxF "      replicas: \"0\${$variable:+1}\"" <<<"$service_text"; then
    pass "$service runs only while $variable is set"
  else
    flunk "$service runs only while $variable is set" "$service_text"
  fi
  missing=""
  for line in "$(grep '^    image:' <<<"$edge_text")" "$(grep '^    user:' <<<"$edge_text")" \
    "$(grep '^      API_TRUSTED_PROXY_ADDRESSES:' <<<"$edge_text")" "$(grep '^      ADMIN_TRUSTED_PROXY_ADDRESSES:' <<<"$edge_text")" \
    "$(grep 'edge-certificates:' <<<"$edge_text")"; do
    [[ -n "$line" ]] && grep -qxF "$line" <<<"$service_text" || missing+="$line; "
  done
  if [[ -z "$missing" ]]; then
    pass "$service has the edge's image, user, trusted routers and certificates"
  else
    flunk "$service has the edge's image, user, trusted routers and certificates" "missing: $missing"
  fi
done

# A change of the plain HTTP port must not restart a service that inference nodes
# are connected through: only the port's own service and the address detector,
# which tells the control plane, may read it.
readers="$(awk '/^ *#/ { next } /^  [a-z-]+:$/ { service = $1 } /\$\{API_HTTP_PORT/ { print service }' "$rendered" | sort -u | tr '\n' ' ')"
if [[ "$readers" == "edge-api-http-port: machine-address-detector: " ]]; then
  pass "the plain HTTP port is read by its own service and the machine-address-detector alone"
else
  flunk "the plain HTTP port is read by its own service and the machine-address-detector alone" "read by: $readers"
fi

mkdir -p "$SCRATCH/control/deploy"
cp "$DEPLOY_DIRECTORY"/*.sh "$DEPLOY_DIRECTORY"/*.yaml "$DEPLOY_DIRECTORY"/*.list "$SCRATCH/control/deploy/"
cp -r "$DEPLOY_DIRECTORY/../alert-rules" "$DEPLOY_DIRECTORY/../object-storage" "$DEPLOY_DIRECTORY/../catalog-git" "$SCRATCH/control/"
cp "$DEPLOY_DIRECTORY/../victoria-metrics-scrape.yaml" "$SCRATCH/control/"
refuses_template() { # name sed-expression expected
  cp "$DEPLOY_DIRECTORY/compose.template.yaml" "$SCRATCH/control/deploy/compose.template.yaml"
  sed -i "$2" "$SCRATCH/control/deploy/compose.template.yaml"
  rm -f "$SCRATCH/refused-template.yaml"
  if output="$("$SCRATCH/control/deploy/render-compose.sh" --images "$SCRATCH/images.json" --output "$SCRATCH/refused-template.yaml" 2>&1)"; then
    flunk "$1" "rendered, but it must refuse"
  elif [[ "$output" != *"$3"* ]]; then
    flunk "$1" "refused without naming '$3': $output"
  else
    pass "$1"
  fi
}
# Each port the services listen on behind the edge, published, is refused.
for port in 8437 8428 8450 8451 8452 8453 80; do
  refuses_template "publishing $port is refused" \
    "s/      - \"\${ADMIN_HTTPS_PORT:-3443}:3443\"/&\n      - \"$port:$port\"/" "publishes '$port:$port'"
done
refuses_template "publishing on one host address is refused too" \
  's/      - "${ADMIN_HTTPS_PORT:-3443}:3443"/&\n      - "127.0.0.1:8451:8451"/' "publishes '127.0.0.1:8451:8451'"
refuses_template "the inference port on a fixed number instead of its variable is refused" \
  's/"${API_HTTPS_PORT:-443}:443"/"443:443"/' "publishes '443:443'"
refuses_template "an edge without the control plane port is refused" \
  '/"${ADMIN_HTTPS_PORT:-3443}:3443"/d' "must publish the edge proxy's inference port (443) and control plane port (3443)"

# The machine's network: no other service, and the detector only hardened.
refuses_template "host networking for another service is refused" \
  's/^    image: "@@IMAGE_API_GATEWAY@@"$/&\n    network_mode: host/' "the service 'api-gateway' sets network_mode"
for setting in '    user: "1000:1000"' '    read_only: true' '    cap_drop: \[ALL\]' '    security_opt: \["no-new-privileges:true"\]'; do
  refuses_template "the machine-address-detector without '$(sed 's/^ *//; s/\\//g' <<<"$setting")' is refused" \
    "/^  machine-address-detector:\$/,/^  [a-z]/{/^${setting}\$/d}" "the machine-address-detector uses the machine's network and must run hardened"
done
refuses_template "the machine-address-detector as root is refused" \
  '/^  machine-address-detector:$/,/^  [a-z]/s/^    user: "1000:1000"$/    user: "0:0"/' "lacks user: \"1000:1000\""
refuses_template "the machine-address-detector with its capabilities is refused" \
  '/^  machine-address-detector:$/,/^  [a-z]/s/^    cap_drop: \[ALL\]$/    cap_drop: [NET_RAW]/' "lacks cap_drop: [ALL]"
refuses_template "a port on the machine-address-detector is refused" \
  '/^  machine-address-detector:$/,/^  [a-z]/s/^    read_only: true$/&\n    expose:\n      - "8080"/' "must publish no port"

# Root: every service names its user, and only the two named root parts are root.
refuses_template "a service that names no user is refused" \
  '/^  vmalert:$/,/^  [a-z]/{/^    user: /d}' "the service 'vmalert' names no user"
refuses_template "a service as root is refused" \
  '/^  edge:$/,/^  [a-z]/s/^    user: "1000:1000"$/    user: "0:0"/' "the service 'edge' runs as root"
refuses_template "a service as root by name is refused" \
  '/^  object-storage:$/,/^  [a-z]/s/^    user: "1000:1000"$/    user: root/' "the service 'object-storage' runs as root"
root_services="$(awk '/^  [a-z-]+:$/ { service = $1 } /^    user: "?(0|root)(:|")/ { print service }' "$rendered" | sort | tr '\n' ' ')"
if [[ "$root_services" == "container-admission-control: directory-preparation: " ]]; then
  pass "only container-admission-control and directory-preparation run as root"
else
  flunk "only container-admission-control and directory-preparation run as root" "root: $root_services"
fi

# directory-preparation: no network, only the capabilities to create directories
# and give them away, before every service that uses a directory it prepares, and
# its list stays inside /prepared.
preparation_block="$(awk '/^  directory-preparation:/ { inside = 1; print; next } inside && /^  [a-z]/ { exit } inside { print }' "$rendered")"
if grep -q '^    network_mode: none$' <<<"$preparation_block" &&
   grep -q '^    read_only: true$' <<<"$preparation_block" &&
   grep -q '^    cap_drop: \[ALL\]$' <<<"$preparation_block" &&
   grep -q '^    cap_add: \[CHOWN, DAC_OVERRIDE, FOWNER\]$' <<<"$preparation_block" &&
   grep -q '^    security_opt: \["no-new-privileges:true", "label=disable"\]$' <<<"$preparation_block" &&
   grep -q '^    restart: "no"$' <<<"$preparation_block" &&
   ! grep -qE '^    (ports|expose|secrets|env_file|privileged):' <<<"$preparation_block"; then
  pass "directory-preparation runs with no network and only the capabilities its job needs"
else
  flunk "directory-preparation runs with no network and only the capabilities its job needs" "$preparation_block"
fi
for service in object-storage victoria-metrics vmalertmanager backend; do
  block="$(awk -v s="  $service:" '$0 == s { inside = 1; next } inside && /^  [a-z]/ { exit } inside { print }' "$rendered")"
  if grep -qE '^      directory-preparation:$' <<<"$block" && grep -q 'condition: service_completed_successfully' <<<"$block"; then
    pass "$service starts after directory-preparation completed"
  else
    flunk "$service starts after directory-preparation completed" "$block"
  fi
done
# A volume directory-preparation gives to a user is mounted on a directory the
# service's image does not have. On a directory the image has, an engine copies
# that directory's owner into the empty volume when the container first starts,
# after the preparation ran, and the service cannot write its own volume:
# 5.2.0-rc.1's RustFS on its image's /data (uid 10001) failed so on rootful
# Podman. The paths below were checked against each pinned image; a new prepared
# volume adds its own line once its image is checked the same way
# (podman create, then podman mount, then test for the path).
declare -A image_lacks=(
  [object-storage]=/var/lib/object-storage
  [garage]=/var/lib/garage
  [victoria-metrics]=/victoria-metrics-data
  [vmalertmanager]="/var/lib/alertmanager /etc/alertmanager/generated"
  [backend]=/etc/alertmanager/generated
  [trusted-certificate-authorities-bundle-writer]=/var/lib/onprem-ai/trusted-certificate-authorities-bundle
)
for volume in $(grep -oE '^/prepared/volumes/[a-z-]+' "$DEPLOY_DIRECTORY/directory-preparation.list" | sed 's|/prepared/volumes/||'); do
  while IFS='|' read -r service target; do
    [[ -n "$service" && "$service" != directory-preparation ]] || continue
    checked=false
    for path in ${image_lacks[$service]:-}; do [[ "$target" == "$path" ]] && checked=true; done
    if $checked; then
      pass "$service mounts the prepared volume $volume on $target, which its image does not have"
    else
      flunk "$service mounts the prepared volume $volume on $target, which its image does not have" \
        "not a checked path; the engine may copy the image's owner over the preparation"
    fi
  done < <(awk -v v="$volume" '/^  [a-z-]+:$/ { service = $1; sub(":", "", service) } $0 ~ "^      - " v ":/" { split($2, part, ":"); print service "|" part[2] }' "$rendered")
done
outside="$(grep -vE '^[[:space:]]*(#|$)' "$DEPLOY_DIRECTORY/directory-preparation.list" | awk '$1 !~ /^\/prepared\// { print $1 }')"
if [[ -z "$outside" ]]; then
  pass "every directory the preparation list names is under /prepared"
else
  flunk "every directory the preparation list names is under /prepared" "$outside"
fi
prepared_mounts="$(grep -oE ':/prepared/(data|trusted-certificate-authorities|volumes/[a-z-]+)' <<<"$preparation_block" | sort -u)"
for path in $(grep -vE '^[[:space:]]*(#|$)' "$DEPLOY_DIRECTORY/directory-preparation.list" | awk '{ print $1 }'); do
  under_mount=false
  while IFS= read -r mount; do
    [[ -n "$mount" && "$path" == "${mount#:}"/* || "$path" == "${mount#:}" ]] && under_mount=true
  done <<<"$prepared_mounts"
  if $under_mount; then
    pass "the preparation list's $path is on a mount directory-preparation has"
  else
    flunk "the preparation list's $path is on a mount directory-preparation has" "mounts: $prepared_mounts"
  fi
done

# The control plane reports the exact release it runs: the installed release's
# record, mounted read-only, from its own directory; the rest of the
# state directory never reaches the backend.
if grep -q '^      INSTALLED_RELEASE_FILE: /var/lib/onprem-ai/installed-release/release.json$' <<<"$backend_block" &&
   grep -q '/state/installed-release:/var/lib/onprem-ai/installed-release:ro$' <<<"$backend_block"; then
  pass "the backend reads the installed release's record, read-only"
else
  flunk "the backend reads the installed release's record, read-only" "$backend_block"
fi
# The way the backend asks onprem-ai-ctl to change the addresses and ports: it
# writes one folder and only reads the other, and onprem-ai-ctl names both.
layout="$DEPLOY_DIRECTORY/../ctl/internal/controlplane/layout.go"
if grep -qxF '      - ./state/settings-exchange/request:/var/lib/onprem-ai/settings-request' <<<"$backend_block" &&
   grep -qxF '      - ./state/settings-exchange/answer:/var/lib/onprem-ai/settings-answer:ro' <<<"$backend_block" &&
   [[ "$(grep -c 'state/settings-' "$rendered")" == 2 ]] &&
   grep -qxF '/prepared/data/state/settings-exchange 0:0 0700' "$DEPLOY_DIRECTORY/directory-preparation.list" &&
   grep -qxF '/prepared/data/state/settings-exchange/request 1000:1000 0700 container_file_t' "$DEPLOY_DIRECTORY/directory-preparation.list" &&
   grep -qxF '/prepared/data/state/settings-exchange/answer 0:0 0755 container_file_t' "$DEPLOY_DIRECTORY/directory-preparation.list" &&
   grep -qF 'filepath.Join(l.StateDirectory(), "settings-exchange")' "$layout" &&
   grep -qF 'filepath.Join(l.SettingsExchangeDirectory(), "request")' "$layout" &&
   grep -qF 'filepath.Join(l.SettingsExchangeDirectory(), "answer")' "$layout"; then
  pass "the backend alone writes requests to change the settings, and only reads the answers"
else
  flunk "the backend alone writes requests to change the settings, and only reads the answers" "$(grep 'state/settings-' "$rendered")"
fi
if grep -Eq '/state(/)?:' <<<"$backend_block"; then
  flunk "the backend does not mount the whole state directory" "$(grep -E '/state(/)?:' <<<"$backend_block")"
else
  pass "the backend does not mount the whole state directory"
fi

# Every service's log is capped, so no service can fill the disk.
uncapped="$(awk '
  /^services:/ { in_services = 1; next }
  in_services && /^[a-z]/ { in_services = 0 }
  in_services && /^  [a-z][a-z0-9-]*:$/ { if (service != "" && !capped) print service; service = $1; capped = 0; next }
  in_services && /^    logging:/ { capped = 1 }
  END { if (service != "" && !capped) print service }
' "$rendered")"
if [[ -z "$uncapped" ]] && grep -qF 'max-size: "${CONTAINER_LOG_MAX_SIZE:-50m}"' "$rendered"; then
  pass "every service's log is capped"
else
  flunk "every service's log is capped" "uncapped: $uncapped"
fi

# Restart policies: the keeper decides whether the plane runs.
refuses_template "unless-stopped is refused" \
  '/^  vmalert:$/,/^  [a-z]/s/^    restart: on-failure$/    restart: unless-stopped/' "the service 'vmalert' has restart: unless-stopped"
refuses_template "always is refused" \
  '/^  backend:$/,/^  [a-z]/s/^    restart: on-failure$/    restart: always/' "the service 'backend' has restart: always"
refuses_template "a service without a restart policy is refused" \
  '/^  vmalert:$/,/^  [a-z]/{/^    restart: /d}' "the service 'vmalert' has restart: nothing"
stateful_restartable="$(awk '/^  [a-z-]+:$/ { service = $1 } /ai.onprem.keep-running: restart-when-unhealthy/ { print service }' "$rendered" | grep -E '^(postgres|redis|object-storage|garage|victoria-metrics):$' || true)"
if [[ -z "$stateful_restartable" ]]; then
  pass "no stateful service is restarted for its health"
else
  flunk "no stateful service is restarted for its health" "$stateful_restartable"
fi

# Podman ignores the HEALTHCHECK of an OCI image, so a service's health check
# has one home, the compose file: no image of the control plane declares one,
# and a service another waits for as healthy declares its own here (without
# one, compose on Podman stops the start: "has no healthcheck configured").
# The keeper reads the same health, so none may be switched off.
image_checks="$(grep -l '^HEALTHCHECK' "$DEPLOY_DIRECTORY"/../*/Dockerfile* 2>/dev/null || true)"
if [[ -z "$image_checks" ]]; then
  pass "no image of the control plane declares its own health check"
else
  flunk "no image of the control plane declares its own health check" "$image_checks"
fi
if ! grep -qE '^      disable: true' "$rendered"; then
  pass "no health check is switched off"
else
  flunk "no health check is switched off" "$(grep -nE '^      disable: true' "$rendered")"
fi
unchecked="$(awk '
  /^services:/ { in_services = 1; next }
  in_services && /^[a-z]/ { in_services = 0 }
  in_services && /^  [a-z][a-z0-9-]*:$/ { service = $1; sub(":", "", service); next }
  in_services && /^    healthcheck:/ { checked[service] = 1 }
  in_services && /^      [a-z][a-z0-9-]*:$/ { dependency = $1; sub(":", "", dependency) }
  in_services && /condition: service_healthy/ { awaited[dependency] = 1 }
  END { for (s in awaited) if (!checked[s]) print s }
' "$rendered")"
if [[ -z "$unchecked" ]]; then
  pass "every service waited for as healthy declares its health check"
else
  flunk "every service waited for as healthy declares its health check" "without one: $unchecked"
fi

# On Rocky Linux and RHEL, Podman mounts the subscription folder at
# /run/secrets in every container, and in a read-only container crun cannot
# create a secret's mount point in it: such a service needs a tmpfs there.
unmountable="$(awk '
  /^services:/ { in_services = 1; next }
  in_services && /^[a-z]/ { in_services = 0 }
  in_services && /^  [a-z][a-z0-9-]*:$/ { service = $1; sub(":", "", service); section = ""; next }
  in_services && /^    [a-z_]+:/ { section = $1 }
  in_services && /^    read_only: true/ { read_only[service] = 1 }
  in_services && section == "secrets:" && /^      - / { secrets[service] = 1 }
  in_services && section == "tmpfs:" && /^      - \/run\/secrets$/ { tmpfs[service] = 1 }
  END { for (s in secrets) if (read_only[s] && !tmpfs[s]) print s }
' "$rendered")"
if [[ -z "$unmountable" ]] && grep -q '^      - /run/secrets$' "$rendered"; then
  pass "every read-only service with secrets has a tmpfs at /run/secrets"
else
  flunk "every read-only service with secrets has a tmpfs at /run/secrets" "without one: $unmountable"
fi

# An image without a digest in the template is refused.
cp "$DEPLOY_DIRECTORY/compose.template.yaml" "$SCRATCH/control/deploy/compose.template.yaml"
sed -i 's|image: "redis:8.2-alpine@sha256:[0-9a-f]*"|image: "redis:8.2-alpine"|' "$SCRATCH/control/deploy/compose.template.yaml"
if output="$("$SCRATCH/control/deploy/render-compose.sh" --images "$SCRATCH/images.json" --output "$SCRATCH/unpinned.yaml" 2>&1)"; then
  flunk "an image without a digest is refused" "rendered, but it must refuse"
elif [[ "$output" == *"not pinned by digest"*"redis:8.2-alpine"* ]]; then
  pass "an image without a digest is refused"
else
  flunk "an image without a digest is refused" "$output"
fi

printf '\n%d passed, %d failed\n' "$passed" "$failed"
[[ "$failed" -eq 0 ]]
