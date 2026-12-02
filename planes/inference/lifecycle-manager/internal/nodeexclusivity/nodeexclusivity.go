// Package nodeexclusivity is the start guard itself: one flow every
// platform walks, in one place. It scans for another inference-node
// process, refuses or takes over, then checks the node's health and status
// socket and probes the fixed loopback port.
// The wording of every refusal lives here too, because an operator
// reading one of them must get the holder, the reason, and the next step
// in the same breath, whatever found the holder.
package nodeexclusivity

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The stop and revival timings. SIGTERM gets a long wait because a node's
// graceful shutdown drains its error-report writer and stops the workloads
// it supervises; SIGKILL gets a short one because nothing beyond it is a
// matter of patience; and a stopped systemd-owned node gets a short revival
// window because Restart=always brings it back within its restart delay,
// which a single immediate re-scan could race past.
const (
	defaultTermGraceSeconds = 20.0
	defaultKillGraceSeconds = 5.0
	defaultPollIntervalSecs = 0.2
	defaultRevivalWaitSecs  = 2.0
	// defaultProcRoot is the running kernel's process tree.
	defaultProcRoot = "/proc"
)

// processStartedAtFormat is the one spelling of a process start time an
// operator sees — the same format the node's process evidence uses, so a
// holder named here and a row read there never disagree about the same
// fact.
const processStartedAtFormat = "2006-01-02T15:04:05-07:00"

// nodeProcess is one running inference-node process the scan found on this
// machine, carrying the facts an operator needs to identify it: its pid,
// the user it runs as, the systemd unit that owns it when one does, and
// when it started.
type nodeProcess struct {
	// ProcessID is the running process's pid.
	ProcessID int
	// UserName is the user the process runs as: the passwd name of the uid
	// /proc reported, the uid itself when no passwd entry exists, and an
	// honest unknown when the uid could not be read at all.
	UserName string
	// SystemdUnit is the systemd unit that owns the process — the .service
	// name its cgroup path carries — or empty when systemd does not own it
	// (a development process sits in its session scope).
	SystemdUnit string
	// StartedAt is when the process started, from /proc's start time; nil
	// when it could not be read. It exists for the refusal message, so an
	// operator can tell the process they know from one with a recycled pid.
	StartedAt *time.Time
}

// LoopbackEndpoint is one fixed loopback listener this node is about to
// bind: the metrics relay, which exists once per machine. The start guard
// probes it exactly the way this node's own listener will bind it.
type LoopbackEndpoint struct {
	Host string
	Port int
}

// Options is one start guard invocation. The seams are injected so tests
// simulate holders, EPERM, and revival without touching any real process:
// ProcRoot points the Linux scan at a fixture tree of fake pid entries,
// SignalProcess replaces the kernel's signal answers, and the grace
// periods shrink the waits. Zero values mean the defaults.
type Options struct {
	// Takeover stops a detected running node process instead of refusing.
	Takeover bool
	// Endpoints are the fixed loopback endpoints to probe before start.
	Endpoints []LoopbackEndpoint
	// DiagnosticsSocket is the Unix socket this node serves its health and
	// status endpoints on; empty checks none. A process that answers on it
	// is another inference node with this data directory, and a socket file
	// nothing answers on is what a stopped node left: the start removes it.
	DiagnosticsSocket string
	// ProcRoot is the procfs tree the scan reads; empty means /proc.
	ProcRoot string
	// SelfProcessID is this process's pid, excluded from every scan; 0
	// means os.Getpid().
	SelfProcessID int
	// SignalProcess delivers one signal to one pid — signal 0 is the
	// kernel's existence probe the stop wait polls; nil means the
	// platform's own implementation.
	SignalProcess func(processID int, signal syscall.Signal) error
	// TermGraceSeconds bounds the wait after SIGTERM; 0 means 20.
	TermGraceSeconds float64
	// KillGraceSeconds bounds the wait after SIGKILL; 0 means 5.
	KillGraceSeconds float64
	// PollIntervalSeconds paces the exit and revival waits; 0 means 0.2.
	PollIntervalSeconds float64
	// RevivalWaitSeconds bounds how long a stopped systemd-owned node is
	// watched for its restart; 0 means 2.
	RevivalWaitSeconds float64
	// Logger receives the takeover's own record (what it stopped); nil
	// discards it. Refusals are returned, never logged.
	Logger *slog.Logger
}

