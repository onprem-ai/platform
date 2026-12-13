package modelweights

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// Gap 1: Retry-After header parsing and the backoff that honors it.
func TestParseRetryAfterSeconds(t *testing.T) {
	result := parseRetryAfter("5")
	if result == nil || *result != 5 {
		t.Fatalf("parseRetryAfter(5) = %v, want 5", result)
	}
	result = parseRetryAfter("0")
	if result == nil || *result != 0 {
		t.Fatalf("parseRetryAfter(0) = %v, want 0", result)
	}
	result = parseRetryAfter("-3")
	if result == nil || *result != 0 {
		t.Fatalf("parseRetryAfter(-3) = %v, want 0 (clamped)", result)
	}
	result = parseRetryAfter("")
	if result != nil {
		t.Fatalf("parseRetryAfter(\"\") = %v, want nil", result)
	}
	result = parseRetryAfter("garbage")
	if result != nil {
		t.Fatalf("parseRetryAfter(garbage) = %v, want nil", result)
	}
}

func TestParseRetryAfterHTTPDate(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	future := now.Add(5 * time.Second).Format(time.RFC1123)
	result := retryAfterAt(future, now)
	if result == nil || *result != 5 {
		t.Fatalf("retryAfterAt(HTTP-date) = %v, want exactly 5", result)
	}
	// A date in the past: clamped to 0.
	past := now.Add(-10 * time.Second).Format(time.RFC1123)
	result = retryAfterAt(past, now)
	if result == nil || *result != 0 {
		t.Fatalf("parseRetryAfter(past date) = %v, want 0", result)
	}
}

func TestBackoffDelayHonorsRetryAfter(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		attempt    int
		sample     float64
		retryAfter *float64
		want       float64
	}{
		{"first attempt", 0, 0.5, nil, 0.25},
		{"doubled cap", 1, 0.75, nil, 0.75},
		{"quadrupled cap", 2, 0.75, nil, 1.5},
		{"maximum cap", 20, 0.5, nil, 30},
		{"zero jitter", 2, 0, nil, 0},
		{"retry-after floor", 0, 0.5, float64Ptr(10), 10},
		{"retry-after capped", 0, 0.5, float64Ptr(90), 60},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			if got := retryDelay(scenario.attempt, 0.5, 60, scenario.retryAfter, scenario.sample); got != scenario.want {
				t.Fatalf("retry delay = %g, want %g", got, scenario.want)
			}
		})
	}
}

// Gap 2: The no-progress timeout is present in the config and the Manager
// uses it to classify stalled retryable failures as terminal.
func TestNoProgressTimeoutIsConfigured(t *testing.T) {
	config := DefaultManagerConfig()
	if config.NoProgressTimeout != 3600*time.Second {
		t.Fatalf("no_progress_timeout = %v, want 1 hour", config.NoProgressTimeout)
	}
}

// Gap 3: Integrity retries exhaustion is configured.
func TestIntegrityRetriesIsConfigured(t *testing.T) {
	config := DefaultManagerConfig()
	if config.IntegrityRetries != 2 {
		t.Fatalf("integrity_retries = %d, want 2", config.IntegrityRetries)
	}
}

// Gap 4: Error redaction removes URLs, bearer tokens, and license keys.
func TestRedactErrorDetailRemovesURLs(t *testing.T) {
	input := "download failed from https://storage.example.com/file?X-Amz-Signature=abc123 after 3 retries"
	output := RedactErrorDetail(input, 1000)
	if strings.Contains(output, "storage.example.com") {
		t.Fatalf("output = %q, want the URL redacted", output)
	}
	if !strings.Contains(output, "[URL REDACTED]") {
		t.Fatalf("output = %q, want the [URL REDACTED] marker", output)
	}
	if !strings.Contains(output, "download failed from") {
		t.Fatalf("output = %q, want the-URL text preserved", output)
	}
}

func TestRedactErrorDetailRemovesBearerTokens(t *testing.T) {
	input := "server said: Bearer eyJhbGciOiJIUzI1NiJ9.secret"
	output := RedactErrorDetail(input, 1000)
	if strings.Contains(output, "eyJhbGciOiJIUzI1NiJ9") {
		t.Fatalf("output = %q, want the bearer token redacted", output)
	}
	if !strings.Contains(output, "Bearer [REDACTED]") {
		t.Fatalf("output = %q, want Bearer [REDACTED]", output)
	}
}

