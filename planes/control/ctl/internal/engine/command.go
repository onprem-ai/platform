package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Socket paths the engines serve.
const (
	DockerSocketPath = "/var/run/docker.sock"
	PodmanSocketPath = "/run/podman/podman.sock"
)

// Command is the adapter for Docker and Podman: the docker command line and
// Docker's compose program, against the engine's socket. It is the only code in
// onprem-ai-ctl that names a docker or compose command, flag or template.
type Command struct {
	// Name is the engine the machine records: Docker or Podman.
	Name string
	// Socket is the engine's socket where this program runs; empty is the
	// engine's default. The update job's container has the socket at Docker's
	// path whatever the engine.
	Socket string
	// Directory is the control plane's data folder, the compose
	// project's directory.
	Directory string
	// InstallDirectory holds the installed release's compose file
	// (compose.yaml) and the machine's compose.override.yaml when it has one:
	// the files of a command that names none (Release{}). The project
	// directory is the data folder, where compose finds no compose file.
	InstallDirectory string
	// Recreate makes every start recreate the containers it brings up
	// (Recreating).
	Recreate bool
	// DataFolder is the folder the control plane's data belongs in, which
	// container-admission-control hands to the update job; it is the same
	// whether the data is there yet or still in the install directory.
	DataFolder string
	// Run starts a program and answers its combined output; nil runs it for
	// real. The tests replace it.
	Run func(ctx context.Context, output io.Writer, environment []string, program string, arguments ...string) (string, error)
	// RunAttached starts a program with the caller's streams and answers its
	// exit code; nil runs it for real.
	RunAttached func(ctx context.Context, environment []string, program string, arguments []string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
	// ConfigDirectory is the docker command line's own configuration
	// directory (DOCKER_CONFIG); empty leaves the caller's. A systemd unit
	// with ProtectSystem=strict cannot write root's ~/.docker, so the keeper
	// points it into the install directory.
	ConfigDirectory string
}

// SocketPath is the socket the docker command line is pointed at.
func (c Command) SocketPath() string {
	switch {
	case c.Socket != "":
		return c.Socket
	case c.Name == Podman:
		return PodmanSocketPath
	}
	return DockerSocketPath
}

// Words is the engine's name as an operator reads it.
func (c Command) Words() string {
	if c.Name == Podman {
		return "Podman"
	}
	return "Docker"
}

// passedEnvironment are the variables of this process the docker command line
// gets: what it needs to run, and nothing compose would read as a value of the
// stack. Compose substitutes a variable of its own environment before the env
// file's, so a variable of the update job's container (CONTROL_PLANE_DATA_DIRECTORY,
// DISTRIBUTION_BASE_URL, SSL_CERT_FILE, HTTPS_PROXY) or of an operator's shell
// would give the same release another configuration than the keeper's start on
// the machine, and every start would recreate the services again. Every setting
// of the stack comes from the generated env file; the two folders are layout
// facts this program gives itself (folderEnvironment).
func passedEnvironment(entry string) bool {
	name, _, _ := strings.Cut(entry, "=")
	switch name {
	case "PATH", "HOME", "USER", "LANG", "TMPDIR", "XDG_RUNTIME_DIR", "DOCKER_CONFIG", "DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY":
		return true
	}
	return strings.HasPrefix(name, "LC_")
}

func (c Command) environment() []string {
	environment := make([]string, 0, 8)
	for _, entry := range os.Environ() {
		if !passedEnvironment(entry) || (c.ConfigDirectory != "" && strings.HasPrefix(entry, "DOCKER_CONFIG=")) {
			continue
		}
		environment = append(environment, entry)
	}
	environment = append(environment, "DOCKER_HOST=unix://"+c.SocketPath())
	environment = append(environment, c.folderEnvironment()...)
	if c.ConfigDirectory != "" {
		environment = append(environment, "DOCKER_CONFIG="+c.ConfigDirectory)
	}
	return environment
}

// folderEnvironment names the install directory and the data folder to
// compose, as the layout has them: facts of this program, not settings, so no
// file can lack them or carry an older value. They are process variables,
// which compose reads before the env file's.
func (c Command) folderEnvironment() []string {
	var environment []string
	if c.InstallDirectory != "" {
		environment = append(environment, InstallDirectoryVariable+"="+c.InstallDirectory)
	}
	if c.DataFolder != "" {
		environment = append(environment, DataFolderVariable+"="+c.DataFolder)
	}
	return environment
}

// The compose file's two folder variables (folderEnvironment).
const (
	InstallDirectoryVariable = "CONTROL_PLANE_INSTALL_DIRECTORY"
	DataFolderVariable       = "CONTROL_PLANE_DATA_DIRECTORY"
)

func (c Command) docker(ctx context.Context, output io.Writer, arguments ...string) (string, error) {
	run := c.Run
	if run == nil {
		run = runProgram
	}
	return run(ctx, output, c.environment(), "docker", arguments...)
}

// GeneratedEnvironmentFileName is the compose file's variables in the install
// directory, which onprem-ai-ctl generates (controlplane.Layout.EnvironmentFile).
const GeneratedEnvironmentFileName = "config.generated.env"

func (c Command) compose(ctx context.Context, release Release, output io.Writer, arguments ...string) (string, error) {
	return c.docker(ctx, output, append(c.composeBase(release), arguments...)...)
}

// composeBase is every compose command's start: the project, its directory,
// the generated variables file and the compose files.
func (c Command) composeBase(release Release) []string {
	full := []string{"compose", "--project-name", ProjectName, "--project-directory", c.Directory}
	// The generated variables file, once it exists. Until then (a machine
	// installed before 5.7.0, before its files were adopted) compose reads the
	// project directory's .env by itself, as it always did.
	if environmentFile := filepath.Join(c.Directory, GeneratedEnvironmentFileName); fileExists(environmentFile) {
		full = append(full, "--env-file", environmentFile)
	}
	for _, file := range c.files(release) {
		full = append(full, "--file", file)
	}
	return full
}

// files are a release's compose files; for the installed release (Release{})
// the install directory's compose.yaml and the machine's override.
func (c Command) files(release Release) []string {
	if len(release.Files) > 0 || c.InstallDirectory == "" {
		return release.Files
	}
	files := []string{filepath.Join(c.InstallDirectory, "compose.yaml")}
	if override := filepath.Join(c.InstallDirectory, "compose.override.yaml"); fileExists(override) {
		files = append(files, override)
	}
	return files
}

// Check answers nil when the docker command line, the engine's socket and
// Docker's compose program answer. On Podman the socket is started first.
func (c Command) Check(ctx context.Context) error {
	if c.Name == Podman {
		return c.checkPodman(ctx)
	}
	installHint, startHint := "Install Docker Engine (https://docs.docker.com/engine/install/)", "Start it (systemctl start docker)"
	if runtime.GOOS == "darwin" {
		installHint, startHint = "Install Docker Desktop (https://docs.docker.com/desktop/setup/install/mac-install/)", "Start Docker Desktop"
	}
	if _, err := c.docker(ctx, nil, "version", "--format", "{{.Client.Version}}"); err != nil && errors.Is(err, exec.ErrNotFound) {
		return &CheckError{Code: "docker-missing", Message: fmt.Sprintf("Docker is not installed on this machine (%v). %s and run the command again.", err, installHint)}
	}
	if _, err := c.docker(ctx, nil, "info", "--format", "{{.ServerVersion}}"); err != nil {
		return &CheckError{Code: "docker-not-running", Message: fmt.Sprintf("Docker is installed but its daemon does not answer (%v). %s and run the command again.", err, startHint)}
	}
	if _, err := c.docker(ctx, nil, "compose", "version"); err != nil {
		return &CheckError{Code: "docker-compose-missing", Message: fmt.Sprintf("Docker's compose plugin is missing (%v). Install the docker-compose-plugin package and run the command again.", err)}
	}
	return nil
}

// PodmanComposeInstallHint is how a Podman machine gets the two programs the
// control plane is driven with: the docker command line and Docker's compose
// program, both clients only.
const PodmanComposeInstallHint = "Install the docker command line and Docker's compose program. On Rocky Linux and RHEL, run these " +
	"two commands as root: first dnf config-manager --add-repo https://download.docker.com/linux/rhel/docker-ce.repo, " +
	"then dnf install -y docker-ce-cli docker-compose-plugin. They are only clients: they run no Docker daemon, and " +
	"drive Podman through its socket. Then run the command again."

func (c Command) checkPodman(ctx context.Context) error {
	if _, err := exec.LookPath("podman"); err != nil && c.Socket == "" {
		return &CheckError{Code: "podman-missing", Message: fmt.Sprintf("Podman is not installed on this machine (%v). Install it (dnf install podman) and run the command again.", err)}
	}
	if c.Socket == "" {
		// On the host the socket is systemd's; in the update job's container it
		// is mounted, and the host started it.
		if output, err := exec.CommandContext(ctx, "systemctl", "enable", "--now", "podman.socket").CombinedOutput(); err != nil { //nolint:gosec // a fixed command
			return &CheckError{Code: "podman-socket-not-started", Message: fmt.Sprintf("Podman's API socket could not be started (systemctl enable --now podman.socket: %v: %s). "+
				"Start it and run the command again.", err, strings.TrimSpace(string(output)))}
		}
	}
	if _, err := c.docker(ctx, nil, "version", "--format", "{{.Client.Version}}"); err != nil && errors.Is(err, exec.ErrNotFound) {
		return &CheckError{Code: "podman-docker-cli-missing", Message: "The docker command line is not on this machine. " + PodmanComposeInstallHint}
	}
	if _, err := c.docker(ctx, nil, "info", "--format", "{{.ServerVersion}}"); err != nil {
		return &CheckError{Code: "podman-not-answering", Message: fmt.Sprintf("Podman does not answer on %s (%v). Check it with podman info and systemctl status podman.socket, and run the command again.", c.SocketPath(), err)}
	}
	if _, err := c.docker(ctx, nil, "compose", "version"); err != nil {
		return &CheckError{Code: "podman-compose-missing", Message: fmt.Sprintf("Docker's compose program does not answer (%v). %s", err, PodmanComposeInstallHint)}
	}
	return nil
}

// CheckError is a refusal of Check: the engine or a tool is missing, which the
// operator fixes. Code is stable vocabulary.
type CheckError struct {
	Code    string
	Message string
}

func (e *CheckError) Error() string { return e.Message }

// Validate runs compose's own reading of the stack definition.
func (c Command) Validate(ctx context.Context, release Release) error {
	_, err := c.compose(ctx, release, nil, "config", "--quiet")
	return err
}

// PullImages downloads the release's images.
func (c Command) PullImages(ctx context.Context, release Release, output io.Writer) error {
	_, err := c.compose(ctx, release, output, "pull", "--quiet")
	return err
}

// ReleaseImages answers the image references compose reads from the
// release's stack definition, one per line of `compose config --images`.
// The output is combined with compose's warnings, which are sentences: a
// line with a space in it is never an image reference.
func (c Command) ReleaseImages(ctx context.Context, release Release) ([]string, error) {
	output, err := c.compose(ctx, release, nil, "config", "--images")
	if err != nil {
		return nil, err
	}
	var images []string
	for line := range strings.Lines(output) {
		if image := strings.TrimSpace(line); image != "" && !strings.ContainsAny(image, " \t") {
			images = append(images, image)
		}
	}
	return images, nil
}

// EngineProxy answers the engine's own proxy setting, the one the engine
// itself downloads images through, each value empty when the engine reports
// none.
//
// Verified on Docker: `docker info --format '{{json .}}'` answers the
// daemon's own three settings in the fields HTTPProxy, HTTPSProxy and
// NoProxy, which Docker fills from the daemon's environment (a daemon with
// no proxy answers empty ones, and a field the answer does not carry at all
// is read as unset here). Assumed for Podman: the stack drives Podman
// through its Docker-compatible socket with the same command, and that
// answer carries the same fields when the socket service's environment
// names a proxy (the [engine] env list in /etc/containers/containers.conf);
// a Podman answer without the fields is read as no proxy, which is always
// the safe reading, because the caller only explains a failed image
// download with this setting and never changes anything.
func (c Command) EngineProxy(ctx context.Context) (EngineProxySetting, error) {
	output, err := c.docker(ctx, nil, "info", "--format", "{{json .}}")
	if err != nil {
		return EngineProxySetting{}, err
	}
	var info struct {
		HTTPProxy  string `json:"HTTPProxy"`
		HTTPSProxy string `json:"HTTPSProxy"`
		NoProxy    string `json:"NoProxy"`
	}
	if err := json.Unmarshal([]byte(output), &info); err != nil {
		return EngineProxySetting{}, fmt.Errorf("could not read the engine's proxy setting from its own answer (%w): %s", err, firstLine(output))
	}
	return EngineProxySetting{HTTPProxy: info.HTTPProxy, HTTPSProxy: info.HTTPSProxy, NoProxy: info.NoProxy}, nil
}

// RunOnce runs a one-shot container of a service.
func (c Command) RunOnce(ctx context.Context, release Release, service string, command []string, output io.Writer) (string, error) {
	arguments := append([]string{"run", "--rm", "--no-deps", service}, command...)
	return c.compose(ctx, release, output, arguments...)
}

// StopRunOnce removes (with --force: stops first) the one-off containers of a
// service. Compose labels every container of `compose run` with the project,
// the service and oneoff=True; the labels are the plain way to find them,
// because the client that started one (and was ended by its context) is gone.
func (c Command) StopRunOnce(ctx context.Context, service string) error {
	found, err := c.docker(ctx, nil, "ps", "--all", "--quiet",
		"--filter", "label=com.docker.compose.project="+ProjectName,
		"--filter", "label=com.docker.compose.service="+service,
		"--filter", "label=com.docker.compose.oneoff=True")
	if err != nil {
		return fmt.Errorf("could not list the one-off containers of %s: %w", service, err)
	}
	var failures []error
	for _, container := range strings.Fields(found) {
		if _, err := c.docker(ctx, nil, "rm", "--force", container); err != nil {
			failures = append(failures, fmt.Errorf("container %s: %w", container, err))
		}
	}
	return errors.Join(failures...)
}

func waitSeconds(timeout time.Duration) string { return strconv.Itoa(int(timeout.Seconds())) }

// Recreating is this command with Recreate set.
func (c Command) Recreating() Stack {
	c.Recreate = true
	return c
}

// upArguments are compose up's arguments of a start, never pulling.
func (c Command) upArguments(timeout time.Duration) []string {
	arguments := []string{"up", "--detach", "--pull", "never", "--wait", "--wait-timeout", waitSeconds(timeout)}
	if c.Recreate {
		arguments = append(arguments, "--force-recreate")
	}
	return arguments
}

// StartAndWaitHealthy is compose up --wait, never pulling.
func (c Command) StartAndWaitHealthy(ctx context.Context, release Release, services []string, timeout time.Duration, output io.Writer) error {
	arguments := c.upArguments(timeout)
	if len(services) == 0 {
		arguments = append(arguments, "--remove-orphans")
	}
	_, err := c.compose(ctx, release, output, append(arguments, services...)...)
	return c.withUnhealthyNamed(ctx, release, err)
}

// StartService is compose up --no-deps for one service.
func (c Command) StartService(ctx context.Context, release Release, service string, timeout time.Duration) error {
	arguments := []string{"up", "--detach", "--no-deps", "--pull", "never", "--wait", "--wait-timeout", waitSeconds(timeout)}
	if c.Recreate {
		arguments = append(arguments, "--force-recreate")
	}
	_, err := c.compose(ctx, release, nil, append(arguments, service)...)
	return c.withUnhealthyNamed(ctx, release, err)
}

// RestartService restarts a service's container, then waits for it.
func (c Command) RestartService(ctx context.Context, service string, timeout time.Duration) error {
	if _, err := c.compose(ctx, Release{}, nil, "restart", service); err != nil {
		return err
	}
	return c.waitHealthy(ctx, service, timeout)
}

// waitHealthy waits until a service runs and is healthy (or has no health
// check), at most timeout, whatever ctx allows. compose has no wait without an
// up, and up could recreate the container RestartService promises to keep. A
// service that is not listed (its container is gone) counts against the same
// deadline, so the wait always ends.
func (c Command) waitHealthy(parent context.Context, service string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	last := "not listed"
	for {
		services, err := c.ListServices(ctx)
		if err != nil && ctx.Err() == nil {
			return err
		}
		for _, state := range services {
			if state.Service != service {
				continue
			}
			if state.Running() && (state.Health == "" || state.Health == "healthy") {
				return nil
			}
			last = state.Status
		}
		select {
		case <-ctx.Done():
			if errors.Is(parent.Err(), context.Canceled) {
				return parent.Err()
			}
			if parent.Err() != nil {
				return c.withUnhealthyNamed(parent, Release{},
					fmt.Errorf("%s did not become healthy before the command's own time ran out: %s", service, last))
			}
			return c.withUnhealthyNamed(parent, Release{},
				fmt.Errorf("%s did not become healthy within %s: %s", service, timeout, last))
		case <-time.After(healthPoll):
		}
	}
}

// healthPoll is how often waitHealthy asks the engine.
const healthPoll = 2 * time.Second

// withUnhealthyNamed turns a failed up into a NotHealthyError naming the
// services that are not healthy: compose's own text names the one it waited
// for, not why the others are not up.
func (c Command) withUnhealthyNamed(parent context.Context, release Release, err error) error {
	if err == nil {
		return nil
	}
	ctx, stop, interrupted := diagnosticsContext(parent)
	if interrupted {
		return err
	}
	defer stop()
	services, listErr := c.listServices(ctx, release)
	if listErr != nil {
		return fmt.Errorf("%w (the services could not be listed to say which is not healthy: %v)", err, listErr)
	}
	var notHealthy []ServiceState
	for _, state := range services {
		if !state.Finished() && (!state.Running() || (state.Health != "" && state.Health != "healthy")) {
			notHealthy = append(notHealthy, state)
		}
	}
	if len(notHealthy) == 0 {
		return err
	}
	return &NotHealthyError{Services: notHealthy, Err: err, Diagnostics: c.failedStartDiagnostics(ctx, release, services, notHealthy)}
}

// The limits of a failed start's diagnostics: how long reading them may take,
// whatever is left of the start's own deadline, and how many of a service's
// last log lines are read.
const (
	diagnosticsTimeout  = 90 * time.Second
	diagnosticsLogLines = "2000"
)

// diagnosticsContext is what a failed start's diagnostics are read on: a
// deadline of their own, because the start's deadline may be used up, which
// still ends when the person interrupts the command (the caller's context is
// cancelled rather than past its deadline). interrupted is true when that
// already happened: nothing is read then. A caller's deadline that passed
// before collection began hides a later interruption of its ancestors; the
// diagnosticsTimeout still bounds the reading then.
func diagnosticsContext(parent context.Context) (ctx context.Context, stop func(), interrupted bool) {
	if errors.Is(parent.Err(), context.Canceled) {
		return nil, nil, true
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), diagnosticsTimeout)
	stopWatching := context.AfterFunc(parent, func() {
		if errors.Is(parent.Err(), context.Canceled) {
			cancel()
		}
	})
	return ctx, func() { stopWatching(); cancel() }, false
}