// scanResult is what one platform's scan for node processes found.
type scanResult struct {
	// Supported says whether this platform can scan for node processes at
	// all; false is the other platforms' honest answer, not an error.
	Supported bool
	// UnsupportedReason is the complete reason when Supported is false.
	UnsupportedReason string
	// Processes are the running inference-node processes, this process
	// excluded, lowest pid first.
	Processes []nodeProcess
}

// scanNodeProcesses and defaultSignalProcess are the two platform seams,
// declared and documented in the platform files (the Linux procfs scan and
// the kernel's signal answer; the other platforms' honest stubs). They are
// plain variables so a test can stand in for either one.

// errPortHeld marks a probe that found the endpoint already bound. It is
// internal: the operator-facing text is built from the endpoint, not from
// this sentinel.
var errPortHeld = errors.New("the loopback endpoint is already bound")

// Ensure enforces the one-inference-node-per-machine rule for one start:
// before this node binds any listener, another running inference-node
// process must be gone — refused with its complete identity by default,
// stopped first when options.Takeover — the diagnostics socket must be
// free (a stale one is removed), and every fixed loopback endpoint must be
// bindable, with a holder that is not a detected inference node named but
// never killed.
//
// The returned error is an expected, operator-facing refusal (or an
// unexpected scan failure with its complete reason); a takeover that
// succeeded is logged through options.Logger and returns nil.
func Ensure(ctx context.Context, options Options) error {
	scan, scanError := scanNodeProcesses(options.resolvedProcRoot(), options.resolvedSelfProcessID())
	if scanError != nil {
		return fmt.Errorf(
			"this start could not check this machine for a running inference node: %w", scanError)
	}
	if !scan.Supported {
		// The stub platforms: no scan, so no holder can be named and
		// nothing can be taken over — the takeover refusal says exactly
		// that, and a plain start falls through to the port probe, the one
		// check this platform can honestly run.
		if options.Takeover {
			return errors.New(takeoverUnsupportedMessage(scan.UnsupportedReason))
		}
	} else if len(scan.Processes) > 0 {
		if !options.Takeover {
			return errors.New(defaultRefusalMessage(scan.Processes[0]))
		}
		if stopError := stopDetectedNodeProcesses(ctx, scan.Processes, options); stopError != nil {
			return stopError
		}
		revived, revivalError := reScanAfterStop(ctx, options, anyServiceOwned(scan.Processes))
		if revivalError != nil {
			return revivalError
		}
		if len(revived) > 0 {
			return errors.New(takeoverRevivalRefusalMessage(revived[0]))
		}
	}
	// The socket check and the port probe run last, on every platform: by
	// this point no detected node process is running, so a socket answered
	// or a bound endpoint is held by a process this start did not identify
	// — and an unidentified process is never killed, whatever the flag says.
	socket, socketError := checkDiagnosticsSocket(ctx, options.DiagnosticsSocket)
	if socketError != nil {
		return socketError
	}
	switch socket {
	case socketServed:
		return errors.New(socketServedRefusalMessage(options.DiagnosticsSocket, scan.Supported))
	case socketStale:
		if err := os.Remove(options.DiagnosticsSocket); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf(
				"this start could not remove the health and status socket %s, which an inference node that "+
					"stopped without closing it left: %w -- remove the file, then start this node again",
				options.DiagnosticsSocket, err)
		}
		options.resolvedLogger().Info(
			"removed the health and status socket an inference node that stopped without closing it left",
			"socket", options.DiagnosticsSocket)
	}
	for _, endpoint := range options.Endpoints {
		probeError := probeLoopbackEndpoint(endpoint)
		if probeError == nil {
			continue
		}
		if errors.Is(probeError, errPortHeld) {
			return errors.New(portHeldRefusalMessage(endpoint, scan.Supported))
		}
		return probeError
	}
	return nil
}

