// The one redactor this inference node has, pinned case by case: every
// secret shape is replaced, every
// routine diagnostic field that merely looks like one (`tokenizer`,
// `prompt_tokens`, `TOKENIZERS_PARALLELISM`) is kept, and ordinary detail
// survives byte for byte.
package redaction

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestRedactSensitiveTextRedactsBearerTokens(t *testing.T) {
	redacted := RedactSensitiveText("Authorization: Bearer secret-token-value", DefaultTextLimit)
	if strings.Contains(redacted, "secret-token-value") {
		t.Fatalf("the bearer token survived: %q", redacted)
	}
	if !strings.Contains(redacted, "Bearer") {
		t.Fatalf("the Bearer scheme was dropped: %q", redacted)
	}
}

func TestRedactSensitiveTextRedactsURLUserinfoForAnyScheme(t *testing.T) {
	if strings.Contains(RedactSensitiveText("tcp://user:hunter2@10.0.0.1:2375 refused", DefaultTextLimit), "hunter2") {
		t.Fatal("the tcp URL password survived")
	}
	if strings.Contains(
		RedactSensitiveText("https://alice:hunter2@example.test/write failed", DefaultTextLimit), "hunter2",
	) {
		t.Fatal("the https URL password survived")
	}
}

func TestRedactSensitiveTextRedactsSignedURLQueryParametersAndKeepsTheRest(t *testing.T) {
	redacted := RedactSensitiveText(
		"GET https://storage.test/model.bin?X-Amz-Signature=abc123"+
			"&X-Amz-Credential=cred456&sig=zzz&region=eu-central-1 returned HTTP 403",
		DefaultTextLimit,
	)
	for _, secret := range []string{"abc123", "cred456", "zzz"} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("the signed-URL parameter value %q survived in %q", secret, redacted)
		}
	}
	for _, kept := range []string{"region=eu-central-1", "HTTP 403"} {
		if !strings.Contains(redacted, kept) {
			t.Fatalf("the non-secret detail %q was dropped from %q", kept, redacted)
		}
	}
}

func TestRedactSensitiveTextRedactsNamedSecretAssignmentsInProse(t *testing.T) {
	redacted := RedactSensitiveText(
		"started with LICENSE_KEY=abcd-1234 API_KEY=zzz password=hunter2 tenant=blue",
		DefaultTextLimit,
	)
	for _, secret := range []string{"abcd-1234", "zzz", "hunter2"} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("the secret assignment value %q survived in %q", secret, redacted)
		}
	}
	if !strings.Contains(redacted, "tenant=blue") {
		t.Fatalf("the non-secret assignment was dropped from %q", redacted)
	}
}

func TestRedactSensitiveTextRedactsPEMBlocksWhole(t *testing.T) {
	redacted := RedactSensitiveText(
		"config contained -----BEGIN PRIVATE KEY-----\nMIIEvQIBADAN\n"+
			"-----END PRIVATE KEY----- and nothing else",
		DefaultTextLimit,
	)
	if strings.Contains(redacted, "MIIEvQIBADAN") {
		t.Fatalf("the PEM body survived in %q", redacted)
	}
	if !strings.Contains(redacted, "and nothing else") {
		t.Fatalf("the text after the PEM block was dropped from %q", redacted)
	}
}

func TestRedactSensitiveTextPreservesOrdinaryDetailExactly(t *testing.T) {
	detail := "ConnectionRefusedError: [Errno 61] Connection refused"
	if got := RedactSensitiveText(detail, DefaultTextLimit); got != detail {
		t.Fatalf("RedactSensitiveText() = %q, want the detail unchanged %q", got, detail)
	}
}

func TestRedactSensitiveTextCapsLength(t *testing.T) {
	if got := lengthInRunes(RedactSensitiveText(strings.Repeat("x", 100_000), DefaultTextLimit)); got > DefaultTextLimit {
		t.Fatalf("capped length = %d, want at most %d", got, DefaultTextLimit)
	}
}

