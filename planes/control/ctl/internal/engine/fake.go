package engine

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
)

// Fake is a Stack for the tests of the packages above the seam: it records
// every operation in the control plane's own words and answers through rules.
// It is in the package, not a test file, because three packages' tests use it.
type Fake struct {
	mutex sync.Mutex
	// Calls are the operations in order: "pull", "start", "start backend",
	// "start-service backend", "restart backend", "run init", "stop",
	// "remove", "remove --data", "exec backend ...", "validate", "list", ...
	// with " (next)" when the release is not the installed one.
	Calls []string
	// Fail answers an error for an operation it matches; nil answers none.
	Fail func(operation string) error
	// Answer is an operation's output (RunOnce, Exec).
	Answer func(operation string) string
	// Block makes PullImages, RunOnce and ExecAttached wait, once recorded,
	// until their context ends and then answer its error, for the operation
	// it matches ("pull", "run init", "exec postgres pg_dump ..."): a call
	// that never finishes on its own. nil blocks none.
	Block func(operation string) bool
	// Services is what ListServices answers.
	Services []ServiceState
	// Images is what ControlPlaneImages answers.
	Images []string
	// ReleaseImageReferences is what ReleaseImages answers, for every
	// release.
	ReleaseImageReferences []string
	// ProxySetting is what EngineProxy answers.
	ProxySetting EngineProxySetting
	// Name is the engine's name: Docker (empty) or Podman.
	Name string
}

func (f *Fake) record(operation string, release Release) error {
	if len(release.Files) > 0 {
		operation += " (" + strings.Join(release.Files, " ") + ")"
	}
	f.mutex.Lock()
	f.Calls = append(f.Calls, operation)
	fail := f.Fail
	f.mutex.Unlock()
	if fail != nil {
		return fail(operation)
	}
	return nil
}

func (f *Fake) answer(operation string) string {
	if f.Answer == nil {
		return ""
	}
	return f.Answer(operation)
}

// Ran reports whether an operation that contains part was recorded.
func (f *Fake) Ran(part string) bool {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return slices.ContainsFunc(f.Calls, func(call string) bool { return strings.Contains(call, part) })
}

// Index is the position of the first operation that contains part, or -1.
func (f *Fake) Index(part string) int {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return slices.IndexFunc(f.Calls, func(call string) bool { return strings.Contains(call, part) })
}

// Reset forgets the recorded operations.
func (f *Fake) Reset() {
	f.mutex.Lock()
	f.Calls = nil
	f.mutex.Unlock()
}

func (f *Fake) Check(context.Context) error { return f.record("check", Release{}) }
func (f *Fake) Validate(_ context.Context, release Release) error {
	return f.record("validate", release)
}
func (f *Fake) PullImages(ctx context.Context, release Release, _ io.Writer) error {
	if err := f.record("pull", release); err != nil {
		return err
	}
	return f.blockUntilDone(ctx, "pull")
}

