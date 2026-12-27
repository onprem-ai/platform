// The Docker runtime probe: an ordered sequence of checks and its trace.
// Each check runs in a fixed order; the first fatal failure short-circuits
// the rest (recorded as SKIPPED, naming what stopped them). A broken probe
// degrades to direct-process rather than crashing startup.

package containers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// The reason codes, pinned by tests.
const (
	reasonGPUNotSupportedInDockerMacOS   = "gpu-not-supported-in-docker-macos"
	reasonGPUNotSupportedInDockerDesktop = "gpu-not-supported-in-docker-desktop"
	ReasonGPUNotAvailableInDocker        = "gpu-not-available-in-docker"
	ReasonNvidiaRuntimeNotRegistered     = "nvidia-container-runtime-not-registered"
	ReasonAMDGPUDevicesNotAvailable      = "amd-gpu-devices-not-available-in-docker"
	reasonDockerNotInstalled             = "docker-not-installed"
	reasonSocketNotFound                 = "docker-socket-not-found"
	ReasonDaemonNotRunning               = "docker-daemon-not-running"
	reasonDaemonTimeout                  = "docker-daemon-timeout"
	reasonSocketPermissionDenied         = "docker-socket-permission-denied"
	reasonAPIVersionTooOld               = "docker-api-version-too-old"
	reasonAPIVersionUnreadable           = "docker-api-version-unreadable"
	// The node is configured to reach Docker through the admission control,
	// but its socket is missing or does not answer: the service is stopped.
	reasonAdmissionControlNotRunning = "container-admission-control-not-running"
	// The node is configured to reach Docker through the admission control,
	// but resolved another socket: a setting goes around it.
	reasonAdmissionControlBypassed     = "container-admission-control-bypassed"
	ReasonDockerProbeFailed            = "docker-probe-failed"
	ReasonVerificationImageUnavailable = "docker-verification-image-unavailable"
	ReasonVerificationContainerFailed  = "docker-verification-container-failed"
)

// Check statuses.
const (
	CheckStatusPassed  = "passed"
	CheckStatusFailed  = "failed"
	CheckStatusSkipped = "skipped"
)

// The execution classes.
const (
	ExecutionClassContainer     = "container"
	ExecutionClassDirectProcess = "direct-process"
)

// The node statuses.
const (
	NodeStatusAvailable     = "available"
	NodeStatusMisconfigured = "misconfigured"
	nodeStatusUnsupported   = "unsupported"
	NodeStatusFailed        = "failed"
)

// minimumDockerAPIVersion is the default minimum supported API version.
const minimumDockerAPIVersion = "1.44"

// maximumTestedDockerAPIVersion is the newest Engine API version this
// node's software was built and tested against. A daemon reporting a newer
// version still works (the API is backward-compatible), and the probe
// says so in its evidence rather than refusing: the operator sees the
// honest "newer than tested" note, and if anything behaves unexpectedly,
// the first fix is updating this node's software, not debugging the
// daemon.
const maximumTestedDockerAPIVersion = "1.55"

// candidateTraceDetailLimit caps the socket-candidate trace detail, the one
// check detail with its own limit above the redaction default: the trace is
// the entire point of the socket check — the operator-visible record of
// every place the node looked. Up to eight candidates can appear (override,
// DOCKER_HOST, proxy, standard, systemd, rootless-xdg, rootless-uid,
// docker-desktop); this limit is sized generously above that realistic worst
// case so the full list is never truncated.
const candidateTraceDetailLimit = 4000

// CheckResult is one check's outcome.
type CheckResult struct {
	Name                string
	Status              string
	Reason              string // the reason code on failure
	Message             string
	ElapsedMilliseconds int
}

// ProbeResult is the whole probe's outcome.
type ProbeResult struct {
	ExecutionClass      string
	NodeStatus          string
	ReasonCode          string
	Message             string
	Retryable           bool
	DockerAPIVersion    string
	DockerServerVersion string
	Trace               []CheckResult
}

// ProbeSettings carries what the probe reads from configuration. Everything
// socket-related is read through Getenv, so discovery and the probe agree
// on one source.
type ProbeSettings struct {
	// Getenv reads the process environment (DOCKER_API_SOCKET_PATH,
	// DOCKER_HOST, CONTAINER_ADMISSION_CONTROL_*, XDG_RUNTIME_DIR). Nil means os.Getenv.
	Getenv func(string) string
	// DockerAPIMinimumVersion is the minimum supported daemon API version;
	// empty means the default 1.44.
	DockerAPIMinimumVersion string
}

func (s ProbeSettings) getenv() func(string) string {
	if s.Getenv != nil {
		return s.Getenv
	}
	return os.Getenv
}

func (s ProbeSettings) minimumAPIVersion() string {
	if strings.TrimSpace(s.DockerAPIMinimumVersion) != "" {
		return strings.TrimSpace(s.DockerAPIMinimumVersion)
	}
	return minimumDockerAPIVersion
}

