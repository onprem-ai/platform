// Stage 2's parent side and child entry.
//
// The launcher runs one collector child to completion and never raises into
// its caller: the caller is the seed, which is itself running because
// something already failed, and a second exception from here would replace
// the failure an operator has to read. Every failure the child can have — a
// crash, a hang past its 60-second budget, a start that never happened — is
// answered by marking the row PARTIAL with the complete reason and resending
// it (send 3 of up to 4 on the failing path), so the seed stays downloadable
// and the control plane is never left on PENDING with nothing to explain it.
//
// The child is a re-exec of this binary under a hidden subcommand
// (`onprem-ai-node error-reports collect <id>`), placed beside the
// operator-facing error-reports commands but not advertised in help or docs:
// it is internal machinery the seed starts, not an operator capability. A
// child crash cannot touch the lifecycle manager's event loop, memory or
// SQLite connections; a bug in a Docker call cannot stall a reconciliation
// loop; the GPU sampling's cgo faults die in the child and become a PARTIAL
// row, which is exactly the designed outcome.

package errorreports

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// launcherStore is the row seam the launcher's PARTIAL marking needs:
// the row read, the package-state update, and the identity read that stamps
// this node's id onto the resend — the same stand-in for the outbox id that
// the eviction and sweep seams document.
// Satisfied by *state.errorReportStore unchanged.
type launcherStore interface {
	GetErrorReport(ctx context.Context, errorReportID string) (*LocalRecord, error)
	UpdateErrorReportPackage(
		ctx context.Context,
		errorReportID string,
		packageState PackageState,
		packageStateReason string,
		packageSizeBytes int64,
		packageFiles []PackageFile,
	) (*LocalRecord, error)
	LoadInferenceNodeID(ctx context.Context) (string, error)
}

// LauncherDependencies is everything the launcher runs its child against.
type LauncherDependencies struct {
	// DataDirectory and DatabasePath are stamped into the child's
	// environment; the child loads its config from them.
	DataDirectory string
	DatabasePath  string
	// Store marks the row PARTIAL when the child failed.
	Store launcherStore
	// Outbox resends the PARTIAL report; nil means no resend.
	Outbox Outbox
	// Command overrides the child command entirely, the error report id
	// included — the launcher tests' route to a scripted child. Nil means
	// the default: a re-exec of this binary under the hidden subcommand.
	Command []string
	// Timeout bounds the child; zero means collectorTimeout.
	Timeout time.Duration
	// Executable resolves the binary the default command re-execs; nil means
	// os.Executable.
	Executable func() (string, error)
	// Log is where the launcher's own failures are logged; nil means the
	// process's default logger.
	Log *slog.Logger
}

// Launcher starts collector children, at most collectorConcurrency at once,
// and records what became of each one. Constructed once per writer and bound
// as its collectorLauncher — the one place a collector can be started
// (BuildErrorReportWriter is that place in the composition root).
type Launcher struct {
	deps LauncherDependencies
	log  *slog.Logger
	// slots bounds how many collector children run at once: a buffered
	// channel of capacity collectorConcurrency, one channel owned by this
	// launcher, which is the same limit with no per-key map to keep. There
	// is deliberately no per-id guard: the channel
	// bounds concurrency and the writer's coalescing map prevents duplicate
	// collectors for repeat failures.
	slots chan struct{}
}

// NewLauncher builds the launcher over its dependencies, owning the
// collector concurrency slots for the rest of the process.
func NewLauncher(deps LauncherDependencies) *Launcher {
	log := deps.Log
	if log == nil {
		log = slog.Default()
	}
	return &Launcher{
		deps:  deps,
		log:   log,
		slots: make(chan struct{}, collectorConcurrency),
	}
}

