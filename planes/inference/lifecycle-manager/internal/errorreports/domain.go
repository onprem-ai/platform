// The inference node's error report models, identifiers, settings, coalescing
// key and own-frame finder. `Report` is this
// plane's counterpart of the contract's ErrorReport: the row the control plane
// lists and the manifest.json inside the error report package. It carries
// metadata only. The debugging material — stack trace, log tail, timeline,
// state snapshot, metrics history, container logs and inspect output, GPU and
// host facts — lives in the package files and never in this model.
//
// This file imports nothing from the sibling Go packages that write state or
// events; converting a model to the wire redacts, and therefore lives one
// layer up, in wire.go.

package errorreports

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// packageSizeLimitBytes is the size one error report package never exceeds
// (docs/architecture/error-reports.md, "The package"). The node default cap for the whole package directory,
// DefaultPackageCapBytes (2 GiB), and the window every "what happened before"
// file covers, CaptureWindowSeconds (fifteen minutes), are spelled once in
// this package, in eviction.go and rings.go.
const packageSizeLimitBytes = 200 << 20

// The error report domains this node uses. They are API domain names
// (error-reports.md, "The report").
const (
	DomainInferenceServices = "inference-services"
	DomainModelWeights      = "model-weights"
	DomainModelImages       = "model-images"
	DomainInferenceNodes    = "inference-nodes"
)

// Error codes this package assigns itself; every other code comes from the
// reconciler.
const (
	CodeUnexpectedException = "unexpected-exception"
	CodeUncleanShutdown     = "unclean-shutdown"
	// CodeInferenceNodeRestartedOutOfMemory is an unclean shutdown whose
	// machine rebooted because its kernel panicked on out of memory
	// (vm.panic_on_oom): the kernel's lines of the boot that ended name the
	// cause, and the report says it instead of a bare unclean shutdown.
	CodeInferenceNodeRestartedOutOfMemory = "inference-node-restarted-out-of-memory"
	// CodeGpuHardwareFailure is the device-failure class the DCGM health
	// monitoring reports (XID errors, row-remap failure, uncorrectable ECC
	// or row remapping): an operator-actionable hardware fault whose error
	// report package is what an operator attaches to a hardware case.
	CodeGpuHardwareFailure = "gpu-hardware-failure"
	// CodeGpuHealthMonitoringFailed is the GPU health monitoring failing to
	// start on a node that should run it (the exporter container's own
	// refusal, a pull that could not be done): an operator-actionable
	// capability failure whose error report package carries the exporter's
	// own log.
	CodeGpuHealthMonitoringFailed = "gpu-health-monitoring-failed"
	// CodeDirectoryNotWritable is a directory this node writes that it
	// cannot write (its owner or mode, a read-only filesystem, a full disk,
	// a security policy): an expected failure whose message names the path,
	// the cause and the fix (directoryaccess.Code, the same value).
	CodeDirectoryNotWritable = "inference-node-directory-not-writable"
)

// PackageState is what the node knows about its own error report package.
// RETRIEVING and RETRIEVED exist only on the control plane (error-reports.md, "Storage on the control plane"): they
// describe a transfer the control plane drives, and the node never sets them.
//
// The empty string is the Go zero value and means "not set"; every boundary
// (the store insert and the wire conversion) normalizes it to Pending, the
// default state of a fresh error report.
type PackageState string

// The package states the node's own error reports pass through, the four the
// control plane stores on the node's word.
const (
	PackageStatePending   PackageState = "PENDING"
	PackageStateAvailable PackageState = "AVAILABLE"
	PackageStatePartial   PackageState = "PARTIAL"
	PackageStateEvicted   PackageState = "EVICTED"
)

// ErrorDetail is the failure itself: the contract's ErrorDetail as this node
// holds it.
type ErrorDetail struct {
	Code      string
	Message   string
	Retryable bool
	// Context carries the ids and facts the failure is about.
	Context map[string]string
}

