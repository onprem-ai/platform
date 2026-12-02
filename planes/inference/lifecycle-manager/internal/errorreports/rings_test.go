// The three in-process rings stage 1 copies: the log ring (fifteen minutes, at most
// 5000 lines, redacted as formatted), the telemetry sample ring and the
// connection message ring live in the lifecycle manager process and nowhere
// else, so the seed copies them before anything else. docs/architecture/error-reports.md, "Design rules":
// every window is the same fifteen minutes, so the files line up when read
// side by side.
package errorreports

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

const ringsInferenceNodeID = "f1ff3c16-cd5b-460d-8816-e3cb9a15a18b"

// ringsTelemetry carries a second GPU whose
// model name needs escaping and whose zero values pin the "0.0" float
// spelling.
func ringsTelemetry(cpu float64) *platformv1.NodeTelemetry {
	return &platformv1.NodeTelemetry{
		InferenceNodeId: ringsInferenceNodeID,
		Host: &platformv1.HostTelemetry{
			CpuUtilizationPercent: cpu,
			MemoryTotalBytes:      64 << 30,
			MemoryUsedBytes:       8 << 30,
		},
		GpuDevices: []*platformv1.GpuTelemetry{
			{
				GpuUuid:               "GPU-1",
				PciBusId:              "0000:01:00.0",
				Vendor:                "NVIDIA",
				ModelName:             "RTX 6000 Ada",
				VramTotalBytes:        48 << 30,
				VramUsedBytes:         1 << 30,
				GpuUtilizationPercent: 42,
				TemperatureCelsius:    61,
				PowerUsageWatts:       180,
			},
			{
				GpuUuid:               "GPU-2",
				PciBusId:              "0000:02:00.0",
				Vendor:                "AMD",
				ModelName:             `Weird "GPU"\model`,
				VramTotalBytes:        1 << 30,
				VramUsedBytes:         1 << 29,
				GpuUtilizationPercent: 0,
				TemperatureCelsius:    0,
				PowerUsageWatts:       0,
			},
		},
	}
}

// logThrough records one line through a logger built on the ring's wrapping
// handler, the way the node's own logging reaches the ring.
func logThrough(ring *logRing, next slog.Handler, level slog.Level, message string, attributes ...any) {
	logger := slog.New(ring.WrapHandler(next))
	switch level {
	case slog.LevelDebug:
		logger.Debug(message, attributes...)
	case slog.LevelInfo:
		logger.Info(message, attributes...)
	case slog.LevelWarn:
		logger.Warn(message, attributes...)
	default:
		logger.Error(message, attributes...)
	}
}

func TestLogRingKeepsFormattedLinesAndRedactsThem(t *testing.T) {
	ring := newLogRing()
	logThrough(ring, nil, slog.LevelError,
		"pulling from https://storage.test/a?X-Amz-Signature=abc123")

	lines := ring.Lines(CaptureWindowSeconds)
	if len(lines) != 1 {
		t.Fatalf("lines = %d, want 1", len(lines))
	}
	if strings.Contains(lines[0], "abc123") {
		t.Fatalf("the signed-URL signature survived into the ring: %q", lines[0])
	}
	if !strings.Contains(lines[0], "storage.test") {
		t.Fatalf("the non-secret detail was lost: %q", lines[0])
	}
	// The ring's line format: `%(asctime)s %(levelname)s %(name)s
	// %(message)s` — asctime with comma milliseconds (23 characters, spaces
	// inside), the level name, the logger name (the logging caller's
	// package, module-relative), the message.
	timestamp := lines[0][:23]
	if timestamp[19] != ',' || timestamp[4] != '-' || timestamp[10] != ' ' {
		t.Fatalf("the timestamp is not '2006-01-02 15:04:05,000': %q", timestamp)
	}
	rest := strings.SplitN(lines[0][24:], " ", 3)
	if len(rest) != 3 {
		t.Fatalf("the line behind the timestamp is %q, want level name message", lines[0][24:])
	}
	if rest[0] != "ERROR" {
		t.Fatalf("the level name = %q, want ERROR", rest[0])
	}
	if rest[1] != "internal/errorreports" {
		t.Fatalf("the logger name = %q, want the logging caller's package", rest[1])
	}
	if !strings.HasPrefix(rest[2], "pulling from https://storage.test/a?") {
		t.Fatalf("the message = %q, want the redacted pull line", rest[2])
	}
}

