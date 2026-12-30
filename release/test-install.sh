#!/bin/sh
# The gate for install.sh, the thin bootstrap: syntax gates across the sh
# dialects it must run on, shellcheck, a size ceiling (the bootstrap is
# small on purpose; the install surface itself lives in the Go binary and
# is tested by `go test` in the lifecycle manager), unit tests of its few
# helpers extracted verbatim with sed, and the em dash gate over every
# shell script of the release tooling and the deploy trees (U+2014 in what renders, quoted
# literals and here-document bodies, comments exempt: the same
# operator-words rule the panel's ESLint rule, the backend's operator-words
# test, and the lifecycle manager's gate enforce over their planes).
# Everything runs unprivileged and writes only under one mktemp directory.
#
#   ./test-install.sh
#
# Exit status 0 means every check passed; the summary names any failure.
set -eu

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
INSTALL_SH="$SCRIPT_DIR/install.sh"

pass_count=0
fail_count=0

pass() { pass_count=$((pass_count + 1)); }

record_failure() {
  fail_count=$((fail_count + 1))
  printf 'not ok: %s\n' "$*" >&2
}

check_equal() {
  check_description=$1
  check_expected=$2
  check_actual=$3
  if [ "$check_expected" = "$check_actual" ]; then
    pass
  else
    record_failure "$check_description: expected [$check_expected], got [$check_actual]"
  fi
}

check_succeeds() {
  check_description=$1
  shift
  if "$@" >/dev/null 2>&1; then
    pass
  else
    record_failure "$check_description: expected success, got failure"
  fi
}

check_fails() {
  check_description=$1
  shift
  if "$@" >/dev/null 2>&1; then
    record_failure "$check_description: expected failure, got success"
  else
    pass
  fi
}

check_file_contains() {
  check_description=$1
  check_file=$2
  check_needle=$3
  if grep -qF -- "$check_needle" "$check_file"; then
    pass
  else
    record_failure "$check_description: [$check_needle] not found in $check_file"
  fi
}

check_file_lacks() {
  check_description=$1
  check_file=$2
  check_needle=$3
  if grep -qF -- "$check_needle" "$check_file"; then
    record_failure "$check_description: [$check_needle] must not be in $check_file"
  else
    pass
  fi
}

TEST_WORK=$(mktemp -d)
trap 'rm -rf "$TEST_WORK"' EXIT HUP INT TERM

printf '==> Syntax gates\n'
check_succeeds 'install.sh parses as /bin/sh' sh -n "$INSTALL_SH"
check_succeeds 'install.sh parses as bash' bash -n "$INSTALL_SH"
if [ -x /bin/dash ]; then
  check_succeeds 'install.sh parses as dash' /bin/dash -n "$INSTALL_SH"
fi
if command -v shellcheck >/dev/null 2>&1; then
  check_succeeds 'install.sh is shellcheck-clean' shellcheck "$INSTALL_SH"
else
  printf '    (shellcheck not present -- skipped)\n'
fi
# The bootstrap stays a bootstrap: the ceiling keeps release mechanics
# from growing back into sh beside their Go implementation.
bootstrap_lines=$(wc -l <"$INSTALL_SH" | tr -d ' ')
if [ "$bootstrap_lines" -lt 500 ]; then
  pass
else
  record_failure "install.sh is $bootstrap_lines lines; the bootstrap stays under 500 (the install surface belongs in onprem-ai-node install)"
fi

# The em dash gate: every shell script of the release tooling and the deploy trees carries
# the same operator-words rule the panel's ESLint rule, the backend's
# operator-words test, and the lifecycle manager's em dash gate enforce
# over their planes. In a shell script, rendered text takes two shapes:
# the quoted string literal and the here-document body; both are
# scanned, and comments -- the house style's own territory -- are not.
# The em dash is matched by its UTF-8 bytes through octal escapes, so
# this file carries no U+2014 and the gate never flags its own
# program, mocks, or fixtures. Line-based, the same simplification the
# Go gate accepts: a quoted literal cannot span lines, one
# here-document per line, and $( ) depth is tracked only inside double
# quotes.
printf '==> The em dash gate\n'
EM_DASH_AWK="$TEST_WORK/em-dash-gate.awk"
cat >"$EM_DASH_AWK" <<'AWK_GATE'
BEGIN {
  EM = "\342\200\224"
  SP = " "
  TAB = "\t"
}

# A new file starts outside any here-document: an unterminated
# here-document is a syntax defect the shell itself reports.
FNR == 1 { inhere = 0 }

# A here-document body: every line renders, so an em dash anywhere
# outside a comment line is a finding. <<- strips leading tabs from
# the body and the terminator alike.
inhere {
  body = $0
  if (here_tabs) sub("^[" TAB "]+", "", body)
  probe = body
  sub("^[" SP TAB "]+", "", probe)
  if (probe == here_delim) { inhere = 0; next }
  if (substr(probe, 1, 1) == "#") next
  if (index(body, EM)) printf "%s:%d: here-document body\n", FILENAME, FNR
  next
}

{
  line = $0
  probe = line
  sub("^[" SP TAB "]+", "", probe)
  if (substr(probe, 1, 1) == "#") next

  n = length(line)
  i = 1
  state = 0
  dq_paren = 0
  span = ""
  prev = ""
  while (i <= n) {
    c = substr(line, i, 1)

    # Code: a quote opens a literal, a word-initial # comments out the
    # rest of the line, and << opens a here-document from the next
    # line while the rest of the line keeps parsing as shell.
    if (state == 0) {
      if (c == "\\") { i += 2; continue }
      if (c == "'") { state = 1; span = ""; i++; prev = c; continue }
      if (c == "\"") { state = 2; span = ""; i++; prev = c; continue }
      if (c == "#" && (i == 1 || prev == SP || prev == TAB)) break
      if (c == "<" && substr(line, i, 2) == "<<") {
        j = i + 2
        here_tabs = 0
        if (substr(line, j, 1) == "-") { here_tabs = 1; j++ }
        if (substr(line, j, 1) == "\\") j++
        q = substr(line, j, 1)
        if (q == "'" || q == "\"") {
          j++
        } else {
          q = ""
        }
        d = ""
        while (j <= n && substr(line, j, 1) ~ /[A-Za-z_0-9]/) {
          d = d substr(line, j, 1)
          j++
        }
        if (q != "" && substr(line, j, 1) == q) j++
        if (d != "") { here_delim = d; here_next = 1 }
        i = j
        prev = ""
        continue
      }
      i++
      prev = c
      continue
    }

    # Single quotes carry no escapes: the first quote closes.
    if (state == 1) {
      if (c == "'") {
        if (index(span, EM)) printf "%s:%d: string literal\n", FILENAME, FNR
        state = 0
      } else {
        span = span c
      }
      i++
      prev = c
      continue
    }

    # Double quotes: \ escapes the next character, $( opens a nested
    # command substitution whose quotes do not close the outer
    # literal, and ) closes it again.
    if (c == "\\" && dq_paren == 0) { span = span substr(line, i, 2); i += 2; continue }
    if (c == "$" && substr(line, i, 2) == "$(") {
      dq_paren++
      span = span substr(line, i, 2)
      i += 2
      continue
    }
    if (c == ")" && dq_paren > 0) { dq_paren--; span = span c; i++; prev = c; continue }
    if (c == "\"" && dq_paren == 0) {
      if (index(span, EM)) printf "%s:%d: string literal\n", FILENAME, FNR
      state = 0
      i++
      prev = c
      continue
    }
    span = span c
    i++
    prev = c
  }

  if (here_next) { inhere = 1; here_next = 0 }
}
AWK_GATE

em_dash_gate() {
  LC_ALL=C awk -f "$EM_DASH_AWK" "$@"
}

# Fixtures carry the em dash only as bytes written through printf's
# octal escapes; every assertion compares the gate's findings exactly.
EM_DASH_FIX="$TEST_WORK/em-dash-fixtures"
mkdir -p "$EM_DASH_FIX"

printf 'say "boom \342\200\224 here"\n' >"$EM_DASH_FIX/double-quoted.sh"
printf 'x='\''boom \342\200\224 here'\''\n' >"$EM_DASH_FIX/single-quoted.sh"
printf 'say "it'\''s a \342\200\224 test"\n' >"$EM_DASH_FIX/apostrophe.sh"
printf 'say "a\\"b \342\200\224 c"\n' >"$EM_DASH_FIX/escaped-quote.sh"
# The nested fixture must carry $( ) as literal text: the gate scans
# it, it is never run.
# shellcheck disable=SC2016
printf 'say "v $(x "inner \342\200\224 y") t"\n' >"$EM_DASH_FIX/nested.sh"
printf 'x=a#b; say "flag \342\200\224 me"\n' >"$EM_DASH_FIX/word-hash.sh"
printf 'x=a\342\200\224b\n' >"$EM_DASH_FIX/bare-word.sh"
printf '# whole-line comment \342\200\224 skipped\n' >"$EM_DASH_FIX/comment.sh"

{
  printf 'say "a \342\200\224 b"\n'
  printf '# comment \342\200\224 skipped\n'
  printf 'cat <<EOF\n'
  printf 'prose \342\200\224 flagged\n'
  printf '# comment in the body \342\200\224 skipped\n'
  printf 'EOF\n'
  printf 'y='\''c \342\200\224 d'\''\n'
  printf 'say "done" # trailing comment \342\200\224 skipped\n'
} >"$EM_DASH_FIX/mixed.sh"