// PackageFile is one package file, with the description shown to the operator
// verbatim. The JSON tags are the field names persisted in the
// error_reports.package_files column, so a row written by an earlier release
// of this node reads back in this one.
type PackageFile struct {
	Path        string `json:"path"`
	ByteSize    int64  `json:"byte_size"`
	Description string `json:"description"`
}

// sourceLocation is the innermost frame in this node's own code,
// module-relative.
type sourceLocation struct {
	SourceFile     string
	SourceFunction string
	SourceLine     int
}

// Report is one error report as this inference node holds it.
type Report struct {
	ErrorReportID   string
	OccurredAt      time.Time
	InferenceNodeID string
	Domain          string
	Operation       string
	Error           ErrorDetail
	// ExceptionClassName is empty when no exception was raised (reconciliation
	// failures, unclean shutdown).
	ExceptionClassName string
	SourceFile         string
	SourceFunction     string
	SourceLine         int
	// InvolvedObjectIDs are the ids of the platform objects the failure
	// involves, keyed by their id name.
	InvolvedObjectIDs map[string]string
	// CorrelationID is empty until slice 3 lands.
	CorrelationID    string
	PackageSizeBytes int64
	PackageFiles     []PackageFile
	EventSequence    int64
	// The control plane's row follows this node's without an operator asking
	// for the package, so these four travel with every send of this error
	// report.
	OccurrenceCount int
	// LastOccurredAt is the zero time while the report has never repeated;
	// every boundary that stores or sends the report falls back to
	// OccurredAt, so the distinction never leaves this process.
	LastOccurredAt     time.Time
	PackageState       PackageState
	PackageStateReason string
}

// LocalRecord is one row of the node's error_reports table. The four
// send-time fields stay reachable from the row through the methods below, so
// a caller reading a row never has to know which of the two structs holds
// which field, and there is still exactly one place each value lives: the
// Report.
type LocalRecord struct {
	Report        Report
	CoalescingKey string
	PackagePath   string
}

// OccurrenceCount is the row's report's count.
func (r LocalRecord) OccurrenceCount() int { return r.Report.OccurrenceCount }

// LastOccurredAt is the report's last occurrence, falling back to its first.
func (r LocalRecord) LastOccurredAt() time.Time {
	if r.Report.LastOccurredAt.IsZero() {
		return r.Report.OccurredAt
	}
	return r.Report.LastOccurredAt
}

// PackageState is the row's report's package state.
func (r LocalRecord) PackageState() PackageState { return r.Report.PackageState }

// PackageStateReason is the row's report's package state reason.
func (r LocalRecord) PackageStateReason() string { return r.Report.PackageStateReason }

// ResolvedSettings is where error report packages go on this node and how
// many bytes they may hold.
type ResolvedSettings struct {
	PackageDirectory string
	PackageCapBytes  int64
}

// NewErrorReportID returns a fresh UUIDv7, formatted as the contract's
// `string error_report_id`. A UUIDv7 carries its creation time in its high
// bits, so ids sort in the order they were minted: "newest first" on the
// control plane's list is a plain sort, and the node's own error-reports
// listing needs no separate timestamp index. The id is minted where the
// failure happened and never changes (error-reports.md, "The report").
//
// google/uuid's NewV7 carries an error channel: it fails only when the
// system's random source is unreadable. That
// failure is logged in full, never swallowed, and a version-4 id keeps the
// caller's unconditional-id contract (the error report writer must always
// return an id, because the caller may already have put it in a response);
// newest-first ordering degrades only for ids minted while the source was
// unreadable.
func NewErrorReportID() string {
	id, err := uuid.NewV7()
	if err != nil {
		slog.Default().Error(fmt.Sprintf(
			"could not mint a UUIDv7 error report id from the system random source (%T): %v; "+
				"falling back to a UUIDv4 id, so newest-first ordering of error reports may "+
				"degrade for ids minted in this state",
			err, err,
		))
		return uuid.NewString()
	}
	return id.String()
}

