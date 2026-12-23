// The direct-process executor: launches one inference engine as a managed
// child process, probes its health, observes its state, and terminates it
// cleanly.

package engines

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines/discovery"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/processgroup"
)

// ExecutorConfig carries the executor's tunables.
type ExecutorConfig struct {
	StopTimeoutSeconds  float64 // SIGTERM → SIGKILL escalation
	StartupGraceSeconds float64 // how long before an exit counts as a crash
	OutputLimitBytes    int     // the bound on the stderr the exit diagnostics report
	// ModelPrepareTimeoutSeconds bounds how long a delegated host runtime
	// (Ollama) may take to open its port before the model is registered.
	ModelPrepareTimeoutSeconds float64
}

// DefaultExecutorConfig is the tunables set the replica loop launches every
// engine with.
func DefaultExecutorConfig() ExecutorConfig {
	return ExecutorConfig{
		StopTimeoutSeconds:         10.0,
		StartupGraceSeconds:        0.25,
		OutputLimitBytes:           32 * 1024,
		ModelPrepareTimeoutSeconds: 30.0,
	}
}

// Executor owns one engine process for one replica.
type Executor struct {
	config   ExecutorConfig
	provider EngineProvider
	logger   *slog.Logger
	client   *http.Client

	mu      sync.Mutex
	process *exec.Cmd
	// stderrTail is the launched engine's last standard error, up to the
	// output limit: what the exit diagnostics report. nil for an adopted
	// process, which this process holds no pipe to.
	stderrTail *boundedTail
	// output is the launched engine's standard output and standard error as
	// lines, for followers; nil for an adopted process (ErrOutputNotCaptured).
	output      *OutputCapture
	running     bool
	exitCode    *int
	commandLine []string
	// startTicks is the engine process's start identity (Linux /proc
	// field 22): a pid alone names whichever process the kernel most
	// recently handed that number, and a reused pid once let Stop signal
	// an unrelated process group. Zero means the identity could not be
	// read (existence-only).
	startTicks int64
}

// NewExecutor creates the executor for one engine provider.
func NewExecutor(config ExecutorConfig, provider EngineProvider, logger *slog.Logger) *Executor {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Executor{
		config:   config,
		provider: provider,
		logger:   logger,
		client:   &http.Client{Timeout: 5 * time.Second},
	}
}

// Launch starts the engine with the spec's arguments, the node's assigned
// port, the model weight path, and the GPU visibility environment. The
// process outlives the launch call: its standard output and standard error
// are read in goroutines into the output capture (FollowOutput), and the
// standard error's tail is kept for the exit diagnostics (Stderr).
//
// The spawn and the state it writes run under the executor's mutex; the
// model preparation a delegated host runtime needs afterwards runs under
// none, because it waits on the engine's port for up to the
// model-prepare timeout and stops the engine when it fails — Stop takes
// this same mutex, and the wait must not hold it.
func (e *Executor) Launch(
	ctx context.Context,
	specArgs []string,
	port uint32,
	modelWeightPath string,
	environment map[string]string,
	gpuUUIDs []string,
) error {
	if err := e.spawnEngine(ctx, specArgs, port, modelWeightPath, environment, gpuUUIDs); err != nil {
		return err
	}
	// A delegated host runtime (Ollama) serves nothing until a model is
	// registered through its local API: wait for the port to answer, then
	// register the node's mapped weight directory. A failure here fails the
	// launch with the engine's complete reason, leaving the process stopped.
	if preparer, ok := e.provider.(modelPreparer); ok {
		if !waitForPort(ctx, "127.0.0.1", port, e.config.ModelPrepareTimeoutSeconds) {
			e.stopAfterFailedLaunch(ctx)
			return fmt.Errorf("the engine did not listen on 127.0.0.1:%d within %.0f seconds of starting", port, e.config.ModelPrepareTimeoutSeconds)
		}
		if err := preparer.PrepareModel(ctx, "127.0.0.1", port, modelWeightPath); err != nil {
			e.stopAfterFailedLaunch(ctx)
			return err
		}
	}
	return nil
}