func TestLogRingSpellsWarnAsWarningAndJoinsAttributesIntoTheMessage(t *testing.T) {
	ring := newLogRing()
	logger := slog.New(ring.WrapHandler(nil))
	logger.Warn("reconcile slowed", "inference_service_replica_id", "r-1", "attempts", 3)

	lines := ring.Lines(CaptureWindowSeconds)
	if len(lines) != 1 {
		t.Fatalf("lines = %d, want 1", len(lines))
	}
	if !strings.Contains(lines[0], " WARNING ") {
		t.Fatalf("WARN was not spelled out as WARNING: %q", lines[0])
	}
	if !strings.HasSuffix(lines[0], "reconcile slowed inference_service_replica_id=r-1 attempts=3") {
		t.Fatalf("the attributes did not join the message: %q", lines[0])
	}
}

func TestLogRingKeepsAtMostFiveThousandLines(t *testing.T) {
	ring := newLogRing()
	handler := ring.WrapHandler(nil)
	for index := 0; index < logRingMaxLines+100; index++ {
		// Seeding the ring under test; its handler cannot fail here.
		_ = handler.Handle(context.Background(), slog.NewRecord(
			time.Now(), slog.LevelInfo, fmt.Sprintf("line %d", index), 0,
		))
	}

	lines := ring.Lines(CaptureWindowSeconds)

	if logRingMaxLines != 5000 {
		t.Fatalf("logRingMaxLines = %d, want 5000", logRingMaxLines)
	}
	if len(lines) != logRingMaxLines {
		t.Fatalf("lines = %d, want %d (the bound)", len(lines), logRingMaxLines)
	}
	if !strings.HasSuffix(lines[len(lines)-1], "line 5099") {
		t.Fatalf("the newest line is %q, want 'line 5099' (the oldest were dropped)",
			lines[len(lines)-1])
	}
}

func TestLogRingDropsLinesOlderThanTheWindow(t *testing.T) {
	ring := newLogRing()
	handler := ring.WrapHandler(nil)
	// Seeding the ring under test; its handler cannot fail here.
	_ = handler.Handle(context.Background(), slog.NewRecord(
		time.Now().Add(-20*time.Minute), slog.LevelInfo, "old", 0,
	))
	// Seeding the ring under test; its handler cannot fail here.
	_ = handler.Handle(context.Background(), slog.NewRecord(
		time.Now(), slog.LevelInfo, "recent", 0,
	))

	lines := ring.Lines(CaptureWindowSeconds)

	if len(lines) != 1 {
		t.Fatalf("lines = %d, want 1 (the window filter)", len(lines))
	}
	if !strings.HasSuffix(lines[0], "recent") {
		t.Fatalf("lines[0] = %q, want the recent one", lines[0])
	}
}

// unformattableValue is an attribute value whose rendering misbehaves: the
// ring must keep the reason it could not be formatted, never raise into the
// logging call that produced the line, and never lose the line.
type unformattableValue struct{}

func (unformattableValue) String() string { panic("no") }

func TestALogLineThatCannotBeFormattedNeverRaisesIntoTheLogger(t *testing.T) {
	// Capture code can never raise into its caller, and a log handler is
	// capture code that runs on every log line the node writes. slog renders
	// a value whose formatting misbehaves as `%!v(PANIC=…)` — its own
	// "could not be formatted" line — so the
	// line is kept with the reason in it, never dropped, and never raises.
	ring := newLogRing()
	defer func() {
		if recovered := recover(); recovered != nil {
			t.Fatalf("the ring raised into the logger: %v", recovered)
		}
	}()
	logThrough(ring, nil, slog.LevelError, "a record with a hostile value", "value", unformattableValue{})

	lines := ring.Lines(CaptureWindowSeconds)
	if len(lines) != 1 {
		t.Fatalf("lines = %d, want 1 (the line is kept, not dropped)", len(lines))
	}
	if !strings.Contains(lines[0], "a record with a hostile value") {
		t.Fatalf("the line lost the message: %q", lines[0])
	}
	if !strings.Contains(lines[0], "%!v(PANIC=String method: no)") {
		t.Fatalf("the line is not kept with the reason the value could not be formatted: %q", lines[0])
	}
}