// failedStartDiagnostics reads what every service said, while its container
// still exists: the list of all services, the engine's own record of each
// service that is not healthy (its health check's answers included), and each
// service's last log lines with their times. The services that are not healthy
// come first, so a reader, and a store with a limit, meets them first. A text
// the engine does not give is replaced by the reason, never left out silently.
func (c Command) failedStartDiagnostics(ctx context.Context, release Release, services, notHealthy []ServiceState) []DiagnosticFile {
	// A text the engine gave only in part ends with the reason it stopped.
	orNote := func(text string, err error) string {
		switch {
		case err == nil:
			return text
		case strings.TrimSpace(text) == "":
			return "(not read: " + err.Error() + ")"
		default:
			return strings.TrimRight(text, "\n") + "\n(the reading stopped before its end: " + err.Error() + ")\n"
		}
	}
	var list strings.Builder
	list.WriteString(orNote(c.compose(ctx, release, nil, "ps", "--all")))
	list.WriteString("\n")
	for _, state := range notHealthy {
		fmt.Fprintf(&list, "\n---- %s: the engine's record of its container ----\n", state.Service)
		container, err := c.compose(ctx, release, nil, "ps", "--all", "--quiet", state.Service)
		if container = firstLine(container); err != nil || container == "" {
			list.WriteString(orNote("(it has no container)", err) + "\n")
			continue
		}
		list.WriteString(orNote(c.docker(ctx, nil, "inspect", "--format", "{{json .State}}", container)) + "\n")
	}
	files := []DiagnosticFile{{
		Name:        "services.txt",
		Description: "Every service of the control plane when the start failed, and the engine's record of each one that was not healthy, with its health check's last answers.",
		Text:        list.String(),
	}}
	ordered := append([]ServiceState{}, notHealthy...)
	for _, state := range services {
		if !slices.ContainsFunc(notHealthy, func(other ServiceState) bool { return other.Service == state.Service }) {
			ordered = append(ordered, state)
		}
	}
	for _, state := range ordered {
		files = append(files, DiagnosticFile{
			Name:        "service-" + state.Service + ".log",
			Description: fmt.Sprintf("The last log lines of the service %s when the start failed (%s), each with its time.", state.Service, state.Status),
			Text:        orNote(c.compose(ctx, release, nil, "logs", "--no-color", "--no-log-prefix", "--timestamps", "--tail", diagnosticsLogLines, state.Service)),
		})
	}
	return files
}

