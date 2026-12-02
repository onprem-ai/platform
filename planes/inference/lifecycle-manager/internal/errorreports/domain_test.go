// The node's error report models, ids, settings, own-frame finder and
// coalescing key.
//
// Vocabulary check for anyone editing this file: the row is an **error
// report**, the directory is an **error report package**, the files inside it
// are **package files**, the ids of the platform objects a failure involves
// are **involved object ids**, and the area of the platform is the **error
// report domain**. No other word is used for any of them.
package errorreports

import (
	"bytes"
	"log/slog"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

const inferenceNodeID = "f1ff3c16-cd5b-460d-8816-e3cb9a15a18b"

func testReport(overrides ...func(*Report)) Report {
	report := Report{
		ErrorReportID:   NewErrorReportID(),
		OccurredAt:      time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC),
		InferenceNodeID: inferenceNodeID,
		Domain:          DomainInferenceServices,
		Operation:       "reconcile inference service replica",
		Error: ErrorDetail{
			Code:      "container-exited",
			Message:   "Container vllm exited with code 1",
			Retryable: true,
			Context:   map[string]string{"inference_service_replica_id": "r-1"},
		},
		ExceptionClassName: "",
		SourceFile:         "lifecycle_manager/reconciliation/inference_service_replicas.py",
		SourceFunction:     "_transition",
		SourceLine:         812,
		InvolvedObjectIDs:  map[string]string{"inference_service_replica_id": "r-1"},
		CorrelationID:      "",
		PackageSizeBytes:   0,
		PackageFiles:       nil,
		EventSequence:      0,
		OccurrenceCount:    1,
		LastOccurredAt:     time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC),
		PackageState:       PackageStatePending,
		PackageStateReason: "",
	}
	for _, override := range overrides {
		override(&report)
	}
	return report
}

func TestNewErrorReportIDsAreUUIDVersionSeven(t *testing.T) {
	parsed, err := uuid.Parse(NewErrorReportID())
	if err != nil {
		t.Fatalf("NewErrorReportID() does not parse as a UUID: %v", err)
	}
	if parsed.Version() != 7 {
		t.Fatalf("NewErrorReportID() is UUID version %d, want 7", parsed.Version())
	}
}

func TestNewErrorReportIDsSortInTheOrderTheyWereMinted(t *testing.T) {
	// UUIDv7 is time-ordered, which is what makes "newest first" a plain
	// sort. The google/uuid v7 source carries the millisecond sequence
	// guarantee: every returned timestamp is strictly greater than the
	// previous one.
	minted := make([]string, 0, 50)
	for range 50 {
		minted = append(minted, NewErrorReportID())
	}
	sorted := append([]string(nil), minted...)
	sort.Strings(sorted)
	for index := range minted {
		if minted[index] != sorted[index] {
			t.Fatalf("minted ids are not in mint order at %d: %q vs sorted %q", index, minted, sorted)
		}
	}
}

func TestPackageStatesAreTheOnesTheControlPlaneStores(t *testing.T) {
	// RETRIEVING and RETRIEVED are control-plane-only states (docs/architecture/error-reports.md, "Storage on the control plane"): the
	// node never sets them, so they are not in the node's set.
	states := map[PackageState]bool{
		PackageStatePending:   true,
		PackageStateAvailable: true,
		PackageStatePartial:   true,
		PackageStateEvicted:   true,
	}
	if len(states) != 4 {
		t.Fatalf("the node's package states are %v, want exactly the four the control plane stores", states)
	}
	for _, state := range []PackageState{"RETRIEVING", "RETRIEVED"} {
		if states[state] {
			t.Fatalf("the node never sets the control-plane-only state %q", state)
		}
	}
}

func TestCoalescingKeyTheSameFailureOnTheSameObjectsSharesAKey(t *testing.T) {
	first := CoalescingKey(
		"inference-services",
		"reconcile inference service replica",
		"container-exited",
		"",
		"lifecycle_manager/reconciliation/inference_service_replicas.py",
		812,
		map[string]string{"inference_service_replica_id": "r-1"},
	)
	second := CoalescingKey(
		"inference-services",
		"reconcile inference service replica",
		"container-exited",
		"",
		"lifecycle_manager/reconciliation/inference_service_replicas.py",
		812,
		map[string]string{"inference_service_replica_id": "r-1"},
	)
	if first != second {
		t.Fatalf("the same failure on the same objects gave two keys: %q and %q", first, second)
	}
}

