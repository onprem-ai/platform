#!/bin/sh
# The one-line installer for onprem.ai: a thin bootstrap.
#
#   curl -fsSL https://get.onprem.ai/platform | sh                   both, on this machine
#   curl -fsSL https://get.onprem.ai/node | sh                       an inference node only
#   curl -fsSL https://get.onprem.ai/control-plane | sh              the control plane only
#   curl -fsSL https://get.onprem.ai/node | sh -s -- uninstall       remove the inference node
#
# One file for every release, published three times (/node and /control-plane set
# MODE below), and per release with it written in (get.onprem.ai/<namespace>/vX.Y.Z).
# It runs as you: it checks the arguments, chooses the release (that one; else the one
# installed here; else the release server's), fetches the programs, verifies them against the
# release manifest's digests, names what it does as root and asks sudo once: root copies
# them into its own directory, checks them again and hands over to onprem-ai-ctl and onprem-ai-node.
#
# The programs install only themselves; the options for addresses, ports and TLS files go on to them as they are; every
# other setting is in their config files. The outbound proxy is never an option: the
# downloads here and both programs read HTTPS_PROXY, HTTP_PROXY, NO_PROXY, ALL_PROXY.
set -eu

# A mirror the caller names as a variable, as --software-release-url does.
MIRROR_VARIABLE=${SOFTWARE_RELEASE_URL:-${DISTRIBUTION_BASE_URL:-}}
SOFTWARE_RELEASE_URL=${MIRROR_VARIABLE:-https://get.onprem.ai} SOFTWARE_RELEASE_URL_OPTION=
RELEASE= # a release's own published copy (get.onprem.ai/<namespace>/v<release>) sets its release here
PASSTHROUGH='' CTL_FLAGS='' UNINSTALL_FLAGS='' # for onprem-ai-node install, onprem-ai-ctl install, onprem-ai-node uninstall
CTL_OPTION='' NODE_OPTION='' OPTION_FROM_5_10_9='' RELEASE_OPTION='' # the last option given of the kind
GATEWAY_ADDRESS='' GATEWAY_ADMIN_ADDRESS=''         # the two address options of releases before 5.10.9
MODE=both # the published node/ and control-plane/ copies set this to their own word

# Color for a person at a terminal (https://no-color.org), as the programs do it.
BLUE='' RED='' RESET=''
if [ -z "${NO_COLOR:-}" ] && [ -t 1 ] && [ -t 2 ]; then BLUE=$(printf '\033[34m') RED=$(printf '\033[31m') RESET=$(printf '\033[0m'); fi
fail() { printf '%sError: %s%s\n' "$RED" "$*" "$RESET" >&2; exit 1; }
usage() {
  printf 'Usage: install.sh [node | control-plane] [--container-engine docker|podman] [--if-installed restart|reinstall|reset] [--software-release-url URL] [-y|--yes]\n'
  printf '       install.sh uninstall [--remove-data] [--dry-run] [-y|--yes]\n'
  printf '  no word installs the control plane and an inference node on this machine\n'
  printf '  behind an outbound proxy, set the usual variables first: export HTTPS_PROXY=http://proxy:3128 NO_PROXY=10.0.0.0/8,.example.com; the downloads, the control plane and the node use them, and a new install saves them\n'
  printf '  one release: its own copy of this script, https://get.onprem.ai/<platform|node|control-plane>/vX.Y.Z; without it, a new machine gets the release the release server names, and an installed control plane is installed again as the release it runs\n'
  printf '  --software-release-url  a mirror: where this script and the programs download releases from\n'
  printf 'The control plane:\n'
  printf '  --api-address HOST, --api-https-port PORT      where API clients reach it; default: the addresses of this machine, port 443\n'
  printf '  --api-tls-mode allow-http, --api-http-port PORT  the API answers over plain HTTP too, without encryption, for clients that cannot use HTTPS; default: https-only, port 80 when allowed\n'
  printf '  --admin-address HOST, --admin-https-port PORT  where people open it in a browser; default: the API address, port 3443\n'
  printf '  --node-connect-address HOST, --node-connect-https-port PORT  where inference nodes connect; default: the address of this machine, the API port\n'
  printf '  --tls-certificate-file PATH, --tls-private-key-file PATH  your own certificate, in PEM format\n'
  printf '  a new install writes them into /etc/onprem-ai/control-plane/config.env, each under its own name (--api-address as API_ADDRESS); on an installed machine, one that differs from the file is refused. To change a setting later, edit that file and run sudo onprem-ai-ctl config apply. To set everything beforehand, write that file first and leave these options out\n'
  printf 'The inference node: copy the whole command from Servers, Add Inference Node\n'
  printf '  --control-plane-addresses HOST[:PORT][,HOST[:PORT]...]  the control plane machines it connects to, port 443 when omitted\n'
  printf '  --join-token TOKEN, --control-plane-root-certificate-sha256 HEX  from that command\n'
}
usage_error() { usage >&2; printf '%sError: %s%s\n' "$RED" "$*" "$RESET" >&2; exit 2; }
renamed() { usage_error "$1 is renamed: use $2."; }
proxy_option() { usage_error "${1%%=*} is not an option any more: the proxy is given in the usual variables. Set them and run the same command without the option: export HTTPS_PROXY=http://HOST:PORT NO_PROXY=HOST,.DOMAIN,10.0.0.0/8"; }

redacted_arguments() { # the arguments as printed: never the join token
  printf '%s' "$*" | sed -e 's/--join-token[ =][^ ]*/--join-token <join token>/g'
}
# The flags this script needs (the release, the source) are read and passed on.
ARGUMENTS=$(redacted_arguments "$@")
while [ $# -gt 0 ]; do
  case "$1" in
    node|control-plane) MODE=$1; shift ;;
    uninstall) MODE=uninstall; shift ;;
    -y|--yes) UNINSTALL_FLAGS="$UNINSTALL_FLAGS --yes"; PASSTHROUGH="$PASSTHROUGH --yes"; shift ;;
    --remove-data|--dry-run)
      [ "$MODE" = uninstall ] || usage_error "$1 belongs to install.sh uninstall."; UNINSTALL_FLAGS="$UNINSTALL_FLAGS $1"; PASSTHROUGH="$PASSTHROUGH $1"; shift ;;
    --if-installed) [ $# -ge 2 ] || usage_error "$1 needs a value."
      [ "$2" != update ] || fail "--if-installed update is removed: an inference node is updated only from its control plane (Updates page). To install it again, use --if-installed reinstall."
      PASSTHROUGH="$PASSTHROUGH $1 $2"; shift 2 ;;
    --release|--release=*|-v|--version) RELEASE_OPTION=$1; shift; [ "${RELEASE_OPTION#*=}" != "$RELEASE_OPTION" ] || [ $# -eq 0 ] || shift ;;
    --software-release-url) [ $# -ge 2 ] || usage_error "$1 needs a value."; SOFTWARE_RELEASE_URL_OPTION=$2; shift 2 ;;
    --control-plane-addresses) [ $# -ge 2 ] || usage_error "$1 needs a value."; NODE_OPTION=$1 OPTION_FROM_5_10_9=$1; PASSTHROUGH="$PASSTHROUGH $1 $2"; shift 2 ;;
    --api-address|--api-https-port|--api-tls-mode|--api-http-port|--node-connect-address|--node-connect-https-port|--admin-address|--admin-https-port)
      [ $# -ge 2 ] || usage_error "$1 needs a value."; CTL_OPTION=$1 OPTION_FROM_5_10_9=$1; CTL_FLAGS="$CTL_FLAGS $1 $2"; shift 2 ;;
    --control-plane-gateway-address) [ $# -ge 2 ] || usage_error "$1 needs a value."; GATEWAY_ADDRESS=$2; shift 2 ;;
    --control-plane-admin-address) [ $# -ge 2 ] || usage_error "$1 needs a value."; CTL_OPTION=$1 GATEWAY_ADMIN_ADDRESS=$2; shift 2 ;;
    --tls-certificate-file) [ $# -ge 2 ] || usage_error "$1 needs a value."; CTL_OPTION=$1 TLS_CERTIFICATE_OPTION=$2; CTL_FLAGS="$CTL_FLAGS $1 $2"; shift 2 ;;
    --tls-private-key-file) [ $# -ge 2 ] || usage_error "$1 needs a value."; CTL_OPTION=$1 TLS_PRIVATE_KEY_OPTION=$2; CTL_FLAGS="$CTL_FLAGS $1 $2"; shift 2 ;;
    --container-engine) [ $# -ge 2 ] || usage_error "$1 needs a value."; CONTAINER_ENGINE=$2; PASSTHROUGH="$PASSTHROUGH $1 $2"; [ "$MODE" = node ] || CTL_FLAGS="$CTL_FLAGS $1 $2"; shift 2 ;;
    --join-token) [ $# -ge 2 ] || usage_error "$1 needs a value."; JOIN_TOKEN=$2; shift 2 ;;
    --control-plane-root-certificate-sha256) [ $# -ge 2 ] || usage_error "$1 needs a value."; ROOT_CERTIFICATE_SHA256=$2; shift 2 ;;
    --base-url) renamed "$1" --software-release-url ;;
    -cp|--control-plane-address) renamed "$1" --control-plane-addresses ;; --api-gateway-public-base-url) renamed "$1" --api-address ;;
    --ca-sha256) renamed "$1" --control-plane-root-certificate-sha256 ;; --takeover) renamed "$1" '--if-installed reinstall' ;;
    --action) renamed "$1" --if-installed ;;
    --outbound-proxy-url|--outbound-proxy-url=*|--https-proxy|--https-proxy=*|--outbound-proxy-exceptions|--outbound-proxy-exceptions=*|--no-proxy|--no-proxy=*) proxy_option "$1" ;;
    -h|--help) usage; exit 0 ;;
    *) usage_error "unknown argument: $1" ;;
  esac