func TestRedactSensitiveTextCapIsConfigurableForTheFourKilobyteErrorMessage(t *testing.T) {
	// ErrorDetail.message is capped at 4 kB before it leaves the process.
	if got := lengthInRunes(RedactSensitiveText(strings.Repeat("x", 10_000), 4096)); got > 4096 {
		t.Fatalf("capped length = %d, want at most 4096", got)
	}
}

func TestRedactSensitiveTextDoesNotTreatTokenizerAndFriendsAsSecrets(t *testing.T) {
	// `token` is a routine diagnostic field on an LLM platform when it is part
	// of `tokenizer`, `tokens`, or `TOKENIZERS_PARALLELISM` — only a
	// token-shaped name on its own is a secret.
	detail := "EngineArgs(model='Qwen/Qwen3-8B', tokenizer='Qwen/Qwen3-8B', max_model_len=4096)"
	if got := RedactSensitiveText(detail, DefaultTextLimit); got != detail {
		t.Fatalf("RedactSensitiveText() = %q, want the tokenizer detail unchanged %q", got, detail)
	}
}

func TestRedactSensitiveTextDoesNotTreatTokenCountsAsSecrets(t *testing.T) {
	detail := "prompt_tokens=120 completion_tokens=45 total_tokens=165"
	if got := RedactSensitiveText(detail, DefaultTextLimit); got != detail {
		t.Fatalf("RedactSensitiveText() = %q, want the token counts unchanged %q", got, detail)
	}
}

func TestRedactSensitiveTextStillRedactsABareTokenAssignment(t *testing.T) {
	redacted := RedactSensitiveText("token=abc123 HF_TOKEN=zzz ACCESS_TOKEN=yyy", DefaultTextLimit)
	for _, secret := range []string{"abc123", "zzz", "yyy"} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("the token value %q survived in %q", secret, redacted)
		}
	}
}

func TestRedactSensitiveTextRedactsAuthorizationHeadersForAnyScheme(t *testing.T) {
	redacted := RedactSensitiveText("Authorization: Basic dXNlcjpwYXNz", DefaultTextLimit)
	if strings.Contains(redacted, "dXNlcjpwYXNz") {
		t.Fatalf("the Basic credential survived in %q", redacted)
	}
	if !strings.Contains(redacted, "Authorization: Basic") {
		t.Fatalf("the header name and scheme were dropped from %q", redacted)
	}
}

func TestRedactSensitiveTextALineEndingInBearerDoesNotSwallowTheNextLine(t *testing.T) {
	// `bearer\s+` crossed a newline and replaced the next line's first word,
	// which on a stack trace is a frame's file or a local's name — detail an
	// operator needs.
	detail := "raised by the bearer\nlifecycle_manager rest"
	if got := RedactSensitiveText(detail, DefaultTextLimit); got != detail {
		t.Fatalf("RedactSensitiveText() = %q, want both lines unchanged %q", got, detail)
	}
}

func TestRedactSensitiveTextAnAuthorizationHeaderAtTheEndOfALineDoesNotSwallowTheNext(t *testing.T) {
	redacted := RedactSensitiveText("authorization: Basic\nlifecycle_manager rest", DefaultTextLimit)
	if !strings.Contains(redacted, "lifecycle_manager") {
		t.Fatalf("the next line's first word was swallowed: %q", redacted)
	}
}

func TestRedactSensitiveTextAnUnterminatedQuotedSecretValueIsRedactedToTheEndOfTheLine(t *testing.T) {
	// A cap cuts an object repr mid-value, losing the closing quote.
	redacted := RedactSensitiveText("settings = Settings(license_key='abcd-1234", DefaultTextLimit)
	if strings.Contains(redacted, "abcd-1234") {
		t.Fatalf("the unterminated quoted secret survived in %q", redacted)
	}
	if !strings.Contains(redacted, "license_key") {
		t.Fatalf("the secret's name was dropped from %q", redacted)
	}
}