// admissionControlSocketPath reads the CONTAINER_ADMISSION_CONTROL_SOCKET_PATH setting.
func (s ProbeSettings) admissionControlSocketPath() string {
	return strings.TrimSpace(s.getenv()("CONTAINER_ADMISSION_CONTROL_SOCKET_PATH"))
}

// The check sequence, in order. Each check is a function taking the probe
// context; those that talk to the daemon receive the client through it.
type checkFunction func(ctx *probeContext) CheckResult

type probeContext struct {
	settings            ProbeSettings
	devices             []domain.ComputeDevice
	clientFactory       func(socketPath string) (DockerClient, error)
	socketPath          string
	dockerAPIVersion    string
	dockerServerVersion string
	client              DockerClient
	clientErr           error
}

// docker returns the lazily built client, dialing the socket a prior check
// found. The factory error is remembered so every daemon check sees it.
func (ctx *probeContext) docker() (DockerClient, error) {
	if ctx.client == nil && ctx.clientErr == nil {
		ctx.client, ctx.clientErr = ctx.clientFactory(ctx.socketPath)
	}
	return ctx.client, ctx.clientErr
}

// checkStep is one step of the probe's ordered sequence: the check's name
// and the function that runs it.
type checkStep struct {
	name     string
	function checkFunction
}

// checkSequence is the probe's ordered checks — the single source of truth
// for both the loop Probe runs and the name list, the one place each
// check's name and invocation live.
var checkSequence = []checkStep{
	{"host-platform-supports-containers", checkHostPlatform},
	{"docker-socket-present", checkSocketPresent},
	{"docker-daemon-reachable", checkDaemonReachable},
	{"docker-api-version-supported", checkAPIVersion},
	{"container-admission-control-configured", checkAdmissionControlConfigured},
	{"docker-not-desktop-on-linux", checkNotDesktopOnLinux},
	{"gpu-reachable-from-containers", checkGPUReachable},
}

// allCheckNames is every check the Docker runtime probe runs, in order —
// derived from the sequence, so the name list can never drift from the
// checks that actually run.
var allCheckNames = checkNames(checkSequence)

func checkNames(steps []checkStep) []string {
	names := make([]string, 0, len(steps))
	for _, step := range steps {
		names = append(names, step.name)
	}
	return names
}

// The seams, injectable for tests.
var (
	hostOperatingSystem = func() string {
		if runtime.GOOS == "darwin" {
			return "macos"
		}
		return runtime.GOOS
	}
	lookPath = func(name string) string {
		path, err := exec.LookPath(name)
		if err != nil {
			return ""
		}
		return path
	}
)

// checkTimer measures one check's elapsed time.
type checkTimer struct{ started time.Time }

func startCheck() checkTimer { return checkTimer{started: time.Now()} }

func (t checkTimer) elapsedMilliseconds() int {
	return int(time.Since(t.started).Milliseconds())
}

// Probe runs the check sequence once and returns the complete verdict. It
// never panics through to the caller: an unexpected failure inside a check
// degrades the node to direct-process with the complete reason.
func Probe(
	clientFactory func(socketPath string) (DockerClient, error),
	devices []domain.ComputeDevice,
	settings ProbeSettings,
) (result ProbeResult) {
	ctx := &probeContext{
		settings:      settings,
		devices:       devices,
		clientFactory: clientFactory,
	}
	trace := make([]CheckResult, 0, len(checkSequence))
	var firstFatal *CheckResult
	reasonCode := ""
	message := ""

	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				// A broken probe degrades to direct-process, never crashes startup.
				reasonCode = ReasonDockerProbeFailed
				message = redaction.RedactSensitiveDetailLine(
					fmt.Sprintf("the Docker runtime probe failed unexpectedly: %v", recovered),
					redaction.DefaultDetailLineLimit,
				)
				// The trace has exactly one entry per completed loop
				// iteration, in order, so its length is the index of the
				// check that was executing when the panic escaped — that
				// check ran and threw, it did not skip. Only what comes
				// after it never ran at all.
				remaining := allCheckNames[len(trace):]
				if len(remaining) > 0 {
					fatal := CheckResult{
						Name:                remaining[0],
						Status:              CheckStatusFailed,
						Message:             message,
						ElapsedMilliseconds: 0,
					}
					trace = append(trace, fatal)
					// The panic is that check's fatal result: the verdict
					// below must degrade to direct-process exactly as a
					// failed check does. A broken probe never reports the
					// node as available.
					firstFatal = &fatal
				} else {
					// The loop cannot complete every check and still panic
					// here, but if a future edit ever makes that reachable,
					// the probe still failed and the verdict must say so.
					firstFatal = &CheckResult{
						Name:                ReasonDockerProbeFailed,
						Status:              CheckStatusFailed,
						Message:             message,
						ElapsedMilliseconds: 0,
					}
				}
				for _, name := range remaining[1:] {
					trace = append(trace, CheckResult{
						Name:                name,
						Status:              CheckStatusSkipped,
						Message:             "short-circuited by docker-probe-failed",
						ElapsedMilliseconds: 0,
					})
				}
			}
		}()
		for _, check := range checkSequence {
			if firstFatal != nil {
				// Short-circuited: record as skipped, naming what stopped it.
				trace = append(trace, CheckResult{
					Name:                check.name,
					Status:              CheckStatusSkipped,
					Message:             fmt.Sprintf("short-circuited by %s", firstFatal.Name),
					ElapsedMilliseconds: 0,
				})
				continue
			}
			checkResult := check.function(ctx)
			trace = append(trace, checkResult)
			if checkResult.Status == CheckStatusFailed {
				fatal := checkResult
				firstFatal = &fatal
				reasonCode = checkResult.Reason
				message = checkResult.Message
			}
		}
	}()

	// The available verdict requires a clean pass: no fatal check, and no
	// failure reason recorded by the panic recovery (which knows the probe
	// failed even in the corner where no check result could be built).
	if firstFatal == nil && reasonCode == "" {
		return ProbeResult{
			ExecutionClass:      ExecutionClassContainer,
			NodeStatus:          NodeStatusAvailable,
			Retryable:           true,
			DockerAPIVersion:    ctx.dockerAPIVersion,
			DockerServerVersion: ctx.dockerServerVersion,
			Trace:               trace,
		}
	}
	return ProbeResult{
		ExecutionClass:      ExecutionClassDirectProcess,
		NodeStatus:          nodeStatusForFailure(reasonCode),
		ReasonCode:          reasonCode,
		Message:             message,
		Retryable:           reasonRetryable(reasonCode),
		DockerAPIVersion:    ctx.dockerAPIVersion,
		DockerServerVersion: ctx.dockerServerVersion,
		Trace:               trace,
	}
}