// spawnEngine discovers the engine's command, builds the process, spawns it
// in its own group, records its start identity, and starts its output
// readers and its exit waiter — all under the executor's mutex, because
// the running check and the state writes are one critical section.
func (e *Executor) spawnEngine(
	ctx context.Context,
	specArgs []string,
	port uint32,
	modelWeightPath string,
	environment map[string]string,
	gpuUUIDs []string,
) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running {
		return fmt.Errorf("the executor already has a running process")
	}

	discovered, err := e.provider.Discover(ctx)
	if err != nil {
		// The discovery's evidence rides the refusal: the probes the
		// adapter ran and their answers reach the failure surface with the
		// refusal itself, instead of being dropped with the discovery
		// answer here — the answer a caller keeps is the error alone.
		return &discovery.RefusedError{Refusal: err, Evidence: discovered.ProbeEvidence}
	}
	command, engineVersion := discovered.Command, discovered.Version
	fullArgs := e.provider.BuildLaunchArguments(specArgs, port, modelWeightPath, engineVersion)

	// Launch in a new process group: the engine survives the lifecycle
	// manager's death (orphan adoption re-attaches on restart). Stop is
	// explicit (SIGTERM to the group, then SIGKILL), never implicit.
	// The engine process deliberately outlives the launch call: a reconcile
	// pass's context ends while the engine keeps serving, so the child's
	// lifetime is not bound to that context — its termination is Stop's
	// process-group SIGTERM→SIGKILL escalation, not a context cancellation.
	cmd := exec.Command(command[0], command[1:]...) //nolint:gosec,noctx // the engine launcher builds a fixed command from configured paths, and the child outlives any launch context, by design
	cmd.Args = append(cmd.Args[:1], fullArgs...)
	cmd.SysProcAttr = processgroup.Attr()
	// Engines whose local model path is relative to the process directory
	// (mlx_lm.server) get the mapped weight directory's parent here.
	if directory, ok := e.provider.(workingDirectoryProvider); ok {
		if workingDirectory := directory.WorkingDirectory(modelWeightPath); workingDirectory != "" {
			cmd.Dir = workingDirectory
		}
	}
	// Merge the environment: the engine's variables, the engine's
	// port-addressed variables (Ollama's OLLAMA_HOST), and the spec's
	// variables on top of the node's own environment.
	engineEnv := e.provider.EnvironmentVariables(gpuUUIDs)
	if addressable, ok := e.provider.(launchEnvironmentProvider); ok {
		for name, value := range addressable.LaunchEnvironment("127.0.0.1", port) {
			if engineEnv == nil {
				engineEnv = map[string]string{}
			}
			engineEnv[name] = value
		}
	}
	cmd.Env = buildEnvironment(environment, engineEnv)

	// The engine's two streams are plain pipes the child writes directly
	// (no exec copying goroutine): cmd.Wait never waits on them, so the
	// exit is seen the moment the process ends even when a child of the
	// engine still holds a stream open, and the readers below drain every
	// byte until the last writer closes.
	stdoutReader, stdoutWriter, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("could not capture the engine's standard output: %w", err)
	}
	stderrReader, stderrWriter, err := os.Pipe()
	if err != nil {
		closeAll(stdoutReader, stdoutWriter)
		return fmt.Errorf("could not capture the engine's standard error: %w", err)
	}
	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderrWriter
	startErr := cmd.Start()
	// The child holds its own copies of the write ends; this process's
	// copies are closed either way, so the readers see EOF when the engine
	// (and anything it started) is done writing.
	closeAll(stdoutWriter, stderrWriter)
	if startErr != nil {
		closeAll(stdoutReader, stderrReader)
		return fmt.Errorf("could not start the engine: %w", startErr)
	}

	// The start identity is captured the moment the child exists: a pid
	// alone names whichever process the kernel most recently handed that
	// number, and Stop verifies this before signalling so a reused pid
	// can never be signalled as this engine.
	startTicks, identityOK := processgroup.Identity(cmd.Process.Pid)
	if !identityOK {
		startTicks = 0
	}

	output := NewOutputCapture()
	stderrTail := &boundedTail{limit: e.config.OutputLimitBytes}
	e.process = cmd
	e.running = true
	e.exitCode = nil
	e.stderrTail = stderrTail
	e.output = output
	e.commandLine = append([]string{command[0]}, fullArgs...)
	e.startTicks = startTicks

	// Read both streams into the output capture — each its own line
	// splitter, so the two never tear each other's lines — and the standard
	// error also into the exit diagnostics' tail. The capture ends when both
	// streams have.
	var readers sync.WaitGroup
	readers.Add(2)
	go e.readOutput(&readers, stdoutReader, &outputLineWriter{capture: output}, nil)
	go e.readOutput(&readers, stderrReader, &outputLineWriter{capture: output}, stderrTail)
	go func() {
		readers.Wait()
		output.End()
	}()

	// Wait for the exit in a goroutine; the exit code is recorded.
	go func() {
		err := cmd.Wait()
		e.mu.Lock()
		e.running = false
		if err != nil {
			var exitError *exec.ExitError
			if errors.As(err, &exitError) {
				code := exitError.ExitCode()
				e.exitCode = &code
			} else {
				code := -1
				e.exitCode = &code
			}
		} else {
			code := 0
			e.exitCode = &code
		}
		e.mu.Unlock()
	}()

	e.logger.Info("launched the inference engine",
		"command", strings.Join(e.commandLine, " "),
		"port", port,
		"engine_version", engineVersion)
	return nil
}

