// The redaction engine itself: the secret-name rule and the text passes,
// applied in one fixed order so the same text always redacts to the same
// remaining detail.

package redaction

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// DefaultTextLimit caps a redacted text: 32,768 code points.
const DefaultTextLimit = 32_768

// ErrorMessageLimitBytes caps an ErrorDetail.Message: every message the
// node answers or reports is redacted and capped at 4 kB before it leaves
// the process.
const ErrorMessageLimitBytes = 4096

// DefaultDetailLineLimit caps a redacted detail line: 500 code points.
const DefaultDetailLineLimit = 500

// Redacted is what replaces a secret.
const Redacted = "[REDACTED]"

// truncationMargin is added to limit before the redaction passes run, so a
// secret whose keyword starts just before the eventual cut point still has
// enough trailing text present for the patterns below to recognise and replace
// it in full. The hard limit truncation is applied afterwards, once nothing
// unredacted remains near the cut.
const truncationMargin = 256

// secretTokenName and secretOtherNames are the name shapes whose value is a
// secret. A name is treated as secret-shaped only as a whole word or `_`/`-`
// delimited segment, never as a substring: `token` must not match inside
// `tokenizer`, `prompt_tokens`, or `TOKENIZERS_PARALLELISM`, which are routine
// diagnostic fields on an LLM platform, but must still match a bare `token`,
// `HF_TOKEN`, or `ACCESS_TOKEN`.
const secretTokenName = `(?:access|refresh|id|auth|api|bearer|session|csrf)?[_-]?token` //nolint:gosec // the constant is the redaction rule's pattern naming token-shaped keys, not a credential

const secretOtherNames = `join[_-]?token|password|passwd|secret|api[_-]?key|apikey|licen[cs]e[_-]?key|authorization|cookie|set-cookie|signature|credential(?:s)?|private[_-]?key` //nolint:gosec // the redaction rule's pattern naming secret-shaped keys, not a credential

// SecretNamePattern reports whether a key, environment-variable or
// query-parameter name is one whose value is a secret. `sig` is an
// exact-match exception: it is how S3-style signed URLs name the signature
// query parameter, and as a bare three-letter word it would otherwise be
// indistinguishable from ordinary prose if it were matched as a substring.
//
// Go's regexp has no lookarounds, so the whole-word boundary is expressed as
// a consumed boundary character (or the string edge) on each side. That
// spelling accepts exactly the names a lookaround assertion would, because
// the engine tries every start position.
var SecretNamePattern = regexp.MustCompile(
	`(?i)(?:^sig$|(?:^|[^A-Za-z0-9])(?:` + secretTokenName + `|` + secretOtherNames + `)(?:$|[^A-Za-z0-9]))`,
)

// `[ \t]+`, never `\s+`: a line that happens to end in the word "bearer" would
// otherwise let the token class start on the next line and replace its first
// word, which in a stack trace is a frame's filename or a local's name —
// non-secret detail an operator needs.
var bearerPattern = regexp.MustCompile(`(?i)(bearer[ \t]+)[A-Za-z0-9._~+/=-]+`)

// `Authorization: <scheme> <credential>` for any scheme (Basic, Digest, ...),
// not only Bearer. Runs after bearerPattern, which already narrows a bare
// "Bearer <token>" (with no "Authorization:" prefix) to just the token; this
// pattern only ever drops the second of the two space-separated words that
// follow the header, so a line bearerPattern already redacted is left
// unchanged the second time through. Horizontal whitespace only, for the same
// reason as bearerPattern: a header at the end of a line must not consume the
// next line's first word as though it were the credential.
var authorizationHeaderPattern = regexp.MustCompile(`(?i)(authorization)([ \t]*:[ \t]*)(\S+)[ \t]+\S+`)

// Both quantifiers are bounded (schemes and userinfo are never realistically
// longer than this) so a long run of text with no `://` or `@` at all cannot
// make the engine backtrack character-by-character across the whole input.
var urlUserinfoPattern = regexp.MustCompile(`(?i)(?P<scheme>[a-z][a-z0-9+.-]{0,20}://)(?:[^/\s@]{1,256}@)+`)