// stopDetectedNodeProcesses stops every detected node process, in pid
// order, and logs each stop as it happens: the takeover's own record, in
// the log rather than an error, because a stop that succeeded is not a
// failure. The first process this start cannot stop ends the takeover with
// that process's own refusal — nothing after it is signalled.
func stopDetectedNodeProcesses(ctx context.Context, holders []nodeProcess, options Options) error {
	for _, holder := range holders {
		options.resolvedLogger().Info(
			"stopping the running inference-node process to take over (SIGTERM, then SIGKILL if it needs longer)",
			"pid", holder.ProcessID, "user", holder.UserName)
		refusal, stopError := stopOneDetectedNodeProcess(ctx, holder, options)
		if stopError != nil {
			return stopError
		}
		if refusal == nil {
			options.resolvedLogger().Info(fmt.Sprintf(
				"Stopped the running inference-node process (PID %d, user %s) and took over.",
				holder.ProcessID, holder.UserName))
			continue
		}
		switch refusal.kind {
		case stopRefusalPermission:
			return errors.New(takeoverPermissionRefusalMessage(holder))
		case stopRefusalSurvived:
			return errors.New(takeoverSurvivedRefusalMessage(
				holder, options.resolvedTermGraceSeconds(), options.resolvedKillGraceSeconds()))
		default:
			return errors.New(takeoverStopFailedMessage(holder, refusal.reason))
		}
	}
	return nil
}

// stopRefusalKind says why one stop attempt did not stop the process; each
// kind has its own operator wording.
type stopRefusalKind int

const (
	// stopRefusalPermission: the kernel refused the signal (EPERM) — the
	// process belongs to another user.
	stopRefusalPermission stopRefusalKind = iota
	// stopRefusalSurvived: SIGTERM's wait and SIGKILL's wait both expired.
	stopRefusalSurvived
	// stopRefusalFailed: the signal itself failed for another reason, whose
	// complete text the refusal carries.
	stopRefusalFailed
)

// stopRefusal is one stop attempt's outcome when the process did not stop.
type stopRefusal struct {
	kind   stopRefusalKind
	reason string
}

// stopOneDetectedNodeProcess stops one running node process: SIGTERM, a
// bounded wait, then SIGKILL and a second bounded wait. A nil refusal means
// the process is gone — including the races where it exited just before a
// signal, which are still this start's to answer for. The returned error is
// only the context ending mid-stop; every failure to stop is a refusal,
// because the operator's question is whether this node may start.
func stopOneDetectedNodeProcess(
	ctx context.Context, holder nodeProcess, options Options,
) (*stopRefusal, error) {
	if err := options.resolvedSignalProcess()(holder.ProcessID, syscall.SIGTERM); err != nil {
		return signalFailureRefusal(err, ""), nil
	}
	exited, waitError := waitForProcessExit(ctx, holder.ProcessID, options.resolvedTermGraceSeconds(), options)
	if waitError != nil {
		return nil, interruptedStopError(holder, waitError)
	}
	if exited {
		return nil, nil
	}
	if err := options.resolvedSignalProcess()(holder.ProcessID, syscall.SIGKILL); err != nil {
		return signalFailureRefusal(err, fmt.Sprintf(
			"it survived SIGTERM for %.1f seconds and sending SIGKILL then failed", options.resolvedTermGraceSeconds())), nil
	}
	exited, waitError = waitForProcessExit(ctx, holder.ProcessID, options.resolvedKillGraceSeconds(), options)
	if waitError != nil {
		return nil, interruptedStopError(holder, waitError)
	}
	if exited {
		return nil, nil
	}
	return &stopRefusal{kind: stopRefusalSurvived}, nil
}

// signalFailureRefusal classifies one signal's failure: ESRCH means the
// process is already gone (the takeover's answer for it is success, not a
// refusal), EPERM means another user's process (the message that names the
// stop command), and anything else is carried whole.
func signalFailureRefusal(err error, prefix string) *stopRefusal {
	switch {
	case errors.Is(err, syscall.ESRCH):
		return nil
	case errors.Is(err, syscall.EPERM):
		return &stopRefusal{kind: stopRefusalPermission}
	default:
		reason := fmt.Sprintf("sending SIGTERM failed: %v", err)
		if prefix != "" {
			reason = fmt.Sprintf("%s: %v", prefix, err)
		}
		return &stopRefusal{kind: stopRefusalFailed, reason: reason}
	}
}

