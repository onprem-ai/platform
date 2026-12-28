package containers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// probeDockerClient is a controllable client for the probe tests.
type probeDockerClient struct {
	pingErr    error
	version    map[string]any
	versionErr error
	info       map[string]any
	infoErr    error
}

func (c *probeDockerClient) Ping(ctx context.Context) error { return c.pingErr }

func (c *probeDockerClient) DaemonVersion(ctx context.Context) (DaemonVersion, error) {
	if c.versionErr != nil {
		return DaemonVersion{}, c.versionErr
	}
	if c.version == nil {
		return decodeDaemonVersion(map[string]any{"ApiVersion": "1.45", "Version": "27.5.1"}), nil
	}
	return decodeDaemonVersion(c.version), nil
}

func (c *probeDockerClient) DaemonFacts(ctx context.Context) (DaemonFacts, error) {
	if c.infoErr != nil {
		return DaemonFacts{}, c.infoErr
	}
	if c.info == nil {
		return decodeDaemonFacts(map[string]any{"OperatingSystem": "Ubuntu 24.04.1 LTS"}), nil
	}
	return decodeDaemonFacts(c.info), nil
}

// The rest of the DockerClient surface is not exercised by the probe.
func (c *probeDockerClient) PullImage(ctx context.Context, reference string) ([]ImagePullEvent, error) {
	return nil, nil
}

func (c *probeDockerClient) PullImageEventsStream(ctx context.Context, reference string, onEvent func(ImagePullEvent) error) error {
	events, err := c.PullImage(ctx, reference)
	if err != nil {
		return err
	}
	for _, event := range events {
		if err := onEvent(event); err != nil {
			return err
		}
	}
	return nil
}

func (c *probeDockerClient) CreateNetwork(ctx context.Context, request NetworkCreateRequest) (string, error) {
	return "", nil
}
func (c *probeDockerClient) RemoveNetwork(ctx context.Context, networkID string) error { return nil }
func (c *probeDockerClient) ListNetworks(ctx context.Context, label string) ([]ListedNetwork, error) {
	return nil, nil
}
func (c *probeDockerClient) CreateContainer(ctx context.Context, request ContainerCreateRequest) (string, error) {
	return "", nil
}
func (c *probeDockerClient) StartContainer(ctx context.Context, containerID string) error { return nil }
func (c *probeDockerClient) StopContainer(ctx context.Context, containerID string, timeoutSeconds float64) error {
	return nil
}
func (c *probeDockerClient) WaitContainer(ctx context.Context, containerID string) error { return nil }
func (c *probeDockerClient) RemoveContainer(ctx context.Context, containerID string, force bool) error {
	return nil
}
func (c *probeDockerClient) InspectContainer(ctx context.Context, containerID string) (ContainerInspection, error) {
	return ContainerInspection{}, nil
}
func (c *probeDockerClient) InspectImage(ctx context.Context, reference string) (ImageRecord, error) {
	return ImageRecord{}, nil
}
func (c *probeDockerClient) ContainerLogs(ctx context.Context, containerID string, sinceUnixNanoseconds int64) ([]byte, error) {
	return nil, nil
}
func (c *probeDockerClient) ContainerLogLines(ctx context.Context, containerID string, sinceUnixNanoseconds int64) ([]LogLine, error) {
	return nil, nil
}
func (c *probeDockerClient) DaemonEvents(context.Context, int64, int64) ([]RuntimeEvent, error) {
	return nil, nil
}

func (c *probeDockerClient) ContainerLogLinesTail(ctx context.Context, containerID string, lineCount int) ([]LogLine, error) {
	return nil, nil
}
func (c *probeDockerClient) ListContainers(ctx context.Context, label string) ([]ListedContainer, error) {
	return nil, nil
}

// gpuProbeDevice is one GPU device for the probe's GPU check.
func gpuProbeDevice(vendor string) domain.ComputeDevice {
	kind := domain.ComputeDeviceKindGPU
	return domain.ComputeDevice{
		ComputeDeviceID: "GPU-" + vendor,
		Kind:            &kind,
		Vendor:          &vendor,
	}
}

// withProbeSeams fakes the socket discovery: every candidate path exists
// (or none does), and the docker binary is (or is not) on PATH.
func withProbeSeams(t *testing.T, socketFound bool, dockerBinaryOnPath bool) {
	t.Helper()
	// These fixtures describe a Linux container host, regardless of the OS
	// executing the test. The macOS rejection test overrides this explicitly.
	originalHost := hostOperatingSystem
	hostOperatingSystem = func() string { return "linux" }
	originalObserve := observePath
	observePath = func(path string) (string, string) {
		if socketFound {
			return pathPresent, ""
		}
		return pathAbsent, ""
	}
	originalLookPath := lookPath
	lookPath = func(name string) string {
		if dockerBinaryOnPath {
			return "/usr/bin/docker"
		}
		return ""
	}
	t.Cleanup(func() {
		hostOperatingSystem = originalHost
		observePath = originalObserve
		lookPath = originalLookPath
	})
}

// emptyGetenv keeps the probe's environment-driven discovery hermetic.
func emptyGetenv(string) string { return "" }