func TestCoalescingKeyADifferentInvolvedObjectGivesADifferentKey(t *testing.T) {
	// error-reports.md, "Coalescing": one replica crash-looping coalesces into one error
	// report, while a Docker daemon death failing ten replicas gives ten
	// error reports, because each names a different replica.
	base := func(involved map[string]string) string {
		return CoalescingKey(
			"inference-services",
			"reconcile inference service replica",
			"docker-call-failed",
			"",
			"lifecycle_manager/reconciliation/inference_service_replicas.py",
			812,
			involved,
		)
	}
	if base(map[string]string{"inference_service_replica_id": "r-1"}) ==
		base(map[string]string{"inference_service_replica_id": "r-2"}) {
		t.Fatal("two failures on two different replicas share a coalescing key")
	}
	// A daemon death failing ten replicas gives ten reports: every replica's
	// key differs.
	keys := make(map[string]bool)
	for replica := 1; replica <= 10; replica++ {
		keys[base(map[string]string{
			"inference_service_replica_id": "r-" + strconv.Itoa(replica),
		})] = true
	}
	if len(keys) != 10 {
		t.Fatalf("ten failed replicas produced %d distinct keys, want 10", len(keys))
	}
}

func TestCoalescingKeyDoesNotDependOnMappingOrder(t *testing.T) {
	// Go map iteration order is randomized, so computing the key for the same
	// mapping many times is the honest order-independence test.
	first := CoalescingKey(
		"model-weights",
		"reconcile model weight download",
		"model-weight-download-failed",
		"",
		"lifecycle_manager/reconciliation/model_weights.py",
		560,
		map[string]string{"a": "1", "b": "2"},
	)
	for range 100 {
		if again := CoalescingKey(
			"model-weights",
			"reconcile model weight download",
			"model-weight-download-failed",
			"",
			"lifecycle_manager/reconciliation/model_weights.py",
			560,
			map[string]string{"a": "1", "b": "2"},
		); again != first {
			t.Fatalf("the coalescing key changed with mapping order: %q vs %q", again, first)
		}
	}
}

