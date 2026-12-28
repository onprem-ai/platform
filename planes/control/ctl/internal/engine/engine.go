// Package engine is the control plane's container engine seam
// (docs/architecture/container-engine-seam.md): the one package that knows the
// engine's command line, its compose program, their flags, Go templates and
// JSON. Everything else in onprem-ai-ctl asks for what it needs in the control
// plane's own words through Stack, and gets typed answers.
//
// One adapter, Command, serves Docker and Podman alike: both are driven by the
// docker command line and Docker's compose program against the engine's socket
// (DOCKER_HOST). Podman is only another socket and two facts: its socket is
// started by systemd (podman.socket), and a firewalld reload drops its network
// entries (AfterFirewallReload). The adapter never runs the podman command, so
// the update job's container, which has only docker and compose, runs every
// operation the host runs.
package engine

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"
)

// ProjectName is the control plane's compose project on every machine.
const ProjectName = "onprem-ai-control-plane"

// The engines a machine records (.env CONTAINER_ENGINE).
const (
	Docker = "docker"
	Podman = "podman"
)

// Release is the stack definition one operation reads: the compose file of a
// release, with the machine's compose.override.yaml when it has one. The zero
// value is the installed release in the install directory.
type Release struct {
	// Files are the compose files to read, in order; empty reads the install
	// directory's own (compose.yaml with compose.override.yaml).
	Files []string
}

// EngineProxySetting is the container engine's own proxy setting, the one
// the engine itself downloads images through, as the engine reports it
// (Stack.EngineProxy): each value empty when the engine has none. It is the
// engine's setting, not the control plane's saved outbound proxy (.env's
// HTTPS_PROXY and NO_PROXY, the controlplane.OutboundProxy): the image
// downloads take the engine's, everything this program downloads itself
// takes the saved one.
type EngineProxySetting struct {
	HTTPProxy  string
	HTTPSProxy string
	NoProxy    string
	// Reported: the engine's answer carries its proxy setting at all. An
	// engine that does not say may have one.
	Reported bool
}

// ServiceState is one service of the stack as the engine reports it.
type ServiceState struct {
	Service string
	// State is the container's state: running, exited, created, restarting,
	// paused or dead.
	State string
	// Health is healthy, unhealthy or starting; empty for a service without a
	// health check.
	Health string
	// ExitCode is the last exit code of a container that is not running.
	ExitCode int
	// Status is the engine's own short description ("Up 3 minutes (healthy)",
	// "Exited (1) 2 minutes ago"), for messages only.
	Status string
	// Labels are the service's labels from the release (keep-running policy).
	Labels map[string]string
}

// Running reports whether the service's container runs.
func (s ServiceState) Running() bool { return s.State == "running" }

// Finished reports whether the service is a one-shot that ended well: it
// exited with 0. A one-shot that exited with an error is not finished.
func (s ServiceState) Finished() bool { return s.State == "exited" && s.ExitCode == 0 }