// interruptedStopError carries a wait's context failure with the pid it
// belonged to, so the operator reads which stop was interrupted and that
// this node did not start.
func interruptedStopError(holder nodeProcess, waitError error) error {
	return fmt.Errorf(
		"the takeover was interrupted while stopping the running inference node (PID %d): %w -- this node did not start",
		holder.ProcessID, waitError)
}

// waitForProcessExit polls until the process has actually finished or the
// deadline passes. The poll is the kernel's own existence probe (signal 0)
// through the same seam that delivered the stop, so a test's simulated
// kernel and the real one answer identically.
func waitForProcessExit(
	ctx context.Context, processID int, deadlineSeconds float64, options Options,
) (bool, error) {
	startedAt := time.Now()
	for {
		if !processStillPresent(options, processID) {
			return true, nil
		}
		if time.Since(startedAt).Seconds() >= deadlineSeconds {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(time.Duration(options.resolvedPollIntervalSeconds() * float64(time.Second))):
		}
	}
}

// processStillPresent probes one pid. A probe error other than ESRCH means
// the process exists (EPERM above all — it is there and not ours); no error
// means it is alive unless it is a zombie, which has exited and is only
// waiting to be reaped — its listeners and ports are already gone, so a
// zombie counts as stopped.
func processStillPresent(options Options, processID int) bool {
	if err := options.resolvedSignalProcess()(processID, 0); err != nil {
		return !errors.Is(err, syscall.ESRCH)
	}
	return processStateCharacter(options.resolvedProcRoot(), processID) != "Z"
}

// processStateCharacter reads the process's state character from the same
// tree the scan read. An unreadable entry is not state Z, so it counts as
// present: the signal probe said the process is there, and a file that
// cannot be read must not turn a live process into a stopped one.
func processStateCharacter(procRoot string, processID int) string {
	content, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(processID), "stat")) //nolint:gosec // a procfs path built from the injected root, a numeric pid, and the fixed file name "stat"; nothing operator-supplied reaches it
	if err != nil {
		return ""
	}
	return stateCharacterOfStatText(string(content))
}

// stateCharacterOfStatText reads the state character from one stat file's
// text — the field right after the comm field, located after its last ")",
// the way the stat parser locates every field after comm.
func stateCharacterOfStatText(statText string) string {
	closing := strings.LastIndex(statText, ")")
	if closing == -1 {
		return ""
	}
	fields := strings.Fields(statText[closing+1:])
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

// reScanAfterStop looks for a node process that came back after the stops.
// A systemd service with Restart=always revives its node within its restart
// delay, so when a stopped process was service-owned the scan is polled for
// a short bounded window rather than read once — a single immediate read
// could win the race against systemd and let this start collide with the
// revived node on the fixed ports after all. A development process has
// nothing that restarts it, so one read is the honest whole of the check.
func reScanAfterStop(
	ctx context.Context, options Options, stoppedServiceOwned bool,
) ([]nodeProcess, error) {
	scan, scanError := scanNodeProcesses(options.resolvedProcRoot(), options.resolvedSelfProcessID())
	if scanError != nil {
		return nil, fmt.Errorf(
			"this start could not re-check this machine for a running inference node after stopping it: %w", scanError)
	}
	if len(scan.Processes) > 0 || !stoppedServiceOwned {
		return scan.Processes, nil
	}
	startedAt := time.Now()
	for time.Since(startedAt).Seconds() < options.resolvedRevivalWaitSeconds() {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf(
				"the takeover was interrupted while checking whether the stopped inference node came back: %w -- this node did not start",
				ctx.Err())
		case <-time.After(time.Duration(options.resolvedPollIntervalSeconds() * float64(time.Second))):
		}
		scan, scanError = scanNodeProcesses(options.resolvedProcRoot(), options.resolvedSelfProcessID())
		if scanError != nil {
			return nil, fmt.Errorf(
				"this start could not re-check this machine for a running inference node after stopping it: %w", scanError)
		}
		if len(scan.Processes) > 0 {
			return scan.Processes, nil
		}
	}
	return nil, nil
}

