// What this process knows and nothing else does: three bounded in-memory
// rings, fed while the inference node runs and copied by stage 1 when a
// failure happens — the log ring, the telemetry sample ring and the
// connection message ring. All three cover the same fifteen minutes (docs/architecture/error-reports.md, "Design rules"), so log_tail.txt, metrics_history.prom and timeline.json
// line up when an engineer reads them side by side.
//
// No file, no goroutine,
// no dependency beyond the redactor: a bounded slice each. The metrics
// renderer writes Prometheus text exposition with millisecond timestamps by
// hand rather than through a Prometheus client, because a client library
// exposes the current value of a gauge and this file needs fifteen minutes of
// them, each with its own timestamp.

package errorreports

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// The ring bounds: at most 5000
// log lines in a package, a telemetry sample every few seconds for fifteen
// minutes with headroom, and messages on the node's connection to the control
// plane as summaries only.
const (
	logRingMaxLines          = 5000
	telemetryRingMaxSamples  = 1000
	connectionRingMaxEntries = 5000
)

// CaptureWindowSeconds is the window every "what happened before" file
// covers: fifteen minutes (error-reports.md, "Design rules").
const CaptureWindowSeconds = 900

// connectionTimelineSource is the timeline source of every entry the
// connection ring records: one name for where a connection summary came
// from, in the timeline.json an operator reads.
const connectionTimelineSource = "node connection to the control plane"

// The connection events the management stream records, with their four fixed
// spellings; an event outside the four is summarized with its own name.
const (
	connectionEventConnected    = "connected"
	connectionEventDisconnected = "disconnected"
	connectionEventAttempt      = "connection-attempt"
	connectionEventFailed       = "connection-failed"
)

// connectionDetailLimit caps the redacted detail a connection entry carries:
// a refusal reason is a line of evidence, not a payload.
const connectionDetailLimit = 1000

// The metric names of the exposition /metrics already speaks, so a package's
// metrics_history.prom imports into VictoriaMetrics beside the node's live
// series. Each table maps a metric name to the TelemetrySample or
// gpuTelemetrySample field it reads, in the order the headers and the value
// lines are rendered in; the names are spelled here again, unexported,
// because internal/telemetry owns the live exposition and this file owns the
// history, and neither imports the other for a table both need.
var hostMetricSeries = []struct {
	name  string
	value func(TelemetrySample) float64
}{
	{
		"onprem_ai_inference_node_cpu_utilization_percent",
		func(sample TelemetrySample) float64 { return sample.CPUUtilizationPercent },
	},
	{
		"onprem_ai_inference_node_memory_total_bytes",
		func(sample TelemetrySample) float64 { return float64(sample.MemoryTotalBytes) },
	},
	{
		"onprem_ai_inference_node_memory_used_bytes",
		func(sample TelemetrySample) float64 { return float64(sample.MemoryUsedBytes) },
	},
}

var gpuMetricSeries = []struct {
	name  string
	value func(gpuTelemetrySample) float64
}{
	{
		"onprem_ai_gpu_vram_total_bytes",
		func(device gpuTelemetrySample) float64 { return float64(device.VRAMTotalBytes) },
	},
	{
		"onprem_ai_gpu_vram_used_bytes",
		func(device gpuTelemetrySample) float64 { return float64(device.VRAMUsedBytes) },
	},
	{
		"onprem_ai_gpu_utilization_percent",
		func(device gpuTelemetrySample) float64 { return device.GPUUtilizationPercent },
	},
	{
		"onprem_ai_gpu_temperature_celsius",
		func(device gpuTelemetrySample) float64 { return device.TemperatureCelsius },
	},
	{
		"onprem_ai_gpu_power_usage_watts",
		func(device gpuTelemetrySample) float64 { return device.PowerUsageWatts },
	},
}