// recordingNextHandler captures what the wrapping handler forwards, so the
// ring can be checked for being a tap rather than a replacement.
type recordingNextHandler struct {
	mu      sync.Mutex
	handled []string
	levels  []slog.Level
	attrs   []string
	grouped bool
}

func (h *recordingNextHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordingNextHandler) Handle(_ context.Context, record slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.handled = append(h.handled, record.Message)
	h.levels = append(h.levels, record.Level)
	return nil
}

func (h *recordingNextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, attr := range attrs {
		h.attrs = append(h.attrs, attr.Key)
	}
	return h
}

func (h *recordingNextHandler) WithGroup(name string) slog.Handler {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.grouped = true
	return h
}

func TestTheLogRingForwardsToTheNextHandler(t *testing.T) {
	ring := newLogRing()
	next := &recordingNextHandler{}
	logThrough(ring, next, slog.LevelError, "one line through the tap")

	if len(next.handled) != 1 || next.handled[0] != "one line through the tap" {
		t.Fatalf("the next handler saw %v, want the one line forwarded", next.handled)
	}
	if len(ring.Lines(CaptureWindowSeconds)) != 1 {
		t.Fatal("the ring did not record the line it forwarded")
	}
}

func TestDerivedLoggersKeepFeedingTheRing(t *testing.T) {
	// A logger derived with WithAttrs or WithGroup still reaches the ring:
	// the wrapper re-wraps whatever next returns, so no derived logger can
	// skip the tap.
	ring := newLogRing()
	logger := slog.New(ring.WrapHandler(nil)).With("inference_service_replica_id", "r-1")
	logger.Info("a line through a derived logger")

	lines := ring.Lines(CaptureWindowSeconds)
	if len(lines) != 1 {
		t.Fatalf("lines = %d, want 1", len(lines))
	}
	if !strings.Contains(lines[0], "inference_service_replica_id=r-1") {
		t.Fatalf("the derived logger's attribute was lost: %q", lines[0])
	}
	if !strings.HasSuffix(lines[0], "a line through a derived logger inference_service_replica_id=r-1") {
		t.Fatalf("the derived logger's line lost its message or its bound attribute: %q", lines[0])
	}
}

func TestInstallingTheRingOnTheDefaultLoggerRecordsEachLineExactlyOnce(t *testing.T) {
	// The Go install: the process owns a root sink, the ring wraps it, and
	// the wrapped handler becomes the default logger. One root logger means
	// one line reaches the ring exactly once — the property a single root
	// logger preserves.
	//
	// The root sink here is one the process built, not the implicit default
	// handler: the default handler forwards through the log package, whose
	// default output slog.SetDefault repoints at the newly installed logger,
	// so wrapping it would make every line loop back into the ring forever.
	// Uninstalling is installing the bare sink as the default again, which
	// repoints the log package's output at the sink — no tap, no residue
	// (both documented on WrapHandler).
	previous := slog.Default()
	rootSink := slog.New(slog.NewTextHandler(io.Discard, nil))
	ring := newLogRing()
	slog.SetDefault(slog.New(ring.WrapHandler(rootSink.Handler())))
	defer slog.SetDefault(previous)

	slog.Info("one line via the default logger")

	lines := ring.Lines(CaptureWindowSeconds)
	if len(lines) != 1 {
		t.Fatalf("lines = %d, want 1 (one root logger, one line once)", len(lines))
	}
	if !strings.HasSuffix(lines[0], "one line via the default logger") {
		t.Fatalf("lines[0] = %q", lines[0])
	}

	// Uninstalling stops the recording: the ring keeps what it had and takes
	// nothing new.
	slog.SetDefault(rootSink)
	count := len(ring.Lines(CaptureWindowSeconds))
	slog.Info("a line after the uninstall")
	if len(ring.Lines(CaptureWindowSeconds)) != count {
		t.Fatal("the ring recorded a line after it was uninstalled")
	}
}

