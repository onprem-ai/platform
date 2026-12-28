// Package hostlog reads the logs of the machine the inference node runs on:
// the system journal on Linux, the unified log on macOS. It is the node's one
// journal reader. The control plane's HostLogReadRequest reads one of them
// (the node's own service, the kernel, the out-of-memory daemon, or what a
// running replica printed, which internal/replicaoutput reads) through New; the node's error reports read the kernel's lines of a boot that
// ended, a dead process's own lines and the out-of-memory killer's lines
// through ReadJournal, InstalledOutOfMemoryDaemons and ReadMacOSLog. Every
// read runs as the node's own service account, bounded by its window, a line
// bound, a byte bound and a time limit, keeps the newest lines, and redacts
// every line the way the node redacts every log it sends.
//
// A log the node cannot read is a refusal with its complete reason, never an
// empty answer: journalctl run by an account outside the systemd-journal
// group answers only that account's own lines and exits 0, so its notice on
// stderr is read and turned into a JournalAccessDeniedError
// (host-log-permission-denied on the management stream), with the one fix:
// the install, run again, grants the group in the node's unit.
package hostlog

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/platform"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// ReadFailedCode is the refusal of a read that failed: contract vocabulary
// (HostLogReadResult.error), frozen. The management stream answers it too,
// for a node built without a reader.
const ReadFailedCode = "host-log-read-failed"

// The other refusal codes: contract vocabulary, frozen.
const (
	permissionDeniedCode           = "host-log-permission-denied"
	oomDaemonNotInstalledCode      = "host-log-oom-daemon-not-installed"
	notAServiceCode                = "host-log-not-a-service"
	unsupportedOperatingSystemCode = "host-log-unsupported-operating-system"
	requestInvalidCode             = "host-log-request-invalid"
	replicaOutputUnavailableCode   = "host-log-replica-output-unavailable"
)

// JournalReadGroup is the group whose members may read the system journal
// on every systemd distribution. The install names it in the node's unit
// (SupplementaryGroups=) wherever the machine has it.
const JournalReadGroup = "systemd-journal"

// KernelSelection selects the kernel's own lines, of every boot the window
// reaches: not -k, which reads the current boot only, while the kill that
// ended the previous boot is often the one asked about.
const KernelSelection = "_TRANSPORT=kernel"

const (
	// maximumLines and maximumBytes are the node's own bounds on one answer
	// (HostLogReadRequest.max_lines and max_bytes): well inside the
	// management stream's 4 MiB message limit with the framing around it.
	maximumLines = 10000
	maximumBytes = 2 * 1024 * 1024
	// readTimeout bounds one read, the reader's start included; a caller's
	// earlier deadline bounds it more.
	readTimeout = 30 * time.Second
	// lineMaximumCodePoints caps one answered line after redaction: a kernel
	// out-of-memory line with its cgroup path fits several times over.
	lineMaximumCodePoints = 2000
	// rawLineMaximumBytes caps one journal entry as read, before it is
	// decoded, so a pathological entry cannot grow this process's memory.
	rawLineMaximumBytes = 256 * 1024
	// lineTimeLayout writes a line's time, in UTC: one width for every line,
	// so lines compare by time as text.
	lineTimeLayout = "2006-01-02T15:04:05.000000Z"
	// stderrMaximumBytes caps the reader's own error text kept for a refusal.
	stderrMaximumBytes = 16 * 1024
)

// outOfMemoryDaemonUnits are the out-of-memory daemons the node looks for,
// in the order their lines are named.
var outOfMemoryDaemonUnits = []string{"earlyoom.service", "systemd-oomd.service"}

// permissionNotices are journalctl's own words when the account may not read
// the system journal: the first is printed with exit status 0 next to the
// account's own lines only, the second when no file could be opened at all.
var permissionNotices = []string{
	"not seeing messages from other users and the system",
	"insufficient permissions",
}

// commandRunner runs one command to completion, handing each line of its
// standard output to onLine (at most rawLineMaximumBytes of it) and
// answering its standard error, bounded. A seam so a test names what the
// journal answers.
type commandRunner func(ctx context.Context, argv []string, onLine func(line []byte)) (stderr string, err error)