// StopStack is compose stop: dependents first, each within its grace period.
func (c Command) StopStack(ctx context.Context) error {
	_, err := c.compose(ctx, Release{}, nil, "stop")
	return err
}

// composeService is one line of `compose ps --format json`.
type composeService struct {
	Service  string `json:"Service"`
	State    string `json:"State"`
	Health   string `json:"Health"`
	Status   string `json:"Status"`
	ExitCode int    `json:"ExitCode"`
	Labels   string `json:"Labels"`
}

// ListServices is compose ps --all, typed.
func (c Command) ListServices(ctx context.Context) ([]ServiceState, error) {
	return c.listServices(ctx, Release{})
}

func (c Command) listServices(ctx context.Context, release Release) ([]ServiceState, error) {
	output, err := c.compose(ctx, release, nil, "ps", "--all", "--format", "json")
	if err != nil {
		return nil, err
	}
	return parseServices(output)
}

// parseServices reads compose ps --format json: one object per line, or one
// array (older compose versions).
func parseServices(output string) ([]ServiceState, error) {
	var raw []composeService
	trimmed := strings.TrimSpace(output)
	switch {
	case trimmed == "":
	case strings.HasPrefix(trimmed, "["):
		if err := json.Unmarshal([]byte(trimmed), &raw); err != nil {
			return nil, fmt.Errorf("could not read the list of services (%w): %s", err, firstLine(trimmed))
		}
	default:
		for line := range strings.Lines(trimmed) {
			var service composeService
			if err := json.Unmarshal([]byte(line), &service); err != nil {
				return nil, fmt.Errorf("could not read the list of services (%w): %s", err, firstLine(line))
			}
			raw = append(raw, service)
		}
	}
	services := make([]ServiceState, 0, len(raw))
	for _, service := range raw {
		if service.Service == "" {
			continue
		}
		services = append(services, ServiceState{
			Service: service.Service, State: service.State, Health: service.Health,
			ExitCode: service.ExitCode, Status: service.Status, Labels: parseLabels(service.Labels),
		})
	}
	return services, nil
}