func TestTelemetryRingKeepsSamplesInsideTheWindowOnly(t *testing.T) {
	ring := newTelemetryRing()
	ring.Record(ringsTelemetry(12.5), time.Now().UTC().Add(-20*time.Minute))
	ring.Record(ringsTelemetry(99.0), time.Now().UTC())

	samples := ring.Samples(CaptureWindowSeconds)

	if len(samples) != 1 {
		t.Fatalf("samples = %d, want 1 (the window filter)", len(samples))
	}
	if samples[0].CPUUtilizationPercent != 99.0 {
		t.Fatalf("cpu = %v, want the recent sample's 99.0", samples[0].CPUUtilizationPercent)
	}
	if samples[0].GPUDevices[0].GPUUUID != "GPU-1" || samples[0].GPUDevices[1].ModelName != `Weird "GPU"\model` {
		t.Fatalf("the pinned scalar fields did not convert: %+v", samples[0].GPUDevices)
	}
	if samples[0].InferenceNodeID != ringsInferenceNodeID {
		t.Fatalf("inference_node_id = %q", samples[0].InferenceNodeID)
	}
}

func TestTelemetryRingKeepsAtMostOneThousandSamples(t *testing.T) {
	ring := newTelemetryRing()
	for index := 0; index < telemetryRingMaxSamples+50; index++ {
		ring.Record(ringsTelemetry(float64(index)), time.Now().UTC())
	}
	if samples := ring.Samples(CaptureWindowSeconds); len(samples) != telemetryRingMaxSamples {
		t.Fatalf("samples = %d, want %d (the bound)", len(samples), telemetryRingMaxSamples)
	}
}

// metricsHistoryGolden is the exact text renderMetricsHistory produces for
// the fixture sample below: the eight `# TYPE` headers, per-sample grouping,
// the full label sets in the pinned order, the stable float spellings,
// millisecond timestamps, escaped label values, a trailing newline, and no
// `# EOF`.
const metricsHistoryGolden = `# TYPE onprem_ai_inference_node_cpu_utilization_percent gauge
# TYPE onprem_ai_inference_node_memory_total_bytes gauge
# TYPE onprem_ai_inference_node_memory_used_bytes gauge
# TYPE onprem_ai_gpu_vram_total_bytes gauge
# TYPE onprem_ai_gpu_vram_used_bytes gauge
# TYPE onprem_ai_gpu_utilization_percent gauge
# TYPE onprem_ai_gpu_temperature_celsius gauge
# TYPE onprem_ai_gpu_power_usage_watts gauge
onprem_ai_inference_node_cpu_utilization_percent{inference_node_id="f1ff3c16-cd5b-460d-8816-e3cb9a15a18b"} 12.5 1788696000000
onprem_ai_inference_node_memory_total_bytes{inference_node_id="f1ff3c16-cd5b-460d-8816-e3cb9a15a18b"} 68719476736.0 1788696000000
onprem_ai_inference_node_memory_used_bytes{inference_node_id="f1ff3c16-cd5b-460d-8816-e3cb9a15a18b"} 8589934592.0 1788696000000
onprem_ai_gpu_vram_total_bytes{inference_node_id="f1ff3c16-cd5b-460d-8816-e3cb9a15a18b",gpu_uuid="GPU-1",pci_bus_id="0000:01:00.0",vendor="NVIDIA",model_name="RTX 6000 Ada"} 51539607552.0 1788696000000
onprem_ai_gpu_vram_used_bytes{inference_node_id="f1ff3c16-cd5b-460d-8816-e3cb9a15a18b",gpu_uuid="GPU-1",pci_bus_id="0000:01:00.0",vendor="NVIDIA",model_name="RTX 6000 Ada"} 1073741824.0 1788696000000
onprem_ai_gpu_utilization_percent{inference_node_id="f1ff3c16-cd5b-460d-8816-e3cb9a15a18b",gpu_uuid="GPU-1",pci_bus_id="0000:01:00.0",vendor="NVIDIA",model_name="RTX 6000 Ada"} 42.0 1788696000000
onprem_ai_gpu_temperature_celsius{inference_node_id="f1ff3c16-cd5b-460d-8816-e3cb9a15a18b",gpu_uuid="GPU-1",pci_bus_id="0000:01:00.0",vendor="NVIDIA",model_name="RTX 6000 Ada"} 61.0 1788696000000
onprem_ai_gpu_power_usage_watts{inference_node_id="f1ff3c16-cd5b-460d-8816-e3cb9a15a18b",gpu_uuid="GPU-1",pci_bus_id="0000:01:00.0",vendor="NVIDIA",model_name="RTX 6000 Ada"} 180.0 1788696000000
onprem_ai_gpu_vram_total_bytes{inference_node_id="f1ff3c16-cd5b-460d-8816-e3cb9a15a18b",gpu_uuid="GPU-2",pci_bus_id="0000:02:00.0",vendor="AMD",model_name="Weird \"GPU\"\\model"} 1073741824.0 1788696000000
onprem_ai_gpu_vram_used_bytes{inference_node_id="f1ff3c16-cd5b-460d-8816-e3cb9a15a18b",gpu_uuid="GPU-2",pci_bus_id="0000:02:00.0",vendor="AMD",model_name="Weird \"GPU\"\\model"} 536870912.0 1788696000000
onprem_ai_gpu_utilization_percent{inference_node_id="f1ff3c16-cd5b-460d-8816-e3cb9a15a18b",gpu_uuid="GPU-2",pci_bus_id="0000:02:00.0",vendor="AMD",model_name="Weird \"GPU\"\\model"} 0.0 1788696000000
onprem_ai_gpu_temperature_celsius{inference_node_id="f1ff3c16-cd5b-460d-8816-e3cb9a15a18b",gpu_uuid="GPU-2",pci_bus_id="0000:02:00.0",vendor="AMD",model_name="Weird \"GPU\"\\model"} 0.0 1788696000000
onprem_ai_gpu_power_usage_watts{inference_node_id="f1ff3c16-cd5b-460d-8816-e3cb9a15a18b",gpu_uuid="GPU-2",pci_bus_id="0000:02:00.0",vendor="AMD",model_name="Weird \"GPU\"\\model"} 0.0 1788696000000
`