// Dependencies configures the reader New builds.
type Dependencies struct {
	// ServiceUnit is the inference node's installed service unit
	// ("onprem-ai-inference-node.service"), from the installer's layout.
	ServiceUnit string
	// Run runs a command; nil runs it on this machine.
	Run commandRunner
	// OperatingSystem is the machine's; empty reads it from this machine.
	OperatingSystem platform.HostOperatingSystem
	// RunsAsServiceUnit answers whether this process runs in ServiceUnit;
	// nil reads /proc/self/cgroup.
	RunsAsServiceUnit func(unit string) (bool, error)
	// ServiceAccount is the account this process runs as, for the
	// permission refusal; empty reads it from this machine.
	ServiceAccount string
	// JournalReadGroupExists answers whether the machine has
	// JournalReadGroup, for the permission refusal's fix; nil asks this
	// machine's group database.
	JournalReadGroupExists func() bool
	// ReplicaOutput reads what a replica's processes printed; nil on a node
	// that was built without one refuses that log.
	ReplicaOutput ReplicaOutputReader
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// reader answers HostLogReadRequest and the node's own journal reads.
type reader struct {
	dependencies Dependencies
}

// New builds the function that answers one HostLogReadRequest, filling every
// seam left empty with this machine's.
func New(dependencies Dependencies) func(context.Context, *platformv1.HostLogReadRequest) *platformv1.HostLogReadResult {
	return newReader(dependencies).Read
}

func newReader(dependencies Dependencies) *reader {
	if dependencies.Run == nil {
		dependencies.Run = runCommand
	}
	if dependencies.OperatingSystem == "" {
		dependencies.OperatingSystem = platform.HostOS()
	}
	if dependencies.RunsAsServiceUnit == nil {
		dependencies.RunsAsServiceUnit = runsAsServiceUnit
	}
	if dependencies.ServiceAccount == "" {
		if current, err := user.Current(); err == nil {
			dependencies.ServiceAccount = current.Username
		}
	}
	if dependencies.JournalReadGroupExists == nil {
		dependencies.JournalReadGroupExists = journalReadGroupExists
	}
	if dependencies.Now == nil {
		dependencies.Now = time.Now
	}
	return &reader{dependencies: dependencies}
}

// JournalQuery is one read of the system journal.
type JournalQuery struct {
	// Selection is journalctl's matches and options that select the
	// entries: KernelSelection, "--unit=<unit>", "_PID=<id>",
	// "--boot=<boot id>", "--user".
	Selection []string
	// Since and Until bound the window; a zero time leaves that side open.
	Since time.Time
	Until time.Time
	// MaxLines and MaxBytes bound the answer, the newest lines kept; zero,
	// or more than the node's own bounds, is the node's bound.
	MaxLines int
	MaxBytes int
}

// JournalLines is what one read answered: the newest lines of the
// selection, each redacted, oldest first, and whether older ones were left
// out for the bounds.
type JournalLines struct {
	Lines   []string
	Cropped bool
}

// JournalAccessDeniedError is a read the system journal refused because the
// node's service account is not in JournalReadGroup: journalctl's own
// notice, and whether the machine has the group at all, which decides the
// fix.
type JournalAccessDeniedError struct {
	Account            string
	Notice             string
	ReadGroupIsMissing bool
}

func (e *JournalAccessDeniedError) Error() string {
	account := e.Account
	if account == "" {
		account = "of the inference node"
	}
	return fmt.Sprintf("the service account %s may not read the system journal: it is not in the %s group "+
		"(journalctl: %q)", account, JournalReadGroup, e.Notice)
}

// Fix is the steps that let the node read the system journal.
func (e *JournalAccessDeniedError) Fix() []string {
	return JournalAccessFix(e.ReadGroupIsMissing)
}

// JournalAccessFix is the one fix for a node that may not read the system
// journal: the install grants JournalReadGroup in the node's unit, so it is
// run again; where the machine has no such group, the group is created
// first, or the install leaves the grant out again.
func JournalAccessFix(readGroupIsMissing bool) []string {
	steps := []string{}
	if readGroupIsMissing {
		steps = append(steps, "Create the group on this machine: sudo groupadd --system "+JournalReadGroup)
	}
	return append(steps, "Run the install command from Servers, Add Inference Node on this machine again, "+
		"with --if-installed reinstall: it lets the inference node read the system journal")
}

// ReadJournal reads the system journal of this machine as this process's
// account. A refused read is a *JournalAccessDeniedError, never an empty
// answer; any other failure names the command and journalctl's own words.
// A read cancelled by ctx answers an error that wraps context.Canceled.
func ReadJournal(ctx context.Context, query JournalQuery) (JournalLines, error) {
	return newReader(Dependencies{}).readJournal(ctx, query)
}

// InstalledOutOfMemoryDaemons names the out-of-memory daemons (earlyoom,
// systemd-oomd) whose unit the service manager knows on this machine, as
// --unit= selections take them. systemctl show needs no privilege.
func InstalledOutOfMemoryDaemons(ctx context.Context) ([]string, error) {
	return newReader(Dependencies{}).installedOutOfMemoryDaemons(ctx)
}

// ReadMacOSLog reads macOS's unified log for one predicate ("processID ==
// 0" is the kernel) over the window, bounded and redacted like a journal
// read.
func ReadMacOSLog(ctx context.Context, predicate string, since, until time.Time, maxLines, maxBytes int) (JournalLines, error) {
	return newReader(Dependencies{}).readMacOSLog(ctx, predicate, since, until, maxLines, maxBytes)
}

// Read answers one request (request_id left empty; the management stream
// fills it). It never answers an error and lines together.
func (r *reader) Read(ctx context.Context, request *platformv1.HostLogReadRequest) *platformv1.HostLogReadResult {
	result, refusal := r.read(ctx, request)
	if refusal != nil {
		return &platformv1.HostLogReadResult{
			ObservedAt: timestamppb.New(r.dependencies.Now()),
			Error: &platformv1.ErrorDetail{
				Code:    refusal.code,
				Message: redaction.RedactSensitiveText(refusal.message.String(), redaction.ErrorMessageLimitBytes),
			},
		}
	}
	return result
}

type refusal struct {
	code    string
	message operatormessage.Message
}

func refused(code, what string, cause string, fix ...string) *refusal {
	return &refusal{code: code, message: operatormessage.Message{What: what, Cause: []string{cause}, Fix: fix}}
}

func (r *reader) read(ctx context.Context, request *platformv1.HostLogReadRequest) (*platformv1.HostLogReadResult, *refusal) {
	if request.GetHostLog() == platformv1.HostLog_HOST_LOG_INFERENCE_SERVICE_REPLICA_OUTPUT {
		return r.readReplicaOutput(ctx, request)
	}
	window, invalid := windowOf(request, r.dependencies.Now())
	if invalid != nil {
		return nil, invalid
	}
	maxLines, maxBytes := boundsOf(int(request.GetMaxLines()), int(request.GetMaxBytes()))
	notRead := fmt.Sprintf("The %s was not read.", logName(request.GetHostLog()))
	switch r.dependencies.OperatingSystem {
	case platform.OperatingSystemLinux:
	case platform.OperatingSystemMacOS:
		return r.readMacOS(ctx, request.GetHostLog(), window, maxLines, maxBytes)
	default:
		return nil, refused(unsupportedOperatingSystemCode, notRead, fmt.Sprintf(
			"this inference node runs on %s, which keeps no system journal the node can read.",
			r.dependencies.OperatingSystem))
	}
	var selection []string
	var units []string
	switch request.GetHostLog() {
	case platformv1.HostLog_HOST_LOG_INFERENCE_NODE_SERVICE:
		unit := r.dependencies.ServiceUnit
		runs, err := r.dependencies.RunsAsServiceUnit(unit)
		if err != nil {
			return nil, refused(ReadFailedCode, notRead, fmt.Sprintf(
				"the node could not tell whether it runs as the service %s: %v", unit, err))
		}
		if !runs {
			return nil, refused(notAServiceCode, notRead, fmt.Sprintf(
				"this inference node does not run as the installed service %s (a development checkout runs it "+
					"from a terminal), so the service's log holds none of its lines.", unit),
				"Read its output in the terminal that started it.")
		}
		selection = []string{"--unit=" + unit}
		units = []string{unit}
	case platformv1.HostLog_HOST_LOG_KERNEL:
		selection = []string{KernelSelection}
	case platformv1.HostLog_HOST_LOG_OOM_DAEMON:
		installed, err := r.installedOutOfMemoryDaemons(ctx)
		if err != nil {
			return nil, refused(ReadFailedCode, notRead, err.Error())
		}
		if len(installed) == 0 {
			return nil, refused(oomDaemonNotInstalledCode, notRead,
				"no out-of-memory daemon (earlyoom, systemd-oomd) is installed on this machine.",
				"Read the kernel log: it holds the kernel's own out-of-memory kills.")
		}
		for _, unit := range installed {
			selection = append(selection, "--unit="+unit)
		}
		units = installed
	default:
		return nil, refused(requestInvalidCode, "No log was read.", fmt.Sprintf(
			"the request names the log %s, which this inference node does not know.", request.GetHostLog()))
	}
	read, err := r.readJournal(ctx, JournalQuery{
		Selection: selection, Since: window.since, Until: window.until, MaxLines: maxLines, MaxBytes: maxBytes,
	})
	if denied := (*JournalAccessDeniedError)(nil); errors.As(err, &denied) {
		return nil, refused(permissionDeniedCode, notRead, denied.Error(), denied.Fix()...)
	}
	if err != nil {
		return nil, refused(ReadFailedCode, notRead, err.Error())
	}
	return &platformv1.HostLogReadResult{
		ObservedAt: timestamppb.New(r.dependencies.Now()),
		Lines:      read.Lines,
		Cropped:    read.Cropped,
		Units:      units,
	}, nil
}

// readJournal runs one journalctl read: JSON entries, UTC, the window, one
// line more than the bound so a window that holds more says so, and the
// selection.
func (r *reader) readJournal(ctx context.Context, query JournalQuery) (JournalLines, error) {
	if r.dependencies.OperatingSystem != platform.OperatingSystemLinux {
		return JournalLines{}, fmt.Errorf(
			"the system journal is read on Linux only, and this machine runs %s", r.dependencies.OperatingSystem)
	}
	maxLines, maxBytes := boundsOf(query.MaxLines, query.MaxBytes)
	argv := []string{"journalctl", "--no-pager", "--output=json", "--utc"}
	if !query.Since.IsZero() {
		argv = append(argv, "--since=@"+strconv.FormatInt(query.Since.Unix(), 10))
	}
	if !query.Until.IsZero() {
		// Up to the next whole second: a window that ends now holds what was just logged.
		argv = append(argv, "--until=@"+strconv.FormatInt(query.Until.Add(time.Second-1).Unix(), 10))
	}
	argv = append(argv, "--lines="+strconv.Itoa(maxLines+1))
	argv = append(argv, query.Selection...)
	tail := newLineTail(maxLines, maxBytes)
	stderr, err := r.run(ctx, argv, func(raw []byte) {
		if line, ok := formatJournalEntry(raw); ok {
			tail.add(line)
		}
	})
	if notice := permissionNotice(stderr); notice != "" {
		return JournalLines{}, &JournalAccessDeniedError{
			Account:            r.dependencies.ServiceAccount,
			Notice:             notice,
			ReadGroupIsMissing: !r.dependencies.JournalReadGroupExists(),
		}
	}
	if err != nil {
		return JournalLines{}, commandFailure(argv, err, stderr)
	}
	lines, cropped := tail.result()
	return JournalLines{Lines: lines, Cropped: cropped}, nil
}

// run runs one reader within readTimeout, or the caller's earlier deadline.
func (r *reader) run(ctx context.Context, argv []string, onLine func(line []byte)) (string, error) {
	readContext, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	return r.dependencies.Run(readContext, argv, onLine)
}

// commandFailure is a failed reader with the command, its error and its own
// words on stderr; the error is wrapped, so a cancellation stays one.
func commandFailure(argv []string, err error, stderr string) error {
	failure := fmt.Errorf("`%s` failed (%T): %w", strings.Join(argv, " "), err, err)
	if stderr = strings.TrimSpace(stderr); stderr != "" {
		failure = fmt.Errorf("%w. %s", failure, stderr)
	}
	return failure
}

// installedOutOfMemoryDaemons names the out-of-memory daemons whose unit the
// service manager knows on this machine.
func (r *reader) installedOutOfMemoryDaemons(ctx context.Context) ([]string, error) {
	argv := append([]string{"systemctl", "show", "--property=Id,LoadState"}, outOfMemoryDaemonUnits...)
	var output bytes.Buffer
	stderr, err := r.run(ctx, argv, func(line []byte) {
		output.Write(line)
		output.WriteByte('\n')
	})
	if err != nil {
		return nil, commandFailure(argv, err, stderr)
	}
	loaded := map[string]bool{}
	identifier := ""
	for _, line := range strings.Split(output.String(), "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), "=")
		if !found {
			continue
		}
		switch key {
		case "Id":
			identifier = value
		case "LoadState":
			if value == "loaded" && identifier != "" {
				loaded[identifier] = true
			}
		}
	}
	installed := []string{}
	for _, unit := range outOfMemoryDaemonUnits {
		if loaded[unit] {
			installed = append(installed, unit)
		}
	}
	return installed, nil
}

// journalReadGroupExists asks this machine's group database for
// JournalReadGroup. Only an answer that the group is unknown is "missing":
// a database that could not be asked does not add a step that creates a
// group the machine may well have.
func journalReadGroupExists() bool {
	_, err := user.LookupGroup(JournalReadGroup)
	var unknown user.UnknownGroupError
	return !errors.As(err, &unknown)
}

// readMacOS reads the kernel log with `log show`; the node's service on macOS
// writes to files launchd keeps, and macOS has no out-of-memory daemon.
func (r *reader) readMacOS(
	ctx context.Context, hostLog platformv1.HostLog, window timeWindow, maxLines, maxBytes int,
) (*platformv1.HostLogReadResult, *refusal) {
	notRead := fmt.Sprintf("The %s was not read.", logName(hostLog))
	switch hostLog {
	case platformv1.HostLog_HOST_LOG_KERNEL:
	case platformv1.HostLog_HOST_LOG_INFERENCE_NODE_SERVICE:
		return nil, refused(unsupportedOperatingSystemCode, notRead,
			"on macOS the service writes its output to files, not to a log the node reads by time.",
			"Read /Library/Logs/onprem-ai/inference-node.err.log and inference-node.out.log on the machine.")
	case platformv1.HostLog_HOST_LOG_OOM_DAEMON:
		return nil, refused(oomDaemonNotInstalledCode, notRead,
			"macOS has no out-of-memory daemon of this kind; its own memory kills (jetsam) are in the kernel log.",
			"Read the kernel log.")
	default:
		return nil, refused(requestInvalidCode, "No log was read.", fmt.Sprintf(
			"the request names the log %s, which this inference node does not know.", hostLog))
	}
	read, err := r.readMacOSLog(ctx, "processID == 0", window.since, window.until, maxLines, maxBytes)
	if err != nil {
		return nil, refused(ReadFailedCode, notRead, err.Error())
	}
	return &platformv1.HostLogReadResult{
		ObservedAt: timestamppb.New(r.dependencies.Now()),
		Lines:      read.Lines,
		Cropped:    read.Cropped,
	}, nil
}

// readMacOSLog runs `log show` for one predicate over the window.
func (r *reader) readMacOSLog(
	ctx context.Context, predicate string, since, until time.Time, maxLines, maxBytes int,
) (JournalLines, error) {
	maxLines, maxBytes = boundsOf(maxLines, maxBytes)
	layout := "2006-01-02 15:04:05-0700"
	argv := []string{
		"log", "show", "--style", "syslog", "--predicate", predicate,
		"--start", since.Format(layout), "--end", until.Format(layout),
	}
	tail := newLineTail(maxLines, maxBytes)
	stderr, err := r.run(ctx, argv, func(raw []byte) {
		text := strings.TrimSpace(strings.ToValidUTF8(string(raw), "�"))
		// `log show` opens with a header line naming its columns.
		if text == "" || strings.HasPrefix(text, "Timestamp") || strings.HasPrefix(text, "Filtering the log data") {
			return
		}
		tail.add(redaction.RedactSensitiveDetailLine(text, lineMaximumCodePoints))
	})
	if err != nil {
		return JournalLines{}, commandFailure(argv, err, stderr)
	}
	lines, cropped := tail.result()
	return JournalLines{Lines: lines, Cropped: cropped}, nil
}

type timeWindow struct {
	since time.Time
	until time.Time
}

func windowOf(request *platformv1.HostLogReadRequest, now time.Time) (timeWindow, *refusal) {
	if request.GetSince() == nil {
		return timeWindow{}, refused(requestInvalidCode, "No log was read.",
			"the request names no start of its window (since).")
	}
	window := timeWindow{since: request.GetSince().AsTime(), until: now}
	if request.GetUntil() != nil {
		window.until = request.GetUntil().AsTime()
	}
	if window.until.Before(window.since) {
		return timeWindow{}, refused(requestInvalidCode, "No log was read.", fmt.Sprintf(
			"the window ends (%s) before it starts (%s).",
			window.until.UTC().Format(time.RFC3339), window.since.UTC().Format(time.RFC3339)))
	}
	return window, nil
}

// boundsOf is the bounds asked for within the node's own.
func boundsOf(maxLines, maxBytes int) (int, int) {
	if maxLines <= 0 || maxLines > maximumLines {
		maxLines = maximumLines
	}
	if maxBytes <= 0 || maxBytes > maximumBytes {
		maxBytes = maximumBytes
	}
	return maxLines, maxBytes
}

func logName(hostLog platformv1.HostLog) string {
	switch hostLog {
	case platformv1.HostLog_HOST_LOG_INFERENCE_NODE_SERVICE:
		return "inference node's service log"
	case platformv1.HostLog_HOST_LOG_KERNEL:
		return "kernel log"
	case platformv1.HostLog_HOST_LOG_OOM_DAEMON:
		return "out-of-memory daemon's log"
	case platformv1.HostLog_HOST_LOG_INFERENCE_SERVICE_REPLICA_OUTPUT:
		return "replica's output"
	default:
		return "log"
	}
}

// permissionNotice is journalctl's notice on stderr that the account may not
// read the system journal: the one test of the journal's permission.
func permissionNotice(stderr string) string {
	for _, line := range strings.Split(stderr, "\n") {
		for _, notice := range permissionNotices {
			if strings.Contains(line, notice) {
				return strings.TrimSpace(line)
			}
		}
	}
	return ""
}

// journalEntry is the part of one `journalctl --output=json` entry a line
// shows. MESSAGE is a string, an array of bytes for text that is not UTF-8,
// or null.
type journalEntry struct {
	RealtimeTimestamp string          `json:"__REALTIME_TIMESTAMP"`
	SyslogIdentifier  string          `json:"SYSLOG_IDENTIFIER"`
	Command           string          `json:"_COMM"`
	ProcessID         string          `json:"_PID"`
	SyslogProcessID   string          `json:"SYSLOG_PID"`
	Message           json.RawMessage `json:"MESSAGE"`
}

// formatJournalEntry writes one journal entry as the contract's line,
// redacted and capped; false for a line that is not an entry.
func formatJournalEntry(raw []byte) (string, bool) {
	var entry journalEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return "", false
	}
	message := messageText(entry.Message)
	when := "time-not-recorded"
	if microseconds, err := strconv.ParseInt(entry.RealtimeTimestamp, 10, 64); err == nil {
		when = time.UnixMicro(microseconds).UTC().Format(lineTimeLayout)
	}
	identifier := entry.SyslogIdentifier
	if identifier == "" {
		identifier = entry.Command
	}
	if identifier == "" {
		identifier = "-"
	}
	processID := entry.ProcessID
	if processID == "" {
		processID = entry.SyslogProcessID
	}
	prefix := when + " " + identifier
	if processID != "" {
		prefix += "[" + processID + "]"
	}
	return redaction.RedactSensitiveDetailLine(prefix+": "+message, lineMaximumCodePoints), true
}