done
# The flags are checked here, before root, so a mistyped command fails unprivileged.
# Only the address names a release, so a copy with its release written in installs that one.
[ -z "$RELEASE_OPTION" ] || { NAMESPACE=$MODE; case "$MODE" in both) NAMESPACE=platform ;; uninstall) NAMESPACE=node ;; esac
  fail "${RELEASE_OPTION%%=*} is not an option: a release is named in the installer's address. Nothing was changed. Run the same command with https://get.onprem.ai/$NAMESPACE/vX.Y.Z (for an inference node, copy the whole command from Servers, Add Inference Node)."; }
case "$MODE:${JOIN_TOKEN:+t}${ROOT_CERTIFICATE_SHA256:+c}" in
  uninstall:?*) fail "uninstall takes no join token; it removes this machine's inference node." ;;
  *:t|*:c) fail "--join-token and --control-plane-root-certificate-sha256 come together: copy the whole install command from Servers, Add Inference Node." ;;
  node:tc) ;;
  *:tc) fail "--join-token joins an inference node to a control plane on another machine: use install.sh node. Installing both joins this machine's inference node by itself." ;;
esac
case "$MODE:${CTL_OPTION:+c}${NODE_OPTION:+n}" in
  node:c*|uninstall:c*) fail "$CTL_OPTION is the control plane's: use install.sh control-plane, or no word to install both." ;;
  control-plane:*n|both:*n) fail "--control-plane-addresses is the inference node's: use install.sh node. With no word, the node of this machine connects to the control plane installed beside it." ;;