func TestRenderMetricsHistoryMatchesTheReferenceByteForByte(t *testing.T) {
	observedAt := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	sample := telemetrySampleFromProtobuf(ringsTelemetry(12.5), observedAt)

	if rendered := renderMetricsHistory([]TelemetrySample{sample}); rendered != metricsHistoryGolden {
		t.Fatalf("metrics_history.prom differs from the golden text:\n%s\nwant:\n%s",
			rendered, metricsHistoryGolden)
	}
}

func TestEveryValueLineEndsInAnIntegerMillisecondTimestamp(t *testing.T) {
	ring := newTelemetryRing()
	observedAt := time.Now().UTC().Truncate(time.Second)
	ring.Record(ringsTelemetry(12.5), observedAt)

	rendered := renderMetricsHistory(ring.Samples(CaptureWindowSeconds))

	valueLines := 0
	for _, line := range strings.Split(rendered, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		valueLines++
		timestamp := line[strings.LastIndexByte(line, ' ')+1:]
		if timestamp == "" {
			t.Fatalf("the line carries no timestamp: %q", line)
		}
		for _, digit := range timestamp {
			if digit < '0' || digit > '9' {
				t.Fatalf("the timestamp %q is not an integer: %q", timestamp, line)
			}
		}
		if want := observedAt.UnixMilli(); timestamp != fmt.Sprintf("%d", want) {
			t.Fatalf("timestamp = %s, want %d (integer milliseconds)", timestamp, want)
		}
	}
	if valueLines != 13 {
		t.Fatalf("value lines = %d, want 13 (3 host + 2 GPUs x 5)", valueLines)
	}
	if strings.Contains(rendered, "# EOF") {
		t.Fatal("the exposition carries an # EOF terminator it must never write")
	}
}