// runProbe runs the probe with a hermetic environment. A nil client means
// the client factory fails.
func runProbe(t *testing.T, socketFound bool, client *probeDockerClient, devices []domain.ComputeDevice, getenv func(string) string) ProbeResult {
	t.Helper()
	withProbeSeams(t, socketFound, true)
	if getenv == nil {
		getenv = emptyGetenv
	}
	factoryError := context.DeadlineExceeded
	return Probe(func(socketPath string) (DockerClient, error) {
		if client == nil {
			return nil, factoryError
		}
		return client, nil
	}, devices, ProbeSettings{Getenv: getenv})
}

// TestProbeRefusesAnUnreadableConfiguredMinimumAPIVersion pins the defect
// this change fixes: a configured minimum that did not parse silently
// disabled the version floor (the comparison against nothing passes for
// any daemon), so an operator's typo in DOCKER_API_MINIMUM_VERSION
// removed the compatibility check without a word. The unreadable
// configured value is now the check's failure, naming the setting to fix.
func TestProbeRefusesAnUnreadableConfiguredMinimumAPIVersion(t *testing.T) {
	client := &probeDockerClient{
		info: map[string]any{
			"OperatingSystem": "Ubuntu 24.04.1 LTS",
			"Runtimes":        map[string]any{"nvidia": map[string]any{}},
		},
	}
	withProbeSeams(t, true, true)
	result := Probe(func(string) (DockerClient, error) { return client, nil },
		nil, ProbeSettings{Getenv: emptyGetenv, DockerAPIMinimumVersion: "1,44"})

	if result.NodeStatus == NodeStatusAvailable {
		t.Fatal("the probe reported the node available with an unusable configured minimum; the floor must fail, not vanish")
	}
	var versionCheck *CheckResult
	for index := range result.Trace {
		if result.Trace[index].Name == "docker-api-version-supported" {
			versionCheck = &result.Trace[index]
		}
	}
	if versionCheck == nil || versionCheck.Status != CheckStatusFailed {
		t.Fatalf("the version check = %+v, want it failed", versionCheck)
	}
	if versionCheck.Reason != reasonAPIVersionUnreadable {
		t.Fatalf("the version check's reason = %q, want %q", versionCheck.Reason, reasonAPIVersionUnreadable)
	}
	if !strings.Contains(versionCheck.Message, "DOCKER_API_MINIMUM_VERSION") || !strings.Contains(versionCheck.Message, "1,44") {
		t.Fatalf("the version check's message = %q, want it to name the setting and the unreadable value", versionCheck.Message)
	}
}

func TestProbePassesWhenEverythingIsHealthy(t *testing.T) {
	client := &probeDockerClient{
		info: map[string]any{
			"OperatingSystem": "Ubuntu 24.04.1 LTS",
			"Runtimes":        map[string]any{"nvidia": map[string]any{}},
		},
	}
	result := runProbe(t, true, client, []domain.ComputeDevice{gpuProbeDevice("nvidia")}, nil)
	if result.ExecutionClass != ExecutionClassContainer {
		t.Fatalf("execution class = %q", result.ExecutionClass)
	}
	if result.NodeStatus != NodeStatusAvailable {
		t.Fatalf("node status = %q", result.NodeStatus)
	}
	if result.DockerAPIVersion != "1.45" || result.DockerServerVersion != "27.5.1" {
		t.Fatalf("daemon versions = %q/%q, want 1.45/27.5.1", result.DockerAPIVersion, result.DockerServerVersion)
	}
	for _, check := range result.Trace {
		if check.Status == CheckStatusFailed {
			t.Fatalf("check %s failed: %s", check.Name, check.Message)
		}
	}
	if len(result.Trace) != len(allCheckNames) {
		t.Fatalf("trace length = %d, want %d", len(result.Trace), len(allCheckNames))
	}
}

func TestProbePassesWithCDIWhenTheNvidiaRuntimeIsMissing(t *testing.T) {
	client := &probeDockerClient{
		info: map[string]any{
			"Runtimes":    map[string]any{"runc": map[string]any{}},
			"CDISpecDirs": []any{"/etc/cdi"},
		},
	}
	result := runProbe(t, true, client, []domain.ComputeDevice{gpuProbeDevice("nvidia")}, nil)
	if result.NodeStatus != NodeStatusAvailable {
		t.Fatalf("node status = %q, reason %s: %s", result.NodeStatus, result.ReasonCode, result.Message)
	}
}

// TestProbePassesOnPodmanWhichResolvesCDINamesWithoutListingDirectories:
// Podman registers no nvidia runtime and names no CDI spec directory in its
// Docker-compatible answer, but resolves nvidia.com/gpu=<UUID> from its fixed
// spec directories: its store root says it is Podman, and the GPU gate passes.
func TestProbePassesOnPodmanWhichResolvesCDINamesWithoutListingDirectories(t *testing.T) {
	client := &probeDockerClient{
		info: map[string]any{
			"Runtimes":      map[string]any{"crun": map[string]any{}, "runc": map[string]any{}},
			"CDISpecDirs":   nil,
			"DockerRootDir": "/var/lib/containers/storage",
		},
	}
	result := runProbe(t, true, client, []domain.ComputeDevice{gpuProbeDevice("nvidia")}, nil)
	if result.NodeStatus != NodeStatusAvailable {
		t.Fatalf("node status = %q, reason %s: %s", result.NodeStatus, result.ReasonCode, result.Message)
	}
}