// nodeStatusForFailure decides the status from the reason code: a condition
// the host can never satisfy is unsupported, a broken probe is failed, and
// every other condition is one an operator can fix on this host.
func nodeStatusForFailure(reasonCode string) string {
	switch reasonCode {
	case reasonGPUNotSupportedInDockerMacOS, reasonGPUNotSupportedInDockerDesktop:
		return nodeStatusUnsupported
	case ReasonDockerProbeFailed:
		return NodeStatusFailed
	default:
		return NodeStatusMisconfigured
	}
}

// reasonRetryable: a condition the host can never satisfy is never worth
// retrying.
func reasonRetryable(reasonCode string) bool {
	return !strings.Contains(reasonCode, "not-supported")
}

// DeclaredExecutionClass is the execution class this node actually declares:
// the Docker probe's finding combined with the operator's EXECUTION_CLASS pin,
// in exactly one place. "auto" means the probe decides — Docker
// available → container, else direct-process. Pinning direct-process is
// always legal, because every host can run a supervised process; pinning
// container never silently upgrades the class here — a container pin the
// probe did not reach is refused by ContainerClassPinRefusal with the
// probe's own reason.
func DeclaredExecutionClass(probeResult *ProbeResult, executionClassOverride string) string {
	if probeResult == nil {
		return ExecutionClassDirectProcess
	}
	if executionClassOverride == ExecutionClassDirectProcess {
		return ExecutionClassDirectProcess
	}
	return probeResult.ExecutionClass
}

// ContainerClassPinRefusal is the startup refusal for EXECUTION_CLASS=container
// pinned on a host whose Docker probe did not reach the container class:
// a pinned class the host cannot serve fails startup with the probe's own
// reason rather than silently running the node in another class. Every other
// pin — "auto", or direct-process on any host — is servable and returns nil.
func ContainerClassPinRefusal(probeResult ProbeResult, executionClassOverride string) error {
	if executionClassOverride != ExecutionClassContainer {
		return nil
	}
	if DeclaredExecutionClass(&probeResult, executionClassOverride) == ExecutionClassContainer {
		return nil
	}
	return fmt.Errorf(
		"EXECUTION_CLASS=container was pinned but the Docker probe did not succeed: %s: %s",
		probeResult.ReasonCode, probeResult.Message,
	)
}

// daemonErrorOutcome is the single mapping from a failed daemon call to a
// reason code, shared by every check that talks to the daemon: an operator
// fixes a hang, a socket permission, a proxy permission, or a stopped
// daemon differently.
func daemonErrorOutcome(checkName string, err error, timer checkTimer) CheckResult {
	reason := ReasonDaemonNotRunning
	var netErr net.Error
	var apiErr *dockerAPIError
	switch {
	case errors.As(err, &netErr) && netErr.Timeout():
		reason = reasonDaemonTimeout
	case errors.Is(err, context.DeadlineExceeded):
		reason = reasonDaemonTimeout
	case permissionDenied(err):
		reason = reasonSocketPermissionDenied
	case errors.As(err, &apiErr) && (apiErr.StatusCode == 401 || apiErr.StatusCode == 403):
		// A bare unix socket never answers 401 or 403, but a restricted proxy
		// in front of it does, and that is the same operator problem.
		reason = reasonSocketPermissionDenied
	}
	// Every check detail is one redacted line, capped at the default.
	return CheckResult{
		Name:                checkName,
		Status:              CheckStatusFailed,
		Reason:              reason,
		Message:             redaction.RedactSensitiveDetailLine(err.Error(), redaction.DefaultDetailLineLimit),
		ElapsedMilliseconds: timer.elapsedMilliseconds(),
	}
}