// Stack is the control plane's stack of services on this machine's engine. Its
// methods are not safe to call concurrently on one machine: their callers hold
// the control plane's lock (internal/controlplane, Lock) for every change.
//
// Every method takes its deadline from ctx. Output, where a method has one,
// receives the engine's own progress lines as they come; nil discards them.
type Stack interface {
	// Check answers nil when the engine answers here and every tool the
	// adapter needs is present; otherwise an error naming what is missing and
	// how to get it. Nothing is changed.
	Check(ctx context.Context) error
	// ConfinesContainers says whether the engine confines its containers with
	// SELinux: Podman does on every SELinux machine, Docker only when its
	// daemon runs with --selinux-enabled. Only then does a file a container
	// reads need the label containers read.
	ConfinesContainers(ctx context.Context) (bool, error)
	// EnableEngine enables and starts the engine's API socket where this
	// program may (Podman on the host, through systemd), so it also starts at
	// every boot; nothing elsewhere. The install takes it, every other command
	// only checks.
	EnableEngine(ctx context.Context) error
	// Validate reads the release's stack definition with this machine's
	// settings and refuses it with the reason when it does not fit.
	Validate(ctx context.Context, release Release) error
	// PullImages downloads every image the release names.
	PullImages(ctx context.Context, release Release, output io.Writer) error
	// ReleaseImages answers every image reference the release's stack
	// definition names, as the engine reads it with this machine's settings
	// (the override and .env included). Nothing is downloaded or changed.
	ReleaseImages(ctx context.Context, release Release) ([]string, error)
	// EngineProxy answers the engine's own proxy setting, the one the engine
	// itself downloads images through, each value empty when the engine has
	// none. Nothing is changed.
	EngineProxy(ctx context.Context) (EngineProxySetting, error)
	// RunOnce runs one service's command to its end in a new container that is
	// removed afterwards, without the service's dependencies, and answers its
	// output: the database preparation, the certificate check.
	RunOnce(ctx context.Context, release Release, service string, command []string, output io.Writer) (string, error)
	// StartAndWaitHealthy brings the whole stack (services empty) or the named
	// services and their dependencies to the release: creates or recreates
	// what is missing or differs, starts what is stopped, removes services the
	// release no longer has (whole stack only), and waits until each is
	// healthy, at most timeout. It never pulls an image. Named volumes are
	// always kept. A service without a health check counts as healthy once it
	// runs. On a timeout it names the service that is not healthy and leaves
	// the containers as they are.
	StartAndWaitHealthy(ctx context.Context, release Release, services []string, timeout time.Duration, output io.Writer) error
	// Recreating is this stack, whose starts (StartAndWaitHealthy,
	// StartService) recreate every container they bring up, also one whose
	// configuration compose finds unchanged. After the data folder moved,
	// every container names the old place in its mounts, and compose does
	// not count a secret file's path when it compares a container with the
	// release: it would keep the old container, whose files are gone.
	Recreating() Stack
	// StartService creates or starts one service's container from the release,
	// without its dependencies and without pulling an image, recreating it when
	// its configuration differs from the release, and waits until it is
	// healthy, at most timeout.
	StartService(ctx context.Context, release Release, service string, timeout time.Duration) error
	// RestartService stops and starts one service's existing container, with
	// the same image and configuration, and waits until it is healthy, at most
	// timeout. A container of another release is StartService's job.
	RestartService(ctx context.Context, service string, timeout time.Duration) error
	// StopStack stops every container of the stack in reverse dependency
	// order, each within its stop grace period, and removes none.
	StopStack(ctx context.Context) error
	// ListServices answers every service of the stack that has a container,
	// with its state, health and keep-running labels.
	ListServices(ctx context.Context) ([]ServiceState, error)
	// Exec runs a command in a service's running container and answers its
	// output: the join token for this machine's inference node.
	Exec(ctx context.Context, service string, command []string) (string, error)
	// ExecAttached runs a command in a service's running container with the
	// caller's terminal streams attached, and answers its exit code; an error
	// only when the command could not be started.
	ExecAttached(ctx context.Context, service string, command []string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
	// Remove stops and removes the stack's containers and networks; with
	// removeData also its volumes and every image it used. Nothing else.
	Remove(ctx context.Context, removeData bool) error
	// RemoveFinishedUpdateJobs removes the update jobs that have ended; their
	// logs are in the install directory.
	RemoveFinishedUpdateJobs(ctx context.Context) error
	// ControlPlaneImages answers every control plane image on this machine as
	// repository@digest; RemoveImage removes one.
	ControlPlaneImages(ctx context.Context) ([]string, error)
	RemoveImage(ctx context.Context, image string) error
	// ServiceLogHint is the command an operator runs to read one service's
	// log, for messages.
	ServiceLogHint(service string) string
	// AfterFirewallReload puts the engine's own firewall entries back after a
	// firewalld reload; nothing on an engine that keeps none.
	AfterFirewallReload(ctx context.Context) error
	// KeepNetworksAcrossFirewallReloads makes the engine put its firewall
	// entries back after every firewalld reload, also one the operator runs;
	// nothing on an engine that keeps none.
	KeepNetworksAcrossFirewallReloads(ctx context.Context) error
	// Words is the engine's name as an operator reads it: Docker or Podman.
	Words() string
}

// NotHealthyError is a start that ended with services that are not healthy:
// the callers name them, and their log commands, to the operator.
type NotHealthyError struct {
	Services []ServiceState
	// Err is the engine's own error.
	Err error
	// Diagnostics is what every service said, read at the moment the start
	// failed: before the caller stops, removes or replaces a container, which
	// takes its log with it. Empty when the engine could not be asked.
	Diagnostics []DiagnosticFile
}

// DiagnosticFile is one text of a failed start, for the error report of the
// failure: the list of the services, or one service's log. Its text is as the
// engine gave it; whoever stores it redacts it.
type DiagnosticFile struct {
	// Name is the file's name in the report's package.
	Name string
	// Description says what the file holds, in words an operator reads.
	Description string
	Text        string
}

func (e *NotHealthyError) Error() string {
	names := make([]string, 0, len(e.Services))
	for _, state := range e.Services {
		names = append(names, state.Service+" ("+state.Status+")")
	}
	return fmt.Sprintf("%v; not healthy: %s", e.Err, strings.Join(names, ", "))
}

func (e *NotHealthyError) Unwrap() error { return e.Err }

// Names are the services that are not healthy.
func (e *NotHealthyError) Names() []string {
	names := make([]string, 0, len(e.Services))
	for _, state := range e.Services {
		names = append(names, state.Service)
	}
	return names
}