{
  printf 'cat <<'\''UNIT'\''\n'
  printf 'prose \342\200\224 flagged\n'
  printf 'UNIT\n'
} >"$EM_DASH_FIX/quoted-delim.sh"

{
  printf 'cat <<-TABS\n'
  printf '\tprose \342\200\224 flagged\n'
  printf '\t# comment \342\200\224 skipped\n'
  printf '\tTABS\n'
  printf '# after the body \342\200\224 skipped\n'
} >"$EM_DASH_FIX/tabs.sh"

{
  printf 'cat <<EOF\n'
  printf 'prose \342\200\224 flagged\n'
} >"$EM_DASH_FIX/unterminated.sh"
printf 'say "y \342\200\224 z"\n' >"$EM_DASH_FIX/plain-literal.sh"

check_equal 'the gate flags a double-quoted literal' \
  "$EM_DASH_FIX/double-quoted.sh:1: string literal" \
  "$(em_dash_gate "$EM_DASH_FIX/double-quoted.sh")"
check_equal 'the gate flags a single-quoted literal' \
  "$EM_DASH_FIX/single-quoted.sh:1: string literal" \
  "$(em_dash_gate "$EM_DASH_FIX/single-quoted.sh")"
check_equal 'the gate flags a double-quoted literal that owns an apostrophe' \
  "$EM_DASH_FIX/apostrophe.sh:1: string literal" \
  "$(em_dash_gate "$EM_DASH_FIX/apostrophe.sh")"
check_equal 'the gate flags a literal containing an escaped quote' \
  "$EM_DASH_FIX/escaped-quote.sh:1: string literal" \
  "$(em_dash_gate "$EM_DASH_FIX/escaped-quote.sh")"
check_equal 'the gate flags a literal through a nested command substitution' \
  "$EM_DASH_FIX/nested.sh:1: string literal" \
  "$(em_dash_gate "$EM_DASH_FIX/nested.sh")"
check_equal 'a mid-word # is not a comment, so the literal after it is flagged' \
  "$EM_DASH_FIX/word-hash.sh:1: string literal" \
  "$(em_dash_gate "$EM_DASH_FIX/word-hash.sh")"
check_equal 'an unquoted em dash in a bare word is not operator-facing text' \
  '' "$(em_dash_gate "$EM_DASH_FIX/bare-word.sh")"
check_equal 'a whole-line comment is the house style'\''s own territory' \
  '' "$(em_dash_gate "$EM_DASH_FIX/comment.sh")"

mixed_expected=$(printf '%s\n' \
  "$EM_DASH_FIX/mixed.sh:1: string literal" \
  "$EM_DASH_FIX/mixed.sh:4: here-document body" \
  "$EM_DASH_FIX/mixed.sh:7: string literal")
check_equal 'the mixed fixture flags literals and a here-document body, skips comments' \
  "$mixed_expected" "$(em_dash_gate "$EM_DASH_FIX/mixed.sh")"

check_equal 'a quoted here-document delimiter still renders its body' \
  "$EM_DASH_FIX/quoted-delim.sh:2: here-document body" \
  "$(em_dash_gate "$EM_DASH_FIX/quoted-delim.sh")"

check_equal 'a <<- here-document strips tabs from body, comments, and terminator' \
  "$EM_DASH_FIX/tabs.sh:2: here-document body" \
  "$(em_dash_gate "$EM_DASH_FIX/tabs.sh")"

leak_expected=$(printf '%s\n' \
  "$EM_DASH_FIX/unterminated.sh:2: here-document body" \
  "$EM_DASH_FIX/plain-literal.sh:1: string literal")
check_equal 'a new file resets here-document state, so each finding carries its own kind' \
  "$leak_expected" \
  "$(em_dash_gate "$EM_DASH_FIX/unterminated.sh" "$EM_DASH_FIX/plain-literal.sh")"

# The trees themselves, this script included: the gate runs over every
# shell script of the release tooling and both planes' deploy trees, so an
# em dash in anything they render is a finding here.
REPO_ROOT=$(dirname -- "$SCRIPT_DIR")
em_dash_tree=$(
  find "$SCRIPT_DIR" "$REPO_ROOT/planes/inference/deploy" "$REPO_ROOT/planes/control/deploy" \
    "$REPO_ROOT/planes/control/update-job" -name '*.sh' -type f | sort |
  while IFS= read -r em_dash_script; do em_dash_gate "$em_dash_script"; done
)
if [ -n "$em_dash_tree" ]; then
  printf 'Em dash (U+2014) in string literals:\n' >&2
  printf '%s\n' "$em_dash_tree" | sed 's/^/  /' >&2
  printf 'Operator-facing text never contains em dashes; rewrite with a comma, a colon, parentheses, or a separate sentence.\n' >&2
  record_failure 'the release tooling and the deploy trees render no em dash'
else
  pass
fi

# Extract the bootstrap's helpers verbatim from install.sh. A missing
# function is fatal: the tests cannot run against code that is not there.
FUNCTIONS="$TEST_WORK/functions.sh"
: >"$FUNCTIONS"
extract_function() {
  extract_name=$1
  extract_before=$(wc -l <"$FUNCTIONS")
  sed -n "/^${extract_name}()/,/^}/p" "$INSTALL_SH" >>"$FUNCTIONS"
  [ "$(wc -l <"$FUNCTIONS")" -gt "$extract_before" ] ||
    { printf 'Error: function %s not found in install.sh; the tests cannot run.\n' "$extract_name" >&2; exit 1; }
  printf '    extracted %s\n' "$extract_name"
}
printf '==> Extracting helpers from install.sh\n'
extract_function downloads_url
extract_function sha256_of
extract_function json_value
extract_function redacted_arguments
sed -n -e '/^[a-z_]*_takes_[a-z_]*_as_options() {/p' -e '/^takes_the_options_before_5_10_9() {/p' "$INSTALL_SH" >>"$FUNCTIONS"
# The sourced helpers are defined by extract_function above, from
# install.sh itself.
# shellcheck disable=SC1090
. "$FUNCTIONS"

printf '==> The download URL builder\n'
# Read by the sourced downloads_url.
# shellcheck disable=SC2034
SOFTWARE_RELEASE_URL=https://get.onprem.ai
check_equal 'the URL joins the root and the key once' \
  "$(downloads_url platform/latest.json)" \
  'https://get.onprem.ai/v1/downloads/platform/latest.json'
check_equal 'the URL builder takes keys with several segments' \
  "$(downloads_url platform/components/inference-node/v3.1.0/onprem-ai.tar.gz)" \
  'https://get.onprem.ai/v1/downloads/platform/components/inference-node/v3.1.0/onprem-ai.tar.gz'

printf '==> The digest helper\n'
: >"$TEST_WORK/empty-file"
check_equal 'the empty file digests to the known value' \
  "$(sha256_of "$TEST_WORK/empty-file")" \
  'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855'

printf '==> The pointer reader\n'
printf '%s\n' '{"version":"3.1.0","manifest_sha256":"abc"}' >"$TEST_WORK/latest-compact.json"
check_equal 'json_value reads the version from a compact pointer' '3.1.0' \
  "$(json_value version "$TEST_WORK/latest-compact.json")"
cat >"$TEST_WORK/latest-pretty.json" <<'LATEST_JSON'
{
  "version": "3.2.0",
  "release": "3.2.0"
}
LATEST_JSON
check_equal 'json_value reads the version from a pretty-printed pointer' '3.2.0' \
  "$(json_value version "$TEST_WORK/latest-pretty.json")"
check_equal 'json_value answers nothing for a missing key' '' \
  "$(json_value absent "$TEST_WORK/latest-pretty.json")"

printf '==> The one check of how the control plane program is called\n'
# Programs up to 5.8.x take their release and their settings as options; from
# 5.9.0 on the program takes neither. The check decides by the release alone.
for release in 4.5.0 5.0.1 5.7.3 5.8.0 5.8.1 5.8.12 5.8.2-rc.1; do
  check_succeeds "the program of $release takes its settings as options" control_plane_program_takes_settings_as_options "$release"
done
for release in 5.9.0 5.9.0-rc.1 5.10.0 5.80.0 6.0.0 10.0.0 40.1.0; do
  check_fails "the program of $release takes no setting as an option" control_plane_program_takes_settings_as_options "$release"
done
check_equal 'the check is the only place that names a release number' '1' \
  "$(grep -c '5\.\[0-8\]' "$INSTALL_SH")"

printf '==> The machine'"'"'s certificate authorities for the downloads\n'
# The shipped functions, run against folders this test builds: the same file
# rules the planes apply, and a refused certificate named with its cause.
TRUST_FUNCTIONS="$TEST_WORK/trust-functions.sh"
for trust_function in fetch fetch_or_fail not_trusted trust_machine_certificate_authorities; do
  sed -n "/^${trust_function}()/,/^}/p" "$INSTALL_SH" >>"$TRUST_FUNCTIONS"
  grep -q "^${trust_function}()" "$TRUST_FUNCTIONS" ||
    { printf 'Error: function %s not found in install.sh; the tests cannot run.\n' "$trust_function" >&2; exit 1; }