// TestCoalescingKeyMatchesPinnedDigests pins the coalescing key's frozen
// format: golden digests for these fixed inputs. This node reads databases
// written by earlier releases after an upgrade and matches rows on this
// text, so the key's bytes are frozen — including on the inputs where a
// naive json.Marshal would drift:
// HTML characters Go escapes by default, non-ASCII and astral runes
// escaped as \uXXXX and surrogate pairs, the control characters
// with short escapes, DEL, and an empty involved-ids mapping.
func TestCoalescingKeyMatchesPinnedDigests(t *testing.T) {
	cases := []struct {
		name                                                         string
		domain, operation, errorCode, exceptionClassName, sourceFile string
		sourceLine                                                   int
		involvedObjectIDs                                            map[string]string
		goldenDigest                                                 string
	}{
		{
			name:               "the pinned failure inputs",
			domain:             "inference-services",
			operation:          "reconcile inference service replica",
			errorCode:          "container-exited",
			exceptionClassName: "",
			sourceFile:         "lifecycle_manager/reconciliation/inference_service_replicas.py",
			sourceLine:         812,
			involvedObjectIDs:  map[string]string{"inference_service_replica_id": "r-1"},
			goldenDigest:       "a6ca01d5df2ba34deddf0b50babf19ba2e298bb10f101bd2078abe8c77e93986",
		},
		{
			name:               "two involved ids, sorted by key",
			domain:             "inference-services",
			operation:          "reconcile inference service replica",
			errorCode:          "docker-call-failed",
			exceptionClassName: "",
			sourceFile:         "lifecycle_manager/reconciliation/inference_service_replicas.py",
			sourceLine:         812,
			involvedObjectIDs: map[string]string{
				"inference_service_replica_id": "r-2",
				"inference_service_id":         "svc-1",
			},
			goldenDigest: "0883aa885ec6e88bdc1493c824f1037553a352e284c3dd70199fbbf4d29d6d7f",
		},
		{
			name:               "HTML characters Go's json.Marshal escapes by default",
			domain:             "inference-nodes",
			operation:          "fetch <weights> & <images>",
			errorCode:          "unexpected-exception",
			exceptionClassName: "sqlalchemy.exc.IntegrityError",
			sourceFile:         "lifecycle_manager/main.py",
			sourceLine:         519,
			involvedObjectIDs: map[string]string{
				"inference_node_id": "n-1",
				"correlation_id":    "c<&>1",
			},
			goldenDigest: "7fa063e78091ac2b850866fe12d295005c2b9d7cc6ec89757b87363be741833b",
		},
		{
			name:               "non-ASCII and an astral character as \\uXXXX escapes",
			domain:             "model-weights",
			operation:          "télécharger les poids 🚀 du modèle",
			errorCode:          "model-weight-download-failed",
			exceptionClassName: "httpx.ConnectError",
			sourceFile:         "lifecycle_manager/reconciliation/model_weights.py",
			sourceLine:         560,
			involvedObjectIDs: map[string]string{
				"model_weight_directory": "Qwen3-8B-é",
				"provider":               "onprem-ai",
			},
			goldenDigest: "02a3080162b064cb187262e9e616daa31d4d82ae6d63716d7b26447180a59950",
		},
		{
			name:               "control characters, their short escapes, and DEL",
			domain:             "model-images",
			operation:          "pull image\a backspace\b formfeed\f newline\n tab\t del\x7f end",
			errorCode:          "model-image-pull-failed",
			exceptionClassName: "",
			sourceFile:         "lifecycle_manager/reconciliation/model_images.py",
			sourceLine:         530,
			involvedObjectIDs:  map[string]string{"model_image_id": "m\ti\x7f"},
			goldenDigest:       "7f66fe00afa4215269bea2d151b90206da817266990cd452b080baece3226a6b",
		},
		{
			name:               "no involved object ids at all",
			domain:             "inference-nodes",
			operation:          "inference node process start",
			errorCode:          "unclean-shutdown",
			exceptionClassName: "",
			sourceFile:         "lifecycle_manager/error_reports/start_marker.py",
			sourceLine:         0,
			involvedObjectIDs:  map[string]string{},
			goldenDigest:       "34a53b1b6bb13dacab93a9d331dbeb0c7aba8f3ea64ee71c1db42525a882cdcf",
		},
		{
			name:               "a zero line and key-ordered ids",
			domain:             "model-weights",
			operation:          "reconcile model weight download",
			errorCode:          "model-weight-download-failed",
			exceptionClassName: "",
			sourceFile:         "lifecycle_manager/reconciliation/model_weights.py",
			sourceLine:         0,
			involvedObjectIDs:  map[string]string{"z-last": "1", "a-first": "2"},
			goldenDigest:       "11002fe0a0e83039677ff83ecf19df619be016c4a2ffe8ebbf93b4b4336c4f43",
		},
	}
	for _, c := range cases {
		if got := CoalescingKey(
			c.domain, c.operation, c.errorCode, c.exceptionClassName, c.sourceFile,
			c.sourceLine, c.involvedObjectIDs,
		); got != c.goldenDigest {
			t.Errorf("%s: CoalescingKey() = %q, want the pinned digest %q",
				c.name, got, c.goldenDigest)
		}
	}
}