var httpURLPattern = regexp.MustCompile(`(?i)https?://[^\s"'<>]+`)

var pemBlockPattern = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]+-----.*?-----END [A-Z ]+-----`)

// huggingFaceTokenPattern is a Hugging Face access token wherever it stands,
// with no name or header beside it to give it away: `hf_` and the token's
// letters and digits. A token is 34 of them; 20 is the least taken for one,
// so a token cut short is still replaced, while the library's own names
// (`hf_hub_download`, `hf_transfer`, `hf_xet`) are kept: none has a run of
// 20 letters and digits after the prefix.
var huggingFaceTokenPattern = regexp.MustCompile(`\bhf_[A-Za-z0-9]{20,}`) //nolint:gosec // the redaction rule's pattern for a token's shape, not a credential

// quotedValue is a quoted assignment value. A quoted value may be missing its
// closing quote because a cap cut it — a message at 4 kB, a detail line at
// 500 — so the closing quote is optional and an unterminated value runs to the
// end of its line. It must not run past the line end: the next line is a
// different frame, and swallowing it would destroy non-secret detail.
//
// A bare value may be followed by a quoted one (`Settings(license_key='...')`
// is a bare `Settings(license_key=` and then a quoted string), so the value
// group takes both. Without that, the outer non-secret assignment consumed
// `license_key=` and left its value behind for nobody to match.
const quotedValue = `"[^"\n]*"?|'[^'\n]*'?`

// assignmentPattern is `NAME=value` in prose. The name is bounded to a
// realistic identifier length so a long run of non-matching text (no secret
// name, or no `=` at all) cannot make the engine backtrack
// character-by-character across the whole input. Whether a matched name is
// secret-shaped is decided separately, by SecretNamePattern — the same check
// RedactSensitiveMapping and RedactEnvironmentEntries use, so all three agree
// on what counts as a secret. A bare value ends at whitespace, a query-string
// separator, a comma or a quote, so surrounding sentence text and sibling
// `NAME=value` pairs joined by `&` survive. Only `=` is treated as the
// assignment operator: a colon is how `Authorization: Bearer <token>` is
// written, and that shape is handled by bearerPattern and
// authorizationHeaderPattern above — treating `:` as an assignment operator
// here would consume the word "Bearer" as if it were the secret value.
var assignmentPattern = regexp.MustCompile(
	`([A-Za-z0-9_.-]{1,80})(\s*=\s*)(` + quotedValue + `|[^\s&;,'"]+(?:` + quotedValue + `)?)`,
)

// joinTokenFlagPattern is the join command's token flag with its value,
// written `--join-token <token>` or `--join-token=<token>`: the
// space-separated spelling is not an assignment, so assignmentPattern alone
// would leave it in clear. `--join-token-file <path>` names a file, not the
// secret, and is kept.
var joinTokenFlagPattern = regexp.MustCompile(`(?i)(--join-token)([ \t]+|=)[^\s'"]+`) //nolint:gosec // the redaction rule's pattern, not a credential

var lineBreaksPattern = regexp.MustCompile(`[\r\n]+`)

// maxAssignmentNesting is how deep `name=value` nesting is followed. An object
// repr nests a few levels at most, and the bound keeps a pathological
// `a=b=c=...` input from recursing once per character.
const maxAssignmentNesting = 8

// RedactSensitiveText redacts every secret shape this plane knows and bounds
// the result to limit code points.
func RedactSensitiveText(text string, limit int) string {
	bounded := truncateRunes(text, limit+truncationMargin)
	redacted := pemBlockPattern.ReplaceAllString(bounded, Redacted+" PEM block")
	redacted = bearerPattern.ReplaceAllString(redacted, "${1}"+Redacted)
	redacted = authorizationHeaderPattern.ReplaceAllString(redacted, "${1}${2}${3} "+Redacted)
	redacted = httpURLPattern.ReplaceAllStringFunc(redacted, redactURLMatch)
	redacted = urlUserinfoPattern.ReplaceAllString(redacted, "${scheme}"+Redacted+"@")
	redacted = RedactHuggingFaceTokens(redacted)
	redacted = joinTokenFlagPattern.ReplaceAllString(redacted, "${1}${2}"+Redacted)
	redacted = redactAssignments(redacted, 0)
	if lengthInRunes(redacted) <= limit {
		return redacted
	}
	return truncateRunes(redacted, limit-3) + "..."
}