// gpuTelemetrySample is one GPU in one telemetry sample: scalars only.
type gpuTelemetrySample struct {
	GPUUUID               string
	PCIBusID              string
	Vendor                string
	ModelName             string
	VRAMTotalBytes        int64
	VRAMUsedBytes         int64
	GPUUtilizationPercent float64
	TemperatureCelsius    float64
	PowerUsageWatts       float64
}

// TelemetrySample is one telemetry sample as the ring holds it: pinned
// scalar fields, never the protobuf message. The message the node sends is
// converted on the way in and not kept — a ring of live protobuf objects
// would be a mutable structure this package does not own, held for fifteen
// minutes and rendered later — and protobuf messages are for transport, not
// application data.
type TelemetrySample struct {
	ObservedAt            time.Time
	InferenceNodeID       string
	CPUUtilizationPercent float64
	MemoryTotalBytes      int64
	MemoryUsedBytes       int64
	GPUDevices            []gpuTelemetrySample
}

// telemetrySampleFromProtobuf converts one NodeTelemetry into the sample the
// ring holds. The protobuf getters are nil-safe, so a message with no host
// section reads as zeros rather than failing the sample.
func telemetrySampleFromProtobuf(
	telemetry *platformv1.NodeTelemetry,
	observedAt time.Time,
) TelemetrySample {
	host := telemetry.GetHost()
	devices := telemetry.GetGpuDevices()
	sample := TelemetrySample{
		ObservedAt:            observedAt,
		InferenceNodeID:       telemetry.GetInferenceNodeId(),
		CPUUtilizationPercent: float64(host.GetCpuUtilizationPercent()),
		MemoryTotalBytes:      int64(host.GetMemoryTotalBytes()), //nolint:gosec // a byte count from the node's own telemetry; cannot exceed int64
		MemoryUsedBytes:       int64(host.GetMemoryUsedBytes()),  //nolint:gosec // a byte count from the node's own telemetry; cannot exceed int64
		GPUDevices:            make([]gpuTelemetrySample, 0, len(devices)),
	}
	for _, device := range devices {
		sample.GPUDevices = append(sample.GPUDevices, gpuTelemetrySample{
			GPUUUID:               device.GetGpuUuid(),
			PCIBusID:              device.GetPciBusId(),
			Vendor:                device.GetVendor(),
			ModelName:             device.GetModelName(),
			VRAMTotalBytes:        int64(device.GetVramTotalBytes()), //nolint:gosec // a byte count from the node's own telemetry; cannot exceed int64
			VRAMUsedBytes:         int64(device.GetVramUsedBytes()),  //nolint:gosec // a byte count from the node's own telemetry; cannot exceed int64
			GPUUtilizationPercent: float64(device.GetGpuUtilizationPercent()),
			TemperatureCelsius:    float64(device.GetTemperatureCelsius()),
			PowerUsageWatts:       float64(device.GetPowerUsageWatts()),
		})
	}
	return sample
}

// TimelineEntry is one line of timeline.json: when, from where, and what
// happened, in one sentence.
type TimelineEntry struct {
	OccurredAt time.Time
	Source     string
	Summary    string
}

// logRingLine is one formatted, redacted line and the moment it was logged.
type logRingLine struct {
	created time.Time
	text    string
}

// logRing is the last fifteen minutes of this process's log, at most 5000
// formatted lines, redacted as they are formatted so a secret never sits in
// the ring waiting to be written into a package. A record
// this cannot format is kept as the complete reason it could not be
// formatted — never dropped, never reduced to a class name, and never raised
// into the logging call that produced it.
type logRing struct {
	mu    sync.Mutex
	lines []logRingLine
	// recordsByLevel counts every record the node has logged since it
	// started, by level -- the node's metrics expose it, so an error that
	// repeats in a loop pages from its rate, whatever part of the node
	// logs it.
	recordsByLevel map[string]uint64
}

// RecordsByLevel is how many records the node has logged since it started,
// by level ("DEBUG", "INFO", "WARN", "ERROR").
func (r *logRing) RecordsByLevel() map[string]uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	counts := make(map[string]uint64, len(r.recordsByLevel))
	for level, count := range r.recordsByLevel {
		counts[level] = count
	}
	return counts
}

