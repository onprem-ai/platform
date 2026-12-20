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
  young) cat <<'JSON'
{"Results":[{"Target":"probe (debian 13)","Type":"debian","Vulnerabilities":[
  {"VulnerabilityID":"CVE-0000-0004","PkgName":"libprobe-bin","InstalledVersion":"1.0","FixedVersion":"2.0-young","Severity":"HIGH","Title":"___probe___"}]}]}
JSON
  ;;
  old) cat <<'JSON'
{"Results":[{"Target":"probe (debian 13)","Type":"debian","Vulnerabilities":[
  {"VulnerabilityID":"CVE-0000-0005","PkgName":"libprobe-bin","InstalledVersion":"1.0","FixedVersion":"2.0-old","Severity":"HIGH","Title":"___probe___"}]}]}
JSON
  ;;
  young-critical) cat <<'JSON'
{"Results":[{"Target":"probe (debian 13)","Type":"debian","Vulnerabilities":[
  {"VulnerabilityID":"CVE-0000-0006","PkgName":"libprobe-bin","InstalledVersion":"1.0","FixedVersion":"2.0-young","Severity":"CRITICAL","Title":"___probe___"}]}]}
JSON
  ;;
  young-and-old) cat <<'JSON'
{"Results":[{"Target":"probe (debian 13)","Type":"debian","Vulnerabilities":[
  {"VulnerabilityID":"CVE-0000-0007","PkgName":"libprobe-bin","InstalledVersion":"1.0","FixedVersion":"2.0-young, 1.1-old","Severity":"HIGH","Title":"___probe___"}]}]}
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

# The stand-in for the registries: when a fixed version was published. A version
# that ends in -young was published 2 days ago, one that ends in -old 8 days ago, and
# any other has no date that can be read. It records what it was asked.
cat >"$scratch/fix-published" <<'STAND_IN'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$FIX_PUBLISHED_QUESTIONS"
case "$3" in
  *-young) date -u -d '2 days ago' +%Y-%m-%dT%H:%M:%SZ ;;
  *-old) date -u -d '8 days ago' +%Y-%m-%dT%H:%M:%SZ ;;
esac
STAND_IN
chmod +x "$scratch/fix-published"
export SCAN_IMAGE_FIX_PUBLISHED="$scratch/fix-published"
export FIX_PUBLISHED_QUESTIONS="$scratch/fix-published-questions"

scan() { "$here/scan-image.sh" "$scratch/trivy" "$1" "$1" "$scratch/$1.json" >"$scratch/$1.out" 2>"$scratch/$1.err"; echo $?; }

# A HIGH and a CRITICAL finding with a fixed version whose publication date cannot
# be read: the release fails, and each finding is named as an annotation with the
# fixed version. A date that is not known is never a reason to wait.
check "a vulnerable image fails the gate" 1 "$(scan vulnerable)"
grep -q '^| vulnerable | 2 | 1 | 0 | 0 |$' "$scratch/vulnerable.out" &&
  grep -q 'CVE-0000-0002 in vulnerable::probe (debian 13): libprobe 1.0, fixed in 1.1 (CRITICAL)' "$scratch/vulnerable.err"
check "its summary row and annotations name every finding" 0 $?

check "a clean image passes" 0 "$(scan clean)"
grep -q '^| clean | 0 | 0 | 0 | 0 |$' "$scratch/clean.out"
check "a clean image's summary row" 0 $?

# A HIGH finding whose fix was published less than 7 days ago waits: the supply-chain
# policy takes no version that young, so the gate passes, counts it and names the day
# it starts to fail. The date is asked for the package and the fixed version.
check "a HIGH finding whose fix is younger than 7 days does not fail the gate" 0 "$(scan young)"
fails_from="$(date -u -d '5 days' +%Y-%m-%d)"
grep -q '^| young | 0 | 0 | 1 | 0 |$' "$scratch/young.out" &&
  grep -q "::warning title=CVE-0000-0004 in young waits for its fix to be 7 days old::probe (debian 13): libprobe-bin 1.0, fixed in 2.0-young (HIGH), published .* the scan fails from that day" "$scratch/young.err" &&
  grep -q "the regular update takes it on $fails_from" "$scratch/young.err" &&
  ! grep -q '::error' "$scratch/young.err"
check "it is counted as waiting, with a warning that names the day it fails" 0 $?
grep -qxF 'debian libprobe-bin 2.0-young' "$FIX_PUBLISHED_QUESTIONS"
check "the fix's date is asked with the package type, the package and the version" 0 $?

# The same finding once its fix is 7 days old or older fails the gate.
check "a HIGH finding whose fix is older than 7 days fails the gate" 1 "$(scan old)"
grep -q '^| old | 1 | 0 | 0 | 0 |$' "$scratch/old.out" && grep -q '::error title=CVE-0000-0005 in old::' "$scratch/old.err"
check "it is counted as failing, with an error annotation" 0 $?

# A CRITICAL finding never waits, whatever the age of its fix.
check "a CRITICAL finding whose fix is younger than 7 days still fails the gate" 1 "$(scan young-critical)"
grep -q '^| young-critical | 1 | 1 | 0 | 0 |$' "$scratch/young-critical.out"
check "it is counted as failing and critical" 0 $?

# Several fixed versions: the earliest published one decides, so a fix that could
# have been taken 8 days ago does not wait behind a younger one.
check "a finding with an old and a young fixed version fails the gate" 1 "$(scan young-and-old)"

# Accepted in .trivyignore.yaml: no finding remains, and the row counts it.
check "an image whose findings are all accepted passes" 0 "$(scan accepted)"
grep -q '^| accepted | 0 | 0 | 0 | 1 |$' "$scratch/accepted.out"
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
    # One binary by its path, or the operating system packages by their package URLs.
    paths = re.search(r'paths: \["([^"\]]+)"\]', entry) or re.search(r'purls:\n(?: +- "pkg:[^"\n]+"\n)+', entry)
    expiry = re.search(r"expired_at: (\d{4}-\d{2}-\d{2})", entry)
    statement = re.search(r'statement: "([^"]+)"', entry)
    assert paths, f"{identifier}: neither a single binary path nor package URLs"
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