func TestEverySampleOfTheWindowIsRenderedInTimeOrder(t *testing.T) {
	ring := newTelemetryRing()
	base := time.Now().UTC().Truncate(time.Second)
	for index := 0; index < 3; index++ {
		ring.Record(ringsTelemetry(float64(index)), base.Add(time.Duration(index)*5*time.Second))
	}

	rendered := renderMetricsHistory(ring.Samples(CaptureWindowSeconds))
	var cpuValues []string
	for _, line := range strings.Split(rendered, "\n") {
		if strings.HasPrefix(line, "onprem_ai_inference_node_cpu_utilization_percent{") {
			fields := strings.Fields(line)
			cpuValues = append(cpuValues, fields[len(fields)-2])
		}
	}

	if len(cpuValues) != 3 {
		t.Fatalf("cpu lines = %d, want 3", len(cpuValues))
	}
	if strings.Join(cpuValues, ",") != "0.0,1.0,2.0" {
		t.Fatalf("cpu values = %v, want [0.0 1.0 2.0] in time order (the stable float spelling)",
			cpuValues)
	}
}

func TestLabelValuesAreEscaped(t *testing.T) {
	sample := telemetrySampleFromProtobuf(
		ringsTelemetry(12.5), time.Now().UTC(),
	)
	rendered := renderMetricsHistory([]TelemetrySample{sample})
	if !strings.Contains(rendered, `model_name="Weird \"GPU\"\\model"`) {
		t.Fatalf("the label value was not escaped: %s", rendered)
	}
}

func TestStableFloatStringSpellings(t *testing.T) {
	cases := []struct {
		value float64
		want  string
	}{
		{0, "0.0"},
		{1, "1.0"},
		{42, "42.0"},
		{61, "61.0"},
		{12.5, "12.5"},
		{0.5, "0.5"},
		{0.0001, "0.0001"},
		{1 << 30, "1073741824.0"},
		{64 << 30, "68719476736.0"},
		{1e15, "1000000000000000.0"},
		{1e16, "1e+16"},
		{1e-5, "1e-05"},
		{-2.5, "-2.5"},
	}
	for _, testCase := range cases {
		if got := stableFloatString(testCase.value); got != testCase.want {
			t.Errorf("stableFloatString(%v) = %q, want %q", testCase.value, got, testCase.want)
		}
	}
}

func TestTheConnectionRingSummarizesMessagesWithTypeDirectionAndSizeNeverPayloads(t *testing.T) {
	// Spec section 6: messages on the node's connection to the control plane
	// are summarized as type, direction and size, never payloads.
	ring := newConnectionRing()
	ring.RecordMessage("sent", "telemetry", 412)
	ring.RecordMessage("received", "desired_state", 8192)

	entries := ring.Entries(CaptureWindowSeconds)

	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	if entries[0].Summary != "sent telemetry (412 bytes)" {
		t.Fatalf("entries[0].Summary = %q", entries[0].Summary)
	}
	if entries[1].Summary != "received desired_state (8192 bytes)" {
		t.Fatalf("entries[1].Summary = %q", entries[1].Summary)
	}
	for _, entry := range entries {
		if entry.Source != connectionTimelineSource {
			t.Fatalf("entry source = %q, want %q", entry.Source, connectionTimelineSource)
		}
		if entry.OccurredAt.IsZero() {
			t.Fatal("the entry carries no occurred_at")
		}
	}
}

func TestTheConnectionRingRecordsConnectsDisconnectsAndReconnectAttempts(t *testing.T) {
	ring := newConnectionRing()
	ring.RecordConnection(connectionEventConnected, "127.0.0.1:8451", "")
	ring.RecordConnection(connectionEventAttempt, "127.0.0.1:8451", "")
	ring.RecordConnection(connectionEventFailed, "127.0.0.1:8451",
		"ConnectionRefusedError: [Errno 111] Connection refused")
	ring.RecordConnection(connectionEventDisconnected, "127.0.0.1:8451", "")
	ring.RecordConnection("restarted", "127.0.0.1:8451", "")

	summaries := []string{}
	for _, entry := range ring.Entries(CaptureWindowSeconds) {
		summaries = append(summaries, entry.Summary)
	}

	want := []string{
		"connected to 127.0.0.1:8451",
		"connecting to 127.0.0.1:8451",
		"connection to 127.0.0.1:8451 failed: ConnectionRefusedError: [Errno 111] Connection refused",
		"disconnected from 127.0.0.1:8451",
		"restarted 127.0.0.1:8451",
	}
	if strings.Join(summaries, "\n") != strings.Join(want, "\n") {
		t.Fatalf("summaries = %q, want %q", summaries, want)
	}
}