// checkHostPlatform: macOS runs containers in a Linux VM with no accelerator
// passthrough; every other host passes (the desktop check catches the rest).
func checkHostPlatform(ctx *probeContext) CheckResult {
	timer := startCheck()
	operatingSystem := hostOperatingSystem()
	if operatingSystem == "macos" {
		return CheckResult{
			Name:   "host-platform-supports-containers",
			Status: CheckStatusFailed,
			Reason: reasonGPUNotSupportedInDockerMacOS,
			Message: redaction.RedactSensitiveDetailLine(
				"macOS executes containers inside a Linux virtual machine with no Metal "+
					"passthrough, so no GPU reaches a container",
				redaction.DefaultDetailLineLimit,
			),
			ElapsedMilliseconds: timer.elapsedMilliseconds(),
		}
	}
	return CheckResult{
		Name:   "host-platform-supports-containers",
		Status: CheckStatusPassed,
		Message: redaction.RedactSensitiveDetailLine(
			fmt.Sprintf("operating_system=%s", operatingSystem),
			redaction.DefaultDetailLineLimit,
		),
		ElapsedMilliseconds: timer.elapsedMilliseconds(),
	}
}

// checkSocketPresent: the full candidate discovery is the operator-visible
// record of every place the node looked.
func checkSocketPresent(ctx *probeContext) CheckResult {
	timer := startCheck()
	candidates := DiscoverSockets(ctx.settings.getenv())
	tried := SocketTrace(candidates)
	for _, candidate := range candidates {
		if candidate.Exists() {
			ctx.socketPath = candidate.Path
			// The candidate trace is the one check detail with its own
			// generous limit.
			return CheckResult{
				Name:   "docker-socket-present",
				Status: CheckStatusPassed,
				Message: redaction.RedactSensitiveDetailLine(
					fmt.Sprintf("using %s from %s; tried: %s",
						candidate.Path, candidate.Source, tried),
					candidateTraceDetailLimit,
				),
				ElapsedMilliseconds: timer.elapsedMilliseconds(),
			}
		}
	}
	// A node configured with the admission control looks at its socket
	// only; with that socket missing, the admission control is not running,
	// whatever Docker's own state.
	if expected := ctx.settings.admissionControlSocketPath(); expected != "" {
		return CheckResult{
			Name:   "docker-socket-present",
			Status: CheckStatusFailed,
			Reason: reasonAdmissionControlNotRunning,
			Message: redaction.RedactSensitiveDetailLine(
				fmt.Sprintf("the container admission control's socket %s does not exist; tried: %s", expected, tried),
				candidateTraceDetailLimit,
			),
			ElapsedMilliseconds: timer.elapsedMilliseconds(),
		}
	}
	// A docker binary with no socket is a stopped or misconfigured daemon;
	// no binary at all means Docker Engine is not installed.
	dockerBinary := lookPath("docker")
	reason := reasonSocketNotFound
	binaryDetail := fmt.Sprintf("docker binary at %s", dockerBinary)
	if dockerBinary == "" {
		reason = reasonDockerNotInstalled
		binaryDetail = "no docker binary on PATH"
	}
	return CheckResult{
		Name:   "docker-socket-present",
		Status: CheckStatusFailed,
		Reason: reason,
		// The not-found trace keeps the same generous limit.
		Message: redaction.RedactSensitiveDetailLine(
			fmt.Sprintf("no socket found; %s; tried: %s", binaryDetail, tried),
			candidateTraceDetailLimit,
		),
		ElapsedMilliseconds: timer.elapsedMilliseconds(),
	}
}

// checkDaemonReachable: the daemon must actually answer on the socket a
// prior check found.
func checkDaemonReachable(ctx *probeContext) CheckResult {
	timer := startCheck()
	client, err := ctx.docker()
	if err != nil {
		return daemonErrorOutcome("docker-daemon-reachable", err, timer)
	}
	if err := client.Ping(context.Background()); err != nil {
		outcome := daemonErrorOutcome("docker-daemon-reachable", err, timer)
		// On the admission control's socket, a socket that does not answer
		// is the admission control not running. A refusal it answers
		// (permission denied) stays what it is.
		if expected := ctx.settings.admissionControlSocketPath(); expected != "" &&
			ctx.socketPath == expected && outcome.Reason != reasonSocketPermissionDenied {
			outcome.Reason = reasonAdmissionControlNotRunning
		}
		return outcome
	}
	return CheckResult{
		Name:                "docker-daemon-reachable",
		Status:              CheckStatusPassed,
		ElapsedMilliseconds: timer.elapsedMilliseconds(),
	}
}