// ResolveErrorReportSettings resolves DesiredState.ErrorReports over the node
// defaults (error-reports.md, "The inference node's writer"). An empty package directory means
// "<data directory>/error-reports"; a zero package cap means 2 GiB. A nil
// desired state means both defaults, so the very first failure of a
// never-connected node still writes a complete error report package.
//
// Spec 4.4 says the package directory is an absolute path, and a relative one
// is refused here rather than resolved: three processes read this setting —
// the lifecycle manager, each collector child and the CLI — and a relative
// path would name a different directory in each of them, depending on where
// each happened to be started. The refusal is logged, not returned: the
// default is resolved in its place, so every reader keeps a directory that
// exists.
func ResolveErrorReportSettings(
	desiredState *platformv1.DesiredState,
	dataDirectory string,
) ResolvedSettings {
	packageDirectory := filepath.Join(dataDirectory, "error-reports")
	packageCapBytes := int64(0)
	if desiredState != nil {
		if configured := desiredState.GetErrorReports(); configured != nil {
			if configuredDirectory := configured.GetPackageDirectory(); configuredDirectory != "" {
				if filepath.IsAbs(configuredDirectory) {
					packageDirectory = configuredDirectory
				} else {
					slog.Default().Error(fmt.Sprintf(
						"The control plane's error report package directory '%s' is not an "+
							"absolute path, so this inference node cannot use it: this inference "+
							"node's service, each error report collector and the command line "+
							"would each resolve it against a different working directory. "+
							"Writing error report packages to %s instead.",
						configuredDirectory, packageDirectory,
					))
				}
			}
			packageCapBytes = int64(configured.GetPackageCapBytes()) //nolint:gosec // a package cap above 2^63 bytes exceeds any storage an inference node holds -- and one that wraps negative is refused below, never taken literally
			if packageCapBytes < 0 {
				// A cap that reads as negative (an unsigned count so large
				// it wraps) passes every total-bytes check in the eviction
				// loop -- nothing is <= a negative number -- so taking it
				// literally would evict every package on the node, oldest
				// first, including the one the collector just finished.
				// The refusal is logged and the default resolved, the same
				// rule as the unusable directory above: a defect in the
				// control plane's settings must never wipe this node's
				// error report packages.
				slog.Default().Error(fmt.Sprintf(
					"The control plane's error report package cap of %d bytes does not fit the "+
						"signed byte counts this inference node compares against (it reads as %d), "+
						"so this node cannot use it: a cap that reads as negative matches no byte "+
						"total, and taking it literally would evict every error report package on "+
						"this node. Keeping the default cap of %d bytes instead; fix the cap in "+
						"the control plane's settings.",
					configured.GetPackageCapBytes(), packageCapBytes, DefaultPackageCapBytes,
				))
				packageCapBytes = 0
			}
		}
	}
	if packageCapBytes == 0 {
		packageCapBytes = DefaultPackageCapBytes
	}
	return ResolvedSettings{
		PackageDirectory: packageDirectory,
		PackageCapBytes:  packageCapBytes,
	}
}