func TestConnectionDetailIsRedactedAndCapped(t *testing.T) {
	ring := newConnectionRing()
	ring.RecordConnection(connectionEventFailed, "cp.test:8451", "rejected token=zzz")

	summary := ring.Entries(CaptureWindowSeconds)[0].Summary
	if strings.Contains(summary, "zzz") {
		t.Fatalf("the secret survived into the summary: %q", summary)
	}
	if !strings.Contains(summary, "rejected token=[REDACTED]") {
		t.Fatalf("the non-secret detail was lost: %q", summary)
	}

	ring.RecordConnection(connectionEventFailed, "cp.test:8451", strings.Repeat("x", 5000))
	entries := ring.Entries(CaptureWindowSeconds)
	if detail := entries[len(entries)-1].Summary; len([]rune(detail)) > len("connection to cp.test:8451 failed: ")+1000 {
		t.Fatalf("the detail was not capped at a thousand characters: %d runes", len([]rune(detail)))
	}
}

func TestTheConnectionRingKeepsAtMostFiveThousandEntries(t *testing.T) {
	ring := newConnectionRing()
	for index := 0; index < connectionRingMaxEntries+10; index++ {
		ring.RecordMessage("sent", "telemetry", index)
	}
	if entries := ring.Entries(CaptureWindowSeconds); len(entries) != connectionRingMaxEntries {
		t.Fatalf("entries = %d, want %d (the bound)", len(entries), connectionRingMaxEntries)
	}
}

func TestAllRingsCoverTheSameWindow(t *testing.T) {
	// The three rings filter to the same cutoff, so log_tail.txt,
	// metrics_history.prom and timeline.json line up when read side by side.
	rings := NewRings()
	handler := rings.Log.WrapHandler(nil)
	// Seeding the ring under test; its handler cannot fail here.
	_ = handler.Handle(context.Background(), slog.NewRecord(
		time.Now().Add(-20*time.Minute), slog.LevelInfo, "too old", 0,
	))
	// Seeding the ring under test; its handler cannot fail here.
	_ = handler.Handle(context.Background(), slog.NewRecord(time.Now(), slog.LevelInfo, "current", 0))
	rings.Telemetry.Record(ringsTelemetry(1), time.Now().UTC().Add(-20*time.Minute))
	rings.Telemetry.Record(ringsTelemetry(2), time.Now().UTC())
	rings.Connection.RecordMessage("sent", "telemetry", 1)

	if lines := rings.Log.Lines(CaptureWindowSeconds); len(lines) != 1 {
		t.Fatalf("the log ring kept %d lines, want 1", len(lines))
	}
	if samples := rings.Telemetry.Samples(CaptureWindowSeconds); len(samples) != 1 {
		t.Fatalf("the telemetry ring kept %d samples, want 1", len(samples))
	}
	if entries := rings.Connection.Entries(CaptureWindowSeconds); len(entries) != 1 {
		t.Fatalf("the connection ring kept %d entries, want 1", len(entries))
	}
}

func TestTheLogRingCountsRecordsByLevel(t *testing.T) {
	ring := newLogRing()
	logger := slog.New(ring.WrapHandler(nil))
	logger.Error("one")
	logger.Error("two")
	logger.Info("three")
	counts := ring.RecordsByLevel()
	if counts["ERROR"] != 2 || counts["INFO"] != 1 {
		t.Fatalf("the counts = %v, want two ERROR and one INFO", counts)
	}
	counts["ERROR"] = 99
	if ring.RecordsByLevel()["ERROR"] != 2 {
		t.Fatal("the counts returned are the ring's own map, not a copy")
	}
}