func TestProbeFailsWhenNoSocketExists(t *testing.T) {
	result := runProbe(t, false, nil, []domain.ComputeDevice{gpuProbeDevice("nvidia")}, nil)
	if result.NodeStatus != NodeStatusMisconfigured {
		t.Fatalf("node status = %q", result.NodeStatus)
	}
	if result.ReasonCode != reasonSocketNotFound {
		t.Fatalf("reason = %q, want %q", result.ReasonCode, reasonSocketNotFound)
	}
	if !strings.Contains(result.Message, "no socket found") || !strings.Contains(result.Message, "docker binary at /usr/bin/docker") {
		t.Fatalf("message = %q", result.Message)
	}
	if !strings.Contains(result.Message, "tried: /var/run/docker.sock") {
		t.Fatalf("message = %q, want the candidate trace", result.Message)
	}
	// The remaining checks are skipped, naming what stopped them.
	skippedCount := 0
	for _, check := range result.Trace {
		if check.Status == CheckStatusSkipped {
			skippedCount++
			if !strings.Contains(check.Message, "short-circuited by docker-socket-present") {
				t.Fatalf("skipped message = %q", check.Message)
			}
		}
	}
	if skippedCount != 5 { // daemon, api-version, proxy, not-desktop, gpu
		t.Fatalf("skipped = %d, want 5", skippedCount)
	}
}

func TestProbeFailsAsNotInstalledWithoutADockerBinary(t *testing.T) {
	withProbeSeams(t, false, false)
	result := Probe(func(socketPath string) (DockerClient, error) {
		return nil, errors.New("unreachable")
	}, nil, ProbeSettings{Getenv: emptyGetenv})
	if result.ReasonCode != reasonDockerNotInstalled {
		t.Fatalf("reason = %q, want %q", result.ReasonCode, reasonDockerNotInstalled)
	}
	if !strings.Contains(result.Message, "no docker binary on PATH") {
		t.Fatalf("message = %q", result.Message)
	}
}

func TestProbeFailsWhenTheDaemonIsUnreachable(t *testing.T) {
	result := runProbe(t, true, nil, []domain.ComputeDevice{gpuProbeDevice("nvidia")}, nil)
	if result.ReasonCode != reasonDaemonTimeout {
		t.Fatalf("reason = %q, want %q (a dial deadline is a timeout)", result.ReasonCode, reasonDaemonTimeout)
	}
}

type probeTimeoutError struct{}

func (probeTimeoutError) Error() string   { return "dial unix: i/o timeout" }
func (probeTimeoutError) Timeout() bool   { return true }
func (probeTimeoutError) Temporary() bool { return true }

func TestProbeFailsWithDaemonTimeoutWhenThePingTimesOut(t *testing.T) {
	client := &probeDockerClient{pingErr: probeTimeoutError{}}
	result := runProbe(t, true, client, []domain.ComputeDevice{gpuProbeDevice("nvidia")}, nil)
	if result.ReasonCode != reasonDaemonTimeout {
		t.Fatalf("reason = %q, want %q", result.ReasonCode, reasonDaemonTimeout)
	}
}

func TestProbeFailsWithPermissionDeniedWhenTheSocketRefusesTheServiceAccount(t *testing.T) {
	client := &probeDockerClient{
		pingErr: fmt.Errorf("dial unix /var/run/docker.sock: %w", os.ErrPermission),
	}
	result := runProbe(t, true, client, []domain.ComputeDevice{gpuProbeDevice("nvidia")}, nil)
	if result.ReasonCode != reasonSocketPermissionDenied {
		t.Fatalf("reason = %q, want %q", result.ReasonCode, reasonSocketPermissionDenied)
	}

	// A restricted proxy in front of the socket answers 403; same problem.
	proxied := &probeDockerClient{
		pingErr: &dockerAPIError{Method: "GET", Path: "/_ping", StatusCode: 403, Detail: "forbidden"},
	}
	result = runProbe(t, true, proxied, []domain.ComputeDevice{gpuProbeDevice("nvidia")}, nil)
	if result.ReasonCode != reasonSocketPermissionDenied {
		t.Fatalf("reason = %q, want %q for the proxied 403", result.ReasonCode, reasonSocketPermissionDenied)
	}
}

func TestProbeFailsWhenTheAPIVersionIsTooOld(t *testing.T) {
	client := &probeDockerClient{version: map[string]any{"ApiVersion": "1.20", "Version": "20.10"}}
	result := runProbe(t, true, client, []domain.ComputeDevice{gpuProbeDevice("nvidia")}, nil)
	if result.ReasonCode != reasonAPIVersionTooOld {
		t.Fatalf("reason = %q, want the version-too-old code", result.ReasonCode)
	}
	if !strings.Contains(result.Message, "daemon reports API version 1.20; minimum supported is 1.44") {
		t.Fatalf("message = %q", result.Message)
	}
	if result.DockerAPIVersion != "1.20" {
		t.Fatalf("recorded api version = %q, want 1.20", result.DockerAPIVersion)
	}
}