// blockUntilDone waits for the context to end, and answers its error, when
// Block matches the operation; otherwise it answers nil at once.
func (f *Fake) blockUntilDone(ctx context.Context, operation string) error {
	f.mutex.Lock()
	block := f.Block
	f.mutex.Unlock()
	if block == nil || !block(operation) {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}
func (f *Fake) ReleaseImages(_ context.Context, release Release) ([]string, error) {
	if err := f.record("list-images", release); err != nil {
		return nil, err
	}
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return slices.Clone(f.ReleaseImageReferences), nil
}
func (f *Fake) EngineProxy(context.Context) (EngineProxySetting, error) {
	if err := f.record("engine-proxy", Release{}); err != nil {
		return EngineProxySetting{}, err
	}
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return f.ProxySetting, nil
}
func (f *Fake) RunOnce(ctx context.Context, release Release, service string, command []string, _ io.Writer) (string, error) {
	operation := strings.TrimSpace("run " + service + " " + strings.Join(command, " "))
	err := f.record(operation, release)
	if err == nil {
		err = f.blockUntilDone(ctx, operation)
	}
	return f.answer(operation), err
}
func (f *Fake) StopRunOnce(_ context.Context, service string) error {
	return f.record("stop-run-once "+service, Release{})
}
func (f *Fake) StartAndWaitHealthy(_ context.Context, release Release, services []string, _ time.Duration, _ io.Writer) error {
	if err := f.record(strings.TrimSpace("start "+strings.Join(services, " ")), release); err != nil {
		return err
	}
	f.becomeHealthy(services)
	return nil
}

// Recreating is this fake, whose starts are recorded with " (recreate)".
func (f *Fake) Recreating() Stack { return recreatingFake{f} }

type recreatingFake struct{ *Fake }

func (r recreatingFake) Recreating() Stack { return r }

func (r recreatingFake) StartAndWaitHealthy(_ context.Context, release Release, services []string, _ time.Duration, _ io.Writer) error {
	if err := r.record(strings.TrimSpace("start "+strings.Join(services, " "))+" (recreate)", release); err != nil {
		return err
	}
	r.becomeHealthy(services)
	return nil
}

func (r recreatingFake) StartService(_ context.Context, release Release, service string, _ time.Duration) error {
	if err := r.record("start-service "+service+" (recreate)", release); err != nil {
		return err
	}
	r.becomeHealthy([]string{service})
	return nil
}

func (f *Fake) StartService(_ context.Context, release Release, service string, _ time.Duration) error {
	if err := f.record("start-service "+service, release); err != nil {
		return err
	}
	f.becomeHealthy([]string{service})
	return nil
}
func (f *Fake) RestartService(_ context.Context, service string, _ time.Duration) error {
	if err := f.record("restart "+service, Release{}); err != nil {
		return err
	}
	f.becomeHealthy([]string{service})
	return nil
}

// becomeHealthy is what a start that succeeded leaves behind: the named
// services (every one when none is named) run and are healthy, as the real
// engine's wait promises. A one-time step that finished stays finished, and a
// service the fake does not list is not added.
func (f *Fake) becomeHealthy(services []string) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	for index := range f.Services {
		state := &f.Services[index]
		if len(services) > 0 && !slices.Contains(services, state.Service) {
			continue
		}
		if len(services) == 0 && state.Finished() {
			continue
		}
		state.State, state.Health, state.ExitCode = "running", "healthy", 0
		state.Status = "Up (healthy)"
	}
}
func (f *Fake) StopStack(context.Context) error { return f.record("stop", Release{}) }
func (f *Fake) ListServices(context.Context) ([]ServiceState, error) {
	if err := f.record("list", Release{}); err != nil {
		return nil, err
	}
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return slices.Clone(f.Services), nil
}
func (f *Fake) Exec(_ context.Context, service string, command []string) (string, error) {
	operation := "exec " + service + " " + strings.Join(command, " ")
	err := f.record(operation, Release{})
	return f.answer(operation), err
}
func (f *Fake) ExecAttached(ctx context.Context, service string, command []string, _ io.Reader, stdout, _ io.Writer) (int, error) {
	operation := "exec " + service + " " + strings.Join(command, " ")
	if err := f.record(operation, Release{}); err != nil {
		return 1, err
	}
	if err := f.blockUntilDone(ctx, operation); err != nil {
		return 1, err
	}
	_, _ = io.WriteString(stdout, f.answer(operation))
	return 0, nil
}
func (f *Fake) Remove(_ context.Context, removeData bool) error {
	if removeData {
		return f.record("remove --data", Release{})
	}
	return f.record("remove", Release{})
}
func (f *Fake) RemoveFinishedUpdateJobs(context.Context) error {
	return f.record("remove-finished-update-jobs", Release{})
}
func (f *Fake) ControlPlaneImages(context.Context) ([]string, error) {
	if err := f.record("images", Release{}); err != nil {
		return nil, err
	}
	return slices.Clone(f.Images), nil
}
func (f *Fake) RemoveImage(_ context.Context, image string) error {
	return f.record("remove-image "+image, Release{})
}
func (f *Fake) ServiceLogHint(service string) string {
	return serviceLogHint(Command{Name: f.Name}.SocketPath(), service)
}
func (f *Fake) AfterFirewallReload(context.Context) error {
	if f.Name != Podman {
		return nil
	}
	return f.record("after-firewall-reload", Release{})
}
func (f *Fake) RunOnceContainersHint(service string) string {
	return runOnceContainersHint(Command{Name: f.Name}.SocketPath(), service)
}
func (f *Fake) ExecHint(service string, command []string) string {
	return execHint(Command{Name: f.Name}.SocketPath(), service, command)
}
func (f *Fake) Words() string {
	if f.Name == Podman {
		return "Podman"
	}
	return "Docker"
}

var _ Stack = (*Fake)(nil)
var _ Stack = Command{}