// parseLabels reads compose's label list, key=value pairs joined by commas.
// A value may itself hold a comma (depends_on lists), so only a comma followed
// by something that looks like a key starts a new pair.
func parseLabels(text string) map[string]string {
	labels := map[string]string{}
	key := ""
	for part := range strings.SplitSeq(text, ",") {
		name, value, found := strings.Cut(part, "=")
		if found && looksLikeLabelKey(name) {
			key = name
			labels[key] = value
			continue
		}
		if key != "" {
			labels[key] += "," + part
		}
	}
	return labels
}

func looksLikeLabelKey(name string) bool {
	if name == "" {
		return false
	}
	return strings.IndexFunc(name, func(character rune) bool { return !isLabelKeyCharacter(character) }) < 0
}

func isLabelKeyCharacter(character rune) bool {
	switch {
	case character == '.', character == '-', character == '_', character == '/':
		return true
	case character >= 'a' && character <= 'z', character >= 'A' && character <= 'Z', character >= '0' && character <= '9':
		return true
	}
	return false
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(text, "\n")
	if len(line) > 200 {
		line = line[:200]
	}
	return line
}

// Exec runs a command in a service.
func (c Command) Exec(ctx context.Context, service string, command []string) (string, error) {
	arguments := append([]string{"exec", "-T", service}, command...)
	return c.compose(ctx, Release{}, nil, arguments...)
}