// stopAfterFailedLaunch stops the engine after a launch that failed or was
// cancelled, on a fresh context the launch's own cancellation cannot cut.
// The stop's SIGTERM-to-SIGKILL escalation runs to completion, bounded by
// the stop grace, so a failed or cancelled launch never leaves a slow
// engine behind with a SIGTERM delivered and no kill after it: on the
// launch's own context, the cancelled wait returned before the SIGKILL
// ran, and the engine survived the cleanup that was meant to stop it.
func (e *Executor) stopAfterFailedLaunch(ctx context.Context) {
	_ = e.Stop(context.WithoutCancel(ctx), 0)
}

// waitForPort polls the engine's port until it accepts a connection or the
// deadline passes; the complete reason names the address.
func waitForPort(ctx context.Context, hostAddress string, port uint32, timeoutSeconds float64) bool {
	deadline := time.Now().Add(time.Duration(timeoutSeconds * float64(time.Second)))
	address := net.JoinHostPort(hostAddress, strconv.FormatUint(uint64(port), 10))
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false
		default:
		}
		connection, err := (&net.Dialer{Timeout: 500 * time.Millisecond}).DialContext(ctx, "tcp", address)
		if err == nil {
			return connection.Close() == nil
		}
		// The poll gap honours the caller's context: a cancelled startup
		// stops within one interval instead of sleeping it out.
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
	return false
}

// Running reports whether the process is still alive.
func (e *Executor) Running() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.running
}

// ExitCode returns the exit code when the process has ended, nil while it runs.
func (e *Executor) ExitCode() *int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.exitCode
}

// readOutput copies one of the engine's streams into its line writer (and
// the stderr tail, when given) until the last writer closes it. A read
// failure other than the end of the stream is logged with its complete
// reason: the engine keeps running, and only its captured output stops.
func (e *Executor) readOutput(
	readers *sync.WaitGroup,
	stream *os.File,
	lines *outputLineWriter,
	tail *boundedTail,
) {
	defer readers.Done()
	defer func() {
		if err := stream.Close(); err != nil {
			e.logger.Warn("closing the engine's output pipe failed", "error", err.Error())
		}
	}()
	var destination io.Writer = lines
	if tail != nil {
		destination = io.MultiWriter(lines, tail)
	}
	if _, err := io.Copy(destination, stream); err != nil {
		e.logger.Error("reading the engine's output failed; its later output is not captured",
			"error", err.Error())
	}
	lines.flush()
}