func TestRedactSensitiveTextASecretNestedInsideANonSecretAssignmentIsRedacted(t *testing.T) {
	// `settings = Settings(license_key='...')`: the outer assignment is not
	// secret, and it used to consume the inner one before the inner one could
	// be matched.
	redacted := RedactSensitiveText("settings = Settings(license_key='abcd-1234')", DefaultTextLimit)
	if strings.Contains(redacted, "abcd-1234") {
		t.Fatalf("the nested secret survived in %q", redacted)
	}
	if !strings.Contains(redacted, "license_key") {
		t.Fatalf("the secret's name was dropped from %q", redacted)
	}
	if !strings.HasPrefix(redacted, "settings = Settings(") {
		t.Fatalf("the non-secret outer assignment was altered: %q", redacted)
	}
}

func TestRedactSensitiveTextABytesSecretValueIsRedactedWhole(t *testing.T) {
	redacted := RedactSensitiveText("password = b'hunter2'", DefaultTextLimit)
	if strings.Contains(redacted, "hunter2") {
		t.Fatalf("the bytes secret survived in %q", redacted)
	}
}

func TestRedactSensitiveTextCostIsLinearInTheInputLength(t *testing.T) {
	// The named-assignment shape was once quadratic. The fact to pin is the
	// growth rate, not a wall-clock figure: an absolute bound measured on a
	// loaded runner is a measurement of the runner, and this test has flaked
	// twice that way. Four times the input costs about four times the work
	// when the cost is linear and about sixteen times when it is quadratic,
	// and a ratio taken in one process a moment apart is insensitive to how
	// busy the machine is. The minimum of two runs discounts a single
	// preemption on either side.
	small := strings.Repeat("x", 25_000)
	large := strings.Repeat("x", 100_000)
	if testing.Short() {
		small, large = small[:5_000], large[:20_000]
	}
	fastest := func(text string) time.Duration {
		best := time.Duration(math.MaxInt64)
		for range 2 {
			startedAt := time.Now()
			RedactSensitiveText(text, DefaultTextLimit)
			best = min(best, time.Since(startedAt))
		}
		return best
	}
	smallCost, largeCost := fastest(small), fastest(large)
	if smallCost <= 0 {
		t.Skipf("the small input redacted below the clock's resolution (%s); the ratio is not measurable here", smallCost)
	}
	const linearRatio, quadraticRatio = 4.0, 16.0
	if ratio := float64(largeCost) / float64(smallCost); ratio > (linearRatio+quadraticRatio)/2 {
		t.Fatalf("redacting 4x the text cost %.1fx the time (%s vs %s); linear is ~%.0fx, the quadratic regression ~%.0fx",
			ratio, largeCost, smallCost, linearRatio, quadraticRatio)
	}
}

func TestRedactSensitiveDetailLineCollapsesLineBreaksSoOneOutcomeIsOneLogLine(t *testing.T) {
	detail := RedactSensitiveDetailLine(
		"Docker API /version returned HTTP 502: <html>\r\n<head><title>502</title>"+
			"</head>\n<body>\n<center>nginx</center>\n</body>\n</html>",
		DefaultDetailLineLimit,
	)
	if strings.ContainsAny(detail, "\n\r") {
		t.Fatalf("the detail spans several lines: %q", detail)
	}
	if !strings.Contains(detail, "nginx") {
		t.Fatalf("collapsing must not drop the evidence: %q", detail)
	}
	if !strings.Contains(detail, "<title>502</title>") {
		t.Fatalf("collapsing must not drop the evidence: %q", detail)
	}
}

func TestRedactSensitiveDetailLineCapsAtFiveHundredCharactersByDefault(t *testing.T) {
	if got := lengthInRunes(RedactSensitiveDetailLine(strings.Repeat("x", 5000), DefaultDetailLineLimit)); got > DefaultDetailLineLimit {
		t.Fatalf("capped length = %d, want at most %d", got, DefaultDetailLineLimit)
	}
}