// CoalescingKey is the identity of a repeating failure (error-reports.md, "Coalescing"): the SHA-256 of the compact JSON array
//
//	[domain,operation,error_code,exception_class_name,source_file,source_line,[["k","v"],…]]
//
// with the involved object ids sorted by key. Including the involved object
// ids is deliberate: one replica crash-looping coalesces into one error
// report, while a Docker daemon death failing ten replicas gives ten error
// reports, because each names a different replica.
//
// The key is frozen across releases: this node reads databases written by
// earlier releases after an upgrade, and the coalescable lookup matches on
// this text: a divergence would turn a 60-second repeat into a second report
// instead of a count. The payload is therefore built by hand with the exact
// JSON spelling this format has always used: no HTML escaping of `<`, `>`,
// `&`; non-ASCII, DEL and control characters as `\uXXXX` escapes (`\b`, `\f`,
// `\n`, `\r`, `\t` in their short forms); astral characters as surrogate
// pairs; the line as a bare integer; the pairs as two-string arrays sorted by
// key. Go's encoding/json differs on exactly these points (it escapes HTML,
// emits raw UTF-8, and lacks the short escapes), so it is not used here.
func CoalescingKey(
	domain, operation, errorCode, exceptionClassName, sourceFile string,
	sourceLine int,
	involvedObjectIDs map[string]string,
) string {
	sum := sha256.Sum256([]byte(coalescingKeyPayload(
		domain, operation, errorCode, exceptionClassName, sourceFile, sourceLine, involvedObjectIDs,
	)))
	return hex.EncodeToString(sum[:])
}