// closeAll closes the pipe ends a failed launch leaves behind. A close
// failure of a pipe that was never used has nothing to report.
func closeAll(files ...*os.File) {
	for _, file := range files {
		_ = file.Close()
	}
}

// Stderr returns the engine's last standard error up to the output limit:
// the actionable reason a dead engine died. Empty for an adopted process,
// whose standard error this process never held.
func (e *Executor) Stderr() string {
	e.mu.Lock()
	tail := e.stderrTail
	e.mu.Unlock()
	if tail == nil {
		return ""
	}
	return tail.String()
}

// FollowOutput returns the engine's newest historyLineCount output lines
// (standard output and standard error, interleaved as they were read) and a
// subscription delivering every later line until the process's output ends.
// It answers ErrOutputNotCaptured for an engine this process holds no pipes
// to: one adopted after a restart of the inference node's service, or none
// launched.
func (e *Executor) FollowOutput(historyLineCount int) ([]string, *OutputSubscription, error) {
	e.mu.Lock()
	output := e.output
	e.mu.Unlock()
	if output == nil {
		return nil, nil, ErrOutputNotCaptured
	}
	history, subscription := output.Subscribe(historyLineCount)
	return history, subscription, nil
}

// RecentOutput answers the captured lines of the engine's output with their
// times, following nothing. It answers ErrOutputNotCaptured where
// FollowOutput does.
func (e *Executor) RecentOutput() ([]OutputLine, error) {
	e.mu.Lock()
	output := e.output
	e.mu.Unlock()
	if output == nil {
		return nil, ErrOutputNotCaptured
	}
	return output.Recent(), nil
}

// CommandLine returns the full command line the engine was launched with.
func (e *Executor) CommandLine() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return strings.Join(e.commandLine, " ")
}

// PID returns the process id, or 0 when not running.
func (e *Executor) PID() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.process != nil && e.process.Process != nil {
		return e.process.Process.Pid
	}
	return 0
}

// StartTicks returns the running engine's start identity (Linux
// /proc/<pid>/stat starttime), 0 when not running or unreadable: the value
// persisted beside the pid so a later stop signals only this process.
func (e *Executor) StartTicks() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.process == nil || e.process.Process == nil {
		return 0
	}
	return e.startTicks
}

// Stop terminates the engine: SIGTERM to the process group, wait for the
// stop grace, then SIGKILL — the shared process-group escalation. The
// grace is the caller's (the operator's stop-grace setting, the same knob
// the container path obeys); a non-positive value keeps the executor's
// configured default. The context bounds the WAIT: cancelled mid-grace,
// the escalation stops before SIGKILL and the cancellation is returned
// for the caller to classify — the process keeps its SIGTERM and the
// removal retries with the handle still in hand.
func (e *Executor) Stop(ctx context.Context, timeoutSeconds float64) error {
	e.mu.Lock()
	if !e.running || e.process == nil || e.process.Process == nil {
		e.mu.Unlock()
		return nil // already stopped
	}
	pid := e.process.Process.Pid
	startTicks := e.startTicks
	e.mu.Unlock()

	grace := timeoutSeconds
	if grace <= 0 {
		grace = e.config.StopTimeoutSeconds
	}
	err := processgroup.Terminate(
		ctx,
		pid,
		startTicks,
		time.Duration(grace*float64(time.Second)),
		func() bool { return ctx.Err() != nil || !e.Running() },
		e.logger,
	)
	if ctxErr := ctx.Err(); err == nil && ctxErr != nil {
		// The wait was cut short by the caller's context, not by the
		// process: the SIGTERM stands, the SIGKILL never ran, and the
		// caller classifies the cancellation (a rollback, not a failure).
		return ctxErr
	}
	return err
}

