// Package processes owns and supervises lifecycle-manager child processes:
// atomically replacing the desired child, restarting it with jittered doubling
// backoff and a stable-period reset, keeping bounded redacted output, and
// stopping the whole process group cleanly.
package processes

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"time"
)

// processPhase is one supervised process phase.
type processPhase string

// The phase values a supervised child moves through: disabled (no child
// wanted), starting, running, retrying after an unexpected exit, failed to
// spawn, and stopping.
const (
	PhaseDisabled processPhase = "disabled"
	PhaseStarting processPhase = "starting"
	PhaseRunning  processPhase = "running"
	PhaseRetrying processPhase = "retrying"
	PhaseFailed   processPhase = "failed"
	PhaseStopping processPhase = "stopping"
)

// Spec is the desired child; NewSpec supplies its defaults.
type Spec struct {
	Name                  string
	Executable            string
	Arguments             []string
	Environment           map[string]string
	WorkingDirectory      string
	StopTimeoutSeconds    float64
	StartupGraceSeconds   float64
	RestartInitialSeconds float64
	RestartMaxSeconds     float64
	StablePeriodSeconds   float64
	OutputLimitBytes      int
}

// NewSpec fills the defaults for the fields a caller does not name.
func NewSpec(name, executable string, arguments ...string) Spec {
	return Spec{
		Name:                  name,
		Executable:            executable,
		Arguments:             arguments,
		StopTimeoutSeconds:    10,
		StartupGraceSeconds:   0.25,
		RestartInitialSeconds: 1,
		RestartMaxSeconds:     30,
		StablePeriodSeconds:   30,
		OutputLimitBytes:      32 * 1024,
	}
}

// State is the supervised process's externally visible state.
type State struct {
	Phase        processPhase
	PID          int
	ExitCode     *int
	RestartCount int
	ChangedAt    time.Time
	Detail       string
	Stdout       string
	Stderr       string
}

// startError is a child that could not be started, with the original
// actionable detail retained.
type startError struct{ Detail string }

func (e *startError) Error() string { return e.Detail }

// Dependencies supplies the supervisor's external effects before it starts.
// Jitter returns a concurrency-safe uniform sample in [0, 1); tests can
// supply an exact value. Start transfers the child's lifetime to us.
type Dependencies struct {
	Start  func(Spec, io.Writer, io.Writer) (Child, error)
	Jitter func() float64
	Redact func(string) string
	Logger *slog.Logger
}

// Supervisor owns at most one child at a time.
type Supervisor struct {
	redact     func(string) string
	jitter     func() float64
	log        *slog.Logger
	startChild func(Spec, io.Writer, io.Writer) (Child, error)

	// replaceMu serializes Replace and Close; the state mutex only guards the
	// state and buffers, and is never held while waiting for the supervision
	// goroutine, which also needs it.
	replaceMu     sync.Mutex
	mu            sync.Mutex
	spec          *Spec
	state         State
	superviseDone chan struct{}
	stopRequested chan struct{}
	initialStart  chan error
	currentChild  Child
	stdout        outputRetention
	stderr        outputRetention
}

