#!/usr/bin/env bash
# Log this GitHub Actions job's Docker in to the platform registry with a one-hour
# publisher session: the job's OIDC token (audience $OIDC_AUDIENCE) is exchanged
# at the license server for a registry user and password. Nothing is stored; the
# token and the password are masked the moment they appear.
#
# Usage (in a job with id-token: write): release/registry-login.sh
# Environment: LICENSE_API_BASE, OIDC_AUDIENCE, REGISTRY (the workflow's env), and
# the runner's ACTIONS_ID_TOKEN_REQUEST_TOKEN and ACTIONS_ID_TOKEN_REQUEST_URL.
set -euo pipefail

token="$(curl -fsSL -H "Authorization: bearer $ACTIONS_ID_TOKEN_REQUEST_TOKEN" \
  "$ACTIONS_ID_TOKEN_REQUEST_URL&audience=$OIDC_AUDIENCE" | jq -r .value)"
echo "::add-mask::$token"
response="$(mktemp)"
trap 'rm -f "$response"' EXIT
code="$(curl -s -o "$response" -w '%{http_code}' -X POST \
  "$LICENSE_API_BASE/v1/registry/publisher/github/exchange" \
  -H "Content-Type: application/json" \
  --data "$(jq -n --arg t "$token" '{token: $t}')")"
if [[ "$code" != "200" && "$code" != "201" ]]; then
  echo "::error::the registry exchange refused this run (HTTP $code): $(cat "$response"). 401/403 mean this repository is not granted for $REGISTRY in the publisher policy."
  exit 1
fi
username="$(jq -r .username "$response")"
password="$(jq -r .password "$response")"
echo "::add-mask::$password"
echo "$password" | docker login "$REGISTRY" -u "$username" --password-stdin
