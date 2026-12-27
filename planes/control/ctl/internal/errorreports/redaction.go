package errorreports

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// Redacted is what replaces a secret.
const Redacted = "[REDACTED]"

// The secret shapes a defect in this program, or a service log a failed start
// keeps, can carry in its text: a bearer token, an Authorization header,
// credentials in a URL, a signed URL's query, a PEM block (also one whose first
// or last line was cut off by a log's tail), a NAME=value pair whose name is
// secret-shaped (also as a quoted JSON or Python key), a license key, the
// inference node join token, a password in an SQL statement, and the bound
// parameters of a failed statement (they carry values such as the API gateway
// database role's password without a name). The control plane redacts every
// submitted report again with its own rules; this pass keeps the local copy and
// the report in flight free of the person's secrets.
var (
	pemBlockPattern            = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]+-----.*?-----END [A-Z ]+-----`)
	bearerPattern              = regexp.MustCompile(`(?i)(bearer[ \t]+)[A-Za-z0-9._~+/=-]+`)
	authorizationHeaderPattern = regexp.MustCompile(`(?i)(authorization)([ \t]*:[ \t]*)(\S+)[ \t]+\S+`)
	urlUserinfoPattern         = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]{0,20}://)(?:[^/\s@]{1,256}@)+`)
	urlQueryPattern            = regexp.MustCompile(`(?i)(https?://[^\s"'<>?]+)\?[^\s"'<>]+`)
	secretAssignmentPattern    = regexp.MustCompile(
		`(?i)((?:^|[^A-Za-z0-9])(?:(?:access|refresh|id|auth|api|bearer|session|csrf|join)?[_-]?token|password|passwd|secret|api[_-]?key|apikey|license[_-]?key|authorization|cookie|signature|credentials?|private[_-]?key)['"]?\s*[=:]\s*)("[^"\n]*"?|'[^'\n]*'?|[^\s&;,'"]+)`,
	)
	// The rest of a PEM block whose BEGIN line a log's tail cut off, and the
	// start of one whose log ended before its END line: complete blocks are gone
	// by then. Each line may start with the time a service log carries.
	pemBlockEndPattern   = regexp.MustCompile(`(?m)(?:^` + logLineTime + `[A-Za-z0-9+/=]{4,}\r?\n)+` + logLineTime + `-----END [A-Z ]+-----`)
	pemBlockStartPattern = regexp.MustCompile(`(-----BEGIN [A-Z ]+-----)(?:\r?\n` + logLineTime + `[A-Za-z0-9+/=]{4,})+`)
	// The license key's own shape, wherever it stands, as the control plane writes it.
	licenseKeyPattern = regexp.MustCompile(`ONPRM(?:-[0-9A-Z]{5}){5}`)
	// The join command's flag: --join-token <token> and --join-token=<token>.
	joinTokenFlagPattern = regexp.MustCompile(`(?i)(--join-token)([ \t]+|=)[^\s'"]+`)
	// PASSWORD '<secret>' in a statement PostgreSQL logs, quotes doubled inside.
	sqlPasswordPattern = regexp.MustCompile(`(?i)(\bPASSWORD\s+)E?'(?:[^'\n]|'')*'?`)
	// The bound parameters SQLAlchemy prints with a failed statement, and those
	// PostgreSQL logs with one: they carry values without a name.
	boundParametersPattern    = regexp.MustCompile(`(\[parameters: )[^\n]*`)
	postgresParametersPattern = regexp.MustCompile(`(?i)(\bparameters:\s*)\$\d+\s*=[^\n]*`)
)

// logLineTime is the time `docker compose logs --timestamps` puts before each
// line, optional.
const logLineTime = `(?:\d{4}-\d\d-\d\dT[0-9:.]+(?:Z|[+-]\d\d:\d\d) )?`

// RedactText removes every secret shape above from text and crops it to limit
// bytes, marking a cropped text as shortened.
func RedactText(text string, limit int) string {
	redacted := pemBlockPattern.ReplaceAllString(text, Redacted+" PEM block")
	redacted = pemBlockEndPattern.ReplaceAllString(redacted, Redacted+" PEM block")
	redacted = pemBlockStartPattern.ReplaceAllString(redacted, "${1} "+Redacted+" PEM block")
	redacted = licenseKeyPattern.ReplaceAllString(redacted, "[LICENSE REDACTED]")
	redacted = joinTokenFlagPattern.ReplaceAllString(redacted, "${1}${2}"+Redacted)
	redacted = sqlPasswordPattern.ReplaceAllString(redacted, "${1}"+Redacted)
	redacted = boundParametersPattern.ReplaceAllString(redacted, "${1}"+Redacted+"]")
	redacted = postgresParametersPattern.ReplaceAllString(redacted, "${1}"+Redacted)
	redacted = bearerPattern.ReplaceAllString(redacted, "${1}"+Redacted)
	redacted = authorizationHeaderPattern.ReplaceAllString(redacted, "${1}${2}${3} "+Redacted)
	redacted = urlUserinfoPattern.ReplaceAllString(redacted, "${1}"+Redacted+"@")
	redacted = urlQueryPattern.ReplaceAllString(redacted, "${1}?"+Redacted)
	redacted = secretAssignmentPattern.ReplaceAllString(redacted, "${1}"+Redacted)
	return Crop(redacted, limit)
}

// croppedMarker ends a text cropped to its limit, so a reader knows it is not
// the whole of it.
const croppedMarker = " [shortened]"

// Crop bounds text to limit bytes on a rune boundary, marking it as shortened
// when it was longer.
func Crop(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := max(limit-len(croppedMarker), 0)
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return strings.TrimRightFunc(text[:cut], func(r rune) bool { return r == ' ' }) + croppedMarker
}

// shortenedStartMarker begins a text whose start was left out.
const shortenedStartMarker = "[shortened: the lines before these are left out]\n"

// CropStart bounds text to limit bytes by keeping its end, from a line's start
// where there is one, and says at its top that the start was left out.
func CropStart(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := len(text) - max(limit-len(shortenedStartMarker), 0)
	for cut < len(text) && !utf8.RuneStart(text[cut]) {
		cut++
	}
	if newline := strings.IndexByte(text[cut:], '\n'); newline >= 0 && newline < 4096 {
		cut += newline + 1
	}
	return shortenedStartMarker + text[cut:]
}