// Launch runs one collector child to completion. Never returns an error to
// the writer: the launcher itself handles every failure by marking the row
// PARTIAL, and the only error it hands back is a cancelled context —
// shutdown, which the writer's guard passes through unreported like every
// other cancellation.
//
// The child's stdout and stderr are drained with bounded tails — never with a
// whole-stream read: a child that writes without bound must not grow this
// process's memory, which is the one thing running the collector in its own
// process is meant to prevent. On the child's 60-second budget expiring it is
// killed and reaped (a child that exited between the timeout and the kill is
// logged, not an error), and the readers get readerDrainTimeout to finish
// what is buffered before they are stopped.
func (l *Launcher) Launch(ctx context.Context, errorReportID string) error {
	timeout := l.deps.Timeout
	if timeout <= 0 {
		timeout = collectorTimeout
	}
	childCommand, commandErr := l.childCommand(errorReportID)
	if commandErr != nil {
		// A start failure of exactly this shape: no command could even be
		// built to re-exec, and the row must still say why nothing was added
		// to its package. markPartial logs any marking failure in full
		// itself; its only non-nil return is context cancellation.
		_ = l.markPartial(ctx, errorReportID, redaction.RedactSensitiveText(
			fmt.Sprintf(
				"The error report collector could not be started (%T): %v. No command "+
					"could be built to start it.",
				commandErr, commandErr,
			),
			redaction.DefaultTextLimit,
		))
		return nil
	}
	// The slot is taken before the child is started, and held until the child
	// has been reaped and its pipes drained; the PARTIAL marking for a child
	// that ran happens after the slot is back, so a queue of waiting
	// launchers is never blocked on a store write.
	select {
	case l.slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	acquired := true
	release := func() {
		if acquired {
			<-l.slots
			acquired = false
		}
	}
	defer release()

	// The child deliberately outlives this context (the shutdown rule the
	// select below documents): CommandContext would kill it on cancel.
	command := exec.Command(childCommand[0], childCommand[1:]...) //nolint:gosec,noctx // fixed re-exec of this binary; the child must survive this ctx's cancellation
	// os.Pipe rather than exec.Cmd's own pipes: this process owns the read
	// ends, so the buffered output survives the child's exit and is closed
	// only once the readers are done or their drain window elapsed. Wait
	// would close the cmd's own pipes the moment the process exits, taking
	// what the child had already written with them.
	stdoutReader, stdoutWriter, err := os.Pipe()
	if err != nil {
		// markPartial logs any marking failure in full itself; its only
		// non-nil return is context cancellation.
		_ = l.markPartial(ctx, errorReportID, startFailure(childCommand, err))
		return nil
	}
	stderrReader, stderrWriter, err := os.Pipe()
	if err != nil {
		_ = stdoutWriter.Close()
		_ = stdoutReader.Close()
		// markPartial logs any marking failure in full itself; its only
		// non-nil return is context cancellation.
		_ = l.markPartial(ctx, errorReportID, startFailure(childCommand, err))
		return nil
	}
	command.Stdout = stdoutWriter
	command.Stderr = stderrWriter
	command.Env = append(os.Environ(),
		"INFERENCE_NODE_DATA_DIRECTORY="+l.deps.DataDirectory,
		"INFERENCE_NODE_DATABASE_PATH="+l.deps.DatabasePath,
	)
	if err := command.Start(); err != nil {
		_ = stdoutWriter.Close()
		_ = stderrWriter.Close()
		_ = stdoutReader.Close()
		_ = stderrReader.Close()
		// markPartial logs any marking failure in full itself; its only
		// non-nil return is context cancellation.
		_ = l.markPartial(ctx, errorReportID, startFailure(childCommand, err))
		return nil
	}
	// The writers belong to the child now; this process holds the read ends.
	_ = stdoutWriter.Close()
	_ = stderrWriter.Close()
	stdoutTail := &byteTail{limit: capturedStderrLimitBytes}
	stderrTail := &byteTail{limit: capturedStderrLimitBytes}
	stdoutDone := make(chan struct{})
	stderrDone := make(chan struct{})
	go stdoutTail.readFrom(stdoutReader, func() { close(stdoutDone) })
	go stderrTail.readFrom(stderrReader, func() { close(stderrDone) })
	waitDone := make(chan error, 1)
	go func() { waitDone <- command.Wait() }()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	timedOut := false
	var waitErr error
	select {
	case waitErr = <-waitDone:
	case <-ctx.Done():
		// A cancelled context is shutdown. The child is left running — it is
		// its own process and finishes its package whether or not this one is
		// still here to watch, the same rule the writer's Drain documents —
		// and the readers are stopped so this launch lets go.
		stopPipeReaders([]chan struct{}{stdoutDone, stderrDone}, stdoutReader, stderrReader)
		release()
		return ctx.Err()
	case <-timer.C:
		// The timer fired: kill the child and take its real outcome. A
		// child that exited in the window between the timer and the kill
		// completed on its own -- its AVAILABLE state and complete file
		// list were already written and sent, and overwriting them with a
		// false "was killed" PARTIAL reason once lied to the operator
		// about a collection that had succeeded.
		exitedByItself, killWaitErr := killAndWait(l.log, command, waitDone,
			fmt.Sprintf("error report collector for %s", errorReportID))
		waitErr = killWaitErr
		timedOut = !exitedByItself
	}
	// Always, whether the readers have finished or not: their pipes reach EOF
	// the moment the child exits unless a grandchild inherited them, and that
	// must not hold this launch open for ever.
	stopPipeReaders([]chan struct{}{stdoutDone, stderrDone}, stdoutReader, stderrReader)
	release()
	if timedOut {
		return l.markPartial(ctx, errorReportID, fmt.Sprintf(
			"The error report collector did not finish within %s seconds and was "+
				"killed. The error report package holds the seed files only. Its last "+
				"output was: %s",
			durationSecondsString(timeout), capturedOutput(stderrTail, stdoutTail),
		))
	}
	if waitErr == nil {
		// Exit 0: done, nothing is written.
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		return l.markPartial(ctx, errorReportID, fmt.Sprintf(
			"The error report collector ended with exit status %d. Its last output "+
				"was: %s",
			childExitStatus(exitErr), capturedOutput(stderrTail, stdoutTail),
		))
	}
	// The child could not even be reaped; the reason is its own words, never
	// reduced to a class name.
	return l.markPartial(ctx, errorReportID, redaction.RedactSensitiveText(
		fmt.Sprintf(
			"The error report collector could not be waited for (%T): %v. Its last "+
				"output was: %s",
			waitErr, waitErr, capturedOutput(stderrTail, stdoutTail),
		),
		redaction.DefaultTextLimit,
	))
}

// childCommand is the command the launcher runs: the caller's override, or a
// re-exec of this binary under the hidden subcommand, exactly the shape the
// cmd wiring registers.
func (l *Launcher) childCommand(errorReportID string) ([]string, error) {
	if len(l.deps.Command) > 0 {
		return append([]string(nil), l.deps.Command...), nil
	}
	executable := l.deps.Executable
	if executable == nil {
		executable = os.Executable
	}
	binary, err := executable()
	if err != nil {
		return nil, fmt.Errorf(
			"could not resolve this binary to re-exec as the error report collector: %w",
			err,
		)
	}
	return []string{binary, "error-reports", "collect", errorReportID}, nil
}

// startFailure is the redacted reason for a child that could not be started:
// the command and the operating system's words about it both end up on the
// control plane's row.
func startFailure(command []string, err error) string {
	return redaction.RedactSensitiveText(
		fmt.Sprintf(
			"The error report collector could not be started (%T): %v. The command was %s",
			err, err, strings.Join(command, " "),
		),
		redaction.DefaultTextLimit,
	)
}

// markPartial records PARTIAL with the complete reason and resends the error
// report. A row that does not exist is logged, and a
// store failure here is the last guard on the failing path: both reasons are
// logged — the one that could not be recorded and the one that stopped it
// being recorded — never raised into the seed.
func (l *Launcher) markPartial(ctx context.Context, errorReportID, reason string) error {
	l.log.Error(fmt.Sprintf("Error report %s is PARTIAL: %s", errorReportID, reason))
	markingErr := func() error {
		if l.deps.Store == nil {
			return seamFailure("error report store")
		}
		row, err := l.deps.Store.GetErrorReport(ctx, errorReportID)
		if err != nil {
			return err
		}
		if row == nil {
			l.log.Error(fmt.Sprintf(
				"Error report %s has no row on this inference node, so its PARTIAL state "+
					"could not be recorded: %s",
				errorReportID, reason,
			))
			return nil
		}
		var inferenceNodeID string
		if l.deps.Outbox != nil {
			inferenceNodeID, err = l.deps.Store.LoadInferenceNodeID(ctx)
			if err != nil {
				return err
			}
		}
		updated, err := l.deps.Store.UpdateErrorReportPackage(
			ctx, errorReportID, PackageStatePartial, reason,
			row.Report.PackageSizeBytes, row.Report.PackageFiles,
		)
		if err != nil {
			return err
		}
		if l.deps.Outbox != nil && updated != nil {
			report := updated.Report
			report.InferenceNodeID = inferenceNodeID
			if _, err := AppendErrorReportEvent(ctx, l.deps.Outbox, report, 0); err != nil {
				return err
			}
		}
		return nil
	}()
	if markingErr == nil {
		return nil
	}
	if errors.Is(markingErr, context.Canceled) {
		return markingErr
	}
	l.log.Error(fmt.Sprintf(
		"Error report %s could not be marked PARTIAL on this inference node (%T): %v. "+
			"The reason that could not be recorded was: %s",
		errorReportID, markingErr, markingErr, reason,
	))
	return nil
}

// capturedOutput is the child's last output, decoded, redacted and bounded.
// Standard error first, standard output when it is
// empty: a child that dies before its logging is configured — a start that
// cannot fit under the memory bound, a runtime that cannot start — may
// have said the only useful thing on the other stream, and "its last output
// was: " followed by nothing is not a reason.
func capturedOutput(stderrTail, stdoutTail *byteTail) string {
	if captured := stderrTail.decoded(); captured != "" {
		return captured
	}
	if captured := stdoutTail.decoded(); captured != "" {
		return captured +
			" (this is the collector's standard output; it wrote nothing to standard error)"
	}
	return "nothing at all; the collector wrote to neither standard error nor standard output"
}

// childExitStatus is the child's exit status. Go's ExitCode reports -1 for a
// process terminated by a signal
// rather than the signal's negative number; a child this launcher kills on
// its own timeout takes the timeout path above, so -1 here names a child
// something else killed, and the captured output says what that was.
func childExitStatus(err *exec.ExitError) int {
	return err.ExitCode()
}

// durationSecondsString renders a duration the way the PARTIAL reason spells
// its timeout seconds: an integer count when it is whole ("60 seconds"), a
// decimal otherwise ("0.5 seconds").
func durationSecondsString(duration time.Duration) string {
	if duration.Truncate(time.Second) == duration {
		return strconv.Itoa(int(duration / time.Second))
	}
	return strconv.FormatFloat(duration.Seconds(), 'g', -1, 64)
}

// CollectorChildDependencies is everything the collector child needs that it
// cannot construct from the inherited environment itself. The child loads its
// own config, resolves its own Docker socket and bounds its own memory; the
// composition root opens the durable state (this package cannot name
// *state.errorReportStore, because internal/state imports this package for the row
// models), builds the outbox over it, and provides the hardware registry the
// node's own telemetry loop already uses.
type CollectorChildDependencies struct {
	// OpenStore opens the database the child inherited. Read, never
	// Initialize: this process observes a node that has already failed, and
	// running the schema script and the identity upsert from here would let a
	// collector mutate the state it was started to record, or mint an
	// identity on an empty database. Bound by the cmd wiring to state.Open
	// wrapped in the snapshot adapter CollectorStore's doc comment spells.
	OpenStore func(databasePath string) (CollectorStore, error)
	// NewOutbox builds the collector's own outbox over the same database —
	// this process resends the completed report itself. It receives the
	// store OpenStore returned and the inference node id the child read from
	// it; the wiring builds it over the *state.errorReportStore its adapter wrapped.
	NewOutbox func(store CollectorStore, inferenceNodeID string) (Outbox, error)
	// NewHardwareRegistry builds the registry gpus.json samples once. Bound
	// to the composition root's registry — the same providers and identity
	// resolver the node's own hardware loop uses.
	NewHardwareRegistry func() HardwareRegistry
	// DockerClient replaces the socket-resolving default; a test uses it to
	// inject a fake daemon or a refusal.
	DockerClient func(ctx context.Context) (dockerEvidenceClient, error)
	// Log is where the child's own failures are logged; nil means the
	// process's default logger (standard error, which the parent captures).
	Log *slog.Logger
}

// childStderr is where the child's usage errors go; a seam so a test can read
// them back.
var childStderr io.Writer = os.Stderr

// RunCollectorChild is the collector child's main: the callable entry the cmd
// wiring registers under the hidden `onprem-ai-node error-reports collect` subcommand —
// `RunCollectorChild(args, deps)` where args is everything after the
// "collect" word. The exit codes are the parent–child contract: 0 collected,
// 2 usage, 1 the collection itself failed (the parent turns that into a
// PARTIAL row carrying this process's standard error).
//
// The child's first action bounds its own memory (see boundChildAddressSpace);
// everything after it — the argument check, the config load, the store, the
// collection — runs under that bound.
func RunCollectorChild(argv []string, deps CollectorChildDependencies) int {
	boundChildAddressSpace()
	if len(argv) != 1 {
		// The child exits with a usage error regardless; stderr is best-effort.
		_, _ = fmt.Fprintf(childStderr,
			"usage: onprem-ai-node error-reports collect <error_report_id>\n"+
				"the collect command takes exactly one error report id; %d arguments "+
				"were given\n",
			len(argv),
		)
		return 2
	}
	errorReportID := argv[0]
	if _, err := uuid.Parse(errorReportID); err != nil {
		// The child exits with a usage error regardless; stderr is best-effort.
		_, _ = fmt.Fprintf(childStderr, "error_report_id %q is not a UUID: %v\n", errorReportID, err)
		return 2
	}
	log := deps.Log
	if log == nil {
		log = slog.Default()
	}
	settings, err := config.Load(os.Getenv)
	if err != nil {
		log.Error(fmt.Sprintf(
			"The error report collector could not load its configuration from the "+
				"inherited environment (%T): %v",
			err, err,
		))
		return 1
	}
	if deps.OpenStore == nil {
		log.Error(seamFailure("collector store opener").Error())
		return 1
	}
	store, err := deps.OpenStore(settings.InferenceNodeDatabasePath)
	if err != nil {
		log.Error(fmt.Sprintf(
			"The error report collector could not open the inference node database at "+
				"%s (%T): %v",
			settings.InferenceNodeDatabasePath, err, err,
		))
		return 1
	}
	ctx := context.Background()
	inferenceNodeID, err := store.LoadInferenceNodeID(ctx)
	if err != nil {
		log.Error(fmt.Sprintf(
			"The error report collector could not read this inference node's identity "+
				"from %s (%T): %v",
			settings.InferenceNodeDatabasePath, err, err,
		))
		return 1
	}
	if inferenceNodeID == "" {
		log.Error(fmt.Sprintf(
			"This inference node has no identity row in %s, so the error report "+
				"collector cannot say which node the completed package belongs to",
			settings.InferenceNodeDatabasePath,
		))
		return 1
	}
	dockerClient := deps.DockerClient
	if dockerClient == nil {
		dockerClient = func(ctx context.Context) (dockerEvidenceClient, error) {
			// No socket is evidence-missing, not collection-failed: the
			// collector's guarded note path says exactly what is absent.
			socketPath := containers.ResolveSocket(os.Getenv)
			if socketPath == "" {
				return nil, fmt.Errorf( //nolint:staticcheck // deliberately capitalized operator-facing wording, carried into the collection notes
					"No Docker socket could be resolved on this inference node, so the " +
						"error report package has no container evidence",
				)
			}
			return containers.Dial(
				socketPath, time.Duration(settings.DockerProbeTimeoutSeconds*float64(time.Second)),
			)
		}
	}
	var outbox Outbox
	if deps.NewOutbox != nil {
		outbox, err = deps.NewOutbox(store, inferenceNodeID)
		if err != nil {
			log.Error(fmt.Sprintf(
				"The error report collector could not open its event outbox over %s "+
					"(%T): %v",
				settings.InferenceNodeDatabasePath, err, err,
			))
			return 1
		}
	}
	if err := collectErrorReportPackage(ctx, collectorDependencies{
		errorReportStore: store,
		Outbox:           outbox,
		InferenceNodeID:  inferenceNodeID,
		DataDirectory:    settings.InferenceNodeDataDirectory,
		DockerClient:     dockerClient,
		HardwareRegistry: deps.NewHardwareRegistry,
		Log:              log,
	}, errorReportID); err != nil {
		log.Error(fmt.Sprintf(
			"The error report collector could not complete the package of error report "+
				"%s (%T): %v",
			errorReportID, err, err,
		))
		return 1
	}
	return 0
}

// boundChildAddressSpace is the collector child's memory bound, applied as
// its first action.
//
// The bound is debug.SetMemoryLimit(collectorAddressSpaceLimitBytes): a soft
// bound on the Go heap, the same 512 MiB the collector's own bounds spell,
// applied on every platform. A hard address-space limit is unusable in Go,
// measured on this platform: a Go binary reserves ~1.2 GB of virtual address
// space before main runs, so an RLIMIT_AS of 512 MiB kills every collector
// child at birth (fatal error: runtime: out of memory on a 16 MiB
// allocation) and every package would be permanently PARTIAL. The design
// intent is preserved: a collector that tries to read a 10 GiB container log
// dies instead of taking the machine with it, the 60-second kill takes the
// child, and the parent records the PARTIAL row — the designed outcome.
//
// It is a variable so a test can observe the bound it would apply.
var boundChildAddressSpace = func() {
	debug.SetMemoryLimit(collectorAddressSpaceLimitBytes)
}

// byteTail reads one pipe to EOF, keeping only its last limit bytes.
// Chunk reads, never a whole-stream read: the buffers
// belong to the caller's frame, so the tail survives a cancellation, and a
// child that writes without bound must not grow this process's memory.
type byteTail struct {
	mu    sync.Mutex
	limit int
	tail  []byte
}

func (t *byteTail) readFrom(reader io.Reader, done func()) {
	defer done()
	chunk := make([]byte, pipeReadChunkBytes)
	for {
		read, err := reader.Read(chunk)
		if read > 0 {
			t.mu.Lock()
			t.tail = append(t.tail, chunk[:read]...)
			if len(t.tail) > t.limit {
				t.tail = t.tail[len(t.tail)-t.limit:]
			}
			t.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

// decoded is the tail as redacted text: invalid UTF-8 is replaced rather than
// dropped, and the redaction is bounded by the same cap the tail is.
func (t *byteTail) decoded() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return redaction.RedactSensitiveText(
		strings.ToValidUTF8(string(t.tail), "\ufffd"), capturedStderrLimitBytes,
	)
}

// stopPipeReaders lets the readers finish what is already buffered, then
// forces what is left closed: a grandchild that
// inherited the pipe must not hold the caller open for ever.
func stopPipeReaders(dones []chan struct{}, readers ...io.ReadCloser) {
	deadline := time.NewTimer(readerDrainTimeout)
	defer deadline.Stop()
	remaining := dones
	for len(remaining) > 0 {
		select {
		case <-remaining[0]:
			remaining = remaining[1:]
		case <-deadline.C:
			for _, reader := range readers {
				_ = reader.Close()
			}
			for _, done := range remaining {
				<-done
			}
			return
		}
	}
}

// killAndWait kills the child and reaps it. A child
// that already exited when the kill arrived reports exitedByItself with
// its own wait result, so a caller that timed out can tell a collection
// that completed in the window between its timer and this kill from one
// the kill actually ended; any other kill failure is logged in full
// before the reap.
func killAndWait(
	log *slog.Logger, command *exec.Cmd, waitDone <-chan error, description string,
) (exitedByItself bool, err error) {
	if err := command.Process.Kill(); err != nil {
		if errors.Is(err, os.ErrProcessDone) {
			log.Info(fmt.Sprintf("The %s exited between its timeout and the kill", description))
			exitedByItself = true
		} else {
			log.Error(fmt.Sprintf(
				"Could not kill the %s (%T): %v", description, err, err,
			))
		}
	}
	return exitedByItself, <-waitDone
}