func TestRedactSensitiveDetailLineHonoursAnExplicitLimit(t *testing.T) {
	if got := lengthInRunes(RedactSensitiveDetailLine(strings.Repeat("x", 5000), 2000)); got > 2000 {
		t.Fatalf("capped length = %d, want at most 2000", got)
	}
}

func TestRedactSensitiveDetailLineRedactsEverythingTheTextRedactorDoes(t *testing.T) {
	if strings.Contains(
		RedactSensitiveDetailLine("tcp://user:hunter2@10.0.0.1:2375 refused", DefaultDetailLineLimit),
		"hunter2",
	) {
		t.Fatal("the URL password survived the detail-line redactor")
	}
	if strings.Contains(
		RedactSensitiveDetailLine("Authorization: Bearer tok", DefaultDetailLineLimit),
		"tok",
	) {
		t.Fatal("the bearer token survived the detail-line redactor")
	}
}

func TestRedactSensitiveMappingRedactsValuesUnderSecretKeysAndKeepsTheOthers(t *testing.T) {
	redacted := RedactSensitiveMapping(map[string]string{
		"inference_service_replica_id": "r-1",
		"api_key":                      "zzz",
		"LICENSE_KEY":                  "abcd",
		"authorization":                "Bearer t",
		"model_weight_directory":       "Qwen3-8B",
	})
	if redacted["inference_service_replica_id"] != "r-1" {
		t.Fatalf("the replica id was redacted: %q", redacted["inference_service_replica_id"])
	}
	if redacted["model_weight_directory"] != "Qwen3-8B" {
		t.Fatalf("the model weight directory was redacted: %q", redacted["model_weight_directory"])
	}
	for _, key := range []string{"api_key", "LICENSE_KEY", "authorization"} {
		if strings.Contains(redacted[key], "zzz") || strings.Contains(redacted[key], "abcd") ||
			strings.Contains(redacted[key], "Bearer t") {
			t.Fatalf("the value under the secret key %q survived: %q", key, redacted[key])
		}
	}
}

func TestRedactSensitiveMappingRedactsSecretsInsideANonSecretKeyValue(t *testing.T) {
	redacted := RedactSensitiveMapping(map[string]string{"url": "https://a:b@host/x?token=zzz"})
	if strings.Contains(redacted["url"], "zzz") {
		t.Fatalf("the token inside the url value survived: %q", redacted["url"])
	}
	if !strings.Contains(redacted["url"], "host") {
		t.Fatalf("the host was dropped from the url value: %q", redacted["url"])
	}
}

func TestRedactEnvironmentEntriesRedactsTheValueOfASecretNamedVariable(t *testing.T) {
	// Docker inspect `Env` is a list of `NAME=value` strings.
	redacted := RedactEnvironmentEntries([]string{"HF_TOKEN=hf_zzz", "VLLM_PORT=8000", "ONPREMAI_LICENSE_KEY=abcd"})
	want := []string{"HF_TOKEN=" + Redacted, "VLLM_PORT=8000", "ONPREMAI_LICENSE_KEY=" + Redacted}
	if strings.Join(redacted, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("RedactEnvironmentEntries() = %q, want %q", redacted, want)
	}
}

func TestRedactEnvironmentEntriesAnEntryWithoutAnEqualsSignIsKeptAndStillRedacted(t *testing.T) {
	if got := RedactEnvironmentEntries([]string{"MALFORMED"}); strings.Join(got, "\x00") != "MALFORMED" {
		t.Fatalf("RedactEnvironmentEntries() = %q, want the entry kept and redacted", got)
	}
}

func TestRedactEnvironmentEntriesRedactsOnlyTokenShapedNames(t *testing.T) {
	redacted := RedactEnvironmentEntries([]string{
		"TOKENIZERS_PARALLELISM=false", "MAX_TOKENS=100", "HF_TOKEN=abc", "ACCESS_TOKEN=xyz",
	})
	want := []string{
		"TOKENIZERS_PARALLELISM=false", "MAX_TOKENS=100", "HF_TOKEN=" + Redacted, "ACCESS_TOKEN=" + Redacted,
	}
	if strings.Join(redacted, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("RedactEnvironmentEntries() = %q, want %q", redacted, want)
	}
}