// TestCoalescingKeyPayloadBytesArePinned pins the exact payload
// bytes for the cases where a naive Go marshal drifts, in the canonical
// compact JSON spelling.
func TestCoalescingKeyPayloadBytesArePinned(t *testing.T) {
	cases := []struct {
		name                                                         string
		domain, operation, errorCode, exceptionClassName, sourceFile string
		sourceLine                                                   int
		involvedObjectIDs                                            map[string]string
		goldenPayload                                                string
	}{
		{
			name:               "HTML characters kept raw",
			domain:             "inference-nodes",
			operation:          "fetch <weights> & <images>",
			errorCode:          "unexpected-exception",
			exceptionClassName: "sqlalchemy.exc.IntegrityError",
			sourceFile:         "lifecycle_manager/main.py",
			sourceLine:         519,
			involvedObjectIDs: map[string]string{
				"inference_node_id": "n-1",
				"correlation_id":    "c<&>1",
			},
			goldenPayload: `["inference-nodes","fetch <weights> & <images>","unexpected-exception",` +
				`"sqlalchemy.exc.IntegrityError","lifecycle_manager/main.py",519,` +
				`[["correlation_id","c<&>1"],["inference_node_id","n-1"]]]`,
		},
		{
			name:               "non-ASCII escaped, astral as a surrogate pair",
			domain:             "model-weights",
			operation:          "télécharger les poids 🚀 du modèle",
			errorCode:          "model-weight-download-failed",
			exceptionClassName: "httpx.ConnectError",
			sourceFile:         "lifecycle_manager/reconciliation/model_weights.py",
			sourceLine:         560,
			involvedObjectIDs: map[string]string{
				"model_weight_directory": "Qwen3-8B-é",
				"provider":               "onprem-ai",
			},
			goldenPayload: `["model-weights","t\u00e9l\u00e9charger les poids \ud83d\ude80 du mod\u00e8le",` +
				`"model-weight-download-failed","httpx.ConnectError",` +
				`"lifecycle_manager/reconciliation/model_weights.py",560,` +
				`[["model_weight_directory","Qwen3-8B-\u00e9"],["provider","onprem-ai"]]]`,
		},
		{
			name:               "control characters and DEL as escapes",
			domain:             "model-images",
			operation:          "pull image\a backspace\b formfeed\f newline\n tab\t del\x7f end",
			errorCode:          "model-image-pull-failed",
			exceptionClassName: "",
			sourceFile:         "lifecycle_manager/reconciliation/model_images.py",
			sourceLine:         530,
			involvedObjectIDs:  map[string]string{"model_image_id": "m\ti\x7f"},
			goldenPayload: `["model-images","pull image\u0007 backspace\b formfeed\f newline\n ` +
				`tab\t del\u007f end","model-image-pull-failed","",` +
				`"lifecycle_manager/reconciliation/model_images.py",530,` +
				`[["model_image_id","m\ti\u007f"]]]`,
		},
		{
			name:               "an empty involved-ids mapping is an empty array",
			domain:             "inference-nodes",
			operation:          "inference node process start",
			errorCode:          "unclean-shutdown",
			exceptionClassName: "",
			sourceFile:         "lifecycle_manager/error_reports/start_marker.py",
			sourceLine:         0,
			involvedObjectIDs:  map[string]string{},
			goldenPayload: `["inference-nodes","inference node process start","unclean-shutdown","",` +
				`"lifecycle_manager/error_reports/start_marker.py",0,[]]`,
		},
	}
	for _, c := range cases {
		if got := coalescingKeyPayload(
			c.domain, c.operation, c.errorCode, c.exceptionClassName, c.sourceFile,
			c.sourceLine, c.involvedObjectIDs,
		); got != c.goldenPayload {
			t.Errorf("%s: payload =\n  %s\nwant the pinned bytes\n  %s", c.name, got, c.goldenPayload)
		}
	}
}

func TestResolveErrorReportSettingsDefaultsWhenDesiredStateNamesNothing(t *testing.T) {
	dataDirectory := t.TempDir()
	for name, desiredState := range map[string]*platformv1.DesiredState{
		"a nil desired state":        nil,
		"no error report settings":   {},
		"settings present but empty": {ErrorReports: &platformv1.ErrorReportSettings{}},
	} {
		resolved := ResolveErrorReportSettings(desiredState, dataDirectory)
		if resolved.PackageDirectory != filepath.Join(dataDirectory, "error-reports") {
			t.Fatalf("%s: package directory = %q, want %q",
				name, resolved.PackageDirectory, filepath.Join(dataDirectory, "error-reports"))
		}
		if resolved.PackageCapBytes != DefaultPackageCapBytes {
			t.Fatalf("%s: package cap = %d, want the default %d", name, resolved.PackageCapBytes, DefaultPackageCapBytes)
		}
	}
	if DefaultPackageCapBytes != 2*1024*1024*1024 {
		t.Fatalf("the default package cap is %d, want 2 GiB", DefaultPackageCapBytes)
	}
}

