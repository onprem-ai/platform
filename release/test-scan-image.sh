#!/usr/bin/env bash
# The gate for release/scan-image.sh, the image scan the publish workflow fails a
# release on, and for .trivyignore.yaml, the findings it accepts. Runs offline: a stand-in
# for trivy writes the report a real scan of each case would, so what is tested is the
# gate's decision, not the scanner. The release-notes gate runs it.
#
#   ./test-scan-image.sh
#
# Exit status 0 means every check passed; the summary names any failure.
set -uo pipefail

here="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
repository_root="$(cd -- "$here/.." && pwd)"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT
pass_count=0
failures=()

check() {
  local name="$1" expected_status="$2" actual_status="$3"
  if [[ "$expected_status" == "$actual_status" ]]; then
    pass_count=$((pass_count + 1))
  else
    failures+=("$name: exit $actual_status, want $expected_status")
  fi
}

# The stand-in trivy: answers with the report named by the reference, the way the
# real one answers with the scan of that image. It also records its arguments, so
# the gate's options are checked.
cat >"$scratch/trivy" <<'STAND_IN'
#!/usr/bin/env bash
printf '%s\n' "$@" >"$SCAN_ARGUMENTS"
reference="${*: -1}"
case "$reference" in
  vulnerable) cat <<'JSON'
{"Results":[{"Target":"probe (debian 13)","Vulnerabilities":[
  {"VulnerabilityID":"CVE-0000-0001","PkgName":"libprobe","InstalledVersion":"1.0","FixedVersion":"1.1","Severity":"HIGH","Title":"___probe___"},
  {"VulnerabilityID":"CVE-0000-0002","PkgName":"libprobe","InstalledVersion":"1.0","FixedVersion":"1.1","Severity":"CRITICAL","Title":"___probe___"}]}]}
JSON
  ;;
  clean) echo '{"Results":[{"Target":"probe (debian 13)","Class":"os-pkgs"}]}' ;;
  accepted) cat <<'JSON'
{"Results":[{"Target":"opt/probe/bin","ExperimentalModifiedFindings":[{"Status":"ignored","Finding":{"VulnerabilityID":"CVE-0000-0003"}}]}]}
JSON
  ;;
  no-results) echo '{"error":"___probe___"}' ;;
  unscannable) echo "unable to find the image" >&2; exit 1 ;;
esac
STAND_IN
chmod +x "$scratch/trivy"
export SCAN_ARGUMENTS="$scratch/arguments"

scan() { "$here/scan-image.sh" "$scratch/trivy" "$1" "$1" "$scratch/$1.json" >"$scratch/$1.out" 2>"$scratch/$1.err"; echo $?; }

# A HIGH and a CRITICAL finding with a fixed version: the release fails, and each
# finding is named as an annotation with the fixed version.
check "a vulnerable image fails the gate" 1 "$(scan vulnerable)"
grep -q '^| vulnerable | 2 | 1 | 0 |$' "$scratch/vulnerable.out" &&
  grep -q 'CVE-0000-0002 in vulnerable::probe (debian 13): libprobe 1.0, fixed in 1.1 (CRITICAL)' "$scratch/vulnerable.err"
check "its summary row and annotations name every finding" 0 $?

check "a clean image passes" 0 "$(scan clean)"
grep -q '^| clean | 0 | 0 | 0 |$' "$scratch/clean.out"
check "a clean image's summary row" 0 $?

# Accepted in .trivyignore.yaml: no finding remains, and the row counts it.
check "an image whose findings are all accepted passes" 0 "$(scan accepted)"
grep -q '^| accepted | 0 | 0 | 1 |$' "$scratch/accepted.out"
check "the accepted finding is counted" 0 $?

# A scan that did not run, or wrote no results, is never a clean image.
check "an image trivy cannot scan fails as a scan failure" 2 "$(scan unscannable)"
check "a report without results fails as a scan failure" 2 "$(scan no-results)"

# The gate's options: HIGH and CRITICAL with a fix, the repository's ignore file.
scan clean >/dev/null
for option in "--severity" "HIGH,CRITICAL" "--ignore-unfixed" "--show-suppressed" \
  "--ignorefile" "$repository_root/.trivyignore.yaml" "--scanners" "vuln"; do
  grep -qxF -- "$option" "$SCAN_ARGUMENTS"
  check "the scan is run with $option" 0 $?
done

# Every accepted finding names one binary, a reason, and an expiry date in the future
# (an empty list passes);
# an entry past its date fails the release, so it is caught here first.
python3 - "$repository_root/.trivyignore.yaml" >"$scratch/ignore.out" 2>&1 <<'PYTHON'
import datetime, re, sys
text = open(sys.argv[1]).read()
entries = re.split(r"\n  - id: ", text)[1:]
# No accepted finding is the state to keep; an empty list must say so explicitly.
assert entries or re.search(r"^vulnerabilities: \[\]$", text, re.MULTILINE), "neither entries nor an empty list"
today = datetime.date.today()
for entry in entries:
    identifier = entry.splitlines()[0].strip()
    paths = re.search(r'paths: \["([^"\]]+)"\]', entry)
    expiry = re.search(r"expired_at: (\d{4}-\d{2}-\d{2})", entry)
    statement = re.search(r'statement: "([^"]+)"', entry)
    assert paths, f"{identifier}: no single binary path"
    assert expiry, f"{identifier}: no expiry date"
    assert statement and len(statement.group(1)) > 20, f"{identifier}: no reason"
    assert datetime.date.fromisoformat(expiry.group(1)) > today, f"{identifier}: expired {expiry.group(1)}"
print(len(entries), "entries")
PYTHON
ignore_status=$?
check "every accepted finding names one binary, a reason and a future expiry ($(tail -1 "$scratch/ignore.out"))" 0 "$ignore_status"

echo "scan-image: $pass_count checks passed"
if ((${#failures[@]} > 0)); then
  printf 'FAILED: %s\n' "${failures[@]}"
  exit 1
fi