func TestRedactErrorDetailRemovesLicenseKeys(t *testing.T) {
	input := "license ONPRM-ABCDE-FGHIJ-KLMNO-PQRST-UVWXY rejected"
	output := RedactErrorDetail(input, 1000)
	if strings.Contains(output, "ONPRM-ABCDE") {
		t.Fatalf("output = %q, want the license key redacted", output)
	}
	if !strings.Contains(output, "[LICENSE REDACTED]") {
		t.Fatalf("output = %q, want [LICENSE REDACTED]", output)
	}
}

func TestRedactErrorDetailTruncates(t *testing.T) {
	long := strings.Repeat("x", 2000)
	output := RedactErrorDetail(long, 500)
	if len(output) != 500 {
		t.Fatalf("output length = %d, want 500", len(output))
	}
}

func TestRedactErrorDetailHandlesEmptyInput(t *testing.T) {
	output := RedactErrorDetail("", 100)
	if output != "unspecified failure" {
		t.Fatalf("output = %q, want 'unspecified failure'", output)
	}
}

func TestExtractHTTPErrorDetailFromJSON(t *testing.T) {
	body := []byte(`{"detail":"the model directory was not found at https://storage.example.com/x"}`)
	output := ExtractHTTPErrorDetail(body, 1000)
	if strings.Contains(output, "storage.example.com") {
		t.Fatalf("output = %q, want the URL redacted", output)
	}
	if !strings.Contains(output, "the model directory was not found at") {
		t.Fatalf("output = %q, want the detail text", output)
	}
}

func TestExtractHTTPErrorDetailFromPlainText(t *testing.T) {
	body := []byte("plain error with https://signed-url.example.com/path?sig=123")
	output := ExtractHTTPErrorDetail(body, 1000)
	if strings.Contains(output, "signed-url.example.com") {
		t.Fatalf("output = %q, want the URL redacted", output)
	}
}

// Gap 5: The snapshot walk with its exact error messages.
func TestSnapshotWalkCollectsObjectsAndValidatesChecksums(t *testing.T) {
	// A model with two payload files, SHA256SUMS, and a .source.json that
	// is an ordinary model file: its schema-2 file list disagrees with the
	// listing (wrong sizes, a missing file), and the walk neither reads nor
	// cross-checks it.
	shaA := strings.Repeat("a", 64)
	shaB := strings.Repeat("b", 64)
	shaSource := strings.Repeat("c", 64)
	sums := shaB + "  config.json\n" + shaSource + "  .source.json\n" + shaA + "  model.safetensors\n"
	modelFiles := map[string]int64{
		"model.safetensors": 1024,
		"config.json":       32,
		".source.json":      50,
		"SHA256SUMS":        int64(len(sums)),
	}
	var readPaths []string

	listAll := func(ctx context.Context, repository, prefix string) (*ListAllResult, error) {
		var objects []ListedObject
		for path, size := range modelFiles {
			objects = append(objects, ListedObject{RelativePath: path, Size: size})
		}
		return &ListAllResult{Objects: objects}, nil
	}
	readSmall := func(ctx context.Context, repository, relativePath string) ([]byte, error) {
		readPaths = append(readPaths, relativePath)
		if relativePath == "SHA256SUMS" {
			return []byte(sums), nil
		}
		if relativePath == ".source.json" {
			return []byte(`{"schema_version":2,"files":[{"path":"config.json","size":1}]}`), nil
		}
		return nil, nil
	}
	accessFile := func(ctx context.Context, repository, objectPath string) (*AccessGrant, error) {
		return &AccessGrant{SourceID: "src", Size: modelFiles[objectPath]}, nil
	}

	snapshot, err := SnapshotModel(
		context.Background(), listAll, readSmall, accessFile,
		"test-model", nil, true, false, nil, nil, nil,
	)
	if err != nil {
		t.Fatalf("SnapshotModel() error = %v, want nil", err)
	}
	if len(snapshot.Files) != 3 {
		t.Fatalf("files = %d, want 3 (config.json, model.safetensors, .source.json)", len(snapshot.Files))
	}
	if !slices.Equal(readPaths, []string{"SHA256SUMS"}) {
		t.Fatalf("metadata reads = %q, want only SHA256SUMS", readPaths)
	}
	if snapshot.TotalBytes != 1024+32+50 {
		t.Fatalf("total = %d, want 1106", snapshot.TotalBytes)
	}
	// Sorted by relative path; .source.json is downloaded like any file.
	if snapshot.Files[0].RelativePath != ".source.json" || snapshot.Files[0].SHA256 == nil ||
		*snapshot.Files[0].SHA256 != shaSource {
		t.Fatalf("first file = %+v, want .source.json carrying its SHA256SUMS digest", snapshot.Files[0])
	}
}