done
# run_trust FOLDER: the bundle path it made (empty when none), then its messages.
run_trust() {
  run_work="$TEST_WORK/trust-run-$(basename "$1")"
  mkdir -p "$run_work"
  (
    BLUE='' RESET='' WORKDIR="$run_work" TRUSTED_CA_DIRECTORY="$1" TRUSTED_BUNDLE=''
    fail() { printf 'Error: %s\n' "$*"; exit 1; }
    # shellcheck disable=SC1090
    . "$TRUST_FUNCTIONS"
    trust_machine_certificate_authorities 2>&1
    printf 'bundle=%s\n' "$TRUSTED_BUNDLE"
  )
}
TEST_CA="$TEST_WORK/test-ca.pem"
if command -v openssl >/dev/null 2>&1; then
  openssl req -x509 -newkey rsa:2048 -nodes -subj '/CN=___probe___ test authority' -days 1 \
    -keyout "$TEST_WORK/test-ca.key" -out "$TEST_CA" >/dev/null 2>&1 ||
    { printf 'Error: openssl could not make the test certificate authority.\n' >&2; exit 1; }
else
  printf '%s\n' '-----BEGIN CERTIFICATE-----' 'MIIB' '-----END CERTIFICATE-----' >"$TEST_CA"
fi

mkdir -m 0755 "$TEST_WORK/ca-good"; cp "$TEST_CA" "$TEST_WORK/ca-good/corp-ca.pem"; chmod 0644 "$TEST_WORK/ca-good/corp-ca.pem"
run_trust "$TEST_WORK/ca-good" >"$TEST_WORK/ca-good.out" 2>"$TEST_WORK/ca-good.err"
check_file_contains 'a usable .pem file is trusted' "$TEST_WORK/ca-good.out" "Trusting $TEST_WORK/ca-good/corp-ca.pem for the downloads"
check_file_contains 'the bundle is made' "$TEST_WORK/ca-good.out" "bundle=$TEST_WORK/trust-run-ca-good/trusted-ca-bundle.pem"
check_file_contains 'the bundle holds the folder'"'"'s certificate' "$TEST_WORK/trust-run-ca-good/trusted-ca-bundle.pem" "$(sed -n 2p "$TEST_CA")"
check_equal 'the bundle starts with the system'"'"'s certificate authorities' 'true' \
  "$( [ "$(wc -l <"$TEST_WORK/trust-run-ca-good/trusted-ca-bundle.pem")" -gt "$(wc -l <"$TEST_CA")" ] && echo true || echo false )"
ln -s "$TEST_WORK/ca-good" "$TEST_WORK/ca-linked"
run_trust "$TEST_WORK/ca-linked" >"$TEST_WORK/ca-linked.out"
check_file_contains 'a link to the folder is followed, as the planes do' "$TEST_WORK/ca-linked.out" "Trusting $TEST_WORK/ca-linked/corp-ca.pem"

mkdir -m 0755 "$TEST_WORK/ca-refused"
cp "$TEST_CA" "$TEST_WORK/ca-refused/writable.pem"; chmod 0666 "$TEST_WORK/ca-refused/writable.pem"
ln -s "$TEST_CA" "$TEST_WORK/ca-refused/link.crt"
cp "$TEST_CA" "$TEST_WORK/ca-refused/corp-ca.cer"
printf 'not a certificate\n' >"$TEST_WORK/ca-refused/text.pem"; chmod 0644 "$TEST_WORK/ca-refused/text.pem"
run_trust "$TEST_WORK/ca-refused" >"$TEST_WORK/ca-refused.out" 2>"$TEST_WORK/ca-refused.err"
check_file_contains 'a file others can write is named and refused' "$TEST_WORK/ca-refused.out" "Not trusting for the downloads: $TEST_WORK/ca-refused/writable.pem is writable by other users."
check_file_contains 'the refusal names the fix' "$TEST_WORK/ca-refused.out" "Fix:   sudo chmod 0644 $TEST_WORK/ca-refused/writable.pem"
check_file_contains 'a link is named and refused' "$TEST_WORK/ca-refused.out" "Not trusting for the downloads: $TEST_WORK/ca-refused/link.crt is not a regular file."
check_file_contains 'a file of another name is named as ignored' "$TEST_WORK/ca-refused.out" "Not trusting for the downloads: $TEST_WORK/ca-refused/corp-ca.cer is ignored."
check_file_contains 'a file without a certificate is refused' "$TEST_WORK/ca-refused.out" "Not trusting for the downloads: $TEST_WORK/ca-refused/text.pem holds no PEM certificate."
check_equal 'with nothing usable, no bundle is made' 'bundle=' "$(grep '^bundle=' "$TEST_WORK/ca-refused.out")"
check_file_lacks 'with nothing usable, nothing is trusted' "$TEST_WORK/ca-refused.out" 'Trusting '
check_equal 'the trust lines and the refusals share one stream' '' "$(cat "$TEST_WORK/ca-refused.err" "$TEST_WORK/ca-good.err")"
if command -v openssl >/dev/null 2>&1; then
  mkdir -m 0755 "$TEST_WORK/ca-broken"
  awk 'NR == 5 { print "@@@@not base64@@@@"; next } { print }' "$TEST_CA" >"$TEST_WORK/ca-broken/broken.pem"
  chmod 0644 "$TEST_WORK/ca-broken/broken.pem"
  run_trust "$TEST_WORK/ca-broken" >"$TEST_WORK/ca-broken.out"
  check_file_contains 'a certificate that does not parse is refused, never put in the bundle' "$TEST_WORK/ca-broken.out" "Not trusting for the downloads: $TEST_WORK/ca-broken/broken.pem is not a valid certificate."
  check_equal 'a certificate that does not parse makes no bundle' 'bundle=' "$(grep '^bundle=' "$TEST_WORK/ca-broken.out")"
fi

mkdir -m 0777 "$TEST_WORK/ca-open-folder"; cp "$TEST_CA" "$TEST_WORK/ca-open-folder/corp-ca.pem"; chmod 0644 "$TEST_WORK/ca-open-folder/corp-ca.pem"
chmod 0777 "$TEST_WORK/ca-open-folder"
run_trust "$TEST_WORK/ca-open-folder" >"$TEST_WORK/ca-open-folder.out"
check_file_contains 'a folder others can write is refused as a whole' "$TEST_WORK/ca-open-folder.out" "Not trusting for the downloads: $TEST_WORK/ca-open-folder is writable by other users."
check_file_lacks 'a folder others can write trusts nothing' "$TEST_WORK/ca-open-folder.out" 'Trusting '

run_trust "$TEST_WORK/ca-absent" >"$TEST_WORK/ca-absent.out"
check_equal 'without the folder, the downloads trust the system only' 'bundle=' "$(cat "$TEST_WORK/ca-absent.out")"

# fetch_or_fail with curl standing in: exit 60 is curl's refused certificate.
run_fetch() {
  (
    TRUSTED_CA_DIRECTORY=/etc/onprem-ai/trusted-certificate-authorities TRUSTED_BUNDLE=''
    curl() { return "$CURL_STATUS"; }
    fail() { printf 'Error: %s\n' "$*"; exit 1; }
    # shellcheck disable=SC1090
    . "$TRUST_FUNCTIONS"
    fetch_or_fail https://get.onprem.ai/v1/downloads/x "$TEST_WORK/fetched" 'could not read x. Retry.'
  )
}
CURL_STATUS=60 run_fetch >"$TEST_WORK/fetch-60.out" || true
check_file_contains 'a refused certificate names its cause' "$TEST_WORK/fetch-60.out" "Cause: the server's certificate is not trusted (curl exit 60)."
check_file_contains 'a refused certificate names the folder' "$TEST_WORK/fetch-60.out" '/etc/onprem-ai/trusted-certificate-authorities/, owned by root, mode 0644.'
check_file_lacks 'a refused certificate is not called a missing release' "$TEST_WORK/fetch-60.out" 'Retry.'
CURL_STATUS=22 run_fetch >"$TEST_WORK/fetch-22.out" || true
check_file_contains 'any other failure keeps its own message, with curl'"'"'s exit' "$TEST_WORK/fetch-22.out" 'could not read x. Retry. (curl exit 22)'
CURL_STATUS=35 run_fetch >"$TEST_WORK/fetch-35.out" || true
check_file_lacks 'a failed TLS connection is not called an untrusted certificate' "$TEST_WORK/fetch-35.out" 'is not trusted'
CURL_STATUS=77 run_fetch >"$TEST_WORK/fetch-77.out" || true
check_file_contains 'an unreadable bundle is named as such' "$TEST_WORK/fetch-77.out" 'Cause: curl cannot read the certificate authorities it was given (curl exit 77).'

