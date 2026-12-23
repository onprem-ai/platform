#!/usr/bin/env bash
# The release notes of one release, rendered from git and never
# hand-maintained (docs/architecture/release-and-distribution.md).
#
# Usage:
#   release-notes.sh render --heading TAG --identity LINE --to REV --output FILE
#                           [--from REV] [--operator-notes FILE]
#   release-notes.sh verify NOTES_FILE TO [FROM]
#   release-notes.sh tag-body TAG
#   release-notes.sh candidate-body VERSION
#   release-notes.sh previous-stable STABLE_TAG
#   release-notes.sh check-operator-notes FILE
#
# The publish workflow writes platform/releases/<release>/notes.md with
# `render` at both publication points: a candidate's notes when its tag is
# pushed (the range starts at the previous tag of any kind), and the stable
# notes at promotion, rendered over the whole release (the range starts at
# the previous stable tag, so every candidate's commits land in the one
# stable record). release.sh uses `check-operator-notes` and
# `candidate-body` for the operator section it writes into a candidate tag.
#
# The notes carry two sections:
#   - The operator section: the body of the release tag's annotated message,
#     which release.sh writes from the release's notes file
#     (release/notes/X.Y.Z.md, added by release.sh --notes-file), where the
#     release's author says what breaks and what to do after upgrading, in
#     operator words. A release with
#     nothing to say to an operator has no operator section.
#   - The commit section: every commit in the range, grouped under the
#     commit table's nine types (DEVELOPMENT.md, Commit messages). A subject
#     that is not an index line (a merge commit, a subject older than the
#     convention) is listed under "Other commits", never dropped.
# Each commit line ends in the commit's 12-character hash, and `render`
# refuses to write notes unless every commit in the range appears in them
# exactly once: notes that silently drop a commit would lie about the
# release. `verify` runs the same check over an existing notes file.
set -Eeuo pipefail

HASH_LENGTH=12
COMMIT_TYPES=(feat fix perf refactor docs test ci style chore)
COMMIT_TYPE_HEADINGS=(Features Fixes Performance Refactoring Documentation Tests "Continuous integration" Style Chores)
INDEX_LINE_PATTERN='^(feat|fix|perf|refactor|docs|test|ci|style|chore)(\(([a-z0-9-]+)\))?: (.+)$'
STABLE_TAG_PATTERN='^v[0-9]+\.[0-9]+\.[0-9]+$'

fail() {
  printf 'Error: %s\n' "$*" >&2
  exit 1
}

usage() {
  sed -n '5,11p' "$0" | sed 's/^# \{0,1\}//' >&2
  exit 2
}

require_commit() {
  local role="$1" revision="$2"
  git rev-parse --verify --quiet "$revision^{commit}" >/dev/null ||
    fail "the $role revision '$revision' does not name a commit in this clone; a release notes range needs full history (a shallow checkout lacks it: check out with fetch-depth 0) and the release tags fetched."
}

commit_range() {
  local from="$1" to="$2"
  if [[ -n "$from" ]]; then
    printf '%s..%s' "$from" "$to"
  else
    printf '%s' "$to"
  fi
}

plural_commits() {
  if [[ "$1" -eq 1 ]]; then
    printf '1 commit'
  else
    printf '%d commits' "$1"
  fi
}