func TestSecretNamePatternWholeWordAndSegmentRule(t *testing.T) {
	secretShaped := []string{
		"token", "HF_TOKEN", "ACCESS_TOKEN", "id_token", "auth-token", "api_key", "apiKey",
		"password", "PASSWD", "secret", "license_key", "licence-key", "authorization",
		"cookie", "set-cookie", "signature", "X-Amz-Signature", "credential", "credentials",
		"private_key", "sig", "SIG", "api-key", "bearer_token",
	}
	for _, name := range secretShaped {
		if !SecretNamePattern.MatchString(name) {
			t.Fatalf("SecretNamePattern did not match the secret-shaped name %q", name)
		}
	}
	notSecretShaped := []string{
		"tokenizer", "tokens", "prompt_tokens", "completion_tokens", "total_tokens",
		"TOKENIZERS_PARALLELISM", "MAX_TOKENS", "sig_value", "signal", "signatured",
		"mytokenlist", "inference_service_replica_id", "model_weight_directory",
		"region", "tenant", "VLLM_PORT", "oidctoken",
	}
	for _, name := range notSecretShaped {
		if SecretNamePattern.MatchString(name) {
			t.Fatalf("SecretNamePattern matched the routine name %q, which is not a secret", name)
		}
	}
}

func TestRedactSensitiveTextTruncatesOnARuneBoundary(t *testing.T) {
	// The caps count code points, so a cap must never split one.
	text := strings.Repeat("é", 600)
	redacted := RedactSensitiveText(text, 500)
	if got := lengthInRunes(redacted); got != 500 {
		t.Fatalf("capped length = %d code points, want exactly 500 (497 kept + the ellipsis)", got)
	}
	// Everything before the three-dot ellipsis is whole é runes.
	if kept := strings.TrimSuffix(redacted, "..."); strings.Repeat("é", 497) != kept {
		t.Fatalf("the capped text split or altered runes: %q", redacted)
	}
}

func TestRedactSensitiveTextKeepsTrailingSentencePunctuationOutOfTheURL(t *testing.T) {
	redacted := RedactSensitiveText("see https://user:pass@example.test/a?sig=abc, then retry", DefaultTextLimit)
	if strings.Contains(redacted, "pass") || strings.Contains(redacted, "abc") {
		t.Fatalf("the URL credentials survived in %q", redacted)
	}
	if !strings.Contains(redacted, "example.test") || !strings.Contains(redacted, ", then retry") {
		t.Fatalf("the host and the sentence after it were altered: %q", redacted)
	}
}