esac
case "$MODE:$PASSTHROUGH" in control-plane:*--if-installed*) fail "--if-installed is the inference node's: use install.sh node, or no word to install both." ;; esac
case "$MODE:${GATEWAY_ADDRESS:+g}$PASSTHROUGH" in
  uninstall:g*|uninstall:*--if-installed*|uninstall:*--control-plane-addresses*)
    fail "uninstall takes only --remove-data, --dry-run and --yes (and --software-release-url for the build to run)." ;;
esac
[ "${MIRROR_VARIABLE:-$SOFTWARE_RELEASE_URL_OPTION}" = "${SOFTWARE_RELEASE_URL_OPTION:-$MIRROR_VARIABLE}" ] ||
  fail "--software-release-url $SOFTWARE_RELEASE_URL_OPTION and the variable SOFTWARE_RELEASE_URL (or DISTRIBUTION_BASE_URL), $MIRROR_VARIABLE, name two servers. Nothing was changed. Run the same command without one of them."
MIRROR=${SOFTWARE_RELEASE_URL_OPTION:-$MIRROR_VARIABLE} SOFTWARE_RELEASE_URL=${SOFTWARE_RELEASE_URL_OPTION:-$SOFTWARE_RELEASE_URL}

# The programs' build target.
case "$(uname -s)/$(uname -m)" in
  Linux/x86_64) TARGET=linux-amd64 ;;
  Linux/aarch64) TARGET=linux-arm64 ;;
  Darwin/arm64) TARGET=darwin-arm64 ;;
  *) fail "onprem.ai runs on linux-amd64, linux-arm64 and darwin-arm64, not on $(uname -s) $(uname -m)." ;;
esac
# The one place a download URL is built: the route root plus a platform/ key.
downloads_url() { printf '%s/v1/downloads/%s' "$SOFTWARE_RELEASE_URL" "$1"; }
# Every download trusts the system's certificate authorities plus the machine's
# own folder, as the planes do (a proxy that inspects TLS needs its own there).
fetch() {
  if [ -n "$TRUSTED_BUNDLE" ]; then curl --fail --location --silent --show-error --cacert "$TRUSTED_BUNDLE" "$1" -o "$2"
  else curl --fail --location --silent --show-error "$1" -o "$2"; fi
}
# fetch_or_fail URL FILE MESSAGE: a refused certificate names its cause and the
# folder; any other failure says MESSAGE.
fetch_or_fail() {
  fetch "$1" "$2" && return 0
  status=$?
  case "$status" in
    60)
      fail "could not download $1.
Cause: the server's certificate is not trusted (curl exit 60). A proxy that inspects TLS signs every connection with its own certificate authority.
Fix:   1. Copy the proxy's certificate authority (PEM, ending in .pem or .crt) into $TRUSTED_CA_DIRECTORY/, owned by root, mode 0644.
       2. Run the install again." ;;
    77)
      fail "could not download $1.
Cause: curl cannot read the certificate authorities it was given (curl exit 77).
Fix:   1. Check the files the lines above name as trusted in $TRUSTED_CA_DIRECTORY/: each holds whole PEM certificates.
       2. Run the install again." ;;
  esac
  fail "$3 (curl exit $status)"
}
TRUSTED_CA_DIRECTORY=/etc/onprem-ai/trusted-certificate-authorities
case "$TARGET" in darwin-*) TRUSTED_CA_DIRECTORY=/Users/Shared/onprem-ai/trusted-certificate-authorities ;; esac
TRUSTED_BUNDLE=""
sha256_of() {
  if command -v shasum >/dev/null 2>&1; then shasum -a 256 "$1" | cut -d' ' -f1
  else sha256sum "$1" | cut -d' ' -f1; fi
}
# One JSON scalar by key, from a pretty-printed or compact body.
json_value() {
  awk -v k="\"$1\":" '{ w = index($0, k); if (w == 0) next; v = substr($0, w + length(k)); sub(/^[ \t]*"/, "", v); sub(/".*$/, "", v); print v; exit }' "$2"
}

WORKDIR=$(mktemp -d)
trap 'rm -rf "$WORKDIR"' EXIT HUP INT TERM