// ExecAttached runs a command in a service with the caller's streams.
func (c Command) ExecAttached(ctx context.Context, service string, command []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	arguments := append(c.composeBase(Release{}), append([]string{"exec", "-T", service}, command...)...)
	run := c.RunAttached
	if run == nil {
		run = runProgramAttached
	}
	return run(ctx, c.environment(), "docker", arguments, stdin, stdout, stderr)
}

// Remove is compose down.
func (c Command) Remove(ctx context.Context, removeData bool) error {
	arguments := []string{"down", "--remove-orphans"}
	if removeData {
		arguments = append(arguments, "--volumes", "--rmi", "all")
	}
	_, err := c.compose(ctx, Release{}, nil, arguments...)
	return err
}

// UpdateJobLabel marks the update job's container (the container admission
// control sets it).
const UpdateJobLabel = "ai.onprem.update-job"

// RemoveFinishedUpdateJobs removes exited update jobs.
func (c Command) RemoveFinishedUpdateJobs(ctx context.Context) error {
	finished, err := c.docker(ctx, nil, "ps", "--all", "--quiet", "--filter", "label="+UpdateJobLabel, "--filter", "status=exited")
	if err != nil {
		return err
	}
	var failures []error
	for _, job := range strings.Fields(finished) {
		if _, err := c.docker(ctx, nil, "rm", job); err != nil {
			failures = append(failures, fmt.Errorf("update job %s: %w", job, err))
		}
	}
	return errors.Join(failures...)
}

