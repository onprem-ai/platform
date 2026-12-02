#!/usr/bin/env bash
# Scan one container image for known vulnerabilities, the gate the release applies to
# every image it publishes (.github/workflows/publish.yml, "Scan the images").
#
# Usage: release/scan-image.sh <trivy> <image reference> <component> <report.json>
#
# It counts the HIGH and CRITICAL findings that have a fixed version, after the
# accepted ones in .trivyignore.yaml (each for one binary, with its reason and an
# expiry date), and prints one line per finding as a GitHub Actions error annotation.
# Exit status: 0 with no finding, 1 with one or more, 2 when the scan itself failed --
# so a scanner that did not run is never read as a clean image.
#
# It prints the summary row on stdout: "| component | findings | critical | accepted |".
set -euo pipefail

if (($# != 4)); then
  echo "Usage: $0 <trivy> <image reference> <component> <report.json>" >&2
  exit 2
fi
trivy="$1" reference="$2" component="$3" report="$4"
repository_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"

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

findings="$(jq '[.Results[]?.Vulnerabilities[]?] | length' "$report")"
critical="$(jq '[.Results[]?.Vulnerabilities[]? | select(.Severity == "CRITICAL")] | length' "$report")"
accepted="$(jq '[.Results[]?.ExperimentalModifiedFindings[]?] | length' "$report")"
echo "| $component | $findings | $critical | $accepted |"
jq -r --arg component "$component" '.Results[]? | .Target as $target | .Vulnerabilities[]? |
  "::error title=\(.VulnerabilityID) in \($component)::\($target): \(.PkgName) \(.InstalledVersion), fixed in \(.FixedVersion) (\(.Severity)): \(.Title // "")"' \
  "$report" >&2
[[ "$findings" == 0 ]]
