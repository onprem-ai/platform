#!/bin/sh
# Install the pinned external VictoriaMetrics vmagent component used to forward inference-node metrics.
#
# Usage: $0 {darwin-arm64|linux-amd64|linux-arm64} [DESTINATION_DIR]
#
# The default destination is this folder's own bin/ directory, the
# package-neutral home of the pinned binary, beside the inference node's
# build script. The optional DESTINATION_DIR installs to a custom directory
# instead.
set -eu

VMAGENT_VERSION="1.150.0"
TARGET="${1:-}"
DESTINATION_DIR="${2:-}"

case "$TARGET" in
  darwin-arm64)
    ARCHIVE_SHA256="98ddfd5c417f4370827e3d1e7e141aaa84f74043bb964f8e0ba718e5fa4db12b"
    ;;
  linux-amd64)
    ARCHIVE_SHA256="dbfb3a747d40de62142bcd6ec615377b27c346cced03763eba3cf6a8ba946bb7"
    ;;
  linux-arm64)
    ARCHIVE_SHA256="4932627812458dc1c89dee7f4aa40d1980d6a546a4ee0eed7561392fd967c084"
    ;;
  *)
    echo "Usage: $0 {darwin-arm64|linux-amd64|linux-arm64} [DESTINATION_DIR]" >&2
    exit 2
    ;;
esac

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
DESTINATION_DIR="${DESTINATION_DIR:-$SCRIPT_DIR/bin/$TARGET}"
DESTINATION="$DESTINATION_DIR/vmagent"
ARCHIVE="vmutils-$TARGET-v$VMAGENT_VERSION.tar.gz"
URL="https://github.com/VictoriaMetrics/VictoriaMetrics/releases/download/v$VMAGENT_VERSION/$ARCHIVE"
TEMP_DIR=$(mktemp -d)
trap 'rm -rf "$TEMP_DIR"' EXIT HUP INT TERM

mkdir -p "$DESTINATION_DIR"
curl --fail --location --silent --show-error "$URL" -o "$TEMP_DIR/$ARCHIVE"
# shasum ships with macOS's perl; Linux machines without perl (a minimal
# Rocky Linux) have coreutils' sha256sum instead. Both read the same line.
if command -v shasum >/dev/null 2>&1; then
  printf '%s  %s\n' "$ARCHIVE_SHA256" "$TEMP_DIR/$ARCHIVE" | shasum -a 256 -c -
else
  printf '%s  %s\n' "$ARCHIVE_SHA256" "$TEMP_DIR/$ARCHIVE" | sha256sum -c -
fi
tar -xzf "$TEMP_DIR/$ARCHIVE" -C "$TEMP_DIR" vmagent-prod
install -m 0755 "$TEMP_DIR/vmagent-prod" "$DESTINATION"
printf 'Installed vmagent %s at %s\n' "$VMAGENT_VERSION" "$DESTINATION"
