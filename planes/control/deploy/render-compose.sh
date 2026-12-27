#!/usr/bin/env bash
# Render the deployed control plane's compose file for one release.
#
#   render-compose.sh --images <image-digests.json> --output <compose.yaml>
#
# <image-digests.json> is the list the release pipeline writes after it pushed
# the control-plane images, one entry per image:
#   [{"component": "backend", "reference": "<registry>/<repo>:<tag>", "digest": "sha256:..."}, ...]
#
# The output references every control-plane image as <repository>@<digest>,
# with no tag: the file is then identical for a release candidate and for the
# stable release it is promoted to, and it runs exactly the images the
# candidate was tested with. The state components' images are pinned in the
# template itself. The configuration files the state components read are
# inlined from the repository, so one release is one document.
#
# Refuses, with the reason, anything that would ship a file that is not what it
# claims: a component missing from the list or listed twice, a digest that is
# not sha256, an unreplaced placeholder, an image anywhere without a digest,
# a published port other than the edge proxy's two, the machine's network
# (network_mode) for any service but the machine-address-detector or for it
# without its hardening, and a file docker compose itself does not accept.

set -Eeuo pipefail

DEPLOY_DIRECTORY="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
CONTROL_PLANE_DIRECTORY="$(cd -- "$DEPLOY_DIRECTORY/.." && pwd)"
TEMPLATE="$DEPLOY_DIRECTORY/compose.template.yaml"

#: The control-plane images the release pipeline builds, and the placeholder
#: each fills. One list; publish.yml builds exactly these. The update-job is
#: not a compose service: the compose file names only its repository (the
#: container-admission-control refuses any other), and its digest travels in the
#: release manifest's images, where the update-sidecar reads it.
COMPONENTS=(backend frontend api-gateway update-sidecar container-admission-control update-job inference-node-transport-endpoint machine-address-detector directory-preparation catalog-git)
placeholder_for() {
  case "$1" in
    backend) echo "@@IMAGE_BACKEND@@" ;;
    frontend) echo "@@IMAGE_FRONTEND@@" ;;
    api-gateway) echo "@@IMAGE_API_GATEWAY@@" ;;
    update-sidecar) echo "@@IMAGE_UPDATE_SIDECAR@@" ;;
    container-admission-control) echo "@@IMAGE_CONTAINER_ADMISSION_CONTROL@@" ;;
    update-job) echo "@@UPDATE_JOB_REPOSITORY@@" ;;
    inference-node-transport-endpoint) echo "@@IMAGE_INFERENCE_NODE_TRANSPORT_ENDPOINT@@" ;;
    machine-address-detector) echo "@@IMAGE_MACHINE_ADDRESS_DETECTOR@@" ;;
    directory-preparation) echo "@@IMAGE_DIRECTORY_PREPARATION@@" ;;
    # Built from a pinned commit of its source, once (release/built-once-images.txt).
    catalog-git) echo "@@IMAGE_CATALOG_GIT@@" ;;
    *) return 1 ;;
  esac
}

#: The ports the deployed control plane publishes, as "container-port|host-port"
#: pairs: the edge proxy's API port and control plane port, each on the
#: machine port the installer's variable names (default 443 and 3443), and the
#: four whose services run only while their variable is set: the port for
#: inference nodes alone, the port they used before a change, the API's plain
#: HTTP port, and the port the web UI had before a change. Nothing else is published
#: (docs/architecture/network-requirements.md, R2): a published 8437 or an
#: unguarded state component would put a service where the edge proxy's
#: client-address rule cannot protect it.
ALLOWED_PUBLISHED_PORTS=(
  '443|${API_HTTPS_PORT:-443}'
  '3443|${ADMIN_HTTPS_PORT:-3443}'
  '444|${NODE_CONNECT_HTTPS_PORT:-444}'
  '${PREVIOUS_NODE_CONNECT_PORT_LISTENER:-443}|${PREVIOUS_NODE_CONNECT_HTTPS_PORT:-443}'
  '8080|${API_HTTP_PORT:-80}'
  '3444|${PREVIOUS_ADMIN_HTTPS_PORT:-3443}'
)

fail() { printf 'render-compose: %s\n' "$*" >&2; exit 1; }

usage() {
  printf 'Usage: render-compose.sh --images <image-digests.json> --output <compose.yaml>\n'
}

