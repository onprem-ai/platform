#!/usr/bin/env bash
# Scan one container image for known vulnerabilities, the gate the release applies to
# every image it publishes (.github/workflows/publish.yml, "Scan the images").
#
# Usage: release/scan-image.sh <trivy> <image reference> <component> <report.json>
#
# It reads the HIGH and CRITICAL findings that have a fixed version, after the accepted
# ones in .trivyignore.yaml (each for one binary, with its reason and an expiry date),
# and sorts each into one of two groups:
#
#   failing   a CRITICAL finding, or a HIGH finding whose fixed version was published
#             7 days ago or earlier, or whose publication date could not be read. One
#             GitHub Actions error annotation each; the gate fails.
#   waiting   a HIGH finding whose fixed version was published less than 7 days ago.
#             The supply-chain policy (SECURITY.md) takes no version that young, so the
#             gate does not demand it: one warning annotation each, naming the day the
#             finding starts to fail. The regular update takes the fix on that day.
#
# When a fixed version was published is asked where it was published: Debian's
# snapshot archive for a Debian package, PyPI for a Python package, the Go module
# proxy for a Go module and for Go itself. Any other kind of package, and any answer
# that does not arrive, counts as failing: a date that is not known is never a reason
# to wait.
#
# Exit status: 0 with no failing finding, 1 with one or more, 2 when the scan itself
# failed -- so a scanner that did not run is never read as a clean image.
#
# It prints the summary row on stdout:
# "| component | failing | critical | waiting | accepted |".
#
# SCAN_IMAGE_FIX_PUBLISHED names a program that answers the publication date in place
# of the registries (the gate's own test, test-scan-image.sh): it is called with the
# package type, the package name and one fixed version, and prints the date
# (2026-12-03T02:36:42Z) or nothing.
set -euo pipefail

if (($# != 4)); then
  echo "Usage: $0 <trivy> <image reference> <component> <report.json>" >&2
  exit 2
fi
trivy="$1" reference="$2" component="$3" report="$4"
repository_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
# The age below which a fixed version is not taken yet (SECURITY.md, rule 2).
readonly MINIMUM_FIX_AGE_DAYS=7

if ! "$trivy" image --quiet --format json --severity HIGH,CRITICAL --ignore-unfixed \
  --ignorefile "$repository_root/.trivyignore.yaml" --show-suppressed \
  --scanners vuln "$reference" >"$report"; then
  echo "::error title=Image scan failed for $component::trivy could not scan $reference; the image was not checked" >&2
  exit 2
fi
if ! jq -e '.Results' "$report" >/dev/null; then
  echo "::error title=Image scan failed for $component::trivy wrote no results for $reference: $(head -c 500 "$report")" >&2
  exit 2
fi

fetch() { curl --silent --fail --location --max-time 20 --retry 2 "$1"; }

# The date one fixed version was published where its kind of package is published,
# as 2026-12-03T02:36:42Z, or nothing when it cannot be read.
fix_published_at_its_registry() {
  local type="$1" package="$2" version="$3" module
  case "$type" in
    debian)
      # The first time the snapshot archive saw a file of this version of the
      # package, for any architecture.
      fetch "https://snapshot.debian.org/mr/binary/$(jq -rn --arg v "$package" '$v | @uri')/$(jq -rn --arg v "$version" '$v | @uri')/binfiles?fileinfo=1" |
        jq -r '[.fileinfo[][] | .first_seen] | min // empty' |
        sed -E 's/^([0-9]{4})([0-9]{2})([0-9]{2})T([0-9]{2})([0-9]{2})([0-9]{2})Z$/\1-\2-\3T\4:\5:\6Z/'
      ;;
    python-pkg)
      fetch "https://pypi.org/pypi/$package/$version/json" |
        jq -r '[.urls[].upload_time_iso_8601] | min // empty'
      ;;
    gobinary)
      if [[ "$package" == stdlib ]]; then
        module="golang.org/toolchain/@v/v0.0.1-go${version#v}.linux-amd64"
      else
        # The proxy writes an upper-case letter of a module path as "!" and its lower case.
        module="$(sed -E 's/[A-Z]/!\L&/g' <<<"$package")/@v/v${version#v}"
      fi
      fetch "https://proxy.golang.org/$module.info" | jq -r '.Time // empty'
      ;;
  esac
}

fix_published() {
  if [[ -n "${SCAN_IMAGE_FIX_PUBLISHED:-}" ]]; then
    "$SCAN_IMAGE_FIX_PUBLISHED" "$@" || true
  else
    fix_published_at_its_registry "$@" 2>/dev/null || true
  fi
}

now="$(date -u +%s)"
failing=0 waiting=0
while IFS=$'\t' read -r target type identifier package installed fixed severity title; do
  [[ "$title" != - ]] || title=""
  # A finding may name several fixed versions (one per maintained branch); the
  # earliest published one decides, so a fix that could have been taken never waits.
  earliest=""
  if [[ "$severity" != CRITICAL ]]; then
    while IFS= read -r version; do
      [[ -n "$version" ]] || continue
      published="$(fix_published "$type" "$package" "$version")"
      published_seconds="$(date -u -d "$published" +%s 2>/dev/null || true)"
      [[ -n "$published" && -n "$published_seconds" ]] || continue
      if [[ -z "$earliest" ]] || ((published_seconds < earliest)); then earliest="$published_seconds"; fi
    done < <(tr ',' '\n' <<<"$fixed" | sed -E 's/^ +| +$//g')
  fi
  if [[ -n "$earliest" ]] && ((now - earliest < MINIMUM_FIX_AGE_DAYS * 86400)); then
    waiting=$((waiting + 1))
    fails_from="$(date -u -d "@$((earliest + MINIMUM_FIX_AGE_DAYS * 86400))" +%Y-%m-%d)"
    echo "::warning title=$identifier in $component waits for its fix to be $MINIMUM_FIX_AGE_DAYS days old::$target: $package $installed, fixed in $fixed ($severity), published $(date -u -d "@$earliest" +%Y-%m-%d): the regular update takes it on $fails_from, and the scan fails from that day: $title" >&2
  else
    failing=$((failing + 1))
    echo "::error title=$identifier in $component::$target: $package $installed, fixed in $fixed ($severity): $title" >&2
  fi
done < <(jq -r '.Results[]? | .Target as $target | (.Type // "") as $type | .Vulnerabilities[]? |
  [$target, $type, .VulnerabilityID, .PkgName, .InstalledVersion, .FixedVersion,
   .Severity, (.Title // "" | gsub("[\t\n]"; " "))] | map(if . == "" then "-" else . end) | @tsv' "$report")

critical="$(jq '[.Results[]?.Vulnerabilities[]? | select(.Severity == "CRITICAL")] | length' "$report")"
accepted="$(jq '[.Results[]?.ExperimentalModifiedFindings[]?] | length' "$report")"
echo "| $component | $failing | $critical | $waiting | $accepted |"
[[ "$failing" == 0 ]]