printf '==> The manifest entry selector\n'
# The selector is inline in install.sh (one awk program in fetch_program); it is
# exercised by running the bootstrap's own awk text against a fixture, extracted
# by its distinctive first and last lines so the test runs the shipped program.
cat >"$TEST_WORK/manifest.json" <<'MANIFEST_JSON'
{
  "files": [
    {
      "component": "vmagent",
      "target": "linux-amd64",
      "file": "vmagent-linux-amd64.tar.gz",
      "sha256": "cccc3333cccc"
    },
    {
      "component": "inference-node",
      "target": "linux-amd64",
      "file": "onprem-ai-inference-node-linux-amd64.tar.gz",
      "sha256": "aaaa1111aaaa"
    },
    {
      "component": "inference-node",
      "target": "darwin-arm64",
      "file": "onprem-ai-inference-node-darwin-arm64.tar.gz",
      "sha256": "bbbb2222bbbb"
    },
    {
      "component": "control-plane",
      "target": "compose",
      "file": "compose.yaml",
      "sha256": "eeee5555eeee"
    },
    {
      "component": "control-plane-cli",
      "target": "linux-amd64",
      "file": "onprem-ai-ctl-linux-amd64.tar.gz",
      "sha256": "dddd4444dddd"
    }
  ]
}
MANIFEST_JSON
SELECTOR="$TEST_WORK/selector.awk"
# The sed patterns are literal text of install.sh, not expansions.
# shellcheck disable=SC2016
sed -n "/^  entry=\$(awk -v c0=/,/^  ' \"\$WORKDIR\/manifest.json\")/p" "$INSTALL_SH" | sed -e '1d' -e '$d' >"$SELECTOR"
[ -s "$SELECTOR" ] || { printf 'Error: the manifest selector was not found in install.sh.\n' >&2; exit 1; }
select_entry() { awk -v c0="$1" -v t="\"$2\"" -f "$SELECTOR" "$TEST_WORK/manifest.json"; }
check_equal 'the selector finds the linux-amd64 node file, skipping the vmagent entry' \
  "$(select_entry inference-node linux-amd64 | sed -n 1p)" 'onprem-ai-inference-node-linux-amd64.tar.gz'
check_equal 'the selector finds the linux-amd64 node digest' \
  "$(select_entry inference-node linux-amd64 | sed -n 2p)" 'aaaa1111aaaa'
check_equal 'the selector finds the darwin-arm64 node file' \
  "$(select_entry inference-node darwin-arm64 | sed -n 1p)" 'onprem-ai-inference-node-darwin-arm64.tar.gz'
check_equal 'the selector finds the control plane program, not the node for the same target' \
  "$(select_entry control-plane-cli linux-amd64 | sed -n 2p)" 'dddd4444dddd'
check_equal 'a build the manifest lacks answers with no file' \
  "$(select_entry inference-node linux-arm64 | sed -n 1p)" ''
# shellcheck disable=SC2016 # the needles are install.sh's literal text
check_file_contains 'the mode words are node and control-plane' "$INSTALL_SH" 'node|control-plane) MODE=$1; shift ;;'
check_file_contains 'no mode word installs both' "$INSTALL_SH" 'MODE=both'
check_file_lacks 'no shell installer of the control plane is fetched' "$INSTALL_SH" 'install-control-plane.sh'

printf '==> The root notice names every program that runs as root, per mode\n'
# What the operator reads before the one sudo call. Rendered from install.sh's
# own lines, so a renamed or added root program fails here, beside the security
# overview (docs/concepts/security-overview.md), the one place that lists them.
notices="$TEST_WORK/notices.sh"
sed -n '/^SECURITY_URL=/,/^esac$/p' "$INSTALL_SH" >"$notices"
render_notice() { MODE=$1 sh -c '. "$1"; printf "%s\n" "$NOTICE"' sh "$notices"; }
OVERVIEW_URL='onprem-ai/platform/blob/main/docs/concepts/security-overview.md'
for mode in node both; do
  notice=$(render_notice "$mode")
  for needle in 'least privilege' 'unprivileged account (onprem-ai)' container-admission-control collect-machine-identity update-root-programs 'SHA-256' "$OVERVIEW_URL"; do
    case "$notice" in
      *"$needle"*) pass ;;
      *) record_failure "the $mode root notice must name [$needle], got [$notice]" ;;
    esac
  done
done
for mode in control-plane both; do
  case "$(render_notice "$mode")" in
    *'least privilege'*'unprivileged users'*'update job'*'directory-preparation'*) pass ;;
    *) record_failure "the $mode root notice must say the control plane runs unprivileged and name its two root containers, container-admission-control and directory-preparation" ;;
  esac
  case "$(render_notice "$mode")" in
    *'no added capabilities'*|*'run in Docker as unprivileged users'*) record_failure "the $mode root notice claims what the security overview does not" ;;
    *) pass ;;
  esac
done
case "$(render_notice uninstall)" in
  *'remove the inference node'*'--remove-data'*"$OVERVIEW_URL"*) pass ;;
  *) record_failure "the uninstall root notice must say what it removes, what stays without --remove-data, and link the security overview" ;;
esac
# Each root program the notice names is one the security overview lists.
for program in container-admission-control collect-machine-identity update-root-programs directory-preparation; do
  check_file_contains "docs/concepts/security-overview.md lists $program, as the notice does" "$REPO_ROOT/docs/concepts/security-overview.md" "\`$program\`"
done
# Each control plane service that runs as root is one the notice names.
for service in $(awk '/^  [a-z][a-z0-9-]*:$/ { service = $1; sub(/:$/, "", service) } /^    user: "?(0|root)(:|")/ { print service }' "$REPO_ROOT/planes/control/deploy/compose.template.yaml"); do
  case "$(render_notice control-plane)" in
    *"$service"*) pass ;;
    *) record_failure "the control plane runs $service as root, and the control-plane root notice does not name it" ;;
  esac
done

printf '==> The node and control-plane namespaces: the same script, one word set\n'
# publish.yml writes get.onprem.ai/node and /control-plane with this sed; the
# copies differ from install.sh in that one line, and start in their own mode.
for namespace in node control-plane; do
  copy="$TEST_WORK/$namespace-install.sh"
  sed "s/^MODE=both # .*/MODE=$namespace/" "$INSTALL_SH" >"$copy"
  differing=$(diff "$INSTALL_SH" "$copy" | grep -c '^[<>]' || true)
  check_equal "the $namespace copy differs in exactly the mode line" 2 "$differing"
  check_succeeds "the $namespace copy parses as sh" sh -n "$copy"
  # The copy's mode decides the refusals before anything is downloaded.
  case "$namespace" in
    node) expected="is the control plane's"; refused=$(sh "$copy" --control-plane-admin-address :3443 2>&1 || true) ;;
    control-plane) expected="is the inference node's"; refused=$(sh "$copy" --if-installed restart 2>&1 || true) ;;
  esac
  case "$refused" in
    *"$expected"*) pass ;;
    *) record_failure "the $namespace copy must start in its own mode, got [$refused]" ;;
  esac
done
# Uninstall stays a word on the node copy.
case "$(sh "$TEST_WORK/node-install.sh" uninstall --if-installed restart 2>&1 || true)" in
  *'uninstall takes only'*) pass ;;
  *) record_failure "the node copy must still take the uninstall word" ;;
esac

printf '==> The root steps hand over to the verified programs, in order\n'
# The root steps of install.sh, run as install.sh runs them (sh -c with the facts
# as arguments, the settings and options in a file), with recording programs in place
# of the real ones. Root is not
# needed for the test: the steps only copy, check and run.
root_steps="$TEST_WORK/root-steps.sh"
sed -n "/^ROOT_STEPS='/,/^  fail .*inference node of this machine was not installed (.*'\$/p" "$INSTALL_SH" |
  sed -e "1s/^ROOT_STEPS='//" -e '$s/'"'"'$//' >"$root_steps"
grep -q 'join-token-file' "$root_steps" || { printf 'Error: the root steps were not found in install.sh.\n' >&2; exit 1; }
programs="$TEST_WORK/programs"; mkdir -p "$programs"
for program in onprem-ai-ctl onprem-ai-node; do
  # Each reads stdin, as a program that runs docker compose without -T would: in
  # both, the control plane's program must not take the node's input.
  printf '#!/bin/sh\n[ "$1 $2" != "config show" ] || { cat "$CONFIG_SHOWN"; exit; }\nprintf "%%s %%s%%s\\n" %s "$*" "${INFERENCE_PORT:+ with INFERENCE_PORT=$INFERENCE_PORT}${LOGIN_METHODS:+ LOGIN_METHODS=$LOGIN_METHODS}${HTTPS_PROXY:+ HTTPS_PROXY=$HTTPS_PROXY}${https_proxy:+ https_proxy=$https_proxy}${NO_PROXY:+ NO_PROXY=$NO_PROXY}" >>"%s/calls"\n[ "$1" != join-token ] || echo join_token=x\ncat >/dev/null\n' \
    "$program" "$TEST_WORK" >"$programs/$program"
  chmod 0755 "$programs/$program"