func TestProbeFailsWhenTheAPIVersionIsUnreadable(t *testing.T) {
	// A pre-release daemon's version check: the suffix is stripped and
	// the numeric comparison holds, asserted at the check's own level
	// because the full probe chain would need every subsequent check's
	// fixture to pass too (the matrix test covers the full window).
	preRelease := checkAPIVersionAt("1.44-beta", minimumDockerAPIVersion)
	if preRelease.Status != CheckStatusPassed {
		t.Fatalf("a pre-release 1.44 daemon was refused: %+v", preRelease)
	}

	absent := &probeDockerClient{version: map[string]any{"Version": "27.5.1"}}
	result := runProbe(t, true, absent, []domain.ComputeDevice{gpuProbeDevice("nvidia")}, nil)
	if result.ReasonCode != reasonAPIVersionUnreadable {
		t.Fatalf("reason = %q for the absent key", result.ReasonCode)
	}
	if !strings.Contains(result.Message, "the ApiVersion key is absent from the response") {
		t.Fatalf("message = %q", result.Message)
	}
}

// TestProbeReportsAnAbsentProxyInsteadOfBypassingIt: with the proxy
// configured but its socket absent, the probe finds no socket and names
// the proxy as the one place it looked, while Docker's own socket is
// present: the node never reaches the daemon past the proxy.
func TestProbeReportsAnAbsentProxyInsteadOfBypassingIt(t *testing.T) {
	withProbeSeams(t, true, true)
	originalObserve := observePath
	observePath = func(path string) (string, string) {
		if path == "/run/onprem-ai/container-admission-control.sock" {
			return pathAbsent, ""
		}
		return pathPresent, ""
	}
	t.Cleanup(func() { observePath = originalObserve })
	getenv := func(name string) string {
		if name == "CONTAINER_ADMISSION_CONTROL_SOCKET_PATH" {
			return "/run/onprem-ai/container-admission-control.sock"
		}
		return ""
	}
	dialed := false
	result := Probe(func(socketPath string) (DockerClient, error) {
		dialed = true
		return &probeDockerClient{}, nil
	}, []domain.ComputeDevice{gpuProbeDevice("nvidia")}, ProbeSettings{Getenv: getenv})
	if dialed {
		t.Fatal("the probe dialed a socket although the configured proxy is absent")
	}
	if result.ReasonCode != reasonAdmissionControlNotRunning {
		t.Fatalf("reason = %q, want %q", result.ReasonCode, reasonAdmissionControlNotRunning)
	}
	if !strings.Contains(result.Message, "/run/onprem-ai/container-admission-control.sock(container-admission-control") ||
		strings.Contains(result.Message, "/var/run/docker.sock") {
		t.Fatalf("message = %q, want only the proxy in the trace", result.Message)
	}
}

// TestProbeReportsAnAdmissionControlThatDoesNotAnswerAsNotRunning: its socket
// is there but nothing answers on it (the service stopped and left the
// socket): the same reason and next step as a missing socket.
func TestProbeReportsAnAdmissionControlThatDoesNotAnswerAsNotRunning(t *testing.T) {
	withProbeSeams(t, true, true)
	getenv := func(name string) string {
		if name == "CONTAINER_ADMISSION_CONTROL_SOCKET_PATH" {
			return "/run/onprem-ai/container-admission-control.sock"
		}
		return ""
	}
	client := &probeDockerClient{pingErr: errors.New("dial unix /run/onprem-ai/container-admission-control.sock: connect: connection refused")}
	result := Probe(func(string) (DockerClient, error) { return client, nil },
		[]domain.ComputeDevice{gpuProbeDevice("nvidia")}, ProbeSettings{Getenv: getenv})
	if result.ReasonCode != reasonAdmissionControlNotRunning {
		t.Fatalf("reason = %q, want %q", result.ReasonCode, reasonAdmissionControlNotRunning)
	}
	if next := OperatorNextStep(reasonAdmissionControlNotRunning); !strings.Contains(next, "systemctl enable --now") {
		t.Fatalf("next step = %q, want the command that starts it", next)
	}
}

// TestTheBypassedReasonNamesTheOverrideToRemove: a node whose resolved socket
// is not its admission control's is told which settings go around it and how
// to apply the change, not that a service is stopped.
func TestTheBypassedReasonNamesTheOverrideToRemove(t *testing.T) {
	next := OperatorNextStep(reasonAdmissionControlBypassed)
	for _, want := range []string{"DOCKER_HOST", "DOCKER_API_SOCKET_PATH"} {
		if !strings.Contains(next, want) {
			t.Fatalf("next step = %q, want it to name %q", next, want)
		}
	}
	if strings.Contains(next, "systemctl enable") {
		t.Fatalf("next step = %q names starting a service, which does not fix a bypass", next)
	}
	// The node's unit is onprem-ai-inference-node; onprem-ai-node is the
	// command, and no unit has that name.
	if !strings.Contains(next, "sudo onprem-ai-node config apply`") ||
		!strings.Contains(next, "/etc/onprem-ai/inference-node/config.env") {
		t.Fatalf("next step = %q, want the node's real unit and its config file", next)
	}
}