// TestRedactSensitiveTextIsPinnedByteForByte pins the exact
// output bytes for a fixed battery,
// including the cases where a rewrite would drift: the URL pass
// percent-escapes [REDACTED] into the query and the later assignment pass
// writes the literal back over it, the host is lowercased, a leading-zero port
// is re-printed from the parsed integer, the raw path is passed through
// untouched, and the fragment is dropped. The expected strings are the exact
// bytes the redactor must produce on these inputs.
func TestRedactSensitiveTextIsPinnedByteForByte(t *testing.T) {
	cases := []struct {
		input  string
		limit  int
		expect string
	}{
		{
			input:  "Authorization: Bearer secret-token-value",
			expect: "Authorization: Bearer [REDACTED]",
		},
		{
			input:  "tcp://user:hunter2@10.0.0.1:2375 refused",
			expect: "tcp://[REDACTED]@10.0.0.1:2375 refused",
		},
		{
			input:  "https://alice:hunter2@example.test/write failed",
			expect: "https://[REDACTED]@example.test/write failed",
		},
		{
			input:  "HTTP://user:p@@ss@word@10.0.0.9:3128 refused",
			expect: "http://[REDACTED]@10.0.0.9:3128 refused",
		},
		{
			input: "GET https://storage.test/model.bin?X-Amz-Signature=abc123" +
				"&X-Amz-Credential=cred456&sig=zzz&region=eu-central-1 returned HTTP 403",
			expect: "GET https://storage.test/model.bin?X-Amz-Signature=[REDACTED]" +
				"&X-Amz-Credential=[REDACTED]&sig=[REDACTED]&region=eu-central-1 returned HTTP 403",
		},
		{
			input: "started with LICENSE_KEY=abcd-1234 API_KEY=zzz password=hunter2 tenant=blue",
			expect: "started with LICENSE_KEY=[REDACTED] API_KEY=[REDACTED] " +
				"password=[REDACTED] tenant=blue",
		},
		{
			input: "config contained -----BEGIN PRIVATE KEY-----\nMIIEvQIBADAN\n" +
				"-----END PRIVATE KEY----- and nothing else",
			expect: "config contained [REDACTED] PEM block and nothing else",
		},
		{
			input:  "Authorization: Basic dXNlcjpwYXNz",
			expect: "Authorization: Basic [REDACTED]",
		},
		{
			input:  "settings = Settings(license_key='abcd-1234')",
			expect: "settings = Settings(license_key=[REDACTED])",
		},
		{
			input:  "password = b'hunter2'",
			expect: "password=[REDACTED]",
		},
		{
			// The host is lowercased, the leading-zero port re-printed from the
			// parsed integer, the raw path kept exactly as spelled, the '+'
			// round trip preserved, and the fragment dropped.
			input:  "referer https://ExaMple.COM:0080/A~B|C%2Fd?q=v+w#frag end.",
			expect: "referer https://example.com:80/A~B|C%2Fd?q=v+w end.",
		},
		{
			// A port that is not an integer in range takes the
			// replaced-whole path.
			input:  "bad port https://host:99999/x?y=1 end",
			expect: "bad port [REDACTED] URL end",
		},
		{
			// An invalid IPv6 authority is one the parser
			// refuses, so the matched URL is replaced whole; the sentence text
			// after it is untouched.
			input:  "weird https://[bad ipv6/p?x=1 ok",
			expect: "weird [REDACTED] URL ipv6/p?x=1 ok",
		},
	}
	for _, c := range cases {
		limit := c.limit
		if limit == 0 {
			limit = DefaultTextLimit
		}
		if got := RedactSensitiveText(c.input, limit); got != c.expect {
			t.Errorf("RedactSensitiveText(%q) =\n  %q\nwant the pinned bytes\n  %q", c.input, got, c.expect)
		}
	}
}

// TestRedactSensitiveDetailLineIsPinnedByteForByte pins the
// collapsed-line output byte for byte.
func TestRedactSensitiveDetailLineIsPinnedByteForByte(t *testing.T) {
	got := RedactSensitiveDetailLine(
		"Docker API /version returned HTTP 502: <html>\r\n<head><title>502</title>"+
			"</head>\n<body>\n<center>nginx</center>\n</body>\n</html>",
		DefaultDetailLineLimit,
	)
	want := "Docker API /version returned HTTP 502: <html> <head><title>502</title>" +
		"</head> <body> <center>nginx</center> </body> </html>"
	if got != want {
		t.Fatalf("RedactSensitiveDetailLine() =\n  %q\nwant the pinned bytes\n  %q", got, want)
	}
}