done
ctl_sha=$(sha256_of "$programs/onprem-ai-ctl"); node_sha=$(sha256_of "$programs/onprem-ai-node")
root_calls() { # RELEASE MODE CTL_SHA GATEWAY ADMIN NODE_FLAGS...: the programs' calls, one per line
  release=$1 mode=$2 ctl=$3 gateway=$4 admin=$5; shift 5
  # The hand-over word, decided as install.sh decides it: by the release.
  handover=settings-and-options
  if control_plane_program_takes_settings_as_options "$release"; then handover=options
  elif takes_the_options_before_5_10_9 "$release"; then handover=settings; fi
  node_handover=variables; if new_node_takes_the_proxy_as_options "$release"; then node_handover=options; fi
  : >"$TEST_WORK/calls"
  printf '%s\n' random u "${MIRROR:-}" "${CTL_FLAGS:-}" "${SETTINGS:-}" >"$programs/settings"
  printf '' | env -u HTTPS_PROXY -u HTTP_PROXY -u NO_PROXY -u ALL_PROXY -u https_proxy -u http_proxy -u no_proxy -u all_proxy \
    sh -c "$(sed "s#/etc/onprem-ai#$TEST_WORK/etc-onprem-ai#g" "$root_steps")" install.sh "$mode" "$programs" "$ctl" "$node_sha" "$release" m "$gateway" "$admin" "${SETTINGS_SHA:-$(sha256_of "$programs/settings")}" "$handover" "$node_handover" "$@" >/dev/null 2>&1 || echo "exit $?"
  sed -e 's#--join-token-file [^ ]*#--join-token-file F#' "$TEST_WORK/calls"
}
# A release up to 5.8.x: the control plane program gets its release and each
# setting as an option, as every published program of those releases expects.
check_equal '5.8.x both: the control plane, its join token, then the node dialling this machine' \
  "$(printf '%s\n' 'onprem-ai-ctl install --release 5.8.1 --release-manifest-sha256 m --software-release-url u' 'onprem-ai-ctl join-token' \
    'onprem-ai-node install --if-installed restart --release 5.8.1 --release-manifest-sha256 m --control-plane-gateway-address 127.0.0.1 --join-token-file F')" \
  "$(root_calls 5.8.1 both "$ctl_sha" '' '' --if-installed restart)"
check_equal '5.8.x both: the gateway address with its port reaches both programs, the admin address the control plane' \
  "$(printf '%s\n' 'onprem-ai-ctl install --release 5.8.1 --release-manifest-sha256 m --software-release-url u --control-plane-gateway-address [fd00::5]:8443 --control-plane-admin-address :9443' 'onprem-ai-ctl join-token' \
    'onprem-ai-node install --release 5.8.1 --release-manifest-sha256 m --control-plane-gateway-address [fd00::5]:8443 --join-token-file F')" \
  "$(root_calls 5.8.1 both "$ctl_sha" '[fd00::5]:8443' :9443)"
check_equal 'node: the node alone, with its flags' \
  'onprem-ai-node install --control-plane-gateway-address 10.0.0.1:443 --release 5.8.1 --release-manifest-sha256 m' \
  "$(root_calls 5.8.1 node - '' '' --control-plane-gateway-address 10.0.0.1:443)"
check_equal 'node: a comma-separated list of control-plane addresses reaches the node unchanged' \
  'onprem-ai-node install --control-plane-gateway-address 10.0.0.5,10.0.0.6:8443,[fd00::10] --release 5.8.1 --release-manifest-sha256 m' \
  "$(root_calls 5.8.1 node - '' '' --control-plane-gateway-address '10.0.0.5,10.0.0.6:8443,[fd00::10]')"
check_equal 'node: a mirror reaches the node as its option' \
  'onprem-ai-node install --software-release-url https://mirror.example.test --release 5.8.1 --release-manifest-sha256 m' \
  "$(MIRROR=https://mirror.example.test root_calls 5.8.1 node - '' '')"
check_equal '5.8.x control-plane: the certificate files reach the control plane'"'"'s program' \
  'onprem-ai-ctl install --release 5.8.1 --release-manifest-sha256 m --software-release-url u --tls-certificate-file /c.pem --tls-private-key-file /k.pem' \
  "$(CTL_FLAGS=' --tls-certificate-file /c.pem --tls-private-key-file /k.pem' root_calls 5.8.1 control-plane "$ctl_sha" '' '')"
check_equal '5.8.x control-plane: the proxy flags reach the control plane'"'"'s program too' \
  'onprem-ai-ctl install --release 5.8.1 --release-manifest-sha256 m --software-release-url u --outbound-proxy-url http://10.0.0.9:3128 --outbound-proxy-exceptions 10.0.0.1' \
  "$(CTL_FLAGS=' --outbound-proxy-url http://10.0.0.9:3128 --outbound-proxy-exceptions 10.0.0.1' root_calls 5.8.1 control-plane "$ctl_sha" '' '')"
check_equal '5.8.x control-plane: the control plane alone' \
  'onprem-ai-ctl install --release 5.8.1 --release-manifest-sha256 m --software-release-url u' "$(root_calls 5.8.1 control-plane "$ctl_sha" '' '')"
check_equal '5.8.x control-plane: the settings named as variables reach the control plane'"'"'s program as its environment' \
  'onprem-ai-ctl install --release 5.8.1 --release-manifest-sha256 m --software-release-url u with INFERENCE_PORT=8443 LOGIN_METHODS=oidc with spaces' \
  "$(SETTINGS=$(printf '%s\n' 'INFERENCE_PORT=8443' 'LOGIN_METHODS=oidc with spaces') root_calls 5.8.1 control-plane "$ctl_sha" '' '')"
# A release from 5.9.0 on: the control plane program gets no release and no
# setting as an option. It installs itself, and its settings are its
# environment. The node's hand-over is the same as for every release.
check_equal '5.9.0 control-plane: no release and no setting option, only the manifest digest' \
  'onprem-ai-ctl install --release-manifest-sha256 m' "$(root_calls 5.9.0 control-plane "$ctl_sha" '' '')"
check_equal '5.9.0 control-plane: the addresses are settings in the environment, never options' \
  'onprem-ai-ctl install --release-manifest-sha256 m with INFERENCE_PORT=8443 LOGIN_METHODS=oidc with spaces HTTPS_PROXY=http://10.0.0.9:3128' \
  "$(SETTINGS=$(printf '%s\n' 'INFERENCE_PORT=8443' 'LOGIN_METHODS=oidc with spaces' 'HTTPS_PROXY=http://10.0.0.9:3128') root_calls 5.9.0 control-plane "$ctl_sha" '[fd00::5]:8443' :9443)"
check_equal '5.9.0 control-plane: the container engine is the one option that stays' \
  'onprem-ai-ctl install --release-manifest-sha256 m --container-engine podman' \
  "$(CTL_FLAGS='--container-engine podman' root_calls 5.9.0 control-plane "$ctl_sha" '' '')"
check_equal '5.9.0 both: the control plane installs itself, the node is called as for every release' \
  "$(printf '%s\n' 'onprem-ai-ctl install --release-manifest-sha256 m with INFERENCE_PORT=8443' 'onprem-ai-ctl join-token with INFERENCE_PORT=8443' \
    'onprem-ai-node install --if-installed restart --release 5.9.0 --release-manifest-sha256 m --control-plane-gateway-address [fd00::5]:8443 --join-token-file F with INFERENCE_PORT=8443')" \
  "$(SETTINGS='INFERENCE_PORT=8443' root_calls 5.9.0 both "$ctl_sha" '[fd00::5]:8443' '' --if-installed restart)"
# A release from 5.10.9 on: the control plane's program takes this script's
# options as they are, and the node of this machine connects to the port the
# control plane beside it has, which the program names.
CONFIG_SHOWN="$TEST_WORK/config-shown.json"; export CONFIG_SHOWN
cat >"$CONFIG_SHOWN" <<'SHOWN'
{
  "settings": [
    {
      "name": "ADMIN_HTTPS_PORT",
      "value": "3443"
    },
    {
      "name": "API_HTTPS_PORT",
      "value": "443",
      "source": "default"
    },
    {
      "name": "NODE_CONNECT_HTTPS_PORT",
      "value": "8443",
      "source": "config-file"
    }
  ]
}
SHOWN
check_equal '5.10.9 control-plane: the options reach the program as they are, the variables as its environment' \
  'onprem-ai-ctl install --release-manifest-sha256 m --api-address ai.example.com --api-https-port 8443 with LOGIN_METHODS=oidc' \
  "$(CTL_FLAGS=' --api-address ai.example.com --api-https-port 8443' SETTINGS='LOGIN_METHODS=oidc' root_calls 5.10.9 control-plane "$ctl_sha" '' '' | sed 's/ m  / m /; s/8443 LOGIN/8443 with LOGIN/')"
check_equal '5.10.9 both: the node connects to the control plane beside it, on its port for inference nodes' \
  "$(printf '%s\n' 'onprem-ai-ctl install --release-manifest-sha256 m --node-connect-https-port 8443' 'onprem-ai-ctl join-token' \
    'onprem-ai-node install --if-installed restart --release 5.10.9 --release-manifest-sha256 m --control-plane-addresses 127.0.0.1:8443 --join-token-file F')" \
  "$(CTL_FLAGS=' --node-connect-https-port 8443' root_calls 5.10.9 both "$ctl_sha" '' '' --if-installed restart)"