// newLogRing creates the ring.
func newLogRing() *logRing {
	return &logRing{}
}

// WrapHandler returns a slog.Handler that feeds every record to this ring
// and forwards to next, which is how the ring is installed: the node wraps
// the root sink it built with it at start
// (`slog.SetDefault(slog.New(ring.WrapHandler(sink)))`) and restores the
// previous default at shutdown.
//
// Go has one root logger, so there is no propagation walk to attach the ring
// to the lifecycle manager's own process and the loggers derived from it: one
// wrapped handler sees every line exactly once. Uninstalling is restoring the
// previous default, which is also why there is no Uninstall method: the
// handler holds no registration to undo.
//
// next must be a sink that does not route back through the log package's
// default output: the handler slog.Default() carries forwards through
// log.Output, and slog.SetDefault repoints the log package's default output
// at whatever was just installed — so wrapping `slog.Default().Handler()`
// and installing the wrapper makes every line loop back into itself, once
// per cycle, forever. Wrap the root sink the process owns (a
// slog.NewTextHandler over os.Stderr, or nil for "feed the ring only").
//
// A nil next is allowed and means "feed the ring only": the CLI installs the
// ring over a discarded sink, so a failing command's log lines still land in
// its error report package. Derived loggers (WithAttrs, WithGroup) keep
// feeding the ring: the wrapper re-wraps whatever next returns, so a record
// logged through a derived logger cannot skip the tap.
func (r *logRing) WrapHandler(next slog.Handler) slog.Handler {
	return &logRingHandler{ring: r, next: next}
}

// Lines returns the formatted lines within the window, oldest first. The
// bound is applied when a line is appended; the window is applied here, on
// read, so a burst of lines younger than the window is never thinned by age
// before it can be read.
func (r *logRing) Lines(windowSeconds int) []string {
	cutoff := time.Now().Add(-time.Duration(windowSeconds) * time.Second)
	r.mu.Lock()
	defer r.mu.Unlock()
	lines := make([]string, 0, len(r.lines))
	for _, line := range r.lines {
		if !line.created.Before(cutoff) {
			lines = append(lines, line.text)
		}
	}
	return lines
}

// emit formats, redacts and appends one record, together with the
// attributes and groups the handler was derived with. It never fails and
// never raises into the logging call that produced the record: slog itself
// renders a value whose formatting misbehaves as `%!v(PANIC=…)`, and the
// guard here catches anything else that might panic, keeping the complete
// reason in the ring either way.
func (r *logRing) emit(record slog.Record, groupPrefix string, boundAttrs []slog.Attr) {
	text := func() (text string) {
		defer func() {
			if recovered := recover(); recovered != nil {
				typeName, detail := panicReason(recovered)
				text = fmt.Sprintf("<log line could not be formatted (%s): %s>", typeName, detail)
			}
		}()
		return formatLogLine(record, groupPrefix, boundAttrs)
	}()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.recordsByLevel == nil {
		r.recordsByLevel = map[string]uint64{}
	}
	r.recordsByLevel[record.Level.String()]++
	r.lines = append(r.lines, logRingLine{created: record.Time, text: text})
	if len(r.lines) > logRingMaxLines {
		r.lines = r.lines[len(r.lines)-logRingMaxLines:]
	}
}

// logRingHandler is the wrapping handler WrapHandler returns: the tap that
// feeds the ring in front of the real sink. It carries the attributes and
// groups the loggers it was derived with bound into it, because those live
// in the handler — a record reaching Handle carries only the call's own
// attributes — so a line logged through a derived logger still reaches the
// ring with everything the call said.
type logRingHandler struct {
	ring   *logRing
	next   slog.Handler
	prefix string
	attrs  []slog.Attr
}

