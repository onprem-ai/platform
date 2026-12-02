#!/bin/sh
# Make the control plane's object storage usable, and say so if it cannot be.
#
# It runs in the object storage's own image (RustFS ships curl), once per start,
# after the store answers its readiness check. It creates every bucket the control
# plane writes to and checks that the credentials can reach each one. Idempotent:
# creating a bucket that exists is accepted by the store, so a second start changes
# nothing. Every failure prints the complete reason and stops, because a backend that
# starts against a half-initialised store fails its own checks with a less useful
# message.
#
# The credentials come from the orchestrator as files, never as variables in the
# compose file, and nothing here writes one anywhere.
set -eu

ENDPOINT="${OBJECT_STORAGE_ENDPOINT_URL:-http://object-storage:9000}"
REGION="${OBJECT_STORAGE_REGION:-us-east-1}"
BUCKETS="${OBJECT_STORAGE_BUCKETS:?OBJECT_STORAGE_BUCKETS names the buckets to create, separated by spaces}"
ACCESS_KEY_FILE="${OBJECT_STORAGE_ACCESS_KEY_FILE:-/run/secrets/object_storage_access_key}"
SECRET_KEY_FILE="${OBJECT_STORAGE_SECRET_KEY_FILE:-/run/secrets/object_storage_secret_key}"
READY_ATTEMPTS="${OBJECT_STORAGE_READY_ATTEMPTS:-60}"

for credential_file in "$ACCESS_KEY_FILE" "$SECRET_KEY_FILE"; do
    if [ ! -s "$credential_file" ]; then
        echo "The object storage credential file ${credential_file} is missing or empty." >&2
        echo "Create it with planes/control/dev/create-dev-secrets.sh (or the installer) and start again." >&2
        exit 1
    fi
done
access_key="$(cat "$ACCESS_KEY_FILE")"
secret_key="$(cat "$SECRET_KEY_FILE")"
# A file holding only a newline passes the size check and leaves an empty credential,
# which fails much later as a signature the store rejects.
if [ -z "$access_key" ] || [ -z "$secret_key" ]; then
    echo "The object storage credential files ${ACCESS_KEY_FILE} and ${SECRET_KEY_FILE} must each hold one value." >&2
    exit 1
fi

attempt=0
until curl -fsS -o /dev/null "${ENDPOINT}/health/ready" 2>/dev/null; do
    attempt=$((attempt + 1))
    if [ "$attempt" -ge "$READY_ATTEMPTS" ]; then
        echo "Object storage at ${ENDPOINT} did not answer its readiness check within ${READY_ATTEMPTS} seconds." >&2
        echo "Its last answer follows:" >&2
        curl -sS "${ENDPOINT}/health/ready" >&2 || true
        exit 1
    fi
    sleep 1
done

# One signed request; prints the HTTP status, and leaves the store's answer in the file.
# The credentials go to curl on standard input, never on its command line, so `ps`
# never shows the secret. HEAD is curl's --head, never -X HEAD: with -X, curl waits for
# a body a HEAD answer never carries, until its timeout.
signed_request() {
    method="$1"
    url="$2"
    body_file="$3"
    if [ "$method" = HEAD ]; then
        set -- --head
    else
        set -- -X "$method"
    fi
    printf 'user = "%s:%s"\n' "$access_key" "$secret_key" | curl -sS --max-time 30 \
        -o "$body_file" -w '%{http_code}' "$@" --aws-sigv4 "aws:amz:${REGION}:s3" \
        --config - "$url"
}

answer="$(mktemp)"
trap 'rm -f "$answer"' EXIT
for bucket in $BUCKETS; do
    status="$(signed_request PUT "${ENDPOINT}/${bucket}" "$answer")" || status="no answer"
    case "$status" in
        200 | 409)
            # 409 is the S3 answer for a bucket the same owner already has.
            ;;
        *)
            echo "Object storage refused to create bucket ${bucket} (HTTP ${status}):" >&2
            cat "$answer" >&2
            echo >&2
            echo "Check that ${ACCESS_KEY_FILE} and ${SECRET_KEY_FILE} hold the key pair the object storage was started with." >&2
            exit 1
            ;;
    esac
    status="$(signed_request HEAD "${ENDPOINT}/${bucket}" "$answer")" || status="no answer"
    if [ "$status" != "200" ]; then
        echo "Bucket ${bucket} cannot be read with access key ${access_key} (HTTP ${status})." >&2
        exit 1
    fi
    echo "Bucket ${bucket} is ready."
done
echo "Object storage is ready at ${ENDPOINT}: ${BUCKETS}."