// ControlPlaneImagePath is the control plane's images' path, whichever
// registry served them.
const ControlPlaneImagePath = "/platform/control-plane/"

// ControlPlaneImages lists the control plane's images by digest.
func (c Command) ControlPlaneImages(ctx context.Context) ([]string, error) {
	output, err := c.docker(ctx, nil, "image", "ls", "--digests", "--format", "{{.Repository}}@{{.Digest}}")
	if err != nil {
		return nil, err
	}
	var images []string
	for _, image := range strings.Fields(output) {
		if repository, _, found := strings.Cut(image, "@"); found && strings.Contains(repository, ControlPlaneImagePath) {
			images = append(images, image)
		}
	}
	return images, nil
}

// RemoveImage removes one image.
func (c Command) RemoveImage(ctx context.Context, image string) error {
	_, err := c.docker(ctx, nil, "image", "rm", image)
	return err
}

// ServiceLogHint names the command that shows a service's log.
func (c Command) ServiceLogHint(service string) string {
	return serviceLogHint(c.SocketPath(), service)
}

// serviceLogHint is the one text of the log command, for the adapter and the
// fake alike.
func serviceLogHint(socket, service string) string {
	return fmt.Sprintf("sudo DOCKER_HOST=unix://%s docker compose --project-name %s logs %s", socket, ProjectName, service)
}