func (h *logRingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	if h.next == nil {
		// Nothing to forward to, so the ring is the whole handler: it takes
		// whatever the logger offers it.
		return true
	}
	return h.next.Enabled(ctx, level)
}

func (h *logRingHandler) Handle(ctx context.Context, record slog.Record) error {
	h.ring.emit(record, h.prefix, h.attrs)
	if h.next == nil {
		return nil
	}
	return h.next.Handle(ctx, record)
}

func (h *logRingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	var next slog.Handler
	if h.next != nil {
		next = h.next.WithAttrs(attrs)
	}
	bound := make([]slog.Attr, 0, len(h.attrs)+len(attrs))
	bound = append(bound, h.attrs...)
	bound = append(bound, attrs...)
	return &logRingHandler{ring: h.ring, next: next, prefix: h.prefix, attrs: bound}
}

func (h *logRingHandler) WithGroup(name string) slog.Handler {
	var next slog.Handler
	if h.next != nil {
		next = h.next.WithGroup(name)
	}
	prefix := h.prefix
	if name != "" {
		if prefix == "" {
			prefix = name
		} else {
			prefix = prefix + "." + name
		}
	}
	return &logRingHandler{ring: h.ring, next: next, prefix: prefix, attrs: h.attrs}
}

// logTimestampLayout is the timestamp spelling every log ring line carries:
// local time with a comma before the milliseconds
// (`2026-09-10 12:34:56,789`), frozen so log_tail.txt lines read alike across
// releases.
const logTimestampLayout = "2006-01-02 15:04:05,000"

// formatLogLine renders one record in the log ring's line format —
// timestamp, level name, logger name, message — and redacts the whole line
// as it is formatted. `WARN` is spelled out as `WARNING`, the level name the
// line format carries; the name is the logging caller's package, as
// loggerName reports it. The bound attributes — the ones the handler was
// derived with — join the message before the call's own, the order every
// slog handler renders them in.
func formatLogLine(record slog.Record, groupPrefix string, boundAttrs []slog.Attr) string {
	line := fmt.Sprintf(
		"%s %s %s %s",
		record.Time.Format(logTimestampLayout),
		levelName(record.Level),
		loggerName(record.PC),
		recordMessage(record, groupPrefix, boundAttrs),
	)
	return redaction.RedactSensitiveText(line, redaction.DefaultTextLimit)
}

// levelName maps the slog levels onto the names the log ring's lines carry; a
// level between them keeps slog's own spelling rather than being guessed
// into a name it is not.
func levelName(level slog.Level) string {
	switch level {
	case slog.LevelDebug:
		return "DEBUG"
	case slog.LevelInfo:
		return "INFO"
	case slog.LevelWarn:
		return "WARNING"
	case slog.LevelError:
		return "ERROR"
	default:
		return level.String()
	}
}

// loggerName is the record's logger name: the package the record was logged
// from, module-relative when it is this module's own code (the way
// innermostOwnFrame reports frames), the full import path otherwise, and the
// empty string when no caller is known.
func loggerName(pc uintptr) string {
	if pc == 0 {
		return ""
	}
	frame, _ := runtime.CallersFrames([]uintptr{pc}).Next()
	function := frame.Function
	if function == "" {
		return ""
	}
	// The function line is "<import path>.<function>"; the package is
	// everything up to the first dot after the last slash of the path.
	packagePath := function
	if slash := strings.LastIndexByte(function, '/'); slash >= 0 {
		packagePath = function[:slash+1] + strings.SplitN(function[slash+1:], ".", 2)[0]
	} else if dot := strings.IndexByte(function, '.'); dot >= 0 {
		packagePath = function[:dot]
	}
	if rest, ok := strings.CutPrefix(packagePath, moduleImportPath+"/"); ok {
		return rest
	}
	return packagePath
}

