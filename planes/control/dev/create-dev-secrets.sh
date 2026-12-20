#!/usr/bin/env bash
# Create the secret files the control-plane compose stack mounts at /run/secrets.
#
# A deployment gets its secrets from its orchestrator, and the control plane never writes
# one (design decision 4). On a developer machine there is no orchestrator, so this script
# is the orchestrator: it writes planes/control/.secrets/<name> once, and the compose file
# mounts those files. It is idempotent -- a value that exists is never replaced -- so a
# developer who runs it again after a secret is added keeps the ones they have.

set -Eeuo pipefail

CONTROL_PLANE_DIRECTORY="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
SECRETS_DIRECTORY="$CONTROL_PLANE_DIRECTORY/.secrets"

fail() { printf 'Error: %s\n' "$*" >&2; exit 1; }

usage() {
  cat <<'USAGE'
Usage: create-dev-secrets.sh [--secrets-directory <dir>]

Creates the development secret files the control-plane compose stack mounts:
  session_key                 signs browser session cookies
  config_encryption_key       encrypts the stored license key
  object_storage_access_key   object storage access key id for the control plane's stored files
  object_storage_secret_key   object storage secret key for that store
  api_gateway_database_password  the API gateway's read-only database role's password
  api_gateway_outbound_control_plane_api_key
                              the API gateway's own control plane API key, which may only
                              submit error reports
  api_gateway_control_plane_api_key_digest
                              its SHA-256 digest, the one copy the control plane keeps

Existing files are never replaced; the key and its digest are written together.
USAGE
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --secrets-directory) [[ $# -ge 2 ]] || fail "--secrets-directory needs a path"; SECRETS_DIRECTORY="$2"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; fail "Unknown argument: $1" ;;
  esac
done

random_base64() {
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -base64 "$1" | tr -d '\n'
  elif command -v python3 >/dev/null 2>&1; then
    python3 -c 'import base64, secrets, sys; sys.stdout.write(base64.b64encode(secrets.token_bytes(int(sys.argv[1]))).decode())' "$1"
  else
    fail "Neither openssl nor python3 is on PATH, so no secret can be generated. Install either one and run this script again."
  fi
}

random_hex() {
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -hex "$1" | tr -d '\n'
  elif command -v python3 >/dev/null 2>&1; then
    python3 -c 'import secrets, sys; sys.stdout.write(secrets.token_hex(int(sys.argv[1])))' "$1"
  else
    fail "Neither openssl nor python3 is on PATH, so no secret can be generated. Install either one and run this script again."
  fi
}

generate_secret() {
  case "$1" in
    session_key) random_base64 48 ;;
    config_encryption_key) random_base64 32 ;;
    # The object storage is started with this pair (RUSTFS_ACCESS_KEY_FILE and
    # RUSTFS_SECRET_KEY_FILE); any printable value of this length works.
    object_storage_access_key) random_hex 12 ;;
    object_storage_secret_key) random_hex 32 ;;
    api_gateway_database_password) random_hex 24 ;;
    *) fail "No generator is defined for the secret '$1'." ;;
  esac
}

# Writes $2 to $1 without ever leaving a half-written file at $1: the value lands in a
# sibling ".tmp" file first, which `[[ -s "$secret_path" ]]` never sees, and only the
# rename -- atomic on the same filesystem -- makes it the real secret.
write_secret_atomically() {
  local destination_path="$1" value="$2" temporary_path
  temporary_path="$1.tmp"
  printf '%s\n' "$value" >"$temporary_path"
  chmod 600 "$temporary_path"
  mv -f "$temporary_path" "$destination_path"
  chmod "$SECRET_FILE_MODE" "$destination_path"
}

# Who may read a secret. The containers read these files as their own user, which is
# not the developer: the API gateway runs as uid 1000 (its release image's user), and a
# developer whose uid is not 1000 would leave it unable to read its database password.
# An installed control plane runs as root and gives each secret to the uid that reads it
# (ctl/internal/controlplane/files.go); this script runs without root and cannot. So the
# files are readable by every user (0444), and the directory (0700) is what keeps them
# private: no other user of the machine can open a path inside it, while Docker mounts
# each file into its container directly.
SECRET_FILE_MODE=444

umask 077
mkdir -p "$SECRETS_DIRECTORY"
chmod 700 "$SECRETS_DIRECTORY"

for secret_name in session_key config_encryption_key object_storage_access_key object_storage_secret_key \
                   api_gateway_database_password; do
  secret_path="$SECRETS_DIRECTORY/$secret_name"
  if [[ -s "$secret_path" ]]; then
    chmod "$SECRET_FILE_MODE" "$secret_path"
    printf 'kept %s (already present)\n' "$secret_path"
    continue
  fi
  write_secret_atomically "$secret_path" "$(generate_secret "$secret_name")"
  printf 'created %s\n' "$secret_path"
done

# The API gateway's control plane API key and its digest, written as a pair: the digest
# is derived from the key, so one without the other is replaced by a new pair.
key_path="$SECRETS_DIRECTORY/api_gateway_outbound_control_plane_api_key"
digest_path="$SECRETS_DIRECTORY/api_gateway_control_plane_api_key_digest"
if [[ -s "$key_path" && -s "$digest_path" ]]; then
  chmod "$SECRET_FILE_MODE" "$key_path" "$digest_path"
  printf 'kept %s and its digest (already present)\n' "$key_path"
else
  gateway_key="onprem-cp-$(random_hex 32)"
  write_secret_atomically "$digest_path" "$(printf '%s' "$gateway_key" | sha256sum | cut -d' ' -f1)"
  write_secret_atomically "$key_path" "$gateway_key"
  printf 'created %s and its digest\n' "$key_path"
fi

printf '\nThe control-plane stack reads these seven files as Docker secrets at /run/secrets/<name>.\n'
printf 'They are git-ignored and machine-local. Losing config_encryption_key means the stored\n'
printf 'license key must be entered again; losing session_key logs everyone out.\n'