func TestSnapshotWalkRefusesAModelWithoutSHA256SUMS(t *testing.T) {
	listAll := func(ctx context.Context, repository, prefix string) (*ListAllResult, error) {
		return &ListAllResult{Objects: []ListedObject{{RelativePath: "file.bin", Size: 10}}}, nil
	}
	readSmall := func(ctx context.Context, repository, relativePath string) ([]byte, error) {
		return nil, nil
	}
	accessFile := func(ctx context.Context, repository, objectPath string) (*AccessGrant, error) {
		return &AccessGrant{SourceID: "s", Size: 10}, nil
	}
	_, err := SnapshotModel(context.Background(), listAll, readSmall, accessFile, "m", nil, true, false, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "model requires SHA256SUMS") {
		t.Fatalf("error = %v, want the SHA256SUMS requirement", err)
	}
}

func TestSnapshotWalkAcceptsAModelWithoutSourceJSON(t *testing.T) {
	sha := strings.Repeat("a", 64)
	sums := sha + "  file.bin\n"
	listAll := func(ctx context.Context, repository, prefix string) (*ListAllResult, error) {
		return &ListAllResult{Objects: []ListedObject{
			{RelativePath: "file.bin", Size: 10},
			{RelativePath: "SHA256SUMS", Size: int64(len(sums))},
		}}, nil
	}
	readSmall := func(ctx context.Context, repository, relativePath string) ([]byte, error) {
		if relativePath == "SHA256SUMS" {
			return []byte(sums), nil
		}
		return nil, nil
	}
	accessFile := func(ctx context.Context, repository, objectPath string) (*AccessGrant, error) {
		return &AccessGrant{SourceID: "s", Size: 10}, nil
	}
	snapshot, err := SnapshotModel(context.Background(), listAll, readSmall, accessFile, "m", nil, true, false, nil, nil, nil)
	if err != nil {
		t.Fatalf("SnapshotModel() error = %v, want a model without .source.json accepted", err)
	}
	if len(snapshot.Files) != 1 || snapshot.Files[0].RelativePath != "file.bin" {
		t.Fatalf("files = %+v, want only file.bin", snapshot.Files)
	}
}

func TestSnapshotWalkRefusesDuplicateObjects(t *testing.T) {
	listAll := func(ctx context.Context, repository, prefix string) (*ListAllResult, error) {
		return &ListAllResult{Objects: []ListedObject{
			{RelativePath: "file.bin", Size: 10},
			{RelativePath: "file.bin", Size: 10},
			{RelativePath: "SHA256SUMS", Size: 50},
		}}, nil
	}
	readSmall := func(ctx context.Context, repository, relativePath string) ([]byte, error) {
		return nil, nil
	}
	accessFile := func(ctx context.Context, repository, objectPath string) (*AccessGrant, error) {
		return &AccessGrant{SourceID: "s"}, nil
	}
	_, err := SnapshotModel(context.Background(), listAll, readSmall, accessFile, "m", nil, true, false, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "duplicate object") {
		t.Fatalf("error = %v, want the duplicate refusal", err)
	}
}

func TestSnapshotWalkRefusesAnEmptyModel(t *testing.T) {
	listAll := func(ctx context.Context, repository, prefix string) (*ListAllResult, error) {
		return &ListAllResult{}, nil
	}
	readSmall := func(ctx context.Context, repository, relativePath string) ([]byte, error) {
		return nil, nil
	}
	accessFile := func(ctx context.Context, repository, objectPath string) (*AccessGrant, error) {
		return &AccessGrant{SourceID: "s"}, nil
	}
	_, err := SnapshotModel(context.Background(), listAll, readSmall, accessFile, "empty", nil, true, false, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "does not exist or is empty") {
		t.Fatalf("error = %v, want the empty-model refusal", err)
	}
}