// coalescingKeyPayload is the coalescing payload's exact bytes in the frozen
// JSON spelling, given as text (they are pure ASCII once every non-ASCII rune
// is escaped).
func coalescingKeyPayload(
	domain, operation, errorCode, exceptionClassName, sourceFile string,
	sourceLine int,
	involvedObjectIDs map[string]string,
) string {
	keys := make([]string, 0, len(involvedObjectIDs))
	for key := range involvedObjectIDs {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var payload strings.Builder
	payload.WriteString("[")
	payload.WriteString(canonicalJSONString(domain))
	payload.WriteString(",")
	payload.WriteString(canonicalJSONString(operation))
	payload.WriteString(",")
	payload.WriteString(canonicalJSONString(errorCode))
	payload.WriteString(",")
	payload.WriteString(canonicalJSONString(exceptionClassName))
	payload.WriteString(",")
	payload.WriteString(canonicalJSONString(sourceFile))
	payload.WriteString(",")
	payload.WriteString(strconv.Itoa(sourceLine))
	payload.WriteString(",[")
	for index, key := range keys {
		if index > 0 {
			payload.WriteString(",")
		}
		payload.WriteString("[")
		payload.WriteString(canonicalJSONString(key))
		payload.WriteString(",")
		payload.WriteString(canonicalJSONString(involvedObjectIDs[key]))
		payload.WriteString("]")
	}
	payload.WriteString("]]")
	return payload.String()
}

// canonicalJSONString encodes one string in the coalescing payload's frozen
// JSON spelling: printable ASCII kept, quotes and backslashes escaped, the
// five control characters with short escapes, everything else — including DEL
// and non-ASCII — as a four-hex-digit \uXXXX escape, and astral characters as
// surrogate pairs.
func canonicalJSONString(value string) string {
	var encoded strings.Builder
	encoded.WriteByte('"')
	for _, r := range value {
		switch r {
		case '"':
			encoded.WriteString(`\"`)
		case '\\':
			encoded.WriteString(`\\`)
		case '\n':
			encoded.WriteString(`\n`)
		case '\r':
			encoded.WriteString(`\r`)
		case '\t':
			encoded.WriteString(`\t`)
		case '\b':
			encoded.WriteString(`\b`)
		case '\f':
			encoded.WriteString(`\f`)
		default:
			switch {
			case r >= 0x20 && r <= 0x7E:
				encoded.WriteRune(r)
			case r < 0x10000:
				fmt.Fprintf(&encoded, `\u%04x`, r)
			default:
				// An astral character is a surrogate pair in this escape
				// spelling.
				high, low := utf16.EncodeRune(r)
				fmt.Fprintf(&encoded, `\u%04x\u%04x`, high, low)
			}
		}
	}
	encoded.WriteByte('"')
	return encoded.String()
}

// moduleImportPath is this module's own import path, the marker that a
// captured stack frame belongs to this plane's code.
const moduleImportPath = "github.com/onprem-ai/platform/planes/inference/lifecycle-manager"

// innermostOwnFrame finds the deepest frame belonging to this module in a
// captured goroutine stack, module-relative, and returns it. The spec calls
// SourceFile "repository-relative", and on this plane that means relative to
// the lifecycle-manager module root, so a frame reads
// internal/errorreports/writer.go — the path an engineer types to open it.
//
// Standard library and third-party frames are skipped: an operator needs the
// line in this node's code that failed, not the line inside net/http where
// the socket gave up. When no frame belongs to this module (or the stack is
// empty) the location is empty, which is exactly what an unclean-shutdown
// report carries.
//
// Go has no traceback objects, so the caller captures runtime.Stack at record
// time and hands the bytes here; and stack locals do not exist in Go, so
// their evidence is carried by the rest of the package (log tail, state
// snapshot, metrics, timeline, container evidence).
func innermostOwnFrame(stack []byte) sourceLocation {
	if len(stack) == 0 {
		return sourceLocation{}
	}
	lines := strings.Split(string(stack), "\n")
	// runtime.Stack lists the most recent (deepest) frame first; walk from
	// there so the first own frame is the innermost one.
	for index := 1; index < len(lines); index++ {
		if !strings.HasPrefix(lines[index], "\t") {
			continue
		}
		if location, ok := ownFrame(strings.TrimSpace(lines[index-1]), strings.TrimSpace(lines[index])); ok {
			return location
		}
	}
	return sourceLocation{}
}

// ownFrame turns one function line and its tab-indented file line of a
// captured stack into a module-relative location, reporting false when the
// frame is not this module's own.
func ownFrame(functionLine, fileLine string) (sourceLocation, bool) {
	// A function line is "<qualified function>(<arguments>)"; the argument
	// list is the parenthesized group at the end, because a method's receiver
	// brings earlier parentheses of its own. runtime.Stack elides unknown
	// arguments as "...", so the argument list must go before any
	// dot-splitting, or the ellipsis owns the last dot.
	call := functionLine
	if arguments := strings.LastIndexByte(call, '('); arguments >= 0 {
		call = call[:arguments]
	}
	packageAndFunction, ok := strings.CutPrefix(call, moduleImportPath+"/")
	if !ok {
		// A stack header, a stdlib or third-party frame, or a "created by"
		// line: not this module's own code.
		return sourceLocation{}, false
	}
	// The function qualifier starts at the first '.' after the module path
	// (none of this module's package paths contains one), so everything
	// before it is the package's directory.
	packageDirectory := packageAndFunction
	if separator := strings.IndexByte(packageAndFunction, '.'); separator >= 0 {
		packageDirectory = packageAndFunction[:separator]
	}
	// SourceFunction is the bare function name, without its package or
	// receiver.
	functionName := packageAndFunction
	if separator := strings.LastIndexByte(packageAndFunction, '.'); separator >= 0 {
		functionName = packageAndFunction[separator+1:]
	}
	// The file line is "<absolute file path>:<line> +0x<offset>"; the offsets
	// and any trailing markers are not part of the location.
	sourceLine := 0
	sourceFile := fileLine
	if fields := strings.Fields(fileLine); len(fields) > 0 {
		sourceFile = fields[0]
		if colon := strings.LastIndexByte(sourceFile, ':'); colon >= 0 {
			if parsed, err := strconv.Atoi(sourceFile[colon+1:]); err == nil {
				sourceLine = parsed
			}
			sourceFile = sourceFile[:colon]
		}
	}
	return sourceLocation{
		// The frame's file always sits in its package's directory in a real
		// build, and deriving the relative path from the import path rather
		// than the compiled file's absolute path keeps the answer independent
		// of where the binary was built.
		SourceFile:     packageDirectory + "/" + path.Base(sourceFile),
		SourceFunction: functionName,
		SourceLine:     sourceLine,
	}, true
}