// buildEnvironment merges the spec's environment and the engine's
// environment on top of the node's own environment.
func buildEnvironment(specEnv, engineEnv map[string]string) []string {
	result := []string{}
	seen := map[string]bool{}

	// The spec's and engine's variables override the node's.
	overrides := map[string]string{}
	for name, value := range engineEnv {
		overrides[name] = value
	}
	for name, value := range specEnv {
		overrides[name] = value
	}

	// Start from the node's own environment, minus the overridden names.
	for _, entry := range environ() {
		name := entry
		if equals := strings.Index(entry, "="); equals >= 0 {
			name = entry[:equals]
		}
		if _, overridden := overrides[name]; overridden {
			continue
		}
		result = append(result, entry)
		seen[name] = true
	}

	// Add the overrides.
	for name, value := range overrides {
		result = append(result, name+"="+value)
		seen[name] = true
	}
	return result
}

// environ is the os.Environ seam, injectable for tests.
var environ = os.Environ

// Adopt re-attaches to a running engine process discovered after a
// lifecycle-manager restart (orphan adoption). The process was launched
// detached (its own process group), so it survived the restart; this
// method wraps it so Stop and observation work as if it were launched
// here. The gate is the recorded identity, the same one Stop signals
// under: a live pid whose current start ticks equal the persisted ones
// adopts, and so does a live pid whose persisted ticks are 0 (existence
// only, the sentinel rule for a row that never read them). A dead pid, and
// a live pid whose ticks differ from the persisted ones — a pid the
// kernel reused between the manager's death and its restart — are both
// refused: neither is this replica's engine, and the caller fails the
// replica with the reason.
func (e *Executor) Adopt(pid int, expectedStartTicks int64, commandLine string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running {
		return fmt.Errorf("the executor already has a running process")
	}
	// The existence probe is the platform seam: signal 0 on Linux and
	// macOS, the honest refusal on Windows (this slice manages engine
	// processes on Linux alone).
	if err := processPresent(pid); err != nil {
		return fmt.Errorf("the engine process %d is not running: %w", pid, err)
	}
	// The start identity, read at adoption: Stop verifies it before
	// signalling and the watcher polls it, so a pid the kernel reused
	// after the old engine died can neither be signalled nor reported
	// alive as this engine. Zero (unreadable) is existence-only.
	startTicks, identityOK := processgroup.Identity(pid)
	if !identityOK {
		startTicks = 0
	}
	if expectedStartTicks != 0 && startTicks != expectedStartTicks {
		return fmt.Errorf(
			"pid %d now names a different process than the engine recorded for this replica "+
				"(the recorded start identity is %d, the current one is %d): the kernel reused the pid "+
				"after the engine died, so the engine did not survive the restart of the inference node's software",
			pid, expectedStartTicks, startTicks)
	}
	// Wrap the existing process: a minimal exec.Cmd carrying the PID.
	e.process = &exec.Cmd{Process: &os.Process{Pid: pid}}
	e.running = true
	e.exitCode = nil
	e.commandLine = []string{commandLine}
	e.stderrTail = nil
	e.output = nil
	e.startTicks = startTicks

	// The liveness watcher: an adopted process has no Wait we can call
	// (it was started by a previous lifecycle manager), so poll /proc
	// until it dies. A zombie (state Z) counts as dead: the parent just
	// hasn't reaped it yet.
	go func() {
		for {
			time.Sleep(200 * time.Millisecond)
			// The identified poll: a pid the kernel reused names a
			// different process now, and the watcher once kept the
			// stranger reported alive as this engine.
			if !processgroup.AliveIdentified(pid, startTicks) {
				e.mu.Lock()
				e.running = false
				code := -1
				e.exitCode = &code
				e.mu.Unlock()
				return
			}
			// Stop requested? The watcher exits when the process is gone
			// (Stop's group signal kills it) or when the executor is
			// reused.
			e.mu.Lock()
			stillAdopted := e.process != nil && e.process.Process != nil && e.process.Process.Pid == pid && e.running
			e.mu.Unlock()
			if !stillAdopted {
				return
			}
		}
	}()
	return nil
}