func messageText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var octets []byte
	var numbers []int
	if err := json.Unmarshal(raw, &numbers); err == nil {
		valid := true
		for _, number := range numbers {
			if number < 0 || number > 255 {
				valid = false
				break
			}
			octets = append(octets, byte(number))
		}
		if valid {
			return strings.ToValidUTF8(string(octets), "�")
		}
	}
	return strings.ToValidUTF8(string(raw), "�")
}

// lineTail keeps the newest lines within a line and a byte bound, dropping
// the oldest as newer ones arrive, so memory stays within the bounds however
// much the reader writes.
type lineTail struct {
	maxLines int
	maxBytes int
	lines    []string
	bytes    int
	dropped  bool
}

func newLineTail(maxLines, maxBytes int) *lineTail {
	return &lineTail{maxLines: maxLines, maxBytes: maxBytes}
}

func (t *lineTail) add(line string) {
	t.lines = append(t.lines, line)
	t.bytes += len(line)
	for len(t.lines) > t.maxLines || (t.bytes > t.maxBytes && len(t.lines) > 0) {
		t.bytes -= len(t.lines[0])
		t.lines[0] = ""
		t.lines = t.lines[1:]
		t.dropped = true
	}
}

func (t *lineTail) result() ([]string, bool) {
	return append([]string{}, t.lines...), t.dropped
}