# A certificate of your own names no loopback address: the node of this machine then
# connects to the address the certificate must name.
config_shown() { # NAME=VALUE...: what onprem-ai-ctl config show --json prints; no value is null
  printf '{\n  "settings": [\n' >"$TEST_WORK/config-own.json"
  for setting in "$@" NODE_CONNECT_HTTPS_PORT=8443; do
    case "$setting" in *=) shown_value=null ;; *) shown_value="\"${setting#*=}\"" ;; esac
    printf '    {\n      "name": "%s",\n      "value": %s,\n      "source": "config-file"\n    },\n' "${setting%%=*}" "$shown_value" >>"$TEST_WORK/config-own.json"
  done
}
node_address_with() { config_shown "$@"; CONFIG_SHOWN="$TEST_WORK/config-own.json" root_calls 5.10.9 both "$ctl_sha" '' '' | sed -n 's/.*--control-plane-addresses \([^ ]*\).*/\1/p'; }
check_equal 'an own certificate: the node connects to the address for inference nodes' 'nodes.example.com:8443' \
  "$(node_address_with API_ADDRESS=ai.example.com NODE_CONNECT_ADDRESS=nodes.example.com TLS_CERTIFICATE_FILE=/c.pem)"
check_equal 'an own certificate without one: the node connects to the API address' 'ai.example.com:8443' \
  "$(node_address_with API_ADDRESS=ai.example.com NODE_CONNECT_ADDRESS= TLS_CERTIFICATE_FILE=/c.pem)"
check_equal 'an own certificate and an IPv6 address: in brackets' '[fd00::5]:8443' \
  "$(node_address_with API_ADDRESS=fd00::5 NODE_CONNECT_ADDRESS= TLS_CERTIFICATE_FILE=/c.pem)"
check_equal 'an own certificate and no address: the loopback address, whose check says why it does not fit' '127.0.0.1:8443' \
  "$(node_address_with API_ADDRESS= NODE_CONNECT_ADDRESS= TLS_CERTIFICATE_FILE=/c.pem)"
check_equal 'the built-in certificate names the loopback address: no way over a router or a DNS name' '127.0.0.1:8443' \
  "$(node_address_with API_ADDRESS=ai.example.com NODE_CONNECT_ADDRESS=nodes.example.com TLS_CERTIFICATE_FILE=)"
check_equal 'settings that changed after the check are refused, and no program runs' 'exit 1' \
  "$(SETTINGS_SHA=0000 SETTINGS='LD_PRELOAD=/x' root_calls 5.10.9 control-plane "$ctl_sha" '' '')"
check_equal '5.10.9 both: without the port the node is not installed' \
  "$(printf '%s\n' 'exit 1' 'onprem-ai-ctl install --release-manifest-sha256 m' 'onprem-ai-ctl join-token')" \
  "$(CONFIG_SHOWN=/dev/null root_calls 5.10.9 both "$ctl_sha" '' '')"
check_equal '5.10.9 node: the addresses of the control plane reach the node unchanged' \
  'onprem-ai-node install --control-plane-addresses 10.0.0.5,10.0.0.6:8443,[fd00::10] --release 5.10.9 --release-manifest-sha256 m' \
  "$(root_calls 5.10.9 node - '' '' --control-plane-addresses '10.0.0.5,10.0.0.6:8443,[fd00::10]')"
# The outbound proxy: every program gets its variables, as the caller spelled
# them. A new node of a release before 5.10.9 saves the proxy only from its
# options, so it gets those too; an installed one keeps the proxy it saved.
proxy_settings=$(printf '%s\n' 'https_proxy=http://10.0.0.9:3128' 'NO_PROXY=10.0.0.0/8, .corp.example')
check_equal 'the proxy variables reach the node, and no option' \
  'onprem-ai-node install --release 5.10.9 --release-manifest-sha256 m https_proxy=http://10.0.0.9:3128 NO_PROXY=10.0.0.0/8, .corp.example' \
  "$(SETTINGS=$proxy_settings root_calls 5.10.9 node - '' '')"
check_equal 'a new node of 5.10.8 gets the proxy as options too' \
  'onprem-ai-node install --outbound-proxy-url http://10.0.0.9:3128 --outbound-proxy-exceptions 10.0.0.0/8, .corp.example --release 5.10.8 --release-manifest-sha256 m https_proxy=http://10.0.0.9:3128 NO_PROXY=10.0.0.0/8, .corp.example' \
  "$(SETTINGS=$proxy_settings root_calls 5.10.8 node - '' '')"
mkdir -p "$TEST_WORK/etc-onprem-ai/inference-node"; : >"$TEST_WORK/etc-onprem-ai/inference-node/config.env"
check_equal 'an installed node of 5.10.8 keeps its saved proxy: no options' \
  'onprem-ai-node install --release 5.10.8 --release-manifest-sha256 m https_proxy=http://10.0.0.9:3128 NO_PROXY=10.0.0.0/8, .corp.example' \
  "$(SETTINGS=$proxy_settings root_calls 5.10.8 node - '' '')"
rm -r "$TEST_WORK/etc-onprem-ai"
for release in 5.6.0 5.7.10 5.8.2; do
  check_succeeds "a new control plane of $release takes the proxy as options" new_control_plane_takes_the_proxy_as_options "$release"
done
for release in 5.5.9 5.9.0 5.10.9 6.6.0; do
  check_fails "a new control plane of $release takes no proxy option" new_control_plane_takes_the_proxy_as_options "$release"
done
for release in 4.5.0 5.10.9 5.10.9-rc.1 5.10.10 5.11.0 6.1.0; do
  check_fails "a node of $release takes no proxy option" new_node_takes_the_proxy_as_options "$release"
done
# The lines the root steps get, run as install.sh runs them: each proxy
# variable that has a value, as it was spelled.
proxy_lines="$TEST_WORK/proxy-lines.sh"
sed -n '/^PROXY_VARIABLES=/,/^done$/p' "$INSTALL_SH" >"$proxy_lines"
grep -q 'all_proxy' "$proxy_lines" || { printf 'Error: the proxy variables were not found in install.sh.\n' >&2; exit 1; }
check_equal 'every proxy variable with a value becomes a line, as it was spelled' \
  "$(printf '%s\n' 'HTTPS_PROXY=http://10.0.0.9:3128' 'https_proxy=http://10.0.0.9:3128/' 'no_proxy=a, b')" \
  "$(env -i PATH="$PATH" HTTPS_PROXY=http://10.0.0.9:3128 HTTP_PROXY='' https_proxy=http://10.0.0.9:3128/ no_proxy='a, b' \
    sh -c ". '$proxy_lines'; printf '%s' \"\$PROXY_VARIABLES\"")"
check_equal 'a release candidate of 5.9.0 is called as 5.9.0 is' \
  'onprem-ai-ctl install --release-manifest-sha256 m' "$(root_calls 5.9.0-rc.1 control-plane "$ctl_sha" '' '')"
# The unprivileged part hands a 5.9.0 program only the container engine as an
# option, and every setting option of this script as a hand-over variable.
# shellcheck disable=SC2016 # the needles are install.sh's literal text
check_file_contains 'for a 5.9.0 program only the container engine stays an option' "$INSTALL_SH" 'CTL_HANDOVER=settings CTL_FLAGS=${CONTAINER_ENGINE:+--container-engine $CONTAINER_ENGINE}'
for option in SOFTWARE_RELEASE_URL TLS_CERTIFICATE_FILE TLS_PRIVATE_KEY_FILE CONTROL_PLANE_GATEWAY_ADDRESS CONTROL_PLANE_ADMIN_ADDRESS; do
  check_file_contains "the option is handed over to the program as INSTALL_SCRIPT_OPTION_$option" "$INSTALL_SH" "INSTALL_SCRIPT_OPTION_$option="
done
# sudo writes the arguments of its command into the machine's log, so nothing that can
# hold a password is one: neither a proxy variable nor the options and settings.
# shellcheck disable=SC2016 # the needles are install.sh's literal text
for secret in SOFTWARE_RELEASE_URL MIRROR PROXY_VARIABLES CTL_FLAGS '{SETTINGS}' 'SETTINGS"' HTTPS_PROXY https_proxy; do
  check_equal "sudo's command holds no \$$secret" '' "$(sed -n '/^\$SUDO sh -c /p' "$INSTALL_SH" | grep -F "\$$secret")"
done
# Every option this script passes on is one that this release's program takes.
for option in api-address api-https-port api-tls-mode api-http-port node-connect-address node-connect-https-port admin-address admin-https-port tls-certificate-file tls-private-key-file software-release-url; do
  check_file_contains "the script takes --$option" "$INSTALL_SH" "--$option"
  check_file_contains "the control plane's program takes --$option" "$REPO_ROOT/planes/control/ctl/cmd/onprem-ai-ctl/install.go" "{\"$option\", "