# not_trusted WHAT CAUSE FIX: one refusal of the machine's folder, in the
# planes' own words and layout (trustedauthorities.Read).
not_trusted() {
  printf '%s==>%s Not trusting for the downloads: %s\n    Cause: %s\n    Fix:   %s\n' "$BLUE" "$RESET" "$1" "$2" "$3"
}
# trust_machine_certificate_authorities: the machine's own certificate
# authorities, read by the rules the planes apply
# (docs/architecture/certificate-management.md): a .pem or .crt
# file, not a link, that group and others cannot write, owned by the folder's
# owner, at most 1 MiB, holding PEM certificates that parse, in a folder group
# and others cannot write (a link to the folder is followed, as the planes do).
# Every other file is named with the reason and the fix and not trusted. With
# one or more trusted, TRUSTED_BUNDLE is the system's bundle plus them.
trust_machine_certificate_authorities() {
  [ -d "$TRUSTED_CA_DIRECTORY" ] || return 0
  if [ -n "$(find -H "$TRUSTED_CA_DIRECTORY" -maxdepth 0 \( -perm -g+w -o -perm -o+w \))" ]; then
    not_trusted "$TRUSTED_CA_DIRECTORY is writable by other users." \
      "group or others may change the certificate authorities in it" "sudo chmod 0755 $TRUSTED_CA_DIRECTORY"
    return 0
  fi
  # shellcheck disable=SC2012 # ls -n prints the numeric owner; POSIX find and stat have no portable way to print it
  folder_owner=$(ls -ldnL "$TRUSTED_CA_DIRECTORY" | awk '{print $3}')
  : >"$WORKDIR/trusted-authorities"
  for candidate in "$TRUSTED_CA_DIRECTORY"/*; do
    [ -e "$candidate" ] || [ -L "$candidate" ] || continue
    case "$candidate" in
      *.pem|*.crt) ;;
      *) not_trusted "$candidate is ignored." "only files ending in .pem or .crt are read." \
           "Rename it to end in .pem or .crt, or take it out of the folder"; continue ;;
    esac
    if [ -L "$candidate" ] || [ ! -f "$candidate" ]; then
      not_trusted "$candidate is not a regular file." "a link or a folder is not read: copy the certificate file itself in." \
        "Replace it with the file: sudo cp --remove-destination <the PEM file> $candidate"
    elif [ -n "$(find "$candidate" \( -perm -g+w -o -perm -o+w \))" ]; then
      not_trusted "$candidate is writable by other users." "group or others may change the certificate authority" \
        "sudo chmod 0644 $candidate"
    elif [ -z "$(find "$candidate" -user "$folder_owner")" ]; then
      # shellcheck disable=SC2012 # ls -n prints the numeric owner; POSIX find and stat have no portable way to print it
      file_owner=$(ls -ldn "$candidate" | awk '{print $3}')
      not_trusted "$candidate belongs to another user than the folder." \
        "its owner is user id $file_owner, the folder's is user id $folder_owner: that user may change the certificate authority" \
        "sudo chown $folder_owner:$folder_owner $candidate"
    elif [ -n "$(find "$candidate" -size +1024k)" ]; then
      not_trusted "$candidate is too large." "a certificate authority file has at most 1 MiB" \
        "Copy only the certificate authority's PEM file into the folder"
    elif ! grep -q -e '-----BEGIN CERTIFICATE-----' "$candidate"; then
      not_trusted "$candidate holds no PEM certificate." "no -----BEGIN CERTIFICATE----- line in the file" \
        "Convert it with: openssl x509 -inform der -in $candidate -out $candidate.pem"
    elif command -v openssl >/dev/null 2>&1 && ! openssl crl2pkcs7 -nocrl -certfile "$candidate" >/dev/null 2>&1; then
      not_trusted "$candidate is not a valid certificate." "a PEM block in it does not parse" \
        "Copy the whole file again, or take it out of the folder"
    else
      printf '%s\n' "$candidate" >>"$WORKDIR/trusted-authorities"
    fi
  done
  [ -s "$WORKDIR/trusted-authorities" ] || return 0
  system_bundle=""
  for known_bundle in /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/cert.pem /etc/ssl/ca-bundle.pem; do
    if [ -f "$known_bundle" ]; then system_bundle=$known_bundle; break; fi
  done
  [ -n "$system_bundle" ] ||
    fail "this machine has no system certificate bundle in a known place, so the certificate authorities in $TRUSTED_CA_DIRECTORY/ cannot be added to it.
Cause: none of /etc/ssl/certs/ca-certificates.crt, /etc/pki/tls/certs/ca-bundle.crt, /etc/ssl/cert.pem, /etc/ssl/ca-bundle.pem exists.
Fix:   1. Install the system's certificate authorities package (ca-certificates).
       2. Run the install again."
  TRUSTED_BUNDLE="$WORKDIR/trusted-ca-bundle.pem"
  cat "$system_bundle" >"$TRUSTED_BUNDLE"
  while IFS= read -r authority; do
    printf '\n' >>"$TRUSTED_BUNDLE"; cat "$authority" >>"$TRUSTED_BUNDLE"
    printf '%s==>%s Trusting %s for the downloads, beside the system'"'"'s certificate authorities\n' "$BLUE" "$RESET" "$authority"
  done <"$WORKDIR/trusted-authorities"
}
trust_machine_certificate_authorities
# The token goes to the binary in a 0600 file, deleted by the binary once read.
if [ -n "${JOIN_TOKEN:-}" ]; then
  ( umask 077; printf 'join_token=%s\nca_sha256=%s\n' "$JOIN_TOKEN" "$ROOT_CERTIFICATE_SHA256" >"$WORKDIR/join-token" )
  PASSTHROUGH="$PASSTHROUGH --join-token-file $WORKDIR/join-token"
fi

printf '%s==>%s onprem.ai bootstrap (%s, %s), arguments: %s\n' "$BLUE" "$RESET" "$MODE" "$TARGET" "${ARGUMENTS:-(none)}"
# An uninstall runs the installed release's own build when the active
# version symlink names one.
if [ "$MODE" = uninstall ] && [ -z "$RELEASE" ]; then
  for INSTALLED_LINK in /opt/onprem-ai/inference-node/current "/Library/Application Support/onprem.ai/versions/current"; do
    if [ -L "$INSTALLED_LINK" ]; then RELEASE=$(basename "$(readlink "$INSTALLED_LINK")"); break; fi
  done
fi
# A control plane installed here, or its kept data, is installed again only as the
# release that wrote it: any other release reaches it by an update, which the
# release server names (docs/architecture/updates.md, "The principle").
INSTALLED_CONTROL_PLANE=
if [ "$MODE" != node ] && [ "$MODE" != uninstall ]; then
  # The record is in the data folder, or still in the install directory.
  for INSTALLED_RECORD in /var/lib/onprem-ai/control-plane/state/installed-release/release.json /Users/Shared/onprem-ai/var/control-plane/state/installed-release/release.json \
    /opt/onprem-ai/control-plane/state/installed-release/release.json /Users/Shared/onprem-ai/control-plane/state/installed-release/release.json; do
    if [ -r "$INSTALLED_RECORD" ]; then INSTALLED_CONTROL_PLANE=$(json_value release "$INSTALLED_RECORD"); break; fi
  done
  [ -n "$RELEASE" ] || RELEASE=$INSTALLED_CONTROL_PLANE
fi
if [ -z "$RELEASE" ] && [ "$MODE" = node ]; then
  # A node is installed at its control plane's release, named by the address of the command
  # from Servers, Add Inference Node. Up to 5.7.0 none is named: the newest 5.7.x then.
  [ -z "$OPTION_FROM_5_10_9" ] || fail "$OPTION_FROM_5_10_9 needs the release of your control plane. Nothing was changed. Copy the whole command from Servers, Add Inference Node: its address, https://get.onprem.ai/node/vX.Y.Z, names the release your control plane runs."
  fetch_or_fail "$(downloads_url platform/latest.json)" "$WORKDIR/latest.json" \
    "could not read the latest-release pointer from $(downloads_url platform/latest.json). Check the network (or pass --software-release-url for a mirror) and retry."
  RELEASE=$(json_value version "$WORKDIR/latest.json")
  [ -n "$RELEASE" ] || fail "the latest-release pointer at $(downloads_url platform/latest.json) names no release. This is a defect on the release server; report it with this output."
fi
if [ -z "$RELEASE" ]; then
  # A new machine: the release server names the release to install.
  NEXT_UPDATE_URL="$SOFTWARE_RELEASE_URL/v1/updates/get-next-update"
  case "$TARGET" in *-amd64) ARCHITECTURE=amd64 ;; *) ARCHITECTURE=arm64 ;; esac
  printf '{"channel": "stable", "control_planes": [{"operating_system": "%s", "architecture": "%s"}]}' "${TARGET%%-*}" "$ARCHITECTURE" >"$WORKDIR/next-update-request.json"
  CACERT_OPTION=; if [ -n "$TRUSTED_BUNDLE" ]; then CACERT_OPTION="--cacert=$TRUSTED_BUNDLE"; fi
  curl --fail-with-body --location --silent --show-error ${CACERT_OPTION:+"$CACERT_OPTION"} -X POST -H 'Content-Type: application/json' \
    --data-binary @"$WORKDIR/next-update-request.json" "$NEXT_UPDATE_URL" -o "$WORKDIR/next-update.json" ||
    fail "could not ask the release server which release to install ($NEXT_UPDATE_URL): $(head -c 500 "$WORKDIR/next-update.json" 2>/dev/null). Check the network (or pass --software-release-url for a mirror) and retry."
  RELEASE=$(json_value next_release "$WORKDIR/next-update.json")
  case "$RELEASE" in [0-9]*.[0-9]*.[0-9]*) ;; *) RELEASE= ;; esac
  [ -n "$RELEASE" ] ||
    fail "the release server names no release to install ($NEXT_UPDATE_URL answered: $(head -c 500 "$WORKDIR/next-update.json")). Retry in a moment, or name the release in the address: https://get.onprem.ai/<platform|node|control-plane>/vX.Y.Z."
fi
# How the older programs are called, decided by the release and never by a probe:
# - Up to 5.8 the control plane's program takes its release and every setting as
#   an option. From 5.9 to 5.10.8 a setting is a variable. From 5.10.9 on it takes the
#   options of this script.
# - Before 5.10.9 the addresses had two other options. The command that such a
#   control plane shows for a new inference node has them, so they work for
#   exactly those releases.
# - The proxy is in its variables. A new control plane of 5.6 to 5.8 and a new
#   inference node before 5.10.9 save it only when they get it as options.
control_plane_program_takes_settings_as_options() { case "$1" in [0-4].*|5.[0-8].*) return 0 ;; esac; return 1; }
takes_the_options_before_5_10_9() { case "$1" in [0-4].*|5.[0-9].*|5.10.[0-8]|5.10.[0-8]-*) return 0 ;; esac; return 1; }
new_control_plane_takes_the_proxy_as_options() { case "$1" in 5.[6-8].*) return 0 ;; esac; return 1; }
new_node_takes_the_proxy_as_options() { case "$1" in 4.[6-9].*|5.[0-9].*|5.10.[0-8]|5.10.[0-8]-*) return 0 ;; esac; return 1; }
if takes_the_options_before_5_10_9 "$RELEASE"; then
  [ -z "$OPTION_FROM_5_10_9" ] || fail "$OPTION_FROM_5_10_9 is an option of release 5.10.9 and later, and this command installs $RELEASE. Nothing was changed. For $RELEASE use --control-plane-gateway-address HOST[:PORT], and --control-plane-admin-address [HOST]:PORT for the control plane's own pages."
elif [ -n "$GATEWAY_ADDRESS" ]; then
  [ "$MODE" != node ] || renamed --control-plane-gateway-address --control-plane-addresses
  renamed --control-plane-gateway-address "--api-address HOST, and --api-https-port PORT for another port than 443"
elif [ -n "$GATEWAY_ADMIN_ADDRESS" ]; then renamed --control-plane-admin-address "--admin-address HOST, and --admin-https-port PORT for another port than 3443"; fi
MANIFEST_KEY="platform/releases/v$RELEASE/manifest.json"
fetch_or_fail "$(downloads_url "$MANIFEST_KEY")" "$WORKDIR/manifest.json" \
  "could not read the release manifest at $(downloads_url "$MANIFEST_KEY"). If the address named release $RELEASE, check that this release exists; otherwise the release may not be published yet. Retry in a moment."

MANIFEST_SHA=$(sha256_of "$WORKDIR/manifest.json")
# fetch_program COMPONENT PROGRAM: the release's build of COMPONENT for this
# machine (the manifest's entry whose component and target match), verified
# against its digest and unpacked to $WORKDIR/PROGRAM.
fetch_program() {
  entry=$(awk -v c0="$1" -v t="\"$TARGET\"" '
    /"component"/ { c = $0; sub(/.*"component": *"/, "", c); sub(/".*/, "", c) }
    /"target"/ && index($0, t) && c == c0 { in_entry = 1; next }
    in_entry && /"file"/ { f = $0; sub(/.*"file": *"/, "", f); sub(/".*/, "", f) }
    in_entry && /"sha256"/ { s = $0; sub(/.*"sha256": *"/, "", s); sub(/".*/, "", s); print f; print s; exit }
  ' "$WORKDIR/manifest.json")
  file=$(printf '%s\n' "$entry" | sed -n 1p); sha=$(printf '%s\n' "$entry" | sed -n 2p)
  [ -n "$file" ] && [ -n "$sha" ] ||
    fail "release $RELEASE publishes no $TARGET build of $2. Choose another release in the address (https://get.onprem.ai/<platform|node|control-plane>/vX.Y.Z); if this is the latest, report it with this output."
  printf '%s==>%s Fetching %s %s for %s\n' "$BLUE" "$RESET" "$2" "$RELEASE" "$TARGET"
  fetch_or_fail "$(downloads_url "platform/components/$1/v$RELEASE/$file")" "$WORKDIR/$1.tar.gz" \
    "could not download $2 of $RELEASE. Check the network (or pass --software-release-url for a mirror) and retry."
  got=$(sha256_of "$WORKDIR/$1.tar.gz")
  [ "$got" = "$sha" ] ||
    fail "the downloaded $2 of $RELEASE does not match the digest in the release manifest (expected $sha, got $got), so nothing was installed. Retry; if it fails again, report this."
  tar -xzf "$WORKDIR/$1.tar.gz" -C "$WORKDIR" "$2" ||
    fail "the verified $2 of $RELEASE does not unpack (a release before 4.5.0 is removed with its own 'sudo onprem-ai node uninstall'). Otherwise report it with this output."
  chmod 0755 "$WORKDIR/$2"
  PROGRAM_SHA=$(sha256_of "$WORKDIR/$2")
}
NODE_HANDOVER=variables; if new_node_takes_the_proxy_as_options "$RELEASE"; then NODE_HANDOVER=options; fi
PROXY_VARIABLES='' value=''
for name in HTTPS_PROXY HTTP_PROXY NO_PROXY ALL_PROXY https_proxy http_proxy no_proxy all_proxy; do
  eval "value=\${$name:-}"
  [ -z "$value" ] || PROXY_VARIABLES="$PROXY_VARIABLES$name=$value