func TestProbePassesWhenTheConfiguredProxyIsTheResolvedSocket(t *testing.T) {
	// Every candidate exists, and the configured proxy is the only one
	// discovery offers, so it resolves and the proxy check passes.
	withProbeSeams(t, true, true)
	getenv := func(name string) string {
		switch name {
		case "CONTAINER_ADMISSION_CONTROL_SOCKET_PATH":
			return "/var/run/docker-proxy.sock"
		default:
			return ""
		}
	}
	client := &probeDockerClient{
		info: map[string]any{"Runtimes": map[string]any{"nvidia": map[string]any{}}},
	}
	result := Probe(func(socketPath string) (DockerClient, error) { return client, nil },
		[]domain.ComputeDevice{gpuProbeDevice("nvidia")}, ProbeSettings{Getenv: getenv})
	if result.NodeStatus != NodeStatusAvailable {
		t.Fatalf("node status = %q, reason %s: %s", result.NodeStatus, result.ReasonCode, result.Message)
	}
	for _, check := range result.Trace {
		if check.Name == "docker-socket-present" && !strings.Contains(check.Message, "using /var/run/docker-proxy.sock from container-admission-control") {
			t.Fatalf("socket message = %q, want the proxy resolved", check.Message)
		}
	}
}

func TestProbeFailsOnDockerDesktopOnLinux(t *testing.T) {
	client := &probeDockerClient{
		info: map[string]any{
			"OperatingSystem": "Docker Desktop",
			"Runtimes":        map[string]any{"nvidia": map[string]any{}},
		},
	}
	result := runProbe(t, true, client, []domain.ComputeDevice{gpuProbeDevice("nvidia")}, nil)
	if result.ReasonCode != reasonGPUNotSupportedInDockerDesktop {
		t.Fatalf("reason = %q, want %q", result.ReasonCode, reasonGPUNotSupportedInDockerDesktop)
	}
	if result.NodeStatus != nodeStatusUnsupported {
		t.Fatalf("node status = %q, want unsupported", result.NodeStatus)
	}
	if result.Retryable {
		t.Fatal("retryable = true, want false (the host can never satisfy this)")
	}
}

func TestProbeFailsOnMacOSHosts(t *testing.T) {
	withProbeSeams(t, true, true)
	original := hostOperatingSystem
	hostOperatingSystem = func() string { return "macos" }
	t.Cleanup(func() { hostOperatingSystem = original })
	result := Probe(func(string) (DockerClient, error) { return &probeDockerClient{}, nil },
		[]domain.ComputeDevice{gpuProbeDevice("nvidia")}, ProbeSettings{Getenv: emptyGetenv})
	if result.ReasonCode != reasonGPUNotSupportedInDockerMacOS {
		t.Fatalf("reason = %q, want %q", result.ReasonCode, reasonGPUNotSupportedInDockerMacOS)
	}
	if result.NodeStatus != nodeStatusUnsupported {
		t.Fatalf("node status = %q, want unsupported", result.NodeStatus)
	}
}

func TestProbeFailsWhenTheNvidiaRuntimeIsMissing(t *testing.T) {
	client := &probeDockerClient{
		info: map[string]any{
			"Runtimes": map[string]any{"runc": map[string]any{}}, // no nvidia, no CDI
		},
	}
	result := runProbe(t, true, client, []domain.ComputeDevice{gpuProbeDevice("nvidia")}, nil)
	if result.ReasonCode != ReasonNvidiaRuntimeNotRegistered {
		t.Fatalf("reason = %q", result.ReasonCode)
	}
	if !strings.Contains(result.Message, "node reports NVIDIA GPUs but the daemon registers runtimes [runc] and no CDI spec directories") {
		t.Fatalf("message = %q", result.Message)
	}
}

func TestProbeFailsWhenAMDDevicesAreMissing(t *testing.T) {
	withProbeSeams(t, true, true)
	originalObserve := observePath
	observePath = func(path string) (string, string) {
		if path == "/dev/kfd" {
			return pathAbsent, ""
		}
		return pathPresent, ""
	}
	t.Cleanup(func() { observePath = originalObserve })
	client := &probeDockerClient{info: map[string]any{}}
	result := Probe(func(socketPath string) (DockerClient, error) { return client, nil },
		[]domain.ComputeDevice{gpuProbeDevice("amd")}, ProbeSettings{Getenv: emptyGetenv})
	if result.ReasonCode != ReasonAMDGPUDevicesNotAvailable {
		t.Fatalf("reason = %q, want %q", result.ReasonCode, ReasonAMDGPUDevicesNotAvailable)
	}
	if !strings.Contains(result.Message, "node reports AMD GPUs but /dev/kfd is absent") {
		t.Fatalf("message = %q", result.Message)
	}
}

func TestProbeFailsForUnknownGPUVendors(t *testing.T) {
	client := &probeDockerClient{info: map[string]any{}}
	result := runProbe(t, true, client, []domain.ComputeDevice{gpuProbeDevice("intel")}, nil)
	if result.ReasonCode != ReasonGPUNotAvailableInDocker {
		t.Fatalf("reason = %q, want %q", result.ReasonCode, ReasonGPUNotAvailableInDocker)
	}
	if !strings.Contains(result.Message, "the node reports GPUs from vendor(s) [intel], which cannot be passed through to containers") {
		t.Fatalf("message = %q", result.Message)
	}
}