done
check_file_contains "the inference node's program takes --control-plane-addresses" "$REPO_ROOT/planes/inference/lifecycle-manager/cmd/onprem-ai-node/cli_install.go" '"control-plane-addresses"'
# The hand-over itself, run as install.sh runs it, with a program that prints
# what it was given: each option of the script arrives under its own name, and
# the proxy variables arrive as the caller set them.
handover="$TEST_WORK/handover.sh"
sed -n '/^    CTL_HANDOVER=settings CTL_FLAGS=/,/ || exit 1$/p' "$INSTALL_SH" >"$handover"
[ -s "$handover" ] || { printf 'Error: the hand-over of the settings was not found in install.sh.\n' >&2; exit 1; }
mkdir -p "$TEST_WORK/handover-work"
# shellcheck disable=SC2016 # the program's own text
printf '#!/bin/sh\nprintf "%%s\\n" "$*"; env | grep -e "^INSTALL_SCRIPT_OPTION_" -e "^DISTRIBUTION_BASE_URL=" -e "^HTTPS_PROXY=" -e "^NO_PROXY=" | sort\n' >"$TEST_WORK/handover-work/onprem-ai-ctl"
chmod 0755 "$TEST_WORK/handover-work/onprem-ai-ctl"
handed_over=$(
  # Read by the sourced hand-over.
  # shellcheck disable=SC2034
  WORKDIR="$TEST_WORK/handover-work" HTTPS_PROXY=http://caller:3128 NO_PROXY='' \
    SOFTWARE_RELEASE_URL_OPTION=https://mirror.example.test MIRROR_VARIABLE=https://mirror.example.test \
    TLS_CERTIFICATE_OPTION=/c.pem TLS_PRIVATE_KEY_OPTION=/k.pem GATEWAY_ADDRESS='[fd00::5]:8443' GATEWAY_ADMIN_ADDRESS=:9443 CONTAINER_ENGINE=podman
  export HTTPS_PROXY NO_PROXY
  # shellcheck disable=SC1090
  . "$handover"
  printf '%s\n%s\n%s\n' "$SETTINGS" "handover=$CTL_HANDOVER" "flags=$CTL_FLAGS"
)
check_equal 'the hand-over gives the program each option under its name and the caller'"'"'s own proxy variables' \
  "$(printf '%s\n' 'install --print-settings-from-environment' 'DISTRIBUTION_BASE_URL=https://mirror.example.test' 'HTTPS_PROXY=http://caller:3128' \
    'INSTALL_SCRIPT_OPTION_CONTROL_PLANE_ADMIN_ADDRESS=:9443' 'INSTALL_SCRIPT_OPTION_CONTROL_PLANE_GATEWAY_ADDRESS=[fd00::5]:8443' \
    'INSTALL_SCRIPT_OPTION_SOFTWARE_RELEASE_URL=https://mirror.example.test' 'INSTALL_SCRIPT_OPTION_TLS_CERTIFICATE_FILE=/c.pem' \
    'INSTALL_SCRIPT_OPTION_TLS_PRIVATE_KEY_FILE=/k.pem' 'NO_PROXY=' 'handover=settings' 'flags=--container-engine podman')" \
  "$handed_over"
# shellcheck disable=SC2016
check_file_contains 'the control plane gets the software release URL as an option only when it was given as one' "$INSTALL_SH" '${SOFTWARE_RELEASE_URL_OPTION:+ --software-release-url $SOFTWARE_RELEASE_URL_OPTION}'
# shellcheck disable=SC2016
check_file_contains 'a refusal of the program stops the script before root' "$INSTALL_SH" '"$WORKDIR/onprem-ai-ctl" install --print-settings-from-environment) || exit 1'
check_equal 'uninstall: the node removes itself with its flags' \
  'onprem-ai-node uninstall --remove-data --yes' "$(root_calls 5.8.1 uninstall - '' '' --remove-data --yes)"
printf 'tampered\n' >"$programs/onprem-ai-node"
check_equal 'a program changed after it was verified runs nothing' 'exit 1' "$(root_calls 5.8.1 node - '' '')"
tls_refusal=$(sh "$INSTALL_SH" node --tls-certificate-file /c.pem 2>&1 || true)
case "$tls_refusal" in
  *"the control plane's"*) pass ;;
  *) record_failure "install.sh node --tls-certificate-file must be refused naming the control plane, got [$tls_refusal]" ;;
esac
# Piped, as operators run it (curl ... | sh): the usage reaches the end of the
# script under every sh this machine has, so no line needs bash.
for piped_shell in sh dash bash; do
  command -v "$piped_shell" >/dev/null 2>&1 || continue
  for help_flag in --help -h; do
    piped=$("$piped_shell" -s -- "$help_flag" <"$INSTALL_SH" 2>&1 || true)
    case "$piped" in
      *'Usage: install.sh'*) pass ;;
      *) record_failure "install.sh piped into $piped_shell must print its usage for $help_flag, got [$piped]" ;;
    esac
  done
done
# shellcheck disable=SC2016 # the needle is install.sh's literal text
check_file_contains '-y is --yes, passed on in the spelling every release knows' "$INSTALL_SH" '-y|--yes) UNINSTALL_FLAGS="$UNINSTALL_FLAGS --yes"; PASSTHROUGH="$PASSTHROUGH --yes"; shift ;;'
# shellcheck disable=SC2016 # the needles are install.sh's literal text
check_file_contains 'the root steps run as root once, with the programs just verified' "$INSTALL_SH" '$SUDO sh -c "$ROOT_STEPS" install.sh'
check_file_lacks 'no sudo -E: the proxy and the settings reach the root steps in their file' "$INSTALL_SH" 'sudo -E'
check_file_lacks 'nothing up front demands root' "$INSTALL_SH" 'must run as root'
# shellcheck disable=SC2016
check_file_contains 'without a terminal, sudo never waits for a password' "$INSTALL_SH" 'elif sudo -n true 2>/dev/null; then SUDO="sudo -n"'
# shellcheck disable=SC2016
check_file_contains 'already root: no sudo' "$INSTALL_SH" 'if [ "$(id -u)" -ne 0 ]; then'

printf '==> Flags of one program are refused for the other, naming the mode\n'
refusal_of() { sh "$INSTALL_SH" "$@" 2>&1 || true; }
# A release's own copy of the script, its release written in the way the publish
# workflow writes it (get.onprem.ai/<namespace>/v<release>).
release_copy() {
  sed "s/^RELEASE= # .*/RELEASE=$1/" "$INSTALL_SH" >"$TEST_WORK/install-$1.sh"
  grep -qx "RELEASE=$1" "$TEST_WORK/install-$1.sh" || record_failure "install.sh has no 'RELEASE= # ...' line to write $1 into"
  printf '%s' "$TEST_WORK/install-$1.sh"
}
for option in --control-plane-admin-address --api-address --api-https-port --api-tls-mode --api-http-port --node-connect-address --node-connect-https-port --admin-address --admin-https-port; do
  for mode in node uninstall; do
    case "$(refusal_of "$mode" "$option" 3443)" in
      *"$option is the control plane's: use install.sh control-plane"*) pass ;;
      *) record_failure "install.sh $mode $option must be refused naming the mode, got [$(refusal_of "$mode" "$option" 3443)]" ;;
    esac
  done
done
for mode in control-plane --yes; do
  case "$(refusal_of "$mode" --control-plane-addresses 10.0.0.5)" in
    *"--control-plane-addresses is the inference node's: use install.sh node"*) pass ;;
    *) record_failure "install.sh $mode --control-plane-addresses must be refused naming the mode" ;;
  esac
done
case "$(refusal_of control-plane --if-installed restart)" in
  *"is the inference node's: use install.sh node"*) pass ;;
  *) record_failure "install.sh control-plane --if-installed must be refused naming the mode" ;;
esac
case "$(refusal_of node --if-installed update)" in
  *"--if-installed update is removed: an inference node is updated only from its control plane"*) pass ;;
  *) record_failure "install.sh node --if-installed update must be refused: a node is updated only from its control plane, got [$(refusal_of node --if-installed update)]" ;;
esac
case "$(refusal_of --join-token t --control-plane-root-certificate-sha256 c)" in
  *'use install.sh node'*) pass ;;
  *) record_failure "a join token without the node word must be refused naming the mode" ;;
esac
check_fails 'an address without its value is a usage error' sh "$INSTALL_SH" control-plane --api-address
# The addresses of releases before 5.10.9 have their own options, which the command
# of such a control plane shows. Each release takes its own ones only. A release
# server that nothing listens on: what is not refused fails at the first download.
release_options() { release=$1; shift; SOFTWARE_RELEASE_URL=http://127.0.0.1:9 sh "$(release_copy "$release")" "$@" 2>&1 || true; }
for refused in \
  '5.10.9 node --control-plane-gateway-address 10.0.0.5|--control-plane-gateway-address is renamed: use --control-plane-addresses.' \
  '5.10.9 control-plane --control-plane-gateway-address 10.0.0.5|--control-plane-gateway-address is renamed: use --api-address HOST, and --api-https-port PORT' \
  '6.0.0 control-plane --control-plane-admin-address :9443|--control-plane-admin-address is renamed: use --admin-address HOST, and --admin-https-port PORT' \
  '5.10.8 control-plane --api-address ai.example.com|--api-address is an option of release 5.10.9 and later, and this command installs 5.10.8' \
  '5.10.8 node --control-plane-addresses 10.0.0.5|For 5.10.8 use --control-plane-gateway-address HOST[:PORT]' \
  '5.10.8 node --control-plane-gateway-address 10.0.0.5|could not read the release manifest at http://127.0.0.1:9/' \
  '5.10.9 node --control-plane-addresses 10.0.0.5|could not read the release manifest at http://127.0.0.1:9/' \
  '5.9.2 control-plane --control-plane-gateway-address 10.0.0.5 --control-plane-admin-address :9443|could not read the release manifest'; do
  # shellcheck disable=SC2086 # the arguments are deliberately word-split
  answer=$(release_options ${refused%%|*})
  case "$answer" in
    *"${refused#*|}"*) pass ;;
    *) record_failure "install.sh of release ${refused%%|*} must answer [${refused#*|}], got [$answer]" ;;
  esac