// RunOnceContainersHint names the command that removes the one-off containers
// of a service, for the message of a failure that could not remove them.
func (c Command) RunOnceContainersHint(service string) string {
	return runOnceContainersHint(c.SocketPath(), service)
}

// runOnceContainersHint is the one text of that command, for the adapter and
// the fake alike. The command substitution runs inside sh, so it reaches the
// engine's socket too.
func runOnceContainersHint(socket, service string) string {
	return fmt.Sprintf("sudo DOCKER_HOST=unix://%s sh -c 'docker rm --force $(docker ps --all --quiet --filter label=com.docker.compose.project=%s --filter label=com.docker.compose.service=%s --filter label=com.docker.compose.oneoff=True)'",
		socket, ProjectName, service)
}

// ExecHint names the command that runs a command in a service's container, for
// the message of a failure that tells the operator to run it by hand. The
// words are quoted for a shell.
func (c Command) ExecHint(service string, command []string) string {
	return execHint(c.SocketPath(), service, command)
}

func execHint(socket, service string, command []string) string {
	quoted := make([]string, len(command))
	for index, word := range command {
		quoted[index] = shellWord(word)
	}
	return fmt.Sprintf("sudo DOCKER_HOST=unix://%s docker compose --project-name %s exec -T %s %s", socket, ProjectName, service, strings.Join(quoted, " "))
}

// shellWord quotes a word for a shell: as it is when it holds only safe
// characters, else in single quotes.
func shellWord(word string) string {
	if word != "" && strings.Trim(word, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-./:=@") == "" {
		return word
	}
	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}

// AfterFirewallReload puts Podman's network entries back: Podman writes its
// networks' address ranges into firewalld at runtime, and a reload drops them.
// It needs the podman command, which the host has; the update job never
// reloads firewalld.
func (c Command) AfterFirewallReload(ctx context.Context) error {
	if c.Name != Podman {
		return nil
	}
	run := c.Run
	if run == nil {
		run = runProgram
	}
	_, err := run(ctx, nil, os.Environ(), "podman", "network", "reload", "--all")
	return err
}