// recordMessage is the record's message: the message text, then the bound
// attributes of the derived logger, then the attributes the call carried,
// joined in slog's `key=value` spelling. The attributes are part of what was
// said, so they join the message and the whole line is redacted as one.
func recordMessage(record slog.Record, groupPrefix string, boundAttrs []slog.Attr) string {
	if record.NumAttrs() == 0 && len(boundAttrs) == 0 {
		return record.Message
	}
	var builder strings.Builder
	builder.WriteString(record.Message)
	var appendAttr func(prefix string, attr slog.Attr)
	appendAttr = func(prefix string, attr slog.Attr) {
		if attr.Value.Kind() == slog.KindGroup {
			for _, nested := range attr.Value.Group() {
				appendAttr(prefix+attr.Key+".", nested)
			}
			return
		}
		builder.WriteByte(' ')
		builder.WriteString(prefix)
		builder.WriteString(attr.Key)
		builder.WriteByte('=')
		builder.WriteString(quoteIfNeeded(attr.Value.String()))
	}
	for _, attr := range boundAttrs {
		appendAttr(groupPrefix, attr)
	}
	record.Attrs(func(attr slog.Attr) bool {
		appendAttr(groupPrefix, attr)
		return true
	})
	return builder.String()
}

// quoteIfNeeded quotes an attribute value that would not survive a round
// trip as one token: the same rule slog's text handler applies, so a value
// with spaces reads back as the one value it was.
func quoteIfNeeded(value string) string {
	if value == "" {
		return `""`
	}
	for _, r := range value {
		if r <= ' ' || r == '=' || r == '"' || r == '\\' || r == 0x7f {
			return strconv.Quote(value)
		}
	}
	return value
}

// telemetryRing is fifteen minutes of the samples this node already sends to
// the control plane. The samples come from the existing telemetry loop, so
// nothing is measured twice, and the ring works when remote write or
// VictoriaMetrics is down — which is exactly when a package needs it (error-reports.md, "The package").
type telemetryRing struct {
	mu      sync.Mutex
	samples []TelemetrySample
}

// newTelemetryRing creates the ring.
func newTelemetryRing() *telemetryRing {
	return &telemetryRing{}
}

// Record converts one telemetry message into a sample on the way in; the
// protobuf message is not retained.
func (r *telemetryRing) Record(telemetry *platformv1.NodeTelemetry, observedAt time.Time) {
	sample := telemetrySampleFromProtobuf(telemetry, observedAt)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.samples = append(r.samples, sample)
	if len(r.samples) > telemetryRingMaxSamples {
		r.samples = r.samples[len(r.samples)-telemetryRingMaxSamples:]
	}
}

// Samples returns the samples within the window, oldest first.
func (r *telemetryRing) Samples(windowSeconds int) []TelemetrySample {
	cutoff := time.Now().Add(-time.Duration(windowSeconds) * time.Second)
	r.mu.Lock()
	defer r.mu.Unlock()
	samples := make([]TelemetrySample, 0, len(r.samples))
	for _, sample := range r.samples {
		if !sample.ObservedAt.Before(cutoff) {
			samples = append(samples, sample)
		}
	}
	return samples
}

// connectionRing is fifteen minutes of the node's connection to the control
// plane. Messages are summarized as type, direction and size; payloads are
// never recorded — a desired state carries a signing policy and a model
// storage response carries a signed URL, and neither belongs in a package
// (error-reports.md, "The package").
type connectionRing struct {
	mu      sync.Mutex
	entries []TimelineEntry
}

// newConnectionRing creates the ring.
func newConnectionRing() *connectionRing {
	return &connectionRing{}
}

// RecordMessage summarizes one message on the connection as
// "{direction} {message_type} ({byte_size} bytes)" — never its payload.
func (r *connectionRing) RecordMessage(direction, messageType string, byteSize int) {
	r.appendEntry(fmt.Sprintf("%s %s (%d bytes)", direction, messageType, byteSize))
}