func TestResolveErrorReportSettingsDesiredStateWinsWhenItNamesThem(t *testing.T) {
	desiredState := &platformv1.DesiredState{
		ErrorReports: &platformv1.ErrorReportSettings{
			PackageDirectory: "/srv/error-reports",
			PackageCapBytes:  5 * 1024 * 1024 * 1024,
		},
	}
	resolved := ResolveErrorReportSettings(desiredState, t.TempDir())
	if resolved.PackageDirectory != "/srv/error-reports" {
		t.Fatalf("package directory = %q, want the configured /srv/error-reports", resolved.PackageDirectory)
	}
	if resolved.PackageCapBytes != 5*1024*1024*1024 {
		t.Fatalf("package cap = %d, want the configured 5 GiB", resolved.PackageCapBytes)
	}
}

func TestResolveErrorReportSettingsARelativePackageDirectoryIsRefused(t *testing.T) {
	// Spec 4.4: the package directory is an absolute path. A relative one
	// would put every package under whatever directory the node happens to be
	// running in — a different place for the lifecycle manager, the collector
	// child and the CLI — so it is refused and logged, and the default is
	// resolved instead.
	desiredState := &platformv1.DesiredState{
		ErrorReports: &platformv1.ErrorReportSettings{PackageDirectory: "error-reports"},
	}
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	dataDirectory := t.TempDir()
	resolved := ResolveErrorReportSettings(desiredState, dataDirectory)

	if resolved.PackageDirectory != filepath.Join(dataDirectory, "error-reports") {
		t.Fatalf("package directory = %q, want the default %q",
			resolved.PackageDirectory, filepath.Join(dataDirectory, "error-reports"))
	}
	message := logged.String()
	if !strings.Contains(message, "'error-reports'") {
		t.Fatalf("the refusal log does not name the refused directory in the expected quoting: %q", message)
	}
	if !strings.Contains(message, "absolute") {
		t.Fatalf("the refusal log does not say the path is not absolute: %q", message)
	}
}

func TestResolveErrorReportSettingsANegativePackageCapIsRefused(t *testing.T) {
	// A cap that reads as negative matches no byte total in the eviction
	// loop (nothing is <= a negative number), so taking it literally would
	// evict every package on the node, oldest first -- including the one
	// the collector just finished writing. The proto field is an unsigned
	// 64-bit count, so the negative reading arrives as wraparound: a
	// configured value of 2^64-1024 bytes reads as int64 -1024. The
	// refusal is logged and the default resolved, the same rule as the
	// unusable directory above: a defect in the control plane's settings
	// must never wipe this node's error report packages.
	desiredState := &platformv1.DesiredState{
		ErrorReports: &platformv1.ErrorReportSettings{PackageCapBytes: ^uint64(0) - 1023},
	}
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	resolved := ResolveErrorReportSettings(desiredState, t.TempDir())

	if resolved.PackageCapBytes != DefaultPackageCapBytes {
		t.Fatalf("package cap = %d, want the default %d after the refusal", resolved.PackageCapBytes, DefaultPackageCapBytes)
	}
	message := logged.String()
	if !strings.Contains(message, "-1024") {
		t.Fatalf("the refusal log does not name the cap's wrapped reading: %q", message)
	}
}

func TestResolveErrorReportSettingsAnAbsolutePackageDirectoryIsUsed(t *testing.T) {
	dataDirectory := t.TempDir()
	absolute := dataDirectory + "/elsewhere"
	desiredState := &platformv1.DesiredState{
		ErrorReports: &platformv1.ErrorReportSettings{PackageDirectory: absolute},
	}
	resolved := ResolveErrorReportSettings(desiredState, dataDirectory)
	if resolved.PackageDirectory != absolute {
		t.Fatalf("package directory = %q, want the configured %q", resolved.PackageDirectory, absolute)
	}
}

func TestResolveErrorReportSettingsAZeroCapMeansTheDefault(t *testing.T) {
	desiredState := &platformv1.DesiredState{
		ErrorReports: &platformv1.ErrorReportSettings{PackageCapBytes: 0},
	}
	resolved := ResolveErrorReportSettings(desiredState, t.TempDir())
	if resolved.PackageCapBytes != DefaultPackageCapBytes {
		t.Fatalf("package cap = %d, want the default %d for a zero cap", resolved.PackageCapBytes, DefaultPackageCapBytes)
	}
}