IMAGES=""
OUTPUT=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --images) [[ $# -ge 2 ]] || { usage >&2; exit 2; }; IMAGES="$2"; shift 2 ;;
    --output) [[ $# -ge 2 ]] || { usage >&2; exit 2; }; OUTPUT="$2"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; exit 2 ;;
  esac
done
[[ -n "$IMAGES" && -n "$OUTPUT" ]] || { usage >&2; exit 2; }
[[ -f "$IMAGES" ]] || fail "the image list $IMAGES does not exist."
command -v jq >/dev/null || fail "jq is required and is not on PATH."

jq -e 'type == "array"' "$IMAGES" >/dev/null 2>&1 ||
  fail "the image list $IMAGES is not a JSON array of {component, reference, digest}."

# Every listed component is one this file knows, exactly once. An on-demand
# image ("on_demand": true, release/control-plane-images.txt) is in the release
# but no service of the control plane: the compose file never names it.
while IFS= read -r listed; do
  placeholder_for "$listed" >/dev/null ||
    fail "the image list names the component '$listed', which the compose template has no place for (known: ${COMPONENTS[*]})."
done < <(jq -r '.[] | select(.on_demand != true) | .component' "$IMAGES")

rendered="$(cat "$TEMPLATE")"
for component in "${COMPONENTS[@]}"; do
  count="$(jq --arg c "$component" '[.[] | select(.component == $c)] | length' "$IMAGES")"
  [[ "$count" == "1" ]] ||
    fail "the image list has $count entries for '$component'; it needs exactly one."
  reference="$(jq -r --arg c "$component" '.[] | select(.component == $c) | .reference' "$IMAGES")"
  digest="$(jq -r --arg c "$component" '.[] | select(.component == $c) | .digest' "$IMAGES")"
  [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] ||
    fail "the digest of '$component' is '$digest', not sha256:<64 hex characters>."
  # The repository is the reference without its tag or digest. A registry
  # host may carry a port (host:5000/repo:tag), so only a colon after the
  # last slash starts the tag.
  repository="${reference%@*}"
  last_segment="${repository##*/}"
  if [[ "$last_segment" == *:* ]]; then
    repository="${repository%:*}"
  fi
  [[ -n "$repository" && "$repository" == */* ]] ||
    fail "the reference of '$component' ('$reference') names no repository."
  if [[ "$component" == "update-job" ]]; then
    # The repository alone: the proxy's one allowed source, never a digest.
    rendered="${rendered//"$(placeholder_for "$component")"/"$repository"}"
  else
    rendered="${rendered//"$(placeholder_for "$component")"/"$repository@$digest"}"
  fi
done

# The alert rules: one config per rule file, mounted into vmalert's rule
# directory. Sorted, so the rendering is the same on every machine.
rule_mounts=""
rule_configs=""
while IFS= read -r rule_file; do
  name="$(basename "$rule_file" .yaml)"
  rule_mounts+="      - source: alert-rules-${name}"$'\n'
  rule_mounts+="        target: /etc/vmalert/rules/${name}.yaml"$'\n'
  rule_configs+="  alert-rules-${name}:"$'\n'
  rule_configs+="    content: |"$'\n'
  rule_configs+="$(sed -e 's/\$/$$/g' -e 's/^/      /' -e 's/^ *$//' "$rule_file")"$'\n'
done < <(find "$CONTROL_PLANE_DIRECTORY/alert-rules" -maxdepth 1 -name '*.yaml' | LC_ALL=C sort)
[[ -n "$rule_mounts" ]] || fail "no alert rule files under $CONTROL_PLANE_DIRECTORY/alert-rules."

inline_config() {
  local name="$1" file="$2"
  [[ -f "$file" ]] || fail "the configuration file $file does not exist."
  printf '  %s:\n    content: |\n' "$name"
  # $ is compose's interpolation character; $$ is a literal $.
  sed -e 's/\$/$$/g' -e 's/^/      /' -e 's/^ *$//' "$file"
}
configs="$(
  inline_config initialize-object-storage "$CONTROL_PLANE_DIRECTORY/object-storage/initialize-object-storage.sh"
  inline_config garage "$CONTROL_PLANE_DIRECTORY/object-storage/garage.toml"
  inline_config catalog-git "$CONTROL_PLANE_DIRECTORY/catalog-git/walgit.toml"
  inline_config start-catalog-git "$CONTROL_PLANE_DIRECTORY/catalog-git/start-catalog-git.sh"
  inline_config victoria-metrics-scrape "$CONTROL_PLANE_DIRECTORY/victoria-metrics-scrape.yaml"
)"$'\n'"${rule_configs%$'\n'}"

rendered="${rendered//"@@ALERT_RULE_MOUNTS@@"$'\n'/"$rule_mounts"}"
rendered="${rendered//"@@CONFIGS@@"/"$configs"}"

if [[ "$rendered" == *"@@"* ]]; then
  fail "placeholders are left in the rendering: $(grep -o '@@[A-Z_]*@@' <<<"$rendered" | sort -u | tr '\n' ' ')"
fi

# Every image line carries a digest: the pin is the whole point of the file.
while IFS= read -r image_line; do
  [[ "$image_line" =~ @sha256:[0-9a-f]{64}\"?$ ]] ||
    fail "an image is not pinned by digest: ${image_line#"${image_line%%[![:space:]]*}"}"
done < <(grep -E '^\s*(image:|x-control-plane-image:)' <<<"$rendered" | grep -v '\*control-plane-image$')

# Published ports: exactly the design's, each on its variable.
allowed_description="${ALLOWED_PUBLISHED_PORTS[*]//|/ on }"
published=()
while IFS= read -r port_line; do
  mapping="$(sed -E 's/^[[:space:]]*-[[:space:]]*"?([^"]*)"?[[:space:]]*$/\1/' <<<"$port_line")"
  # The container's port is the last part, a number or a whole ${VARIABLE:-default}.
  container_port="$(sed -E 's/^.*:(\$\{[^}]*\}|[^:}]+)$/\1/' <<<"$mapping")"
  host_port="${mapping%":$container_port"}"
  allowed=false
  for pair in "${ALLOWED_PUBLISHED_PORTS[@]}"; do
    [[ "$container_port" == "${pair%%|*}" && "$host_port" == "${pair#*|}" ]] && allowed=true
  done
  $allowed ||
    fail "the compose file publishes '$mapping'; only the edge proxy's ports are published (container port on host port: $allowed_description)."
  published+=("$container_port")
done < <(awk '
  # Every list item under a "ports:" key, whatever its spelling, so a
  # host-address form (127.0.0.1:8451:8451) is checked too.
  /^[[:space:]]*ports:[[:space:]]*$/ { match($0, /^[[:space:]]*/); indent = RLENGTH; in_ports = 1; next }
  in_ports {
    match($0, /^[[:space:]]*/)
    if ($0 ~ /^[[:space:]]*-/ && RLENGTH >= indent) { print; next }
    if ($0 !~ /^[[:space:]]*$/) in_ports = 0
  }
' <<<"$rendered")
[[ " ${published[*]} " == *" 443 "* && " ${published[*]} " == *" 3443 "* ]] ||
  fail "the compose file must publish the edge proxy's inference port (443) and control plane port (3443); it publishes: ${published[*]:-nothing}."

# The machine's network: a service with network_mode shares the machine's
# interfaces and reaches every port on it, outside the compose network the
# edge proxy guards. Only the machine-address-detector may, because it must
# see the machine's interfaces, and only hardened: not root, a read-only root
# file system, no capability, no new privileges, and no port.
service_block() {
  awk -v service="$1" '
    /^services:[[:space:]]*$/ { in_services = 1; next }
    in_services && /^[^[:space:]#]/ { in_services = 0 }
    in_services && /^  [A-Za-z0-9_.-]+:[[:space:]]*$/ { current = $1; sub(/:$/, "", current); next }
    in_services && current == service { print }
  ' <<<"$rendered"
}
# network_mode: none takes the network away entirely, which any service may.
while IFS='|' read -r service mode; do
  [[ "$mode" == "none" || "$service" == "machine-address-detector" ]] ||
    fail "the service '$service' sets network_mode: $mode; only the machine-address-detector may use the machine's network (network_mode: host), and any service may have none (network_mode: none)."
done < <(awk '
  /^services:[[:space:]]*$/ { in_services = 1; next }
  in_services && /^[^[:space:]#]/ { in_services = 0 }
  in_services && /^  [A-Za-z0-9_.-]+:[[:space:]]*$/ { current = $1; sub(/:$/, "", current); next }
  in_services && /^[[:space:]]+network_mode:/ { value = $2; gsub(/"/, "", value); print current "|" value }
' <<<"$rendered")
detector_block="$(service_block machine-address-detector)"
[[ -n "$detector_block" ]] || fail "the compose file has no machine-address-detector service, which detects the machine's addresses."
detector_requires() { # description extended-regular-expression
  grep -Eq "$2" <<<"$detector_block" ||
    fail "the machine-address-detector uses the machine's network and must run hardened: it lacks $1."
}
detector_requires "network_mode: host" '^    network_mode: "?host"?[[:space:]]*$'
detector_requires 'user: "1000:1000"' '^    user: "?1000:1000"?[[:space:]]*$'
detector_requires "read_only: true" '^    read_only: true[[:space:]]*$'
detector_requires "cap_drop: [ALL]" '^    cap_drop: \[ *"?ALL"? *\][[:space:]]*$'
detector_requires 'security_opt: ["no-new-privileges:true"]' '^    security_opt: \[ *"no-new-privileges:true" *\][[:space:]]*$'
if grep -Eq '^    (ports|expose):' <<<"$detector_block"; then
  fail "the machine-address-detector uses the machine's network and must publish no port; it has: $(grep -E '^    (ports|expose):' <<<"$detector_block")"
fi

# Root: every service names the user it runs as, here, so the compose file alone
# answers who runs as root (an image's own USER line is not read: a service
# without one in this file is refused). Only the two root parts the security
# overview names may be root, each for one job: container-admission-control
# (the engine's socket, for the update job) and directory-preparation (giving
# directories to the services' users).
ROOT_SERVICES=(container-admission-control directory-preparation)
while IFS='|' read -r service user; do
  is_root_part=false
  for root_service in "${ROOT_SERVICES[@]}"; do [[ "$service" == "$root_service" ]] && is_root_part=true; done
  if [[ -z "$user" ]]; then
    fail "the service '$service' names no user, so it may run as root; give it user: \"<uid>:<gid>\" (only ${ROOT_SERVICES[*]} may be \"0:0\")."
  fi
  uid="${user%%:*}"
  if [[ "$uid" == "0" || "$uid" == "root" ]] && ! $is_root_part; then
    fail "the service '$service' runs as root (user: $user); only ${ROOT_SERVICES[*]} may, each named with its one job in docs/concepts/security-overview.md."
  fi
done < <(awk '
  function emit() { if (current != "") print current "|" user }
  /^services:[[:space:]]*$/ { in_services = 1; next }
  in_services && /^[^[:space:]#]/ { emit(); in_services = 0; current = "" }
  in_services && /^  [A-Za-z0-9_.-]+:[[:space:]]*$/ { emit(); current = $1; sub(/:$/, "", current); user = ""; next }
  in_services && /^    user:/ { user = $2; gsub(/"/, "", user) }
  END { emit() }
' <<<"$rendered")

# Restart: the keeper decides whether the plane runs (onprem-ai-ctl stop keeps
# it stopped across a reboot), so the engine may restart only a crashed
# process: every service has restart: on-failure, or "no" for a one-time step.
while IFS='|' read -r service policy; do
  case "$policy" in
    on-failure|no) ;;
    *) fail "the service '$service' has restart: ${policy:-nothing}; every long-running service has restart: on-failure and a one-time step restart: \"no\", because the keeper (onprem-ai-ctl run) decides whether the control plane runs, and unless-stopped or always would start it against an operator's stop." ;;
  esac
done < <(awk '
  function emit() { if (current != "") print current "|" policy }
  /^services:[[:space:]]*$/ { in_services = 1; next }
  in_services && /^[a-z][a-z0-9_-]*:/ { emit(); in_services = 0; current = "" }
  in_services && /^  [A-Za-z0-9_.-]+:[[:space:]]*$/ { emit(); current = $1; sub(/:$/, "", current); policy = ""; next }
  in_services && /^    restart:/ { policy = $2; gsub(/"/, "", policy) }
  END { emit() }
' <<<"$rendered")

mkdir -p "$(dirname -- "$OUTPUT")"
printf '%s\n' "$rendered" >"$OUTPUT.tmp"

# Docker compose itself accepts the file (with the sibling files it expects
# stubbed in a scratch directory, since those are the machine's own).
if command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1; then
  scratch="$(mktemp -d)"
  trap 'rm -rf "$scratch"' EXIT
  cp "$OUTPUT.tmp" "$scratch/compose.yaml"
  mkdir -p "$scratch/secrets"
  for secret in postgres_password api_gateway_database_password session_key config_encryption_key \
                object_storage_access_key object_storage_secret_key object_storage_rpc_secret; do
    printf '___probe___\n' >"$scratch/secrets/$secret"
  done
  : >"$scratch/backend.generated.env"
  : >"$scratch/machine-identity.generated.env"
  mkdir -p "$scratch/state"
  if ! validation="$(CONTROL_PLANE_DATA_DIRECTORY="$scratch" docker compose --project-directory "$scratch" -f "$scratch/compose.yaml" config --quiet 2>&1)"; then
    rm -f "$OUTPUT.tmp"
    fail "docker compose refuses the rendered file: $validation"
  fi
else
  printf 'render-compose: docker compose is not available here; the rendering was not validated by compose.\n' >&2
fi

mv "$OUTPUT.tmp" "$OUTPUT"
printf 'Rendered %s\n' "$OUTPUT"