// checkAPIVersion: the daemon's reported version must meet the configured
// minimum. Absent, empty, and unparseable are not the same as a version
// that parsed and compared as old: they most plausibly mean the resolved
// socket is not answering as a Docker API at all.
func checkAPIVersion(ctx *probeContext) CheckResult {
	timer := startCheck()
	client, err := ctx.docker()
	if err != nil {
		return daemonErrorOutcome("docker-api-version-supported", err, timer)
	}
	version, err := client.DaemonVersion(context.Background())
	if err != nil {
		return daemonErrorOutcome("docker-api-version-supported", err, timer)
	}
	if !version.APIVersionReported {
		return CheckResult{
			Name:   "docker-api-version-supported",
			Status: CheckStatusFailed,
			Reason: reasonAPIVersionUnreadable,
			Message: redaction.RedactSensitiveDetailLine(
				"the daemon's /version response did not report a usable API version "+
					"(the ApiVersion key is absent from the response)",
				redaction.DefaultDetailLineLimit,
			),
			ElapsedMilliseconds: timer.elapsedMilliseconds(),
		}
	}
	apiVersion := version.APIVersion
	if apiVersion != "" {
		// Record what the daemon reported regardless of the comparison below.
		ctx.dockerAPIVersion = apiVersion
	}
	if version.ServerVersion != "" {
		ctx.dockerServerVersion = version.ServerVersion
	}
	parsedVersion, versionOK := parseDockerAPIVersion(apiVersion)
	if !versionOK {
		reported := "the ApiVersion value is empty"
		if !version.APIVersionNull && apiVersion != "" {
			reported = fmt.Sprintf("the ApiVersion value %q could not be parsed", apiVersion)
		} else if !version.APIVersionNull {
			reported = "the ApiVersion value is null"
		}
		return CheckResult{
			Name:   "docker-api-version-supported",
			Status: CheckStatusFailed,
			Reason: reasonAPIVersionUnreadable,
			Message: redaction.RedactSensitiveDetailLine(
				fmt.Sprintf(
					"the daemon's /version response did not report a usable API version (%s)", reported),
				redaction.DefaultDetailLineLimit,
			),
			ElapsedMilliseconds: timer.elapsedMilliseconds(),
		}
	}
	minimum := ctx.settings.minimumAPIVersion()
	parsedMinimum, minimumOK := parseDockerAPIVersion(minimum)
	if !minimumOK {
		// A configured minimum that does not parse silently disabled the
		// floor (the comparison against nothing passes for any daemon),
		// so an operator's typo in the setting removed the compatibility
		// check without a word. The unreadable configured minimum is the
		// check's failure, naming the setting to fix.
		return CheckResult{
			Name:   "docker-api-version-supported",
			Status: CheckStatusFailed,
			Reason: reasonAPIVersionUnreadable,
			Message: redaction.RedactSensitiveDetailLine(
				fmt.Sprintf(
					"this node's configured minimum Docker API version %q could not be read as a version; "+
						"fix the DOCKER_API_MINIMUM_VERSION setting (for example 1.44) and run "+operatormessage.ConfigApplyCommand,
					minimum),
				redaction.DefaultDetailLineLimit,
			),
			ElapsedMilliseconds: timer.elapsedMilliseconds(),
		}
	}
	if versionLess(parsedVersion, parsedMinimum) { //nolint:gocritic // the comparison is the check; the matrix test exercises both branches
		return CheckResult{
			Name:   "docker-api-version-supported",
			Status: CheckStatusFailed,
			Reason: reasonAPIVersionTooOld,
			Message: redaction.RedactSensitiveDetailLine(
				fmt.Sprintf("daemon reports API version %s; minimum supported is %s",
					apiVersion, minimum),
				redaction.DefaultDetailLineLimit,
			),
			ElapsedMilliseconds: timer.elapsedMilliseconds(),
		}
	}
	// A daemon newer than the tested ceiling: the check passes (the API is
	// backward-compatible), and the evidence says what the operator should
	// know, never a refusal for working software.
	if !versionLess(parsedVersion, mustParseVersion(maximumTestedDockerAPIVersion)) {
		return CheckResult{
			Name:   "docker-api-version-supported",
			Status: CheckStatusPassed,
			Message: redaction.RedactSensitiveDetailLine(
				fmt.Sprintf("api_version=%s server_version=%s (newer than the newest tested %s; the API is backward-compatible, and if anything behaves unexpectedly, update this node's software first)",
					apiVersion, ctx.dockerServerVersion, maximumTestedDockerAPIVersion),
				redaction.DefaultDetailLineLimit,
			),
			ElapsedMilliseconds: timer.elapsedMilliseconds(),
		}
	}
	return CheckResult{
		Name:   "docker-api-version-supported",
		Status: CheckStatusPassed,
		Message: redaction.RedactSensitiveDetailLine(
			fmt.Sprintf("api_version=%s server_version=%s",
				apiVersion, ctx.dockerServerVersion),
			redaction.DefaultDetailLineLimit,
		),
		ElapsedMilliseconds: timer.elapsedMilliseconds(),
	}
}