func TestInnermostOwnFrameNamesTheModuleRelativeFileFunctionAndLine(t *testing.T) {
	// SourceFile is module-relative so the control plane can link to it.
	location := innermostOwnFrame(captureStackHere())
	if location.SourceFile != "internal/errorreports/domain_test.go" {
		t.Fatalf("source file = %q, want internal/errorreports/domain_test.go", location.SourceFile)
	}
	if strings.HasPrefix(location.SourceFile, "/") {
		t.Fatalf("source file = %q, want it relative, not absolute", location.SourceFile)
	}
	if location.SourceFunction != "captureStackHere" {
		t.Fatalf("source function = %q, want captureStackHere", location.SourceFunction)
	}
	if location.SourceLine <= 0 {
		t.Fatalf("source line = %d, want the frame's own line", location.SourceLine)
	}
}

func captureStackHere() []byte {
	buffer := make([]byte, 16*1024)
	written := runtime.Stack(buffer, false)
	return buffer[:written]
}

func TestInnermostOwnFrameSkipsFramesOutsideThisModule(t *testing.T) {
	foreignStack := []byte(`goroutine 1 [running]:
fmt.Errorf({0x0, 0x0}, {0x0, 0x0}, {0x0, 0x0})
	/usr/local/go/src/fmt/errors.go:52 +0x1c
created by main.main in goroutine 1
	/app/main.go:10 +0x1d
`)
	if location := innermostOwnFrame(foreignStack); location != (sourceLocation{}) {
		t.Fatalf("a stack with no frame of this module gave %v, want the empty location", location)
	}
}

func TestInnermostOwnFrameAnEmptyStackGivesAnEmptyLocation(t *testing.T) {
	if location := innermostOwnFrame(nil); location != (sourceLocation{}) {
		t.Fatalf("an empty stack gave %v, want the empty location", location)
	}
}

func TestInnermostOwnFrameTakesTheDeepestOwnFrame(t *testing.T) {
	// The deepest frame listed first is the innermost one in this module's
	// code — the reversed walk takes the deepest frame inside its source
	// root.
	stack := []byte(`goroutine 1 [running]:
github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports.(*Writer).RecordErrorReport(...)
	/src/internal/errorreports/writer.go:273 +0xf2
net/http.(*Client).do(...)
	/usr/local/go/src/net/http/client.go:280 +0x9fe
`)
	location := innermostOwnFrame(stack)
	if location.SourceFile != "internal/errorreports/writer.go" {
		t.Fatalf("source file = %q, want internal/errorreports/writer.go", location.SourceFile)
	}
	if location.SourceFunction != "RecordErrorReport" {
		t.Fatalf("source function = %q, want the method's own name RecordErrorReport", location.SourceFunction)
	}
	if location.SourceLine != 273 {
		t.Fatalf("source line = %d, want 273", location.SourceLine)
	}
}

func TestLocalRecordReadsTheSendTimeFieldsOffTheReport(t *testing.T) {
	occurredAt := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	repeatedAt := time.Date(2026, 9, 6, 12, 3, 0, 0, time.UTC)
	record := LocalRecord{
		Report: Report{
			OccurredAt:         occurredAt,
			OccurrenceCount:    4,
			LastOccurredAt:     repeatedAt,
			PackageState:       PackageStatePartial,
			PackageStateReason: "The error report collector ended with exit status 3.",
		},
		CoalescingKey: "key",
		PackagePath:   "/packages/report",
	}
	if record.OccurrenceCount() != 4 {
		t.Fatalf("OccurrenceCount() = %d, want 4", record.OccurrenceCount())
	}
	if !record.LastOccurredAt().Equal(repeatedAt) {
		t.Fatalf("LastOccurredAt() = %v, want %v", record.LastOccurredAt(), repeatedAt)
	}
	if record.PackageState() != PackageStatePartial {
		t.Fatalf("PackageState() = %q, want PARTIAL", record.PackageState())
	}
	if record.PackageStateReason() != "The error report collector ended with exit status 3." {
		t.Fatalf("PackageStateReason() = %q", record.PackageStateReason())
	}
	// A report that never repeated falls back to its first occurrence.
	fresh := LocalRecord{Report: Report{OccurredAt: occurredAt}}
	if !fresh.LastOccurredAt().Equal(occurredAt) {
		t.Fatalf("LastOccurredAt() = %v, want the occurred-at fallback %v", fresh.LastOccurredAt(), occurredAt)
	}
}