func TestRedactSensitiveTextRedactsTheJoinTokenInEverySpelling(t *testing.T) {
	const secret = "___probe___SeCrEtJoInToKeN0123456789abcdefghijklmn"
	for _, text := range []string{
		"sudo onprem-ai-node connect --control-plane-addresses 10.0.0.1 --control-plane-root-certificate-sha256 ab --join-token " + secret,
		"sudo onprem-ai-node connect --join-token " + secret + " --control-plane-root-certificate-sha256 ab",
		"sudo onprem-ai-node connect --join-token=" + secret,
		"sh -s -- node --control-plane-addresses 10.0.0.1:8451 --join-token\t" + secret,
		"JOIN_TOKEN=" + secret,
		"join-token=" + secret,
		"CreatedJoinToken(join_token='" + secret + "', expires_at=x)",
	} {
		redacted := RedactSensitiveText(text, DefaultTextLimit)
		if strings.Contains(redacted, secret) || !strings.Contains(redacted, Redacted) {
			t.Fatalf("RedactSensitiveText(%q) = %q, want the join token redacted", text, redacted)
		}
	}
	kept := "onprem-ai-node connect --join-token-file /tmp/onprem-ai.x/join-token --control-plane-addresses 10.0.0.1:8451"
	if redacted := RedactSensitiveText(kept, DefaultTextLimit); redacted != kept {
		t.Fatalf("the join token file path is not a secret: %q", redacted)
	}
}

// A Hugging Face access token is replaced wherever it stands: after a
// bearer scheme, under a secret name, and with nothing beside it that gives
// it away (a JSON body, a sentence, a query parameter with an ordinary
// name, a command line).
func TestRedactSensitiveTextRedactsAHuggingFaceAccessTokenInEverySpelling(t *testing.T) {
	const secret = "hf_probeNotARealToken0123456789abcdef"
	for _, text := range []string{
		"Authorization: Bearer " + secret,
		"sent header bearer " + secret + " to the hub",
		"HF_TOKEN=" + secret,
		"the hub answered: invalid credentials for " + secret + ".",
		`{"error":"Invalid user token","sent":"` + secret + `"}`,
		"GET https://hub.example.test/api/models/org/repo?revision=main&user=" + secret + " returned HTTP 401",
		"huggingface-cli login --token " + secret,
		"token: " + secret + "\nnext line",
		// Cut short by a cap before it reached the redactor.
		"the hub answered: invalid credentials for " + secret[:26],
	} {
		redacted := RedactSensitiveText(text, DefaultTextLimit)
		if strings.Contains(redacted, secret[:26]) || !strings.Contains(redacted, "REDACTED") {
			t.Fatalf("RedactSensitiveText(%q) = %q, want the Hugging Face access token redacted", text, redacted)
		}
	}
}

// The text around a Hugging Face access token is kept, and the names the
// Hugging Face libraries use that begin like a token are not tokens.
func TestRedactSensitiveTextKeepsTheDetailAroundAHuggingFaceAccessToken(t *testing.T) {
	const secret = "hf_probeNotARealToken0123456789abcdef"
	got := RedactSensitiveText("Hugging Face refused config.json in org/repo: HTTP 401 for "+secret+", try again", DefaultTextLimit)
	want := "Hugging Face refused config.json in org/repo: HTTP 401 for " + Redacted + ", try again"
	if got != want {
		t.Fatalf("RedactSensitiveText() =\n  %q\nwant\n  %q", got, want)
	}
	for _, kept := range []string{
		"hf_hub_download(repo_id='org/repo') failed",
		"HF_HUB_ENABLE_HF_TRANSFER=1 needs the hf_transfer package",
		"hf_xet is not installed",
		"the file chf_abcdefghijklmnopqrstuvwxyz0123456789.bin is missing",
	} {
		if redacted := RedactSensitiveText(kept, DefaultTextLimit); redacted != kept {
			t.Fatalf("RedactSensitiveText(%q) = %q, want it kept: it holds no access token", kept, redacted)
		}
	}
}

func TestRedactHuggingFaceTokensReplacesOnlyTheToken(t *testing.T) {
	const secret = "hf_probeNotARealToken0123456789abcdef"
	if got, want := RedactHuggingFaceTokens("a "+secret+" b "+secret), "a "+Redacted+" b "+Redacted; got != want {
		t.Fatalf("RedactHuggingFaceTokens() = %q, want %q", got, want)
	}
	if got := RedactHuggingFaceTokens("no token here"); got != "no token here" {
		t.Fatalf("RedactHuggingFaceTokens() = %q, want the text unchanged", got)
	}
}