// anyServiceOwned says whether any of the stopped holders was a systemd
// service, which is what decides whether the revival window is watched.
func anyServiceOwned(holders []nodeProcess) bool {
	for _, holder := range holders {
		if holder.SystemdUnit != "" {
			return true
		}
	}
	return false
}

// probeLoopbackEndpoint tries to bind one fixed loopback endpoint exactly
// the way this node's own listener will bind it, for just long enough to
// learn whether it is free, and closes immediately. A bind that fails with
// "address already in use" is the held-port answer; any other bind failure
// is an unexpected error and is returned with its complete reason rather
// than reported as a holder that was never identified.
func probeLoopbackEndpoint(endpoint LoopbackEndpoint) error {
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", fmt.Sprintf("%s:%d", endpoint.Host, endpoint.Port)) //nolint:gosec // the endpoint is the node's own configured loopback address, never operator input
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return errPortHeld
		}
		return fmt.Errorf(
			"this start could not check whether %s:%d is free to listen on: %w",
			endpoint.Host, endpoint.Port, err)
	}
	// The probe owns nothing: a close failure discards a listener that was
	// never used, and the endpoint's real bind is the caller's to fail at.
	_ = listener.Close()
	return nil
}

// socketState is what one check of the diagnostics socket found.
type socketState int

const (
	// socketAbsent: no file at the path (or no path to check).
	socketAbsent socketState = iota
	// socketServed: a process accepts connections on it.
	socketServed
	// socketStale: a socket file nothing accepts connections on, which a
	// node that stopped without closing its listener (a crash, SIGKILL)
	// leaves behind.
	socketStale
)

// diagnosticsSocketDialTimeout bounds the one connection attempt the check
// makes; a local socket answers at once or refuses at once.
const diagnosticsSocketDialTimeout = 2 * time.Second

// checkDiagnosticsSocket says whether a process serves the socket at path.
// A path that holds something other than a socket is refused with its
// next step: nothing this node owns is there, so nothing is removed.
func checkDiagnosticsSocket(ctx context.Context, path string) (socketState, error) {
	if path == "" {
		return socketAbsent, nil
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return socketAbsent, nil
	}
	if err != nil {
		return socketAbsent, fmt.Errorf("this start could not check the health and status socket %s: %w", path, err)
	}
	if info.Mode().Type() != fs.ModeSocket {
		return socketAbsent, fmt.Errorf(
			"this start found %s, where the inference node serves its health and status socket, but it is not a socket (%s); "+
				"this node did not start. Move or remove that file, then start this node again", path, info.Mode().Type())
	}
	conn, dialErr := (&net.Dialer{Timeout: diagnosticsSocketDialTimeout}).DialContext(ctx, "unix", path)
	if dialErr == nil {
		// The probe owns nothing: the connection only proved a listener.
		_ = conn.Close()
		return socketServed, nil
	}
	if errors.Is(dialErr, syscall.ECONNREFUSED) {
		return socketStale, nil
	}
	return socketAbsent, fmt.Errorf("this start could not check whether a process serves the health and status socket %s: %w", path, dialErr)
}

// socketServedRefusalMessage is the refusal for a diagnostics socket a
// process answers on: another inference node uses this data directory.
func socketServedRefusalMessage(path string, scanRan bool) string {
	holderDescription := "a process that the check for inference nodes did not find"
	if !scanRan {
		holderDescription = "a process this start cannot identify on this operating system"
	}
	return fmt.Sprintf(
		"Another inference node already serves its health and status endpoints on %s (%s): "+
			"it runs with this node's data directory, and one machine runs one inference node. "+
			"Stop it first, then start this node again; this start never stops a process it did not identify.",
		path, holderDescription)
}

// defaultRefusalMessage is the plain start's refusal: the holder named
// completely, why two nodes cannot share this machine, and the next step —
// which depends on who owns the holder. A systemd service is stopped by an
// administrator through systemd (killing the process alone would have
// systemd restart it); a development node is stopped through the dev
// session that supervises it.
func defaultRefusalMessage(holder nodeProcess) string {
	opening := fmt.Sprintf(
		"Another inference-node process is already running on this machine "+
			"(PID %d, user %s, started %s). "+
			"One machine runs one inference node: two would manage the same GPUs, containers and local endpoints.",
		holder.ProcessID, holder.UserName, startedAtText(holder.StartedAt))
	if holder.SystemdUnit != "" {
		return opening + fmt.Sprintf(
			" It runs as the %s systemd service under user %s. "+
				"Stop it as an administrator: sudo systemctl stop %s -- then start this node again.",
			holder.SystemdUnit, holder.UserName, holder.SystemdUnit)
	}
	return opening + " Stop it first -- for a development node, stop the dev session " +
		"(./dev/run-dev.sh --stop) -- or start with --replace-running to replace a node process you may stop."
}