// checkAdmissionControlConfigured: a node with the container-admission-control configured
// reaches Docker through it alone. Discovery never offers another socket
// then (DiscoverSockets), so this check states which access the node uses,
// and fails only if the resolved socket is not the configured proxy.
func checkAdmissionControlConfigured(ctx *probeContext) CheckResult {
	timer := startCheck()
	expected := ctx.settings.admissionControlSocketPath()
	if expected == "" {
		return CheckResult{
			Name:   "container-admission-control-configured",
			Status: CheckStatusPassed,
			Message: redaction.RedactSensitiveDetailLine(
				"no container-admission-control configured; the node uses Docker's own socket",
				redaction.DefaultDetailLineLimit,
			),
			ElapsedMilliseconds: timer.elapsedMilliseconds(),
		}
	}
	if ctx.socketPath == expected {
		return CheckResult{
			Name:                "container-admission-control-configured",
			Status:              CheckStatusPassed,
			ElapsedMilliseconds: timer.elapsedMilliseconds(),
		}
	}
	return CheckResult{
		Name:   "container-admission-control-configured",
		Status: CheckStatusFailed,
		Reason: reasonAdmissionControlBypassed,
		Message: redaction.RedactSensitiveDetailLine(
			fmt.Sprintf("the container-admission-control is configured at %s, but the resolved socket is %s",
				expected, ctx.socketPath),
			redaction.DefaultDetailLineLimit,
		),
		ElapsedMilliseconds: timer.elapsedMilliseconds(),
	}
}

// checkNotDesktopOnLinux: Docker Desktop for Linux runs containers inside a
// VM, same as macOS, and cannot pass host accelerators through.
func checkNotDesktopOnLinux(ctx *probeContext) CheckResult {
	timer := startCheck()
	client, err := ctx.docker()
	if err != nil {
		return daemonErrorOutcome("docker-not-desktop-on-linux", err, timer)
	}
	facts, err := client.DaemonFacts(context.Background())
	if err != nil {
		return daemonErrorOutcome("docker-not-desktop-on-linux", err, timer)
	}
	operatingSystem := facts.OperatingSystem
	if hostOperatingSystem() == "linux" && strings.Contains(strings.ToLower(operatingSystem), "docker desktop") {
		return CheckResult{
			Name:   "docker-not-desktop-on-linux",
			Status: CheckStatusFailed,
			Reason: reasonGPUNotSupportedInDockerDesktop,
			Message: redaction.RedactSensitiveDetailLine(
				"Docker Desktop for Linux executes containers inside a virtual machine "+
					"and cannot pass host GPUs through; install Docker Engine",
				redaction.DefaultDetailLineLimit,
			),
			ElapsedMilliseconds: timer.elapsedMilliseconds(),
		}
	}
	return CheckResult{
		Name:   "docker-not-desktop-on-linux",
		Status: CheckStatusPassed,
		Message: redaction.RedactSensitiveDetailLine(
			fmt.Sprintf("operating_system=%s", operatingSystem),
			redaction.DefaultDetailLineLimit,
		),
		ElapsedMilliseconds: timer.elapsedMilliseconds(),
	}
}