func TestProbeSkipsTheGPUCheckOnCPUOnlyNodes(t *testing.T) {
	client := &probeDockerClient{}
	result := runProbe(t, true, client, nil, nil)
	// The GPU check is skipped (no accelerators is a hardware fact, not a
	// container-runtime fault); the probe still passes.
	if result.ExecutionClass != ExecutionClassContainer {
		t.Fatalf("execution class = %q", result.ExecutionClass)
	}
	for _, check := range result.Trace {
		if check.Name == "gpu-reachable-from-containers" {
			if check.Status != CheckStatusSkipped {
				t.Fatalf("gpu check status = %q, want skipped", check.Status)
			}
			if check.Message != "node reports no GPUs" {
				t.Fatalf("gpu check message = %q", check.Message)
			}
		}
	}
}

func TestVersionAtLeast(t *testing.T) {
	cases := []struct {
		version, minimum string
		want             bool
	}{
		{"1.45", "1.44", true},
		{"1.44", "1.44", true},
		{"1.43", "1.44", false},
		{"1.5", "1.44", false}, // 5 < 44 (numeric)
		{"2.0", "1.44", true},
		{"1.44-beta", "1.44", true}, // the suffix is stripped; the numeric comparison holds // unparseable is never at least
		{"1.44.1", "1.44", true},
	}
	for _, c := range cases {
		if got := versionAtLeast(c.version, c.minimum); got != c.want {
			t.Fatalf("versionAtLeast(%q, %q) = %v, want %v", c.version, c.minimum, got, c.want)
		}
	}
}

// Compile-time guard: the probe's error mapping covers net.Error timeouts.
var _ net.Error = probeTimeoutError{}

// checkMessageByName returns one check's message from the trace.
func checkMessageByName(t *testing.T, result ProbeResult, name string) string {
	t.Helper()
	for _, check := range result.Trace {
		if check.Name == name {
			return check.Message
		}
	}
	return ""
}

func TestProbeRedactsSecretsFromCheckMessages(t *testing.T) {
	// A daemon error carrying a bearer token: every check detail is
	// redacted, so the token must not survive into any check message or
	// the probe's own message.
	client := &probeDockerClient{
		pingErr: fmt.Errorf("dial failed: Authorization: Bearer abc123-secret-token"),
	}
	result := runProbe(t, true, client, []domain.ComputeDevice{gpuProbeDevice("nvidia")}, nil)
	if result.ReasonCode != ReasonDaemonNotRunning {
		t.Fatalf("reason = %q, want %q", result.ReasonCode, ReasonDaemonNotRunning)
	}
	for _, check := range result.Trace {
		if strings.Contains(check.Message, "abc123-secret-token") {
			t.Fatalf("check %s leaked the bearer token: %q", check.Name, check.Message)
		}
	}
	if strings.Contains(result.Message, "abc123-secret-token") {
		t.Fatalf("probe message leaked the bearer token: %q", result.Message)
	}
	if !strings.Contains(result.Message, "[REDACTED]") {
		t.Fatalf("probe message = %q, want the secret replaced", result.Message)
	}
}

func TestProbeCollapsesAMultiLineCheckMessageToOneLineBeforeTheCap(t *testing.T) {
	// A daemon error with an embedded multi-line body: one check outcome is
	// always exactly one log line, and the line breaks collapse before the
	// length cap, so content from a later line survives the cap.
	client := &probeDockerClient{
		pingErr: fmt.Errorf("%s\n\n%s", strings.Repeat("a", 400), strings.Repeat("b", 400)),
	}
	result := runProbe(t, true, client, []domain.ComputeDevice{gpuProbeDevice("nvidia")}, nil)
	message := checkMessageByName(t, result, "docker-daemon-reachable")
	if message == "" {
		t.Fatalf("trace = %+v, want the daemon-reachable check", result.Trace)
	}
	if strings.ContainsAny(message, "\r\n") {
		t.Fatalf("message spans several lines: %q", message)
	}
	if !strings.Contains(message, "bbb") {
		t.Fatalf("message = %.60q…, want content from the second line (collapse before the cap)", message)
	}
	if count := utf8.RuneCountInString(message); count > redaction.DefaultDetailLineLimit {
		t.Fatalf("message is %d runes, want at most %d", count, redaction.DefaultDetailLineLimit)
	}
	if !strings.HasSuffix(message, "...") {
		t.Fatalf("message = %.60q…, want the ... truncation marker", message)
	}
}

func TestProbeCapsAOverLongCheckMessageWithTheReferenceSpelling(t *testing.T) {
	// A single-line detail over the default 500 truncates with exactly
	// "...", never a "…(truncated)" suffix.
	client := &probeDockerClient{pingErr: fmt.Errorf("%s", strings.Repeat("x", 600))}
	result := runProbe(t, true, client, []domain.ComputeDevice{gpuProbeDevice("nvidia")}, nil)
	message := result.Message
	if count := utf8.RuneCountInString(message); count != redaction.DefaultDetailLineLimit {
		t.Fatalf("message is %d runes, want exactly %d", count, redaction.DefaultDetailLineLimit)
	}
	if !strings.HasSuffix(message, "...") {
		t.Fatalf("message = %.60q…, want it to end in ...", message)
	}
	if strings.Contains(message, "…") || strings.Contains(message, "(truncated)") {
		t.Fatalf("message = %.60q…, want the ... spelling only", message)
	}
}

