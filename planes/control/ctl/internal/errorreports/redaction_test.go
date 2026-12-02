package errorreports

import (
	"strings"
	"testing"
)

// TestRedactionRemovesTheSecretsAServiceLogCarries (a PEM body is base64, so
// its marker UFJPQk... is base64 too, not the ___probe___ prefix): the services' logs of a
// failed start carry secrets in shapes this program's own errors never do. Each
// shape is removed, and the lines around it stay readable.
func TestRedactionRemovesTheSecretsAServiceLogCarries(t *testing.T) {
	const at = "2026-11-22T08:40:01.123456789Z "
	shapes := map[string]string{
		"an SQL statement's password": `STATEMENT:  ALTER ROLE "onprem_ai_api_gateway" WITH LOGIN PASSWORD '___probe___s3cr''et'`,
		"a failed statement's bound parameters": "[SQL: SELECT format('ALTER ROLE %I PASSWORD %L', CAST($1 AS text), CAST($2 AS text))]\n" +
			"[parameters: ('onprem_ai_api_gateway', '___probe___bound')]",
		"PostgreSQL's logged parameters": "DETAIL:  parameters: $1 = 'onprem_ai_api_gateway', $2 = '___probe___logged'",
		"a JSON key":                     `{"event": "login", "password": "___probe___json"}`,
		"a Python dict key":              `settings {'api_key': '___probe___dict'}`,
		"a license key":                  "the license ONPRM-AB1CD-EF2GH-IJ3KL-MN4OP-QR5ST was refused",
		"a license key assignment":       "license_key=___probe___license",
		"the join flag":                  "onprem-ai-node install --join-token ___probe___joinflag --yes",
		"the join flag with =":           "onprem-ai-node install --join-token=___probe___joinequals",
		"a join token assignment":        "join_token=___probe___joinassign",
		"a PEM block without its BEGIN line": at + "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC\n" +
			at + "UFJPQkVwZW10YWls==\n" + at + "-----END PRIVATE KEY-----",
		"a PEM block without its END line": at + "-----BEGIN PRIVATE KEY-----\n" +
			at + "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC\n" + at + "UFJPQkVwZW1oZWFk",
	}
	for name, shape := range shapes {
		text := at + "INFO the line before\n" + shape + "\n" + at + "INFO the line after\n"
		redacted := RedactText(text, len(text)*2)
		if strings.Contains(redacted, "___probe___") || strings.Contains(redacted, "ONPRM-AB1CD") || strings.Contains(redacted, "UFJPQk") {
			t.Errorf("%s survived: %s", name, redacted)
		}
		if !strings.Contains(redacted, "the line before") || !strings.Contains(redacted, "the line after") {
			t.Errorf("%s: the lines around it were lost: %s", name, redacted)
		}
	}
}

// TestRedactionKeepsTheTextThatOnlyLooksLikeASecret: words that name a
// secret without carrying one stay, so a log still says what happened.
func TestRedactionKeepsTheTextThatOnlyLooksLikeASecret(t *testing.T) {
	text := `password authentication failed for user "onprem_ai_api_gateway"` + "\n" +
		"Fix: the file holds no -----BEGIN CERTIFICATE----- line\n" +
		"onprem-ai-node install --join-token-file /tmp/token\n" +
		"code=join-token-used\n"
	if redacted := RedactText(text, len(text)*2); redacted != text {
		t.Errorf("a text without a secret was changed:\n got %q\nwant %q", redacted, text)
	}
}