// RecordConnection summarizes one connection event with the four fixed
// spellings, plus the redacted detail when there is one, capped at a
// thousand characters.
func (r *connectionRing) RecordConnection(event, controlPlaneAddress, detail string) {
	var summary string
	switch event {
	case connectionEventConnected:
		summary = fmt.Sprintf("connected to %s", controlPlaneAddress)
	case connectionEventDisconnected:
		summary = fmt.Sprintf("disconnected from %s", controlPlaneAddress)
	case connectionEventAttempt:
		summary = fmt.Sprintf("connecting to %s", controlPlaneAddress)
	case connectionEventFailed:
		summary = fmt.Sprintf("connection to %s failed", controlPlaneAddress)
	default:
		summary = fmt.Sprintf("%s %s", event, controlPlaneAddress)
	}
	if detail != "" {
		summary = fmt.Sprintf(
			"%s: %s", summary,
			redaction.RedactSensitiveText(detail, connectionDetailLimit),
		)
	}
	r.appendEntry(summary)
}

// Entries returns the entries within the window, oldest first.
func (r *connectionRing) Entries(windowSeconds int) []TimelineEntry {
	cutoff := time.Now().Add(-time.Duration(windowSeconds) * time.Second)
	r.mu.Lock()
	defer r.mu.Unlock()
	entries := make([]TimelineEntry, 0, len(r.entries))
	for _, entry := range r.entries {
		if !entry.OccurredAt.Before(cutoff) {
			entries = append(entries, entry)
		}
	}
	return entries
}

func (r *connectionRing) appendEntry(summary string) {
	entry := TimelineEntry{
		OccurredAt: time.Now().UTC(),
		Source:     connectionTimelineSource,
		Summary:    summary,
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, entry)
	if len(r.entries) > connectionRingMaxEntries {
		r.entries = r.entries[len(r.entries)-connectionRingMaxEntries:]
	}
}

// Rings is the three rings, owned once per process — for the life of the
// process, not the life of a connection, because a failure at second zero of
// a reconnect still has the fifteen minutes before it — and handed to the
// writer.
type Rings struct {
	Log        *logRing
	Telemetry  *telemetryRing
	Connection *connectionRing
}

// NewRings creates the bundle.
func NewRings() *Rings {
	return &Rings{
		Log:        newLogRing(),
		Telemetry:  newTelemetryRing(),
		Connection: newConnectionRing(),
	}
}

// renderMetricsHistory renders the samples as Prometheus text exposition
// with millisecond timestamps: the eight `# TYPE <name> gauge` headers first,
// then one `name{labels} value timestamp_ms` line per
// metric per sample, all metrics of one sample together, the full label sets
// — `inference_node_id` for host metrics; `inference_node_id, gpu_uuid,
// pci_bus_id, vendor, model_name` for GPU metrics — label values escaped,
// integer milliseconds, a trailing newline, and no `# EOF` terminator (error-reports.md, "The package"). This is the shape the node's /metrics already speaks and
// /api/v1/import/prometheus accepts, and the control plane renders the same
// shape, so the two planes' files read alike.
func renderMetricsHistory(samples []TelemetrySample) string {
	var builder strings.Builder
	for _, series := range hostMetricSeries {
		fmt.Fprintf(&builder, "# TYPE %s gauge\n", series.name)
	}
	for _, series := range gpuMetricSeries {
		fmt.Fprintf(&builder, "# TYPE %s gauge\n", series.name)
	}
	for _, sample := range samples {
		milliseconds := sample.ObservedAt.UnixMilli()
		hostLabels := fmt.Sprintf(
			"inference_node_id=\"%s\"", escapeLabelValue(sample.InferenceNodeID),
		)
		for _, series := range hostMetricSeries {
			fmt.Fprintf(&builder, "%s{%s} %s %d\n",
				series.name, hostLabels,
				stableFloatString(series.value(sample)), milliseconds,
			)
		}
		for _, device := range sample.GPUDevices {
			gpuLabels := strings.Join([]string{
				fmt.Sprintf("inference_node_id=\"%s\"", escapeLabelValue(sample.InferenceNodeID)),
				fmt.Sprintf("gpu_uuid=\"%s\"", escapeLabelValue(device.GPUUUID)),
				fmt.Sprintf("pci_bus_id=\"%s\"", escapeLabelValue(device.PCIBusID)),
				fmt.Sprintf("vendor=\"%s\"", escapeLabelValue(device.Vendor)),
				fmt.Sprintf("model_name=\"%s\"", escapeLabelValue(device.ModelName)),
			}, ",")
			for _, series := range gpuMetricSeries {
				fmt.Fprintf(&builder, "%s{%s} %s %d\n",
					series.name, gpuLabels,
					stableFloatString(series.value(device)), milliseconds,
				)
			}
		}
	}
	return builder.String()
}