// commandWaitDelay is how long a command waits, after its context ended and the
// program was killed, for the output pipes to close. The docker command line
// runs the compose plugin as a child process: the kill reaches only the command
// line, the plugin keeps the pipe open until its own work ends (a `compose run`
// until the container's command ends), and without this limit Run would wait
// for that, so a time limit would not end the call. After the delay Run closes
// the pipes and returns.
const commandWaitDelay = 5 * time.Second

type endAtDeadlineKey struct{}

// EndAtDeadline marks a context as a phase's time limit: a command started with
// it is ended for good when the context ends (commandWaitDelay), not left
// waiting for the engine's child processes. Only the update job's phases that
// have a time limit use it. Every other command keeps the behaviour it had
// before the limits: it waits for its pipes however long that takes, because a
// command without a limit that is cut off at some arbitrary time would lose
// output (an install's image download, a start that waits for health) that a
// caller reads to the end.
func EndAtDeadline(ctx context.Context) context.Context {
	return context.WithValue(ctx, endAtDeadlineKey{}, true)
}

// endsAtDeadline reports whether ctx came from EndAtDeadline.
func endsAtDeadline(ctx context.Context) bool {
	marked, _ := ctx.Value(endAtDeadlineKey{}).(bool)
	return marked
}

func runProgram(ctx context.Context, output io.Writer, environment []string, program string, arguments ...string) (string, error) {
	var captured bytes.Buffer
	command := exec.CommandContext(ctx, program, arguments...) //nolint:gosec // the engine's command line with the adapter's own arguments
	command.Env = environment
	if endsAtDeadline(ctx) {
		command.WaitDelay = commandWaitDelay
	}
	writer := io.Writer(&captured)
	if output != nil {
		writer = io.MultiWriter(&captured, output)
	}
	command.Stdout, command.Stderr = writer, writer
	err := command.Run()
	text := strings.TrimSpace(captured.String())
	var exitError *exec.ExitError
	switch {
	case errors.As(err, &exitError):
		return text, fmt.Errorf("%s %s exited with %d: %s", program, firstWords(arguments), exitError.ExitCode(), Reason(text))
	case err != nil:
		return text, fmt.Errorf("could not run %s: %w", program, err)
	}
	return text, nil
}

func runProgramAttached(ctx context.Context, environment []string, program string, arguments []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	command := exec.CommandContext(ctx, program, arguments...) //nolint:gosec // the engine's command line with the adapter's own arguments
	command.Env = environment
	if endsAtDeadline(ctx) {
		command.WaitDelay = commandWaitDelay
	}
	command.Stdin, command.Stdout, command.Stderr = stdin, stdout, stderr
	err := command.Run()
	var exitError *exec.ExitError
	if errors.As(err, &exitError) {
		return exitError.ExitCode(), nil
	}
	if err != nil {
		return 1, fmt.Errorf("could not run %s: %w", program, err)
	}
	return 0, nil
}

// firstWords is a command's first words, for its error: "compose up".
func firstWords(arguments []string) string {
	words := make([]string, 0, 3)
	for _, argument := range arguments {
		if strings.HasPrefix(argument, "-") || len(words) == 3 {
			break
		}
		words = append(words, argument)
	}
	return strings.Join(words, " ")
}

// progressWords mark a line of compose's progress, which says what it did and
// never why it stopped.
var progressWords = []string{" Creating", " Created", " Recreate", " Recreated", " Starting", " Started", " Waiting",
	" Healthy", " Pulling", " Pulled", " Running", " Stopping", " Stopped", " Removing", " Removed"}

// Reason is what a failed command said about why: its lines that are not
// progress, or its last line when every line is.
func Reason(text string) string {
	var kept []string
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		progress := line == ""
		for _, word := range progressWords {
			if strings.HasSuffix(" "+line, word) {
				progress = true
			}
		}
		if !progress {
			kept = append(kept, line)
		}
	}
	if len(kept) == 0 {
		return LastLines(text, 1)
	}
	return LastLines(strings.Join(kept, "\n"), 8)
}

// LastLines is the tail of a command's output, the part that says why.
func LastLines(text string, count int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) > count {
		lines = lines[len(lines)-count:]
	}
	return strings.Join(lines, "\n")
}

// fileExists says whether path names an existing file.
func fileExists(path string) bool {
	information, err := os.Stat(path)
	return err == nil && !information.IsDir()
}