done
# No option names a release: the address does, so a release's own copy installs
# that release only.
for release_option in '--release 5.11.0' '--release=5.11.0' '--version 5.11.0' '-v 5.11.0'; do
  # shellcheck disable=SC2086 # the option and its value are deliberately word-split
  set +e; answer=$(sh "$(release_copy 5.10.9)" node $release_option --control-plane-addresses 10.0.0.5 2>&1); status=$?; set -e
  case "$status:$answer" in
    "1:"*"${release_option%%[ =]*} is not an option: a release is named in the installer's address. Nothing was changed."*'https://get.onprem.ai/node/vX.Y.Z'*) pass ;;
    *) record_failure "install.sh $release_option must be refused naming the address, got status $status [$answer]" ;;
  esac
done
case "$(refusal_of control-plane --release 5.10.9)" in
  *'https://get.onprem.ai/control-plane/vX.Y.Z'*) pass ;;
  *) record_failure "the refusal of --release must name the control plane's address for install.sh control-plane" ;;
esac
case "$(refusal_of --release 5.10.9)" in
  *'https://get.onprem.ai/platform/vX.Y.Z'*) pass ;;
  *) record_failure "the refusal of --release must name the platform's address without a word" ;;
esac

printf '==> A mirror named as a variable\n'
for name in SOFTWARE_RELEASE_URL DISTRIBUTION_BASE_URL; do
  answer=$(env "$name=http://127.0.0.1:9" sh "$(release_copy 5.10.9)" node 2>&1 || true)
  case "$answer" in
    *'at http://127.0.0.1:9/v1/downloads/'*) pass ;;
    *) record_failure "the variable $name must name the server to download from, got [$answer]" ;;
  esac
  answer=$(env "$name=http://127.0.0.1:9" sh "$(release_copy 5.10.9)" node --software-release-url http://127.0.0.1:8 2>&1 || true)
  case "$answer" in
    *'name two servers'*) pass ;;
    *) record_failure "the variable $name and --software-release-url with two servers must be refused, got [$answer]" ;;
  esac
done
# What the script passes on to the node, for each way to name a mirror.
mirror_lines="$TEST_WORK/mirror-lines.sh"
sed -n -e '/^MIRROR_VARIABLE=/,/^SOFTWARE_RELEASE_URL=/p' -e '/^MIRROR=/p' "$INSTALL_SH" >"$mirror_lines"
check_equal 'a mirror named as a variable reaches the node as its option' https://mirror.example.test \
  "$(env -i PATH="$PATH" SOFTWARE_RELEASE_URL=https://mirror.example.test sh -c ". '$mirror_lines'; printf '%s' \"\$MIRROR\"")"
check_equal 'without a mirror the node gets no option for it' '' \
  "$(env -i PATH="$PATH" sh -c ". '$mirror_lines'; printf '%s' \"\$MIRROR\"")"

printf '==> Old flags are usage errors that name the new one, never aliases\n'
for renamed_pair in --base-url:--software-release-url \
  -cp:--control-plane-addresses --control-plane-address:--control-plane-addresses \
  --api-gateway-public-base-url:--api-address --ca-sha256:--control-plane-root-certificate-sha256 \
  --takeover:--if-installed --action:--if-installed; do
  old_flag=${renamed_pair%%:*}; new_flag=${renamed_pair#*:}
  set +e; old_output=$(sh "$INSTALL_SH" node "$old_flag" x 2>&1); old_status=$?; set -e
  case "$old_status:$old_output" in
    "2:"*"$old_flag is renamed: use $new_flag"*) pass ;;
    *) record_failure "install.sh node $old_flag must be a usage error naming $new_flag, got status $old_status [$old_output]" ;;
  esac
done
# The proxy is given only in its usual variables: each option that once gave it
# is refused with the variables' names, and a sign-in in its value is not shown.
for proxy_option in --outbound-proxy-url --outbound-proxy-exceptions --https-proxy --no-proxy --outbound-proxy-url=http://u:___probe___SECRET@10.0.0.9:3128; do
  set +e; old_output=$(sh "$INSTALL_SH" node "$proxy_option" http://u:___probe___SECRET@10.0.0.9:3128 2>&1); old_status=$?; set -e
  case "$old_status:$old_output" in
    *SECRET*) record_failure "the refusal of ${proxy_option%%=*} must not show the sign-in" ;;
    "2:"*"${proxy_option%%=*} is not an option any more"*'export HTTPS_PROXY=http://HOST:PORT NO_PROXY='*) pass ;;
    *) record_failure "install.sh node ${proxy_option%%=*} must be a usage error naming the variables, got status $old_status [$old_output]" ;;
  esac
done
# Without a release, a node's command would install the newest 5.7.x, which knows no
# --control-plane-addresses: the refusal says what is missing, before any download.
set +e; no_release_output=$(SOFTWARE_RELEASE_URL=http://127.0.0.1:9 sh "$INSTALL_SH" node --control-plane-addresses 10.0.0.5 2>&1); no_release_status=$?; set -e
case "$no_release_status:$no_release_output" in
  "1:"*'--control-plane-addresses needs the release of your control plane'*'https://get.onprem.ai/node/vX.Y.Z'*) pass ;;
  *) record_failure "a node's command without a release must say so, got status $no_release_status [$no_release_output]" ;;
esac
check_file_lacks 'the script does not turn an address into settings itself: the program does' "$INSTALL_SH" 'API_GATEWAY_PUBLIC_BASE_URL'
check_file_lacks 'the script exports no address of its own making' "$INSTALL_SH" 'export CONTROL_PLANE_ADDRESS'

printf '==> The uninstall word\n'
# shellcheck disable=SC2016 # the needles are install.sh's literal text
check_file_contains 'uninstall is a mode word' "$INSTALL_SH" 'uninstall) MODE=uninstall; shift ;;'
check_file_contains 'the uninstall runs the installed release when one is active' "$INSTALL_SH" '/opt/onprem-ai/inference-node/current'
# The flag parser and the refusal run unprivileged: they come before the
# root check, so a bad combination fails without sudo.
uninstall_refusal=$(sh "$INSTALL_SH" uninstall --if-installed reset 2>&1 || true)
case "$uninstall_refusal" in
  *'uninstall takes only'*) pass ;;
  *) record_failure "install.sh uninstall --if-installed must be refused naming the uninstall's flags, got [$uninstall_refusal]" ;;
esac
check_fails 'an uninstall flag without the uninstall word is a usage error' sh "$INSTALL_SH" --remove-data
check_fails 'the retired uninstall flags are a usage error' sh "$INSTALL_SH" uninstall --keep-data

printf '==> The join token\n'
# shellcheck disable=SC2016 # the needles are install.sh's literal text
check_file_contains 'the join token reaches the binary in a file, never as an argument' "$INSTALL_SH" 'PASSTHROUGH="$PASSTHROUGH --join-token-file $WORKDIR/join-token"'
# shellcheck disable=SC2016
check_file_contains 'the join token file is written under umask 077' "$INSTALL_SH" '( umask 077; printf'
# shellcheck disable=SC2016
check_file_contains 'the join token of both is made under umask 077 too, in the root directory' "$INSTALL_SH" '( umask 077; "$CTL" join-token >"$ROOT_DIR/join-token"'
check_file_lacks 'the join token is never passed as --join-token to the binary' "$INSTALL_SH" 'PASSTHROUGH --join-token $'
check_file_lacks 'the header never prints the raw arguments' "$INSTALL_SH" 'ARGUMENTS=$*'
check_equal 'the header redacts a space-separated join token' \
  'node --control-plane-addresses 10.0.0.1 --join-token <join token> --control-plane-root-certificate-sha256 ab' \
  "$(redacted_arguments node --control-plane-addresses 10.0.0.1 --join-token ___probe___SECRET --control-plane-root-certificate-sha256 ab)"
check_equal 'the header redacts an equals-joined join token' \
  'node --join-token <join token>' "$(redacted_arguments node --join-token=___probe___SECRET)"
check_equal 'the header keeps every other argument' \
  'node --control-plane-addresses 10.0.0.1 --if-installed reinstall' "$(redacted_arguments node --control-plane-addresses 10.0.0.1 --if-installed reinstall)"
check_file_contains 'the usage names the proxy variables' "$INSTALL_SH" 'export HTTPS_PROXY=http://proxy:3128 NO_PROXY='
join_half=$(sh "$INSTALL_SH" node --join-token abc 2>&1 || true)
case "$join_half" in
  *'come together'*) pass ;;
  *) record_failure "a join token without its fingerprint must be refused, got [$join_half]" ;;
esac
join_uninstall=$(sh "$INSTALL_SH" uninstall --join-token abc --control-plane-root-certificate-sha256 def 2>&1 || true)
case "$join_uninstall" in
  *'takes no join token'*) pass ;;
  *) record_failure "uninstall with a join token must be refused, got [$join_uninstall]" ;;
esac

printf '%d checks, %d failures\n' "$pass_count" "$fail_count"
[ "$fail_count" -eq 0 ] ||
  { printf 'Error: %d of %d checks failed; the installer change is not ready.\n' "$fail_count" "$pass_count" >&2; exit 1; }
printf 'All checks passed.\n'