// takeoverPermissionRefusalMessage is the EPERM refusal: this process may
// not stop another user's process, and a systemd service would restart its
// node anyway. The message names the service's own stop command, because
// that is the one action that actually clears the machine.
func takeoverPermissionRefusalMessage(holder nodeProcess) string {
	if holder.SystemdUnit != "" {
		return fmt.Sprintf(
			"The takeover could not stop the running inference node (PID %d, user %s): "+
				"this process may not stop another user's process, and a systemd service "+
				"restarts its node anyway. Stop the service as an administrator: "+
				"sudo systemctl stop %s -- then start with --replace-running again.",
			holder.ProcessID, holder.UserName, holder.SystemdUnit)
	}
	return fmt.Sprintf(
		"The takeover could not stop the running inference node (PID %d, user %s): "+
			"this process may not stop another user's process. "+
			"Stop it as that user or as an administrator -- then start with --replace-running again.",
		holder.ProcessID, holder.UserName)
}

// takeoverRevivalRefusalMessage is the revival refusal: the stop worked and
// something brought the node straight back. A systemd service with
// Restart=always is the one starter that does this on its own; anything
// else is named for what it is, and the operator stops the starter.
func takeoverRevivalRefusalMessage(revived nodeProcess) string {
	if revived.SystemdUnit != "" {
		return fmt.Sprintf(
			"The running inference node was stopped but came back (PID %d): "+
				"the %s systemd service owns it and restarts it. "+
				"Stop the service as an administrator: sudo systemctl stop %s -- then start with --replace-running again.",
			revived.ProcessID, revived.SystemdUnit, revived.SystemdUnit)
	}
	return fmt.Sprintf(
		"The running inference node was stopped but came back (PID %d): "+
			"something on this machine started it again. "+
			"Stop whatever starts it -- then start with --replace-running again.",
		revived.ProcessID)
}

// takeoverSurvivedRefusalMessage is the wedge refusal: SIGTERM's whole wait
// and SIGKILL's whole wait expired and the process is still there. A
// process that survives SIGKILL is stuck in the kernel — usually
// uninterruptible I/O — and no start can proceed past it.
func takeoverSurvivedRefusalMessage(holder nodeProcess, termGrace, killGrace float64) string {
	return fmt.Sprintf(
		"The takeover could not stop the running inference node (PID %d, user %s): "+
			"it did not exit within %.1f seconds of SIGTERM followed by %.1f seconds of SIGKILL. "+
			"A process that survives SIGKILL is wedged in the kernel (usually uninterruptible I/O); "+
			"see /proc/%d/stack. Stop it as an administrator, then start with --replace-running again.",
		holder.ProcessID, holder.UserName, termGrace, killGrace, holder.ProcessID)
}

// takeoverStopFailedMessage is the refusal for a signal failure that is
// neither permission nor the process being gone: the signal's own complete
// reason, carried whole.
func takeoverStopFailedMessage(holder nodeProcess, reason string) string {
	return fmt.Sprintf(
		"The takeover could not stop the running inference node (PID %d, user %s): %s. "+
			"Stop it by hand, then start with --replace-running again.",
		holder.ProcessID, holder.UserName, reason)
}

// takeoverUnsupportedMessage is the stub platforms' takeover refusal: the
// flag asks for a stop this operating system cannot find the process for,
// and pretending otherwise would kill nothing and name no one.
func takeoverUnsupportedMessage(reason string) string {
	return fmt.Sprintf(
		"Starting with --replace-running is not supported on this operating system: %s "+
			"Stop the running inference node by hand, then start this node again.",
		reason)
}