func TestSnapshotWalkRefusesChecksumInventoryMismatch(t *testing.T) {
	// SHA256SUMS lists a file that the listing doesn't have.
	sha := strings.Repeat("a", 64)
	sums := sha + "  file.bin\n" + sha + "  extra.bin\n"
	listAll := func(ctx context.Context, repository, prefix string) (*ListAllResult, error) {
		return &ListAllResult{Objects: []ListedObject{
			{RelativePath: "file.bin", Size: 10},
			{RelativePath: "SHA256SUMS", Size: int64(len(sums))},
		}}, nil
	}
	readSmall := func(ctx context.Context, repository, relativePath string) ([]byte, error) {
		if relativePath == "SHA256SUMS" {
			return []byte(sums), nil
		}
		return nil, nil
	}
	accessFile := func(ctx context.Context, repository, objectPath string) (*AccessGrant, error) {
		return &AccessGrant{SourceID: "s", Size: 10}, nil
	}
	_, err := SnapshotModel(context.Background(), listAll, readSmall, accessFile, "m", nil, true, false, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "SHA256SUMS inventory does not match") {
		t.Fatalf("error = %v, want the inventory mismatch", err)
	}
}

func float64Ptr(value float64) *float64 { return &value }

// TestParseRetryAfterRefusesShapesRFC7231Forbids pins the review finding:
// Go's ParseFloat accepts exponents ("1e3"), hexadecimal floats
// ("0x1p-2"), and the Inf and NaN names — none of which an HTTP header may
// legally carry, and each of which once flowed into a backoff as if the
// sender had sent it properly. The delay-seconds grammar gates the seconds
// branch; the legal shapes (digits, decimals, the negative
// clamp) still parse, and the HTTP-date branch is untouched.
func TestParseRetryAfterRefusesShapesRFC7231Forbids(t *testing.T) {
	for _, forbidden := range []string{"1e3", "0x1p-2", "Inf", "NaN", "1_000"} {
		if got := parseRetryAfter(forbidden); got != nil {
			t.Fatalf("parseRetryAfter(%q) = %v, want nil: the shape is not a legal delay-seconds", forbidden, *got)
		}
	}
	if got := parseRetryAfter("1.5"); got == nil || *got != 1.5 {
		t.Fatalf("parseRetryAfter(1.5) = %v, want the legal decimal", got)
	}
	if got := parseRetryAfter("120"); got == nil || *got != 120 {
		t.Fatalf("parseRetryAfter(120) = %v, want the legal whole seconds", got)
	}
	if got := parseRetryAfter("-3"); got == nil || *got != 0 {
		t.Fatalf("parseRetryAfter(-3) = %v, want the negative clamp to zero", got)
	}
}

// TestRedactErrorDetailCutsOnARuneBoundary pins the review finding: a
// byte-slice cut once split a multi-byte character in half, persisting
// invalid UTF-8 into durable rows and proto strings — evidence no reader
// could render. The cut lands on a rune boundary now.
func TestRedactErrorDetailCutsOnARuneBoundary(t *testing.T) {
	// A message of multi-byte characters whose limit lands mid-rune.
	message := strings.Repeat("模型", 64)         // each rune is 3 bytes
	redacted := RedactErrorDetail(message, 100) // 100 cuts inside a rune
	if !utf8.ValidString(redacted) {
		t.Fatalf("the redacted message is invalid UTF-8 (%d bytes); a cut must land on a rune boundary", len(redacted))
	}
	if len(redacted) > 100 {
		t.Fatalf("the redacted message = %d bytes, want at most the limit", len(redacted))
	}
}

func TestRedactErrorDetailRemovesHuggingFaceAccessTokens(t *testing.T) {
	const secret = "hf_probeNotARealToken0123456789abcdef"
	output := RedactErrorDetail("the hub answered: invalid credentials for "+secret+" in org/repo", 1000)
	if strings.Contains(output, secret) || strings.Contains(output, "probeNotARealToken") {
		t.Fatalf("output = %q, want the Hugging Face access token redacted", output)
	}
	if !strings.Contains(output, "the hub answered: invalid credentials for") || !strings.Contains(output, "in org/repo") {
		t.Fatalf("output = %q, want the text around the token kept", output)
	}
}