// New constructs a fully configured supervisor without spawning work.
func New(deps Dependencies) (*Supervisor, error) {
	if deps.Start == nil || deps.Jitter == nil {
		return nil, fmt.Errorf("process supervision requires a process starter and jitter source")
	}
	redact, logger := deps.Redact, deps.Logger
	if redact == nil {
		redact = func(text string) string { return text }
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Supervisor{
		redact:     redact,
		jitter:     deps.Jitter,
		log:        logger,
		startChild: deps.Start,
		state:      State{Phase: PhaseDisabled, ChangedAt: time.Now().UTC()},
	}, nil
}

// State reports the current state.
func (s *Supervisor) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

// Replace atomically replaces the desired child. The previous child is
// stopped before a changed specification starts, and the call returns only
// after the replacement has spawned and survived its startup grace, so
// reconciliation never claims success for a missing or unexecutable binary.
// A nil spec disables supervision.
func (s *Supervisor) Replace(ctx context.Context, spec *Spec) (State, error) {
	s.replaceMu.Lock()
	defer s.replaceMu.Unlock()

	s.mu.Lock()
	unchanged := sameSpec(s.spec, spec) && s.superviseDone != nil
	s.mu.Unlock()
	if unchanged {
		return s.State(), nil
	}
	if err := s.stop(ctx); err != nil {
		return s.State(), err
	}

	s.mu.Lock()
	if spec == nil {
		s.spec = nil
		s.setStateLocked(PhaseDisabled, 0, nil, 0, "")
		s.mu.Unlock()
		return s.State(), nil
	}
	normalized := normalizeSpec(*spec)
	s.spec = &normalized
	s.stopRequested = make(chan struct{})
	s.initialStart = make(chan error, 1)
	s.superviseDone = make(chan struct{})
	s.stdout.reset(normalized.OutputLimitBytes, s.redact)
	s.stderr.reset(normalized.OutputLimitBytes, s.redact)
	s.setStateLocked(PhaseStarting, 0, nil, 0, "")
	initialStart := s.initialStart
	stopRequested := s.stopRequested
	go s.supervise(&normalized, stopRequested)
	s.mu.Unlock()

	select {
	case err := <-initialStart:
		if err != nil {
			// A failed first spawn must not leave a supervision task behind.
			if stopErr := s.stop(ctx); stopErr != nil {
				return s.State(), stopErr
			}
			return s.State(), err
		}
	case <-ctx.Done():
		if stopErr := s.stop(ctx); stopErr != nil {
			return s.State(), stopErr
		}
		return s.State(), fmt.Errorf("waiting for %s to start: %w", normalized.Name, ctx.Err())
	}

	if err := waitStartupGrace(ctx, time.Duration(normalized.StartupGraceSeconds*float64(time.Second))); err != nil {
		if stopErr := s.stop(ctx); stopErr != nil {
			return s.State(), errors.Join(err, stopErr)
		}
		return s.State(), fmt.Errorf("waiting for %s's startup grace: %w", normalized.Name, err)
	}

	state := s.State()
	if state.Phase != PhaseRunning || state.RestartCount > 0 {
		detail := state.Detail
		if detail == "" {
			detail = fmt.Sprintf("%s did not remain running during startup", normalized.Name)
		}
		// A failed first start must not leave a supervision task behind.
		if stopErr := s.stop(ctx); stopErr != nil {
			return s.State(), stopErr
		}
		return s.State(), &startError{Detail: detail}
	}
	return state, nil
}

func waitStartupGrace(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close stops the child and disables supervision.
func (s *Supervisor) Close(ctx context.Context) error {
	s.replaceMu.Lock()
	defer s.replaceMu.Unlock()
	if err := s.stop(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	s.spec = nil
	s.setStateLocked(PhaseDisabled, 0, nil, 0, "")
	s.mu.Unlock()
	return nil
}

// supervise runs the spawn/wait/restart loop for one spec. It owns the child
// process, published through currentChild so a stop can signal it, and exits
// promptly once stopRequested fires: after its current child dies or during
// its restart backoff.
func (s *Supervisor) supervise(spec *Spec, stopRequested chan struct{}) {
	defer close(s.superviseDone)
	restartDelay := spec.RestartInitialSeconds
	restartCount := 0
	var lastFailureDetail string
	var lastExitCode *int
	for {
		select {
		case <-stopRequested:
			return
		default:
		}
		phase := PhaseStarting
		if restartCount > 0 {
			phase = PhaseRetrying
		}
		s.mu.Lock()
		s.setStateLocked(phase, 0, lastExitCode, restartCount, lastFailureDetail)
		s.mu.Unlock()
		startedAt := time.Now()

		child, err := s.startChild(*spec, processOutputWriter{supervisor: s}, processOutputWriter{supervisor: s, isStderr: true})
		if err == nil && child == nil {
			err = fmt.Errorf("process starter returned no child for %s", spec.Name)
		}
		if err == nil {
			select {
			case <-stopRequested:
				// A stop arrived while this child was spawning: own its
				// cleanup so nothing is left behind unsignalled.
				s.mu.Lock()
				s.currentChild = child
				s.setStateLocked(PhaseStopping, child.PID(), lastExitCode, restartCount, lastFailureDetail)
				s.mu.Unlock()
				s.signalChild(child, false)
				killDeadline := time.NewTimer(time.Duration(spec.StopTimeoutSeconds * float64(time.Second)))
				waitDone := make(chan struct{})
				// The wait only reaps a child this stop path has already
				// signalled; its exit status is the signal we sent, which
				// carries nothing an operator could act on.
				go func() { _, _ = child.Wait(); close(waitDone) }()
				select {
				case <-waitDone:
				case <-killDeadline.C:
					s.signalChild(child, true)
					<-waitDone
				}
				killDeadline.Stop()
				return
			default:
			}
		}
		if err != nil {
			detail := s.redact(err.Error())
			s.mu.Lock()
			s.setStateLocked(PhaseFailed, 0, nil, restartCount, detail)
			initialStart := s.initialStart
			s.mu.Unlock()
			if initialStart != nil {
				select {
				case initialStart <- &startError{Detail: detail}:
				default:
				}
				return
			}
			s.log.Error(detail)
			lastFailureDetail = detail
			lastExitCode = nil
			restartCount++
			if !s.sleepOrStop(stopRequested, restartDelay) {
				return
			}
			restartDelay = min(restartDelay*2, spec.RestartMaxSeconds)
			continue
		}

		s.mu.Lock()
		s.setStateLocked(PhaseRunning, child.PID(), lastExitCode, restartCount, lastFailureDetail)
		s.currentChild = child
		initialStart := s.initialStart
		s.initialStart = nil
		s.mu.Unlock()
		if initialStart != nil {
			select {
			case initialStart <- nil:
			default:
			}
		}

		code, waitError := child.Wait()
		// os/exec owns the output-copy goroutines and Wait joins them, so the
		// streams are complete here and their last unterminated lines are final.
		s.mu.Lock()
		s.currentChild = nil
		s.stdout.finish()
		s.stderr.finish()
		s.mu.Unlock()
		select {
		case <-stopRequested:
			return
		default:
		}

		exitCode := &code
		// A death by signal is named as the signal it was: Go reports a
		// signalled child with exit code -1, and "exited unexpectedly
		// with exit code -1" once sent an operator hunting an exit code
		// no program ever produced — the child was killed, and the
		// signal says by what.
		detail := s.redact(fmt.Sprintf(
			"%s exited unexpectedly with exit code %d", spec.Name, *exitCode,
		))
		if signalName, signalled := deathSignalOf(waitError); signalled {
			detail = s.redact(fmt.Sprintf(
				"%s was terminated by signal %s", spec.Name, signalName,
			))
		}
		if waitError != nil && !signalledExit(waitError) {
			detail += "; " + s.redact(waitError.Error())
		}
		if stderr := s.State().Stderr; stderr != "" {
			detail += fmt.Sprintf("; stderr: %s", stderr)
		}
		restartCount++
		s.mu.Lock()
		s.setStateLocked(PhaseRetrying, 0, exitCode, restartCount, detail)
		s.mu.Unlock()
		s.log.Error(detail)
		lastFailureDetail = detail
		lastExitCode = exitCode
		if time.Since(startedAt).Seconds() >= spec.StablePeriodSeconds {
			restartDelay = spec.RestartInitialSeconds
		}
		if !s.sleepOrStop(stopRequested, restartDelay) {
			return
		}
		restartDelay = min(restartDelay*2, spec.RestartMaxSeconds)
	}
}

type processOutputWriter struct {
	supervisor *Supervisor
	isStderr   bool
}

func (s *Supervisor) signalChild(child Child, force bool) {
	var err error
	operation := "terminate"
	if force {
		operation = "kill"
		err = child.Kill()
	} else {
		err = child.Terminate()
	}
	if err != nil {
		s.log.Warn("could not signal the supervised child", "pid", child.PID(), "operation", operation, "error", s.redact(err.Error()))
	}
}

func (writer processOutputWriter) Write(chunk []byte) (int, error) {
	s := writer.supervisor
	s.mu.Lock()
	defer s.mu.Unlock()
	if writer.isStderr {
		s.stderr.append(chunk)
	} else {
		s.stdout.append(chunk)
	}
	return len(chunk), nil
}

// deathSignalOf names the signal that ended a child, when one did. Go's
// os/exec reports a signalled child through *exec.ExitError with
// ExitCode() -1; the wait status underneath carries the signal.
func deathSignalOf(waitError error) (string, bool) {
	var exitError *exec.ExitError
	if !errors.As(waitError, &exitError) {
		return "", false
	}
	waitStatus, ok := exitError.Sys().(syscall.WaitStatus)
	if !ok || !waitStatus.Signaled() {
		return "", false
	}
	return waitStatus.Signal().String(), true
}

// signalledExit reports whether a wait error is a child's death by signal
// (whose reason the signal name already carries, so the wrapped error's
// own text — Go's "signal: killed" — adds nothing an operator needs).
func signalledExit(waitError error) bool {
	_, signalled := deathSignalOf(waitError)
	return signalled
}

func (s *Supervisor) sleepOrStop(stopRequested chan struct{}, delaySeconds float64) bool {
	delay := time.Duration(delaySeconds * (0.8 + 0.4*s.jitter()) * float64(time.Second))
	select {
	case <-stopRequested:
		return false
	case <-time.After(delay):
		return true
	}
}

// stop stops the current child and supervision loop. SIGTERM goes to the
// child's process group; if the spec's stop timeout passes before the
// supervision goroutine ends, SIGKILL follows. The state mutex is never held
// while waiting on the supervision goroutine, which also takes it.
func (s *Supervisor) stop(ctx context.Context) error {
	s.mu.Lock()
	if s.stopRequested != nil {
		select {
		case <-s.stopRequested:
		default:
			close(s.stopRequested)
		}
	}
	child := s.currentChild
	pid := 0
	if child != nil {
		pid = child.PID()
	}
	stopTimeout := 10.0
	if s.spec != nil && s.spec.StopTimeoutSeconds > 0 {
		stopTimeout = s.spec.StopTimeoutSeconds
	}
	if pid != 0 {
		s.setStateLocked(PhaseStopping, pid, s.state.ExitCode, s.state.RestartCount, s.state.Detail)
	}
	superviseDone := s.superviseDone
	s.mu.Unlock()

	if superviseDone == nil {
		return nil
	}
	if pid != 0 {
		s.signalChild(child, false)
	}
	select {
	case <-superviseDone:
	case <-time.After(time.Duration(stopTimeout * float64(time.Second))):
		if pid != 0 {
			s.signalChild(child, true)
		}
		select {
		case <-superviseDone:
		case <-time.After(5 * time.Second):
			return fmt.Errorf("the supervised process (pid %d) did not exit after SIGTERM and SIGKILL", pid)
		}
	}

	s.mu.Lock()
	s.superviseDone = nil
	s.initialStart = nil
	s.currentChild = nil
	s.stopRequested = nil
	s.mu.Unlock()
	return nil
}

func (s *Supervisor) setStateLocked(phase processPhase, pid int, exitCode *int, restartCount int, detail string) {
	s.state = State{
		Phase:        phase,
		PID:          pid,
		ExitCode:     exitCode,
		RestartCount: restartCount,
		ChangedAt:    time.Now().UTC(),
		Detail:       detail,
		Stdout:       s.stdout.text(),
		Stderr:       s.stderr.text(),
	}
}

func (s *Supervisor) snapshotLocked() State {
	state := s.state
	state.Stdout = s.stdout.text()
	state.Stderr = s.stderr.text()
	return state
}

func normalizeSpec(spec Spec) Spec {
	spec.Arguments = slices.Clone(spec.Arguments)
	spec.Environment = maps.Clone(spec.Environment)
	if spec.StopTimeoutSeconds <= 0 {
		spec.StopTimeoutSeconds = 10
	}
	if spec.StartupGraceSeconds <= 0 {
		spec.StartupGraceSeconds = 0.25
	}
	if spec.RestartInitialSeconds <= 0 {
		spec.RestartInitialSeconds = 1
	}
	if spec.RestartMaxSeconds <= 0 {
		spec.RestartMaxSeconds = 30
	}
	if spec.StablePeriodSeconds <= 0 {
		spec.StablePeriodSeconds = 30
	}
	if spec.OutputLimitBytes <= 0 {
		spec.OutputLimitBytes = 32 * 1024
	}
	return spec
}

func sameSpec(left, right *Spec) bool {
	if left == nil || right == nil {
		return left == right
	}
	if left.Name != right.Name || left.Executable != right.Executable ||
		left.WorkingDirectory != right.WorkingDirectory ||
		left.StopTimeoutSeconds != right.StopTimeoutSeconds ||
		left.StartupGraceSeconds != right.StartupGraceSeconds ||
		left.RestartInitialSeconds != right.RestartInitialSeconds ||
		left.RestartMaxSeconds != right.RestartMaxSeconds ||
		left.StablePeriodSeconds != right.StablePeriodSeconds ||
		left.OutputLimitBytes != right.OutputLimitBytes {
		return false
	}
	if !slices.Equal(left.Arguments, right.Arguments) {
		return false
	}
	if len(left.Environment) != len(right.Environment) {
		return false
	}
	for name, value := range left.Environment {
		if right.Environment[name] != value {
			return false
		}
	}
	return true
}

func environmentSlice(environment map[string]string) []string {
	slice := make([]string, 0, len(environment))
	for name, value := range environment {
		slice = append(slice, name+"="+value)
	}
	return slice
}