// runsAsServiceUnit reads this process's cgroup: a process systemd started
// for a unit lives in that unit's cgroup ("0::/system.slice/<unit>").
func runsAsServiceUnit(unit string) (bool, error) {
	content, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(content), "\n") {
		if strings.HasSuffix(strings.TrimSpace(line), "/"+unit) {
			return true, nil
		}
	}
	return false, nil
}

// runCommand runs one reader on this machine: stdout line by line, each line
// read at most rawLineMaximumBytes, stderr kept to its bound.
//
// exec.CommandContext kills the reader when ctx ends. A reader that exited
// on its own before the kill landed answers its own result, because Wait
// answers that when the kill finds the process done: only a reader the kill
// ended "did not answer", the distinction errorreports' killAndWait makes
// for the collector child, here without a second kill-and-reap path.
func runCommand(ctx context.Context, argv []string, onLine func(line []byte)) (string, error) {
	limit := readTimeout
	if deadline, ok := ctx.Deadline(); ok {
		limit = time.Until(deadline).Round(time.Second)
	}
	command := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // argv is one of this package's fixed readers, never operator input
	stdout, err := command.StdoutPipe()
	if err != nil {
		return "", err
	}
	stderr := &boundedBuffer{limit: stderrMaximumBytes}
	command.Stderr = stderr
	if err := command.Start(); err != nil {
		return "", err
	}
	reader := bufio.NewReaderSize(stdout, 64*1024)
	readErr := readLines(reader, onLine)
	waitErr := command.Wait()
	switch {
	case waitErr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		return stderr.String(), fmt.Errorf("%s did not answer within %s: %w", argv[0], limit, ctx.Err())
	case waitErr != nil && ctx.Err() != nil:
		return stderr.String(), fmt.Errorf("%s was stopped before it answered: %w", argv[0], ctx.Err())
	case waitErr != nil:
		return stderr.String(), waitErr
	}
	return stderr.String(), readErr
}

func readLines(reader *bufio.Reader, onLine func(line []byte)) error {
	var line []byte
	for {
		fragment, err := reader.ReadSlice('\n')
		if len(line) < rawLineMaximumBytes {
			room := rawLineMaximumBytes - len(line)
			if len(fragment) > room {
				fragment = fragment[:room]
			}
			line = append(line, fragment...)
		}
		switch {
		case err == nil:
			onLine(bytes.TrimRight(line, "\r\n"))
			line = line[:0]
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			if len(line) > 0 {
				onLine(bytes.TrimRight(line, "\r\n"))
			}
			return nil
		default:
			return err
		}
	}
}

type boundedBuffer struct {
	mu    sync.Mutex
	limit int
	data  []byte
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.limit - len(b.data); room > 0 {
		if len(p) > room {
			b.data = append(b.data, p[:room]...)
		} else {
			b.data = append(b.data, p...)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.ToValidUTF8(string(b.data), "�")
}