// escapeLabelValue escapes a label value the way the Prometheus text format
// requires: backslash, double quote and newline.
func escapeLabelValue(value string) string {
	replaced := strings.ReplaceAll(value, "\\", "\\\\")
	replaced = strings.ReplaceAll(replaced, "\"", "\\\"")
	return strings.ReplaceAll(replaced, "\n", "\\n")
}

// stableFloatString renders one float in the stable spelling every value in
// metrics_history.prom carries: the shortest decimal that round-trips, a
// `.0` on integral values, and exponent form only beyond 1e16 or below 1e-4
// (12.5, 0.0, 68719476736.0, 1e+16, 1e-05), frozen across releases. Go's own
// float formatting drops the `.0` and switches to exponent form at different
// magnitudes, so it is not used.
func stableFloatString(value float64) string {
	if math.IsNaN(value) {
		return "nan"
	}
	if math.IsInf(value, 0) {
		if value > 0 {
			return "inf"
		}
		return "-inf"
	}
	negative := ""
	if math.Signbit(value) {
		negative = "-"
		value = -value
	}
	if value == 0 {
		return negative + "0.0"
	}
	// The shortest round-trip digits, taken in scientific form: d.dddde±dd.
	scientific := strconv.FormatFloat(value, 'e', -1, 64)
	mantissa, exponentText, _ := strings.Cut(scientific, "e")
	exponent, parseError := strconv.Atoi(exponentText)
	if parseError != nil {
		// Unreachable — FormatFloat's own exponent text always parses — but
		// the scientific form is still an honest float spelling, so the
		// value is never rendered wrongly here.
		return negative + scientific
	}
	digits := strings.Replace(mantissa, ".", "", 1)
	// decimalPoint is how many of the digits sit in front of the decimal
	// point in fixed notation; the stable spelling switches to exponent form
	// when it is beyond 16 or at or below -4.
	decimalPoint := exponent + 1
	if decimalPoint <= -4 || decimalPoint > 16 {
		var builder strings.Builder
		builder.WriteString(negative)
		builder.WriteByte(digits[0])
		if len(digits) > 1 {
			builder.WriteByte('.')
			builder.WriteString(digits[1:])
		}
		fmt.Fprintf(&builder, "e%+03d", exponent)
		return builder.String()
	}
	switch {
	case decimalPoint <= 0:
		return negative + "0." + strings.Repeat("0", -decimalPoint) + digits
	case decimalPoint >= len(digits):
		return negative + digits + strings.Repeat("0", decimalPoint-len(digits)) + ".0"
	default:
		return negative + digits[:decimalPoint] + "." + digits[decimalPoint:]
	}
}

// timestampISOFormat renders a time in the spelling timeline.json's
// occurred_at values and the unclean-shutdown message's start time carry —
// `2026-09-06T12:00:00+00:00`, with microseconds only when there are any and
// the UTC offset spelled out — frozen across releases.
func timestampISOFormat(value time.Time) string {
	if value.Nanosecond() == 0 {
		return value.Format("2006-01-02T15:04:05-07:00")
	}
	return value.Format("2006-01-02T15:04:05.000000-07:00")
}