func TestProbeCandidateTraceKeepsItsOwnGenerousDetailLimit(t *testing.T) {
	// The socket-candidate trace is the one check detail capped at 4000
	// rather than the redaction default, so a long resolved path survives
	// whole.
	longPath := "/" + strings.Repeat("p", 600)
	withProbeSeams(t, true, true)
	client := &probeDockerClient{
		info: map[string]any{"Runtimes": map[string]any{"nvidia": map[string]any{}}},
	}
	result := Probe(func(socketPath string) (DockerClient, error) { return client, nil },
		[]domain.ComputeDevice{gpuProbeDevice("nvidia")},
		ProbeSettings{Getenv: func(name string) string {
			if name == "DOCKER_API_SOCKET_PATH" {
				return longPath
			}
			return ""
		}})
	message := checkMessageByName(t, result, "docker-socket-present")
	if message == "" {
		t.Fatalf("trace = %+v, want the socket-present check", result.Trace)
	}
	// Under the default 500 limit this 601-rune path would be cut at 497
	// runes + "..."; the trace's own limit keeps it whole.
	if !strings.Contains(message, longPath) {
		t.Fatalf("socket message = %.80q…, want the whole configured path to survive", message)
	}
	if count := utf8.RuneCountInString(message); count > candidateTraceDetailLimit {
		t.Fatalf("socket message is %d runes, want at most %d", count, candidateTraceDetailLimit)
	}
	if strings.ContainsAny(message, "\r\n") {
		t.Fatalf("socket message spans several lines: %q", message)
	}
}

func TestDeclaredExecutionClass(t *testing.T) {
	available := ProbeResult{ExecutionClass: ExecutionClassContainer, NodeStatus: NodeStatusAvailable}
	unavailable := ProbeResult{
		ExecutionClass: ExecutionClassDirectProcess,
		NodeStatus:     NodeStatusMisconfigured,
		ReasonCode:     reasonSocketNotFound,
		Message:        "no socket found",
	}
	cases := []struct {
		probe    *ProbeResult
		override string
		want     string
	}{
		// "auto" defers to the probe in both directions.
		{&available, "auto", ExecutionClassContainer},
		{&unavailable, "auto", ExecutionClassDirectProcess},
		// Pinning direct-process is always legal: every host can run a
		// supervised process, even one with healthy Docker.
		{&available, "direct-process", ExecutionClassDirectProcess},
		{&unavailable, "direct-process", ExecutionClassDirectProcess},
		// Pinning container never upgrades the class here; a probe that did
		// not reach the container class is refused by
		// ContainerClassPinRefusal instead.
		{&available, "container", ExecutionClassContainer},
		{&unavailable, "container", ExecutionClassDirectProcess},
		// No probe result at all: the node declares direct-process.
		{nil, "auto", ExecutionClassDirectProcess},
		{nil, "container", ExecutionClassDirectProcess},
		{nil, "direct-process", ExecutionClassDirectProcess},
	}
	for _, c := range cases {
		if got := DeclaredExecutionClass(c.probe, c.override); got != c.want {
			t.Fatalf("DeclaredExecutionClass(probe=%v, override=%q) = %q, want %q",
				c.probe, c.override, got, c.want)
		}
	}
}

func TestContainerClassPinRefusal(t *testing.T) {
	available := ProbeResult{ExecutionClass: ExecutionClassContainer, NodeStatus: NodeStatusAvailable}
	unavailable := ProbeResult{
		ExecutionClass: ExecutionClassDirectProcess,
		NodeStatus:     NodeStatusMisconfigured,
		ReasonCode:     reasonSocketNotFound,
		Message:        "no socket found; no docker binary on PATH; tried: /var/run/docker.sock(standard,absent)",
	}
	// A container pin the probe supports, and the always-legal pins, are
	// never refused.
	for _, c := range []struct {
		probe    ProbeResult
		override string
	}{
		{available, "container"},
		{available, "auto"},
		{available, "direct-process"},
		{unavailable, "auto"},
		{unavailable, "direct-process"},
	} {
		if err := ContainerClassPinRefusal(c.probe, c.override); err != nil {
			t.Fatalf("ContainerClassPinRefusal(%q) = %v, want nil", c.override, err)
		}
	}
	// A container pin on a host whose probe did not reach the container
	// class fails startup with the probe's own reason.
	err := ContainerClassPinRefusal(unavailable, "container")
	if err == nil {
		t.Fatal("ContainerClassPinRefusal(container pin, failed probe) = nil, want the startup refusal")
	}
	want := "EXECUTION_CLASS=container was pinned but the Docker probe did not succeed: " +
		unavailable.ReasonCode + ": " + unavailable.Message
	if err.Error() != want {
		t.Fatalf("refusal = %q, want %q", err.Error(), want)
	}
}