// RedactHuggingFaceTokens replaces every Hugging Face access token in text.
// RedactSensitiveText applies it with every other pass; it stands alone for
// the model weight downloader's error detail, which keeps its own bounds.
func RedactHuggingFaceTokens(text string) string {
	return huggingFaceTokenPattern.ReplaceAllString(text, Redacted)
}

// RedactSensitiveDetailLine is RedactSensitiveText on exactly one line.
//
// Docker runtime detection is collected with `grep "Docker runtime"`, so a
// detail spanning several lines — a proxy answering with HTML, a daemon error
// with an embedded body — would split the log record and silently truncate the
// evidence at the first newline. Line breaks are collapsed before the length
// cap, so one check outcome is always exactly one log line.
func RedactSensitiveDetailLine(text string, limit int) string {
	singleLine := strings.TrimSpace(
		lineBreaksPattern.ReplaceAllString(RedactSensitiveText(text, limit), " "),
	)
	if lengthInRunes(singleLine) <= limit {
		return singleLine
	}
	return truncateRunes(singleLine, limit-3) + "..."
}

// RedactSensitiveMapping replaces values under secret-named keys and redacts
// the remaining values in place.
func RedactSensitiveMapping(values map[string]string) map[string]string {
	redacted := make(map[string]string, len(values))
	for key, value := range values {
		if SecretNamePattern.MatchString(key) {
			redacted[key] = Redacted
		} else {
			redacted[key] = RedactSensitiveText(value, DefaultTextLimit)
		}
	}
	return redacted
}

// RedactEnvironmentEntries redacts `NAME=value` entries as Docker inspect
// reports them in `Config.Env`.
func RedactEnvironmentEntries(entries []string) []string {
	redactedEntries := make([]string, 0, len(entries))
	for _, entry := range entries {
		if equals := strings.IndexByte(entry, '='); equals >= 0 &&
			SecretNamePattern.MatchString(entry[:equals]) {
			redactedEntries = append(redactedEntries, entry[:equals]+"="+Redacted)
		} else {
			redactedEntries = append(redactedEntries, RedactSensitiveText(entry, DefaultTextLimit))
		}
	}
	return redactedEntries
}

// redactAssignments replaces the value of every secret-named `name=value`, at
// any nesting depth. A non-secret assignment is re-scanned rather than passed
// through, because its value can be an object repr holding a secret one: the
// outer match has already consumed that span, so the nested secret has no
// second chance unless it is looked for here.
func redactAssignments(text string, depth int) string {
	if depth >= maxAssignmentNesting {
		return text
	}
	return assignmentPattern.ReplaceAllStringFunc(text, func(match string) string {
		// The match starts with the name group, so re-matching the pattern
		// against the matched span recovers the same groups.
		groups := assignmentPattern.FindStringSubmatch(match)
		if groups == nil {
			return match
		}
		name, separator, value := groups[1], groups[2], groups[3]
		if SecretNamePattern.MatchString(name) {
			return name + "=" + Redacted
		}
		if !strings.Contains(value, "=") {
			return match
		}
		return name + separator + redactAssignments(value, depth+1)
	})
}