// portHeldRefusalMessage is the unidentified-holder refusal: the endpoint,
// the refusal to kill what was not identified, and the command that finds
// the holder. On a platform whose scan ran, "not an inference node" is a
// checked fact; on one whose scan cannot run, the holder is honestly
// unnamed rather than declared not to be a node.
func portHeldRefusalMessage(endpoint LoopbackEndpoint, scanRan bool) string {
	holderDescription := "a process that is not an inference node"
	if !scanRan {
		holderDescription = "a process this start cannot identify on this operating system"
	}
	return fmt.Sprintf(
		"The port %s:%d is held by %s; refusing to stop an unidentified process. "+
			"Find it with: %s",
		endpoint.Host, endpoint.Port, holderDescription, portHolderFinderCommand(endpoint.Port))
}

// startedAtText renders when a holder started, the way the node's process
// evidence renders process start times — one spelling for one fact.
func startedAtText(startedAt *time.Time) string {
	if startedAt == nil {
		return "at an unknown time"
	}
	return startedAt.UTC().Format(processStartedAtFormat)
}

// The resolved option accessors: one place each for "zero means the
// default", so the defaults above stay the only place the numbers live.

func (options Options) resolvedProcRoot() string {
	if options.ProcRoot == "" {
		return defaultProcRoot
	}
	return options.ProcRoot
}

func (options Options) resolvedSelfProcessID() int {
	if options.SelfProcessID == 0 {
		return os.Getpid()
	}
	return options.SelfProcessID
}

func (options Options) resolvedSignalProcess() func(processID int, signal syscall.Signal) error {
	if options.SignalProcess == nil {
		return defaultSignalProcess
	}
	return options.SignalProcess
}

func (options Options) resolvedTermGraceSeconds() float64 {
	if options.TermGraceSeconds <= 0 {
		return defaultTermGraceSeconds
	}
	return options.TermGraceSeconds
}

func (options Options) resolvedKillGraceSeconds() float64 {
	if options.KillGraceSeconds <= 0 {
		return defaultKillGraceSeconds
	}
	return options.KillGraceSeconds
}

func (options Options) resolvedPollIntervalSeconds() float64 {
	if options.PollIntervalSeconds <= 0 {
		return defaultPollIntervalSecs
	}
	return options.PollIntervalSeconds
}

func (options Options) resolvedRevivalWaitSeconds() float64 {
	if options.RevivalWaitSeconds <= 0 {
		return defaultRevivalWaitSecs
	}
	return options.RevivalWaitSeconds
}

func (options Options) resolvedLogger() *slog.Logger {
	if options.Logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return options.Logger
}

// RunningNode reports whether an inference-node process other than this
// one is running on this machine — for the local commands that change the
// node's own state and must not race its service. On a platform without
// the process scan, a served diagnostics socket or a held loopback
// endpoint stands in for the answer. The description names the process
// when one was found (empty otherwise). It changes nothing: a stale socket
// is the next start's to remove.
func RunningNode(options Options) (bool, string, error) {
	scan, scanError := scanNodeProcesses(options.resolvedProcRoot(), options.resolvedSelfProcessID())
	if scanError != nil {
		return false, "", fmt.Errorf("could not check this machine for a running inference node: %w", scanError)
	}
	if scan.Supported {
		if len(scan.Processes) == 0 {
			return false, "", nil
		}
		holder := scan.Processes[0]
		description := fmt.Sprintf("PID %d, user %s, started %s", holder.ProcessID, holder.UserName, startedAtText(holder.StartedAt))
		if holder.SystemdUnit != "" {
			description += fmt.Sprintf(", the %s systemd service", holder.SystemdUnit)
		}
		return true, description, nil
	}
	socket, socketError := checkDiagnosticsSocket(context.Background(), options.DiagnosticsSocket)
	if socketError != nil {
		return false, "", socketError
	}
	if socket == socketServed {
		return true, "a process serving " + options.DiagnosticsSocket, nil
	}
	for _, endpoint := range options.Endpoints {
		probeError := probeLoopbackEndpoint(endpoint)
		if errors.Is(probeError, errPortHeld) {
			return true, fmt.Sprintf("a process listening on %s:%d", endpoint.Host, endpoint.Port), nil
		}
		if probeError != nil {
			return false, "", probeError
		}
	}
	return false, "", nil
}