"
done
CTL_SHA=- CTL_HANDOVER=options SETTINGS=
if [ "$MODE" != node ] && [ "$MODE" != uninstall ]; then
  fetch_program control-plane-cli onprem-ai-ctl; CTL_SHA=$PROGRAM_SHA
  # The program says which settings the caller's variables name; a new install
  # writes them into the config file. sudo drops variables, so they are read here.
  if control_plane_program_takes_settings_as_options "$RELEASE"; then
    [ -z "${TLS_CERTIFICATE_FILE:-}" ] || CTL_FLAGS="--tls-certificate-file $TLS_CERTIFICATE_FILE --tls-private-key-file ${TLS_PRIVATE_KEY_FILE:-} $CTL_FLAGS"
    if [ -z "$INSTALLED_CONTROL_PLANE" ] && new_control_plane_takes_the_proxy_as_options "$RELEASE"; then
      proxy=${HTTPS_PROXY:-${https_proxy:-}} exceptions=$(printf '%s' "${NO_PROXY:-${no_proxy:-}}" | tr -d ' ')
      [ -z "$proxy" ] || CTL_FLAGS="--outbound-proxy-url $proxy ${exceptions:+--outbound-proxy-exceptions $exceptions }$CTL_FLAGS"
    fi
    # A program up to 5.8.0 reads no variable and does not know the option.
    SETTINGS=$("$WORKDIR/onprem-ai-ctl" install --print-settings-from-environment 2>/dev/null) || SETTINGS=
  elif takes_the_options_before_5_10_9 "$RELEASE"; then
    # Its options reach a program of 5.9 to 5.10.8 as INSTALL_SCRIPT_OPTION_ variables.
    CTL_HANDOVER=settings CTL_FLAGS=${CONTAINER_ENGINE:+--container-engine $CONTAINER_ENGINE}
    SETTINGS=$(DISTRIBUTION_BASE_URL=$MIRROR_VARIABLE INSTALL_SCRIPT_OPTION_SOFTWARE_RELEASE_URL=$SOFTWARE_RELEASE_URL_OPTION \
      INSTALL_SCRIPT_OPTION_TLS_CERTIFICATE_FILE=${TLS_CERTIFICATE_OPTION:-} INSTALL_SCRIPT_OPTION_TLS_PRIVATE_KEY_FILE=${TLS_PRIVATE_KEY_OPTION:-} \
      INSTALL_SCRIPT_OPTION_CONTROL_PLANE_GATEWAY_ADDRESS=$GATEWAY_ADDRESS INSTALL_SCRIPT_OPTION_CONTROL_PLANE_ADMIN_ADDRESS=$GATEWAY_ADMIN_ADDRESS \
      "$WORKDIR/onprem-ai-ctl" install --print-settings-from-environment) || exit 1
  else
    # The program checks its options here too, before this script asks for root.
    CTL_HANDOVER=settings-and-options CTL_FLAGS="$CTL_FLAGS${SOFTWARE_RELEASE_URL_OPTION:+ --software-release-url $SOFTWARE_RELEASE_URL_OPTION}"
    # shellcheck disable=SC2086 # CTL_FLAGS is deliberately word-split
    SETTINGS=$("$WORKDIR/onprem-ai-ctl" install --print-settings-from-environment $CTL_FLAGS) || exit 1
  fi