# The totality check: every commit in the range appears in the notes exactly
# once, and the notes name no commit outside it.
verify_notes() {
  local notes_file="$1" from="$2" to="$3"
  [[ -f "$notes_file" ]] || fail "the notes file $notes_file does not exist."
  require_commit "range end" "$to"
  if [[ -n "$from" ]]; then require_commit "range start" "$from"; fi

  local range expected rendered missing unexpected duplicated
  range="$(commit_range "$from" "$to")"
  expected="$(git rev-list "$range" | cut -c1-"$HASH_LENGTH" | LC_ALL=C sort)"
  rendered="$({ grep -oE '\(`[0-9a-f]{'"$HASH_LENGTH"'}`\)$' "$notes_file" || true; } | tr -d '()`' | LC_ALL=C sort)"
  missing="$(LC_ALL=C comm -23 <(printf '%s\n' "$expected" | sed '/^$/d' | uniq) <(printf '%s\n' "$rendered" | sed '/^$/d' | uniq))"
  unexpected="$(LC_ALL=C comm -13 <(printf '%s\n' "$expected" | sed '/^$/d' | uniq) <(printf '%s\n' "$rendered" | sed '/^$/d' | uniq))"
  duplicated="$(printf '%s\n' "$rendered" | sed '/^$/d' | uniq -d)"

  if [[ -n "$missing" || -n "$unexpected" || -n "$duplicated" ]]; then
    {
      printf 'Error: the release notes in %s are not total over %s:\n' "$notes_file" "$range"
      if [[ -n "$missing" ]]; then
        printf '  missing (in the range, absent from the notes):\n'
        while IFS= read -r short; do
          printf '    %s %s\n' "$short" "$(git log -1 --format=%s "$short")"
        done <<<"$missing"
      fi
      if [[ -n "$unexpected" ]]; then
        printf '  unexpected (in the notes, outside the range):\n'
        printf '%s\n' "$unexpected" | sed 's/^/    /'
      fi
      if [[ -n "$duplicated" ]]; then
        printf '  listed more than once:\n'
        printf '%s\n' "$duplicated" | sed 's/^/    /'
      fi
    } >&2
    exit 1
  fi
}

render() {
  local heading="" identity="" from="" to="" output="" operator_notes=""
  while (($#)); do
    (($# >= 2)) || fail "render: $1 needs a value."
    case "$1" in
      --heading) heading="$2" ;;
      --identity) identity="$2" ;;
      --from) from="$2" ;;
      --to) to="$2" ;;
      --output) output="$2" ;;
      --operator-notes) operator_notes="$2" ;;
      *) fail "render: unknown argument '$1'; see the usage at the top of $0." ;;
    esac
    shift 2
  done
  [[ -n "$heading" && -n "$identity" && -n "$to" && -n "$output" ]] ||
    fail "render needs --heading, --identity, --to, and --output."
  require_commit "range end" "$to"
  if [[ -n "$from" ]]; then require_commit "range start" "$from"; fi
  if [[ -n "$operator_notes" && ! -f "$operator_notes" ]]; then
    fail "the operator notes file $operator_notes does not exist."
  fi

  local range count=0 other="" hash subject short line type_index
  local -a sections=()
  for type_index in "${!COMMIT_TYPES[@]}"; do sections[type_index]=""; done
  range="$(commit_range "$from" "$to")"
  while IFS=$'\t' read -r hash subject; do
    count=$((count + 1))
    short="${hash:0:HASH_LENGTH}"
    if [[ "$subject" =~ $INDEX_LINE_PATTERN ]]; then
      local commit_type="${BASH_REMATCH[1]}" scope="${BASH_REMATCH[3]}" summary="${BASH_REMATCH[4]}"
      if [[ -n "$scope" ]]; then
        line="- $scope: $summary (\`$short\`)"
      else
        line="- $summary (\`$short\`)"
      fi
      for type_index in "${!COMMIT_TYPES[@]}"; do
        if [[ "${COMMIT_TYPES[type_index]}" == "$commit_type" ]]; then
          sections[type_index]+="$line"$'\n'
        fi
      done
    else
      other+="- $subject (\`$short\`)"$'\n'
    fi
  done < <(git log --format='%H%x09%s' "$range")

  local operator_body=""
  if [[ -n "$operator_notes" ]]; then
    operator_body="$(cat "$operator_notes")"
  fi

  local draft
  draft="$(mktemp "${output}.XXXXXX")"
  {
    printf '# %s\n\n%s\n' "$heading" "$identity"
    if [[ -n "${operator_body//[[:space:]]/}" ]]; then
      printf '\n## Operator notes\n\n%s\n' "$operator_body"
    fi
    printf '\n## Commits\n\n'
    if [[ -n "$from" ]]; then
      printf '%s since %s.\n' "$(plural_commits "$count")" "$from"
    else
      printf '%s: the whole history up to this release.\n' "$(plural_commits "$count")"
    fi
    for type_index in "${!COMMIT_TYPES[@]}"; do
      if [[ -n "${sections[type_index]}" ]]; then
        printf '\n### %s\n\n%s' "${COMMIT_TYPE_HEADINGS[type_index]}" "${sections[type_index]}"
      fi
    done
    if [[ -n "$other" ]]; then
      printf '\n### Other commits\n\n%s' "$other"
    fi
  } >"$draft"

  if ! (verify_notes "$draft" "$from" "$to"); then
    rm -f "$draft"
    fail "the rendered notes were refused (the reason is above); nothing was written to $output."
  fi
  mv "$draft" "$output"
}