// redactURLMatch redacts one http(s) URL found in prose: userinfo removed,
// secret query values replaced.
//
// Trailing sentence punctuation is not part of the URL and is put back
// untouched. A URL this cannot parse is replaced whole rather than passed
// through, because an unparseable URL is exactly where a credential would
// hide. Go's net/url is a strict parser — it refuses control characters and
// malformed hosts — so more URLs take the replaced-whole path; what cannot
// be parsed is not passed through.
func redactURLMatch(match string) string {
	candidate := match
	trailing := ""
	for len(candidate) > 0 {
		last := candidate[len(candidate)-1]
		if last == ')' || last == '.' || last == ',' || last == ';' || last == ']' || last == '}' {
			trailing = string(last) + trailing
			candidate = candidate[:len(candidate)-1]
			continue
		}
		break
	}
	parsed, err := url.Parse(candidate)
	if err != nil {
		return Redacted + " URL" + trailing
	}
	// The rebuilt authority carries the host lowercased.
	hostname := strings.ToLower(parsed.Hostname())
	if strings.Contains(hostname, ":") && !strings.HasPrefix(hostname, "[") {
		hostname = "[" + hostname + "]"
	}
	netloc := hostname
	// A port that is not an integer in range takes the "[REDACTED] URL" path,
	// so a malformed port is never passed through. The port is re-printed
	// from the parsed integer, so a leading-zero spelling is normalized.
	if portText := parsed.Port(); portText != "" {
		var port int
		if _, err := fmt.Sscanf(portText, "%d", &port); err != nil || port < 0 || port > 65535 {
			return Redacted + " URL" + trailing
		}
		netloc += ":" + strconv.Itoa(port)
	}
	if parsed.User != nil {
		netloc = Redacted + "@" + netloc
	}
	query := redactQueryPairs(parsed.RawQuery)
	// The raw path passes through untouched: Go's EscapedPath
	// re-escapes characters Go considers unsafe and collapses escapes it
	// considers redundant, so the raw path is taken from the original text
	// instead: everything from the first '/' after the authority up to the
	// query or fragment delimiter.
	rebuilt := strings.ToLower(parsed.Scheme) + "://" + netloc + rawURLPath(candidate)
	if query != "" {
		rebuilt += "?" + query
	}
	return rebuilt + trailing
}

// rawURLPath is the path of a matched URL exactly as the text spelled it: the
// span from the first '/' after "scheme://" up to the first '?' or '#', empty
// when the URL names no path.
func rawURLPath(candidate string) string {
	separator := strings.Index(candidate, "://")
	if separator < 0 {
		return ""
	}
	afterScheme := candidate[separator+len("://"):]
	pathStart := strings.IndexAny(afterScheme, "/?#")
	if pathStart < 0 || afterScheme[pathStart] != '/' {
		return ""
	}
	rest := afterScheme[pathStart:]
	if pathEnd := strings.IndexAny(rest, "?#"); pathEnd >= 0 {
		return rest[:pathEnd]
	}
	return rest
}

// redactQueryPairs re-encodes a URL's query with the value of every
// secret-named parameter replaced, preserving the pairs' original order.
// The bracket in [REDACTED] is percent-escaped by the encoder, so the
// rebuilt query is well-formed.
func redactQueryPairs(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	var rebuilt strings.Builder
	for _, field := range strings.Split(rawQuery, "&") {
		if field == "" {
			continue
		}
		var name, value string
		if equals := strings.IndexByte(field, '='); equals >= 0 {
			name, value = field[:equals], field[equals+1:]
		} else {
			name = field
		}
		decodedName := unquoteQueryText(name)
		if rebuilt.Len() > 0 {
			rebuilt.WriteByte('&')
		}
		rebuilt.WriteString(url.QueryEscape(decodedName))
		rebuilt.WriteByte('=')
		if SecretNamePattern.MatchString(decodedName) {
			rebuilt.WriteString(url.QueryEscape(Redacted))
		} else {
			rebuilt.WriteString(url.QueryEscape(unquoteQueryText(value)))
		}
	}
	return rebuilt.String()
}

// unquoteQueryText decodes one query token. Go's decoder refuses malformed
// escapes, so the raw text is kept instead — the non-secret detail an
// operator needs is retained, and nothing secret-shaped survives the
// surrounding passes.
func unquoteQueryText(value string) string {
	if unquoted, err := url.QueryUnescape(value); err == nil {
		return unquoted
	}
	return value
}

// truncateRunes returns the first count code points of text, never splitting
// one, so the caps behave the same on any text.
func truncateRunes(text string, count int) string {
	if count <= 0 {
		return ""
	}
	runes := 0
	for index := range text {
		if runes == count {
			return text[:index]
		}
		runes++
	}
	return text
}

func lengthInRunes(text string) int {
	runes := 0
	for range text {
		runes++
	}
	return runes
}