// checkGPUReachable: whether the accelerators this node reported can reach a
// container. Having no accelerator is a hardware-inventory fact reported
// elsewhere, not a container-runtime fault, so the check is skipped then.
// Each vendor has its own remedy, so NVIDIA and AMD are distinguished from
// the generic case.
func checkGPUReachable(ctx *probeContext) CheckResult {
	timer := startCheck()
	accelerators := gpuDevices(ctx.devices)
	if len(accelerators) == 0 {
		return CheckResult{
			Name:   "gpu-reachable-from-containers",
			Status: CheckStatusSkipped,
			Message: redaction.RedactSensitiveDetailLine(
				"node reports no GPUs",
				redaction.DefaultDetailLineLimit,
			),
			ElapsedMilliseconds: timer.elapsedMilliseconds(),
		}
	}
	client, err := ctx.docker()
	if err != nil {
		return daemonErrorOutcome("gpu-reachable-from-containers", err, timer)
	}
	facts, err := client.DaemonFacts(context.Background())
	if err != nil {
		return daemonErrorOutcome("gpu-reachable-from-containers", err, timer)
	}
	vendors := map[string]bool{}
	vendorless := 0
	for _, device := range accelerators {
		if device.Vendor == nil || *device.Vendor == "" {
			// A GPU without a vendor fails the check by name, never
			// passes silently: the inventory cannot say how the GPU
			// would reach a container, and "reachable" is a claim this
			// check must not make about hardware it cannot classify.
			vendorless++
			continue
		}
		vendors[*device.Vendor] = true
	}
	if vendorless > 0 {
		return CheckResult{
			Name:   "gpu-reachable-from-containers",
			Status: CheckStatusFailed,
			Reason: ReasonGPUNotAvailableInDocker,
			Message: redaction.RedactSensitiveDetailLine(
				fmt.Sprintf("this node's GPU inventory reports %d GPU(s) without a vendor, so the node cannot tell whether they can reach a container. This is a defect in the node's own GPU inventory, not a configuration problem; an error report has been generated, so contact support with the error report id if it repeats",
					vendorless),
				redaction.DefaultDetailLineLimit,
			),
			ElapsedMilliseconds: timer.elapsedMilliseconds(),
		}
	}
	runtimes := map[string]bool{}
	for _, name := range facts.RegisteredRuntimes {
		runtimes[name] = true
	}
	if vendors["nvidia"] {
		if !runtimes["nvidia"] && !facts.ReadsCDISpecs {
			return CheckResult{
				Name:   "gpu-reachable-from-containers",
				Status: CheckStatusFailed,
				Reason: ReasonNvidiaRuntimeNotRegistered,
				Message: redaction.RedactSensitiveDetailLine(
					fmt.Sprintf("node reports NVIDIA GPUs but the daemon registers runtimes %s and no CDI spec directories",
						sortedQuoted(runtimes)),
					redaction.DefaultDetailLineLimit,
				),
				ElapsedMilliseconds: timer.elapsedMilliseconds(),
			}
		}
		delete(vendors, "nvidia")
	}
	if vendors["amd"] {
		// /dev is devtmpfs, backed by kernel memory like /proc and /sys, so
		// this stat cannot block on real disk I/O or a network mount.
		kfdState, kfdDetail := observePath("/dev/kfd")
		if kfdState != pathPresent {
			return CheckResult{
				Name:   "gpu-reachable-from-containers",
				Status: CheckStatusFailed,
				Reason: ReasonAMDGPUDevicesNotAvailable,
				Message: redaction.RedactSensitiveDetailLine(
					fmt.Sprintf("node reports AMD GPUs but /dev/kfd is %s",
						describePathState(kfdState, kfdDetail)),
					redaction.DefaultDetailLineLimit,
				),
				ElapsedMilliseconds: timer.elapsedMilliseconds(),
			}
		}
		delete(vendors, "amd")
	}
	if len(vendors) > 0 {
		return CheckResult{
			Name:   "gpu-reachable-from-containers",
			Status: CheckStatusFailed,
			Reason: ReasonGPUNotAvailableInDocker,
			Message: redaction.RedactSensitiveDetailLine(
				fmt.Sprintf("the node reports GPUs from vendor(s) %s, which cannot be "+
					"passed through to containers (NVIDIA and AMD GPUs are supported); "+
					"deploy this service to a node with NVIDIA or AMD GPUs",
					sortedQuoted(vendors)),
				redaction.DefaultDetailLineLimit,
			),
			ElapsedMilliseconds: timer.elapsedMilliseconds(),
		}
	}
	return CheckResult{
		Name:                "gpu-reachable-from-containers",
		Status:              CheckStatusPassed,
		ElapsedMilliseconds: timer.elapsedMilliseconds(),
	}
}

func sortedQuoted(set map[string]bool) string {
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	return "[" + strings.Join(names, ", ") + "]"
}

// parseDockerAPIVersion parses a dotted Docker API version into a
// comparable slice. A segment that is not a plain integer makes the whole
// version unusable: "1.44-beta" is a version this platform cannot interpret,
// not the same as version 1.
func parseDockerAPIVersion(version string) ([]int, bool) {
	// A pre-release suffix ("1.44-beta", "1.44rc2") is stripped before the
	// numeric comparison: a working daemon with a pre-release build tag
	// must not be refused over a suffix that names no API difference.
	if dash := strings.IndexAny(version, "-+"); dash >= 0 {
		version = version[:dash]
	}
	if suffix := strings.Index(version, "rc"); suffix > 0 {
		version = version[:suffix]
	}
	parts := strings.Split(version, ".")
	if len(parts) < 2 {
		return nil, false
	}
	parsed := make([]int, 0, len(parts))
	for _, part := range parts {
		number, err := strconv.Atoi(part)
		if err != nil {
			return nil, false
		}
		parsed = append(parsed, number)
	}
	return parsed, true
}

// mustParseVersion parses for the constant ceiling, failing loudly at
// startup if a developer typos the constant.
func mustParseVersion(version string) []int {
	parsed, ok := parseDockerAPIVersion(version)
	if !ok {
		panic("the Docker API version constant " + version + " does not parse; fix the constant")
	}
	return parsed
}

// versionLess compares two parsed versions element-wise.
func versionLess(version, minimum []int) bool {
	for i := 0; i < len(version) && i < len(minimum); i++ {
		if version[i] != minimum[i] {
			return version[i] < minimum[i]
		}
	}
	return len(version) < len(minimum)
}