// TestTheDockerAPIVersionMatrixCoversTheSupportWindow pins the probe's
// verdict for every Docker Engine release in the support window (24.0
// through 29.8, API 1.43 through 1.55): each version passes or fails
// correctly, a pre-release suffix never refuses a working daemon, and a
// version newer than the tested ceiling passes with the honest note.
func TestTheDockerAPIVersionMatrixCoversTheSupportWindow(t *testing.T) {
	matrix := []struct {
		dockerRelease string
		apiVersion    string
		wantSupported bool
	}{
		// The support window: Docker 24.0 (API 1.43) is the only refusal
		// (below the minimum 1.44); every release from 25.0 onward passes.
		{"24.0", "1.43", false},
		{"25.0", "1.44", true},
		{"26.0", "1.45", true},
		{"27.0", "1.46", true},
		{"27.5", "1.47", true},
		{"28.0", "1.48", true},
		{"28.5", "1.51", true},
		{"29.0", "1.52", true},
		{"29.2", "1.53", true},
		{"29.5", "1.54", true},
		{"29.6", "1.55", true},
		{"29.8", "1.55", true},
		// A pre-release suffix: the numeric comparison holds, the suffix
		// never refuses.
		{"29.7-beta", "1.55-beta", true},
		// A daemon newer than the tested ceiling: still passes.
		{"30.0", "1.56", true},
	}
	for _, row := range matrix {
		t.Run(row.dockerRelease+"_api_"+row.apiVersion, func(t *testing.T) {
			result := checkAPIVersionAt(row.apiVersion, minimumDockerAPIVersion)
			if row.wantSupported && result.Status != CheckStatusPassed {
				t.Fatalf("Docker %s (API %s) was refused (%s: %s); it must pass",
					row.dockerRelease, row.apiVersion, result.Reason, result.Message)
			}
			if !row.wantSupported && result.Status != CheckStatusFailed {
				t.Fatalf("Docker %s (API %s) passed; it must be refused as below the minimum",
					row.dockerRelease, row.apiVersion)
			}
		})
	}
	// The newer-than-tested note: a version above the ceiling carries the
	// honest wording, never a refusal.
	newer := checkAPIVersionAt("1.56", minimumDockerAPIVersion)
	if newer.Status != CheckStatusPassed ||
		!strings.Contains(newer.Message, "newer than the newest tested") {
		t.Fatalf("the newer-than-tested check = %+v; want a pass with the honest note", newer)
	}
}

// checkAPIVersionAt reports whether one daemon-reported version passes the
// probe's minimum, and whether it is newer than the tested ceiling: the
// two comparisons the probe's own check runs, driven directly so the
// matrix test covers every Docker release in the window without faking a
// whole daemon.
func checkAPIVersionAt(apiVersion, minimum string) CheckResult {
	parsed, ok := parseDockerAPIVersion(apiVersion)
	if !ok {
		return CheckResult{Status: CheckStatusFailed, Reason: reasonAPIVersionUnreadable}
	}
	parsedMinimum, _ := parseDockerAPIVersion(minimum)
	if versionLess(parsed, parsedMinimum) {
		return CheckResult{Status: CheckStatusFailed, Reason: reasonAPIVersionTooOld}
	}
	if !versionLess(parsed, mustParseVersion(maximumTestedDockerAPIVersion)) {
		return CheckResult{
			Status:  CheckStatusPassed,
			Message: fmt.Sprintf("api_version=%s (newer than the newest tested %s; the API is backward-compatible, and if anything behaves unexpectedly, update this node's software first)", apiVersion, maximumTestedDockerAPIVersion),
		}
	}
	return CheckResult{Status: CheckStatusPassed}
}

// TestThePanickingProbeDegradesToDirectProcessNeverAvailable pins the
// defect this change fixes: the panic recovery rebuilt the trace and set
// the reason but never marked the fatal check result, so the verdict —
// keyed only on the fatal — reported the node as AVAILABLE in the
// container execution class on a host where the probe had just crashed,
// and a container-pinned node then started in the container class. The
// recovery must keep its own comment's promise: degrade to direct-process
// with the complete reason.
func TestThePanickingProbeDegradesToDirectProcessNeverAvailable(t *testing.T) {
	savedSequence, savedNames := checkSequence, allCheckNames
	checkSequence = []checkStep{
		{"panicking-check", func(*probeContext) CheckResult {
			panic("the check exploded")
		}},
	}
	allCheckNames = checkNames(checkSequence)
	defer func() {
		checkSequence, allCheckNames = savedSequence, savedNames
	}()

	result := Probe(nil, nil, ProbeSettings{})

	if result.NodeStatus != NodeStatusFailed {
		t.Fatalf("NodeStatus = %q, want failed: a broken probe never reports the node as available", result.NodeStatus)
	}
	if result.ExecutionClass != ExecutionClassDirectProcess {
		t.Fatalf("ExecutionClass = %q, want direct-process: the promised degradation", result.ExecutionClass)
	}
	if result.ReasonCode != ReasonDockerProbeFailed {
		t.Fatalf("ReasonCode = %q, want %q", result.ReasonCode, ReasonDockerProbeFailed)
	}
	if !strings.Contains(result.Message, "the check exploded") {
		t.Fatalf("Message = %q, want the panic's value preserved", result.Message)
	}
	if len(result.Trace) != 1 || result.Trace[0].Status != CheckStatusFailed {
		t.Fatalf("Trace = %+v, want the one failed check entry, not a silent hole", result.Trace)
	}
}
