// Error redaction: retain diagnostic text while removing credentials and
// signed URLs, matching the sanitizer in opai-models (opai_models/errors.py).

package modelweights

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

var (
	urlPattern     = regexp.MustCompile(`(?i)https?://\S+`)
	bearerPattern  = regexp.MustCompile(`(?i)Bearer\s+\S+`)
	licensePattern = regexp.MustCompile(`ONPRM(?:-[0-9A-Z]{5}){5}`)
)

// RedactErrorDetail mirrors sanitize_error_detail: URLs → [URL REDACTED],
// Bearer tokens → Bearer [REDACTED], license keys → [LICENSE REDACTED],
// then truncation to the maximum. A Hugging Face access token is replaced
// as well, by the node's redactor, so a download's error text never holds
// one whatever stands beside it.
func RedactErrorDetail(value string, maximum int) string {
	if value == "" {
		value = "unspecified failure"
	}
	message := urlPattern.ReplaceAllString(value, "[URL REDACTED]")
	message = bearerPattern.ReplaceAllString(message, "Bearer [REDACTED]")
	message = licensePattern.ReplaceAllString(message, "[LICENSE REDACTED]")
	message = redaction.RedactHuggingFaceTokens(message)
	if len(message) > maximum {
		// The cut lands on a rune boundary: a byte-slice cut once split a
		// multi-byte character in half, persisting invalid UTF-8 into
		// durable rows and proto strings — evidence that no reader could
		// render. The boundary walk backs up to the start of the rune the
		// cut landed inside.
		cut := maximum
		for cut > 0 && !utf8.RuneStart(message[cut]) {
			cut--
		}
		message = message[:cut]
	}
	return message
}

// ExtractHTTPErrorDetail mirrors extract_http_error_detail: bounded operator
// detail from a JSON or plain-text HTTP response, sanitized. JSON objects
// yield the first non-empty of the detail/message/error fields.
func ExtractHTTPErrorDetail(body []byte, maximum int) string {
	if len(body) == 0 {
		return ""
	}
	decoded := strings.TrimSpace(string(body[:min(len(body), maximum)]))
	if decoded == "" {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(decoded), &payload); err == nil {
		for _, fieldName := range []string{"detail", "message", "error"} {
			if fieldValue, ok := payload[fieldName].(string); ok && strings.TrimSpace(fieldValue) != "" {
				return RedactErrorDetail(strings.TrimSpace(fieldValue), maximum)
			}
		}
	}
	return RedactErrorDetail(decoded, maximum)
}