# The body of a release tag's annotated message: the operator section. A
# lightweight tag has no message of its own (git would quote the commit's),
# so it is refused rather than read as if it had one.
tag_body() {
  local tag="$1" object_type
  object_type="$(git cat-file -t "refs/tags/$tag" 2>/dev/null)" ||
    fail "the tag $tag does not exist in this clone; fetch it (git fetch origin refs/tags/$tag:refs/tags/$tag) and retry."
  [[ "$object_type" == "tag" ]] ||
    fail "the tag $tag is a lightweight tag with no message of its own; release tags are annotated (release.sh cut-release-candidate creates them with git tag -a), so this tag was not made by the release flow."
  git for-each-ref --format='%(contents:body)' "refs/tags/$tag" | sed -e :a -e '/^\n*$/{$d;N;ba' -e '}'
}

# The operator section a retried candidate inherits: the body of the highest
# existing candidate tag of VERSION, or nothing when none exists.
candidate_body() {
  local version="$1" latest
  [[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
    fail "candidate-body needs a bare X.Y.Z version (got '$version')."
  latest="$(git tag -l "v$version-rc.*" | { grep -E "^v${version//./\\.}-rc\.[0-9]+$" || true; } | sort -V | tail -n 1)"
  if [[ -n "$latest" ]]; then
    tag_body "$latest"
  fi
}

# The stable tag the stable notes' range starts at: the highest stable tag
# below STABLE_TAG, or nothing when STABLE_TAG is the first stable release.
previous_stable() {
  local stable_tag="$1"
  [[ "$stable_tag" =~ $STABLE_TAG_PATTERN ]] ||
    fail "previous-stable needs a stable vX.Y.Z tag (got '$stable_tag')."
  { git tag -l 'v*' | { grep -E "$STABLE_TAG_PATTERN" || true; }; printf '%s\n' "$stable_tag"; } |
    sort -Vu | awk -v stable="$stable_tag" '$0 == stable { print previous; exit } { previous = $0 }'
}

# The operator section is operator-readable text, so it follows the same
# words rule as every string the panel, the backend, and the inference node
# render: no em dash (U+2014).
check_operator_notes() {
  local notes_file="$1" offending
  [[ -f "$notes_file" && -r "$notes_file" ]] ||
    fail "the operator notes file $notes_file does not exist or is not readable."
  offending="$(LC_ALL=C grep -n "$(printf '\342\200\224')" "$notes_file" | cut -d: -f1 | paste -sd, - || true)"
  [[ -z "$offending" ]] ||
    fail "the operator notes in $notes_file contain an em dash on line(s) $offending; operator-readable text uses a comma, a colon, parentheses, or two sentences instead (the rule the panel, the backend, and the inference node enforce)."
}

(($# >= 1)) || usage
command="$1"
shift
case "$command" in
  render) render "$@" ;;
  verify)
    (($# == 2 || $# == 3)) || usage
    verify_notes "$1" "${3-}" "$2"
    ;;
  tag-body)
    (($# == 1)) || usage
    tag_body "$1"
    ;;
  candidate-body)
    (($# == 1)) || usage
    candidate_body "$1"
    ;;
  previous-stable)
    (($# == 1)) || usage
    previous_stable "$1"
    ;;
  check-operator-notes)
    (($# == 1)) || usage
    check_operator_notes "$1"
    ;;
  *) usage ;;
esac