// versionAtLeast compares dotted versions; an unparseable version is never
// at least the minimum.
func versionAtLeast(version, minimum string) bool {
	parsedVersion, versionOK := parseDockerAPIVersion(version)
	parsedMinimum, minimumOK := parseDockerAPIVersion(minimum)
	if !versionOK || !minimumOK {
		return false
	}
	return !versionLess(parsedVersion, parsedMinimum)
}

// OperatorNextStep is the operator's fix for one probe reason code — the
// container detection debug guide's own fixes in its own words, the one
// place the mapping lives. The detection chain's container capability and
// `onprem-ai-node doctor` both render it, so the panel, the CLI, and the guide can
// never disagree about what to do next.
func OperatorNextStep(reasonCode string) string {
	switch reasonCode {
	case reasonGPUNotSupportedInDockerMacOS:
		return "macOS runs containers inside a virtual machine that cannot pass GPUs " +
			"through; a Mac serves GPU workloads as host processes (the direct-process class), " +
			"and nothing to fix on this host changes that"
	case reasonGPUNotSupportedInDockerDesktop:
		return "replace Docker Desktop with Docker Engine on this host (Docker Desktop also " +
			"runs a virtual machine that cannot pass GPUs through), then run `onprem-ai-node " +
			"doctor` again"
	case ReasonNvidiaRuntimeNotRegistered:
		return "install the NVIDIA Container Toolkit and register it: `sudo nvidia-ctk runtime " +
			"configure --runtime=docker`, then `sudo systemctl restart docker`, then run " +
			"`onprem-ai-node doctor` again (under rootless Docker also set no-cgroups = true in " +
			"/etc/nvidia-container-runtime/config.toml and restart the user daemon)"
	case ReasonAMDGPUDevicesNotAvailable:
		return "confirm the amdgpu driver is loaded and that the account running the Docker " +
			"daemon belongs to the render and video groups, then run `onprem-ai-node doctor` again"
	case ReasonGPUNotAvailableInDocker:
		return "use direct-process execution for this GPU vendor, and send the probe trace to " +
			"support so the vendor can be added"
	case reasonDockerNotInstalled:
		return "install Docker Engine on this host, then run `onprem-ai-node doctor` again"
	case reasonSocketNotFound:
		return "point the node at the Docker socket: set DOCKER_HOST or DOCKER_API_SOCKET_PATH " +
			"in the node's environment (the probe's trace lists every path it tried), then " +
			"restart this node"
	case ReasonDaemonNotRunning:
		return "start the Docker service (`sudo systemctl start docker && sudo systemctl " +
			"enable docker`; for a rootless daemon `systemctl --user start docker` and " +
			"`loginctl enable-linger \"$USER\"`), then run `onprem-ai-node doctor` again"
	case reasonDaemonTimeout:
		return "check this host's load and the Docker daemon's health, then restart Docker; " +
			"raise DOCKER_PROBE_TIMEOUT_SECONDS only on a host known to be slow at boot"
	case reasonSocketPermissionDenied:
		return "authorize the node's service account for the Docker socket the probe's trace " +
			"names (with a restricted proxy: ensure the proxy is running and its socket is " +
			"owned by the service account; do not add the account to the docker group, that " +
			"grants effective root), then run `onprem-ai-node doctor` again"
	case reasonAPIVersionTooOld:
		return "upgrade Docker Engine on this host to a release providing API 1.44 or newer " +
			"(`docker version --format '{{.Server.APIVersion}}`' shows what it answers now), " +
			"then run `onprem-ai-node doctor` again"
	case reasonAPIVersionUnreadable:
		return "confirm the resolved socket really is a Docker API (`curl -s --unix-socket " +
			"<socket> http://localhost/version` shows what answered); a proxy or a wrong " +
			"socket path is the usual cause, then run `onprem-ai-node doctor` again"
	case reasonAdmissionControlNotRunning:
		return "the container admission control is not running on this inference node, so the node " +
			"has no way to reach Docker; start it with `sudo systemctl enable --now " +
			"onprem-ai-container-admission-control`, then run `onprem-ai-node doctor` again"
	case reasonAdmissionControlBypassed:
		return "this inference node reaches Docker through a socket other than its docker " +
			"admission control's (CONTAINER_ADMISSION_CONTROL_SOCKET_PATH), which goes around the " +
			"checks it makes; remove the DOCKER_HOST or DOCKER_API_SOCKET_PATH override from " +
			"/etc/onprem-ai/inference-node/config.env (or from the older /etc/onprem-ai/inference-node.env, " +
			"if it is set there), run `" + operatormessage.ConfigApplyCommand + "`, then run `onprem-ai-node doctor` again"
	default:
		return "the container detection debug guide (this control plane's documentation) " +
			"lists the fix for reason " + reasonCode
	}
}