fi
fetch_program inference-node onprem-ai-node
[ "$MODE" != node ] || [ -z "$GATEWAY_ADDRESS" ] || PASSTHROUGH="$PASSTHROUGH --control-plane-gateway-address $GATEWAY_ADDRESS"

# The settings, options and server addresses can hold a password, and sudo logs the arguments of
# its command: they go to the root steps in a file. Its first line is random, for its digest.
( umask 077; printf '%s\n' "$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')" "$SOFTWARE_RELEASE_URL" "$MIRROR" "$CTL_FLAGS" "$PROXY_VARIABLES$SETTINGS" >"$WORKDIR/settings" )
# The root steps: one sh run as root, the facts as its arguments, the node's flags after them.
# shellcheck disable=SC2016 # expanded by the root sh
ROOT_STEPS='set -eu
RED= RESET=; if [ -t 2 ]; then RED=$(printf "\033[31m") RESET=$(printf "\033[0m"); fi
fail() { printf "%sError: %s%s\n" "$RED" "$*" "$RESET" >&2; exit 1; }
MODE=$1 WORKDIR=$2 CTL_SHA=$3 NODE_SHA=$4 RELEASE=$5 MANIFEST_SHA=$6 GATEWAY_ADDRESS=$7 GATEWAY_ADMIN_ADDRESS=$8; shift 8
SETTINGS_SHA=$1 CTL_HANDOVER=$2 NODE_HANDOVER=$3; shift 3
ROOT_DIR=$(mktemp -d); trap "rm -rf \"$ROOT_DIR\"" EXIT HUP INT TERM
for file in settings:$SETTINGS_SHA onprem-ai-ctl:$CTL_SHA onprem-ai-node:$NODE_SHA; do
  name=${file%%:*} sha=${file#*:}; [ "$sha" != - ] || continue
  cp "$WORKDIR/$name" "$ROOT_DIR/$name"; [ "$name" = settings ] || chmod 0755 "$ROOT_DIR/$name"
  if command -v shasum >/dev/null 2>&1; then got=$(shasum -a 256 "$ROOT_DIR/$name" | cut -d" " -f1); else got=$(sha256sum "$ROOT_DIR/$name" | cut -d" " -f1); fi
  [ "$got" = "$sha" ] || fail "$name changed after it was verified (expected $sha, got $got), so nothing was installed. Run the installer again."
done
{ read -r setting; IFS= read -r URL; IFS= read -r MIRROR; IFS= read -r CTL_FLAGS; while IFS= read -r setting; do [ -z "$setting" ] || export "$setting"; done; } <"$ROOT_DIR/settings"
rm "$ROOT_DIR/settings" "$WORKDIR/settings"
[ "$MODE" != uninstall ] || { "$ROOT_DIR/onprem-ai-node" uninstall "$@"; exit; }
# A new node of an older release saves the proxy only from its options.
if [ "$NODE_HANDOVER" = options ] && [ ! -e /etc/onprem-ai/inference-node/config.env ] && [ ! -e /etc/onprem-ai/inference-node.env ] && [ ! -e "/Library/Application Support/onprem.ai/inference-node.env" ]; then
  proxy=${HTTPS_PROXY:-${https_proxy:-}} exceptions=${NO_PROXY:-${no_proxy:-}}
  [ -z "$proxy" ] || set -- "$@" --outbound-proxy-url "$proxy"
  [ -z "$proxy" ] || [ -z "$exceptions" ] || set -- "$@" --outbound-proxy-exceptions "$exceptions"
fi
set -- "$@" ${MIRROR:+--software-release-url "$MIRROR"} --release "$RELEASE" --release-manifest-sha256 "$MANIFEST_SHA"
[ "$MODE" != node ] || { "$ROOT_DIR/onprem-ai-node" install "$@"; exit; }
CTL="$ROOT_DIR/onprem-ai-ctl"
# The one hand-over to the control plane program. A program that takes its
# settings as options gets the release and each setting as an option; any
# other program installs itself, with its settings in the environment above.
install_control_plane() {
  if [ "$CTL_HANDOVER" = options ]; then "$CTL" install --release "$RELEASE" --release-manifest-sha256 "$MANIFEST_SHA" --software-release-url "$URL" ${GATEWAY_ADDRESS:+--control-plane-gateway-address "$GATEWAY_ADDRESS"} ${GATEWAY_ADMIN_ADDRESS:+--control-plane-admin-address "$GATEWAY_ADMIN_ADDRESS"} $CTL_FLAGS </dev/null
  else "$CTL" install --release-manifest-sha256 "$MANIFEST_SHA" $CTL_FLAGS </dev/null; fi
}
[ "$MODE" = both ] || { install_control_plane; exit; }
install_control_plane ||
  fail "the control plane was not installed (the lines above say why), so the inference node of this machine was not installed either. Run the installer again once it is fixed; your data is kept."
( umask 077; "$CTL" join-token >"$ROOT_DIR/join-token" </dev/null ) ||
  fail "the control plane runs, but its join token for the inference node of this machine was not made (the lines above say why). Add the node from Servers, Add Inference Node instead."
# The node of this machine connects to the control plane beside it, on its own port. A
# certificate of your own does not name 127.0.0.1: then on the address it must name.
if [ "$CTL_HANDOVER" = settings-and-options ]; then
  in_effect() { "$CTL" config show --json </dev/null | awk -v name="\"name\": \"$1\"" "/\"name\": / { found = index(\$0, name) } found && /\"value\": \"/ { sub(/.*\"value\": \"/, \"\"); sub(/\".*/, \"\"); print; exit }"; }
  port=$(in_effect NODE_CONNECT_HTTPS_PORT) address=
  [ -z "$(in_effect TLS_CERTIFICATE_FILE)" ] || { address=$(in_effect NODE_CONNECT_ADDRESS); [ -n "$address" ] || address=$(in_effect API_ADDRESS); }
  case "$address" in *:*) address="[$address]" ;; esac
  [ -n "$port" ] || fail "the control plane runs, but the port that inference nodes connect to was not found (sudo onprem-ai-ctl config show). Add the node from Servers, Add Inference Node instead."
  set -- "$@" --control-plane-addresses "${address:-127.0.0.1}:$port"
else set -- "$@" --control-plane-gateway-address "${GATEWAY_ADDRESS:-127.0.0.1}"; fi
"$ROOT_DIR/onprem-ai-node" install "$@" --join-token-file "$ROOT_DIR/join-token" ||
  fail "the control plane runs, but the inference node of this machine was not installed (the lines above say why). Add the node from Servers, Add Inference Node instead."'
# What the one sudo call does, and what runs as root afterwards. The facts are
# docs/concepts/security-overview.md's ("Privileged access at runtime"); a change there
# changes these lines in the same commit.
SECURITY_URL=https://github.com/onprem-ai/platform/blob/main/docs/concepts/security-overview.md
NODE_RUNS="      - The inference node runs as its own unprivileged account (onprem-ai),
        with no sudo, no Docker socket and no privileged containers."
CONTROL_PLANE_RUNS="      - The control plane's services run as unprivileged users, with no
        privileged container."
NODE_ROOT_PARTS="      - container-admission-control: the node's only path to Docker; it creates
        only containers of the node's own restricted shape
      - collect-machine-identity: reads the serial numbers and the TPM key at boot
      - directory-preparation: when the model weights directory is moved from
        the control plane, creates the new directory for the node's account;
        never another account's data, never a system directory
      - update-root-programs: updates only container-admission-control,
        directory-preparation and itself, from a verified release, when the
        control plane updates the node"
CONTROL_PLANE_ROOT_PARTS="      - container-admission-control: the control plane's only path to Docker; it
        starts one kind of container only, the update job that installs a new
        release
      - directory-preparation: at every start, gives the folders the unprivileged
        services need to their user, then exits; no network, nothing deleted
      - onprem-ai-control-plane.service (onprem-ai-ctl run): starts the control
        plane at boot and again when a service stops; downloads nothing"
CHECKED="    Every program was checked against the release's SHA-256 digests.
    Details: $SECURITY_URL
"
case "$MODE" in
  uninstall) NOTICE="==> Your password is needed once now, to remove the inference node: its
    services, its program and the three programs that run as root. The node's
    data, the model weights, the model images and the service account stay,
    unless you passed --remove-data.
    Details: $SECURITY_URL
" ;;
  node) NOTICE="==> Security comes first at onprem.ai. The inference node follows the principle
    of least privilege: it runs as its own unprivileged account (onprem-ai),
    with no sudo, no Docker socket and no privileged containers.

    Your password is needed once now, to install the node and three small
    programs. These three are the only parts that keep root, each for one job:
$NODE_ROOT_PARTS

$CHECKED" ;;
  control-plane) NOTICE="==> Security comes first at onprem.ai. The control plane follows the principle
    of least privilege: its services run as unprivileged users, with no
    privileged container.

    Your password is needed once now, to install the control plane. These three
    small parts are the only ones that keep root, each for one job:
$CONTROL_PLANE_ROOT_PARTS

$CHECKED" ;;
  *) NOTICE="==> Security comes first at onprem.ai. The platform follows the principle of
    least privilege: the control plane and the inference node run as unprivileged
    users, apart from the small parts named below.
$CONTROL_PLANE_RUNS
$NODE_RUNS

    Your password is needed once now, to install both. These are the only
    parts with root-level access, each for one job:
      Control plane:
$CONTROL_PLANE_ROOT_PARTS
      Inference node:
$NODE_ROOT_PARTS

$CHECKED" ;;
esac
SUDO=; if [ "$(id -u)" -ne 0 ]; then
  command -v sudo >/dev/null 2>&1 || fail "the next step needs root, and this machine has no sudo. Run the installer as root: curl -fsSL $SOFTWARE_RELEASE_URL/install.sh | sh"
  printf '%s==>%s%s\n' "$BLUE" "$RESET" "${NOTICE#==>}"
  if (: </dev/tty) 2>/dev/null; then SUDO=sudo; elif sudo -n true 2>/dev/null; then SUDO="sudo -n"; else fail "the next step needs root, and sudo asks for a password, but there is no terminal to type it. Run the installer as root (... | sudo sh)."; fi
fi
TTY=/dev/stdin; [ -t 0 ] || { (: </dev/tty) 2>/dev/null && TTY=/dev/tty; } # piped from curl: ask on the terminal
[ "$MODE" != uninstall ] || PASSTHROUGH=$UNINSTALL_FLAGS
# shellcheck disable=SC2086 # SUDO and PASSTHROUGH are deliberately word-split
$SUDO sh -c "$ROOT_STEPS" install.sh "$MODE" "$WORKDIR" "$CTL_SHA" "$PROGRAM_SHA" "$RELEASE" "$MANIFEST_SHA" "$GATEWAY_ADDRESS" "$GATEWAY_ADMIN_ADDRESS" "$(sha256_of "$WORKDIR/settings")" "$CTL_HANDOVER" "$NODE_HANDOVER" $PASSTHROUGH <"$TTY"
