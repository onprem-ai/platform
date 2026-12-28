package containers

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// verificationDockerClient is a controllable client for the verification
// tests, implementing the full DockerClient seam.
type verificationDockerClient struct {
	pullError    error
	pulledImages []string
	info         map[string]any
	infoError    error
	created      []ContainerCreateRequest
	createError  error
	started      []string
	startError   error
	// keepRunning makes every inspect report a running container; exitState
	// (used when keepRunning is false) is the State map the inspect returns.
	keepRunning  bool
	exitState    map[string]any
	inspectError error
	logs         string
	logsError    error
	removed      []string
	removeError  error
}

func (c *verificationDockerClient) Ping(ctx context.Context) error { return nil }
func (c *verificationDockerClient) DaemonVersion(ctx context.Context) (DaemonVersion, error) {
	return decodeDaemonVersion(map[string]any{"ApiVersion": "1.45", "Version": "27.5.1"}), nil
}
func (c *verificationDockerClient) DaemonFacts(ctx context.Context) (DaemonFacts, error) {
	if c.infoError != nil {
		return DaemonFacts{}, c.infoError
	}
	if c.info == nil {
		return decodeDaemonFacts(map[string]any{"Runtimes": map[string]any{"nvidia": map[string]any{}}}), nil
	}
	return decodeDaemonFacts(c.info), nil
}
func (c *verificationDockerClient) PullImage(ctx context.Context, reference string) ([]ImagePullEvent, error) {
	if c.pullError != nil {
		return nil, c.pullError
	}
	c.pulledImages = append(c.pulledImages, reference)
	return []ImagePullEvent{{Status: "Pull complete"}}, nil
}

func (c *verificationDockerClient) PullImageEventsStream(ctx context.Context, reference string, onEvent func(ImagePullEvent) error) error {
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

func (c *verificationDockerClient) CreateNetwork(ctx context.Context, request NetworkCreateRequest) (string, error) {
	return "network-1", nil
}
func (c *verificationDockerClient) RemoveNetwork(ctx context.Context, networkID string) error {
	return nil
}
func (c *verificationDockerClient) ListNetworks(ctx context.Context, label string) ([]ListedNetwork, error) {
	return nil, nil
}
func (c *verificationDockerClient) CreateContainer(ctx context.Context, request ContainerCreateRequest) (string, error) {
	if c.createError != nil {
		return "", c.createError
	}
	c.created = append(c.created, request)
	return "verification-container-1", nil
}
func (c *verificationDockerClient) StartContainer(ctx context.Context, containerID string) error {
	if c.startError != nil {
		return c.startError
	}
	c.started = append(c.started, containerID)
	return nil
}
func (c *verificationDockerClient) StopContainer(ctx context.Context, containerID string, timeoutSeconds float64) error {
	return nil
}
func (c *verificationDockerClient) WaitContainer(ctx context.Context, containerID string) error {
	return nil
}
func (c *verificationDockerClient) RemoveContainer(ctx context.Context, containerID string, force bool) error {
	if c.removeError != nil {
		return c.removeError
	}
	c.removed = append(c.removed, containerID)
	return nil
}
func (c *verificationDockerClient) InspectContainer(ctx context.Context, containerID string) (ContainerInspection, error) {
	if c.inspectError != nil {
		return ContainerInspection{}, c.inspectError
	}
	if c.keepRunning {
		return containerInspectionOf(map[string]any{"State": map[string]any{"Running": true, "Status": "running"}}), nil
	}
	state := c.exitState
	if state == nil {
		state = map[string]any{"Running": false, "Status": "exited", "ExitCode": 0}
	}
	return containerInspectionOf(map[string]any{"State": state}), nil
}
func (c *verificationDockerClient) InspectImage(ctx context.Context, reference string) (ImageRecord, error) {
	return ImageRecord{}, nil
}
func (c *verificationDockerClient) ContainerLogs(ctx context.Context, containerID string, sinceUnixNanoseconds int64) ([]byte, error) {
	if c.logsError != nil {
		return nil, c.logsError
	}
	return []byte(c.logs), nil
}
func (c *verificationDockerClient) ContainerLogLines(ctx context.Context, containerID string, sinceUnixNanoseconds int64) ([]LogLine, error) {
	payload, err := c.ContainerLogs(ctx, containerID, sinceUnixNanoseconds)
	if err != nil {
		return nil, err
	}
	return DecodeDockerLogLines(payload), nil
}
func (c *verificationDockerClient) DaemonEvents(context.Context, int64, int64) ([]RuntimeEvent, error) {
	return nil, nil
}

func (c *verificationDockerClient) ContainerLogLinesTail(ctx context.Context, containerID string, lineCount int) ([]LogLine, error) {
	lines, err := c.ContainerLogLines(ctx, containerID, 0)
	if err != nil {
		return nil, err
	}
	return lines[max(0, len(lines)-lineCount):], nil
}
func (c *verificationDockerClient) ListContainers(ctx context.Context, label string) ([]ListedContainer, error) {
	return nil, nil
}

func exitedState(exitCode int, stateError string) map[string]any {
	state := map[string]any{"Running": false, "Status": "exited", "ExitCode": exitCode}
	if stateError != "" {
		state["Error"] = stateError
	}
	return state
}

// testVerificationImage is the node's default verification image: the
// pinned busybox.
const testVerificationImage = "busybox:1.36.1@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662"

var availableLightProbe = ProbeResult{
	ExecutionClass: ExecutionClassContainer,
	NodeStatus:     NodeStatusAvailable,
}

func TestVerificationPassesAndRemovesTheContainer(t *testing.T) {
	client := &verificationDockerClient{logs: "/dev/nvidia0\n/dev/nvidia1\n"}
	result := VerifyDockerContainers(
		context.Background(), client, "node-under-test",
		[]domain.ComputeDevice{gpuRequestDevice("GPU-abc", "nvidia")},
		availableLightProbe, testVerificationImage, 5,
	)
	if !result.Succeeded {
		t.Fatalf("verification failed: %s: %s", result.ReasonCode, result.Message)
	}
	if result.ReasonCode != "" || result.Message != "" {
		t.Fatalf("reason/message = %q/%q, want empty", result.ReasonCode, result.Message)
	}
	for index, name := range AllVerificationCheckNames {
		if result.Checks[index].Name != name || result.Checks[index].Result != CheckStatusPassed {
			t.Fatalf("check %d = %+v, want %s passed", index, result.Checks[index], name)
		}
	}
	if result.ContainerRemoved == nil || !*result.ContainerRemoved {
		t.Fatalf("container removed = %v, want true", result.ContainerRemoved)
	}
	// The container was created with the GPU device request and the
	// visibility command, and it was force-removed.
	if len(client.created) != 1 {
		t.Fatalf("created = %d containers, want 1", len(client.created))
	}
	created := client.created[0].body
	if created["Image"] != testVerificationImage {
		t.Fatalf("image = %v", created["Image"])
	}
	if !equalAny(created["Cmd"], []string{"sh", "-c", `for path in /dev/nvidia*; do [ -e "$path" ] && echo "$path"; done`}) {
		t.Fatalf("cmd = %#v, want the /dev/nvidia visibility command", created["Cmd"])
	}
	hostConfig, _ := created["HostConfig"].(map[string]any)
	if hostConfig == nil || hostConfig["Runtime"] != "nvidia" {
		t.Fatalf("host config = %#v, want the nvidia runtime request", created["HostConfig"])
	}
	if len(client.removed) != 1 || client.removed[0] != "verification-container-1" {
		t.Fatalf("removed = %v", client.removed)
	}
	// The gpu-visible check's detail is what the container printed.
	if !strings.Contains(result.Checks[2].Detail, "/dev/nvidia0") {
		t.Fatalf("gpu-visible detail = %q", result.Checks[2].Detail)
	}
}

func TestVerificationSkipsEverythingWhenTheLightProbeFailed(t *testing.T) {
	client := &verificationDockerClient{}
	lightProbe := ProbeResult{
		ExecutionClass: ExecutionClassDirectProcess,
		NodeStatus:     NodeStatusMisconfigured,
		ReasonCode:     reasonSocketNotFound,
		Message:        "no socket found",
	}
	result := VerifyDockerContainers(context.Background(), client, "node-under-test", nil, lightProbe, testVerificationImage, 5)
	if result.Succeeded {
		t.Fatal("verification should not succeed on a failed light probe")
	}
	if result.ReasonCode != reasonSocketNotFound {
		t.Fatalf("reason = %q, want the light probe's reason", result.ReasonCode)
	}
	if !strings.Contains(result.Message, "full verification did not run because the light probe failed") {
		t.Fatalf("message = %q", result.Message)
	}
	for _, check := range result.Checks {
		if check.Result != CheckStatusSkipped || !strings.Contains(check.Detail, "short-circuited by docker-light-probe") {
			t.Fatalf("check = %+v, want skipped by the light probe", check)
		}
	}
	if len(client.pulledImages) != 0 || len(client.created) != 0 {
		t.Fatalf("the daemon should not have been touched: pulled %v created %d", client.pulledImages, len(client.created))
	}
}

func TestVerificationFailsWhenTheImageCannotBePulled(t *testing.T) {
	client := &verificationDockerClient{
		pullError: fmt.Errorf("Docker API POST /images/create returned HTTP 500: registry unreachable"),
	}
	result := VerifyDockerContainers(
		context.Background(), client, "node-under-test",
		[]domain.ComputeDevice{gpuRequestDevice("GPU-abc", "nvidia")},
		availableLightProbe, testVerificationImage, 5,
	)
	if result.Succeeded || result.ReasonCode != ReasonVerificationImageUnavailable {
		t.Fatalf("reason = %q, want %q", result.ReasonCode, ReasonVerificationImageUnavailable)
	}
	if !strings.Contains(result.Message, "registry unreachable") {
		t.Fatalf("message = %q, want the pull's complete reason", result.Message)
	}
	if result.Checks[0].Result != CheckStatusFailed {
		t.Fatalf("image check = %+v", result.Checks[0])
	}
	for _, check := range result.Checks[1:] {
		if check.Result != CheckStatusSkipped {
			t.Fatalf("check = %+v, want skipped", check)
		}
	}
	if result.ContainerRemoved != nil {
		t.Fatalf("container removed = %v, want nil (no container was created)", *result.ContainerRemoved)
	}
}

func TestVerificationFailsWhenTheContainerExitsNonZero(t *testing.T) {
	client := &verificationDockerClient{
		exitState: exitedState(7, "driver setup failed"),
		logs:      "nvidia-container-cli: initialization error",
	}
	result := VerifyDockerContainers(
		context.Background(), client, "node-under-test",
		[]domain.ComputeDevice{gpuRequestDevice("GPU-abc", "nvidia")},
		availableLightProbe, testVerificationImage, 5,
	)
	if result.Succeeded || result.ReasonCode != ReasonVerificationContainerFailed {
		t.Fatalf("reason = %q, want %q", result.ReasonCode, ReasonVerificationContainerFailed)
	}
	if !strings.Contains(result.Message, "exited with code 7") ||
		!strings.Contains(result.Message, "state_error=driver setup failed") ||
		!strings.Contains(result.Message, "logs=nvidia-container-cli: initialization error") {
		t.Fatalf("message = %q, want the exit code, state error, and logs", result.Message)
	}
	// The failed container is still removed.
	if result.ContainerRemoved == nil || !*result.ContainerRemoved {
		t.Fatalf("container removed = %v, want true (cleanup always runs)", result.ContainerRemoved)
	}
}

func TestVerificationFailsWhenTheGPUPathsAreMissingFromTheOutput(t *testing.T) {
	client := &verificationDockerClient{logs: ""}
	result := VerifyDockerContainers(
		context.Background(), client, "node-under-test",
		[]domain.ComputeDevice{gpuRequestDevice("GPU-abc", "nvidia")},
		availableLightProbe, testVerificationImage, 5,
	)
	if result.Succeeded {
		t.Fatal("verification should fail when the markers are missing")
	}
	if result.ReasonCode != ReasonNvidiaRuntimeNotRegistered {
		t.Fatalf("reason = %q, want the NVIDIA remedy for an all-NVIDIA node", result.ReasonCode)
	}
	if !strings.Contains(result.Message, "container output did not show requested GPU paths [/dev/nvidia]") {
		t.Fatalf("message = %q", result.Message)
	}
}

// TestVerificationALogReadFailureIsItsOwnFailureNotMissingGPUs pins the
// defect this change fixes: a container-logs read that failed became the
// empty string, every GPU marker counted missing, and the operator was
// sent to reinstall the NVIDIA Container Toolkit for what was actually a
// Docker API read failure — the wrong remedy for the real problem. The
// read's own reason is now check 3's failure.
func TestVerificationALogReadFailureIsItsOwnFailureNotMissingGPUs(t *testing.T) {
	client := &verificationDockerClient{
		logsError: fmt.Errorf("Docker API GET /containers/verification-container-1/logs returned HTTP 500: daemon hiccup"),
	}
	result := VerifyDockerContainers(
		context.Background(), client, "node-under-test",
		[]domain.ComputeDevice{gpuRequestDevice("GPU-abc", "nvidia")},
		availableLightProbe, testVerificationImage, 5,
	)
	if result.Succeeded {
		t.Fatal("verification should fail when the container's output cannot be read")
	}
	if result.ReasonCode != ReasonVerificationContainerFailed {
		t.Fatalf("reason = %q, want the container-failed reason, never the GPU remedy for a read failure", result.ReasonCode)
	}
	if !strings.Contains(result.Message, "could not read the verification container's output") ||
		!strings.Contains(result.Message, "daemon hiccup") {
		t.Fatalf("message = %q, want the read's own complete reason", result.Message)
	}
}

func TestVerificationReportsAFailedRemoval(t *testing.T) {
	client := &verificationDockerClient{
		logs:        "/dev/nvidia0\n",
		removeError: fmt.Errorf("Docker API DELETE /containers/verification-container-1 returned HTTP 409: could not remove"),
	}
	result := VerifyDockerContainers(
		context.Background(), client, "node-under-test",
		[]domain.ComputeDevice{gpuRequestDevice("GPU-abc", "nvidia")},
		availableLightProbe, testVerificationImage, 5,
	)
	if result.Succeeded {
		t.Fatal("a failed cleanup must fail the verification")
	}
	if result.ReasonCode != ReasonVerificationContainerFailed {
		t.Fatalf("reason = %q, want %q", result.ReasonCode, ReasonVerificationContainerFailed)
	}
	if !strings.Contains(result.Message, "verification container cleanup failed") ||
		!strings.Contains(result.Message, "could not remove") {
		t.Fatalf("message = %q, want the cleanup failure with Docker's reason", result.Message)
	}
	if result.ContainerRemoved == nil || *result.ContainerRemoved {
		t.Fatalf("container removed = %v, want false", result.ContainerRemoved)
	}
	if result.ContainerRemovalDetail == "" {
		t.Fatal("the removal detail must carry the complete reason")
	}
}

func TestVerificationTimesOutWhenTheContainerNeverExits(t *testing.T) {
	client := &verificationDockerClient{keepRunning: true}
	result := VerifyDockerContainers(
		context.Background(), client, "node-under-test",
		[]domain.ComputeDevice{gpuRequestDevice("GPU-abc", "nvidia")},
		availableLightProbe, testVerificationImage, 0.2,
	)
	if result.Succeeded || result.ReasonCode != ReasonVerificationContainerFailed {
		t.Fatalf("reason = %q, want %q", result.ReasonCode, ReasonVerificationContainerFailed)
	}
	if !strings.Contains(result.Message, "did not exit within 0.2 seconds") {
		t.Fatalf("message = %q, want the timeout named", result.Message)
	}
	// The stuck container is still removed.
	if result.ContainerRemoved == nil || !*result.ContainerRemoved {
		t.Fatalf("container removed = %v, want true (cleanup always runs)", result.ContainerRemoved)
	}
}

func TestVisibilityCommand(t *testing.T) {
	cases := []struct {
		markers []string
		want    []string
	}{
		{[]string{"/dev/nvidia"}, []string{"sh", "-c", `for path in /dev/nvidia*; do [ -e "$path" ] && echo "$path"; done`}},
		{[]string{"/dev/kfd", "/dev/dri/"}, []string{"sh", "-c", `[ -c /dev/kfd ] && echo /dev/kfd || true; for path in /dev/dri/*; do [ -e "$path" ] && echo "$path"; done`}},
		{nil, []string{"sh", "-c", "echo no-gpus-reported"}},
	}
	for _, c := range cases {
		if got := visibilityCommand(c.markers); !equalAny(got, c.want) {
			t.Fatalf("visibilityCommand(%v) = %#v, want %#v", c.markers, got, c.want)
		}
	}
}

func TestVerificationRedactsSecretsFromDetailsAndMessages(t *testing.T) {
	// A pull failure and a removal failure carrying bearer tokens: every
	// check detail and failure message is redacted, so neither token
	// survives into the result.
	client := &verificationDockerClient{
		pullError: fmt.Errorf("registry answered: Authorization: Bearer abc123-secret-token"),
	}
	result := VerifyDockerContainers(
		context.Background(), client, "node-under-test",
		[]domain.ComputeDevice{gpuRequestDevice("GPU-abc", "nvidia")},
		availableLightProbe, testVerificationImage, 5,
	)
	if strings.Contains(result.Message, "abc123-secret-token") {
		t.Fatalf("message leaked the bearer token: %q", result.Message)
	}
	if !strings.Contains(result.Message, "[REDACTED]") {
		t.Fatalf("message = %q, want the secret replaced", result.Message)
	}
	if strings.Contains(result.Checks[0].Detail, "abc123-secret-token") {
		t.Fatalf("check detail leaked the bearer token: %q", result.Checks[0].Detail)
	}

	removal := &verificationDockerClient{
		logs:        "/dev/nvidia0\n",
		removeError: fmt.Errorf("delete failed: api_key=abc123-secret-token"),
	}
	removalResult := VerifyDockerContainers(
		context.Background(), removal, "node-under-test",
		[]domain.ComputeDevice{gpuRequestDevice("GPU-abc", "nvidia")},
		availableLightProbe, testVerificationImage, 5,
	)
	if strings.Contains(removalResult.ContainerRemovalDetail, "abc123-secret-token") {
		t.Fatalf("removal detail leaked the api key: %q", removalResult.ContainerRemovalDetail)
	}
	if !strings.Contains(removalResult.ContainerRemovalDetail, "[REDACTED]") {
		t.Fatalf("removal detail = %q, want the secret replaced", removalResult.ContainerRemovalDetail)
	}
}

func TestVerificationCollapsesMultiLineContainerOutputToOneDetailLine(t *testing.T) {
	// The container's output is the gpu-visible check's detail; a
	// multi-line output collapses to one line so one check outcome is
	// always exactly one log line.
	client := &verificationDockerClient{logs: "/dev/nvidia0\n/dev/nvidia1\n"}
	result := VerifyDockerContainers(
		context.Background(), client, "node-under-test",
		[]domain.ComputeDevice{gpuRequestDevice("GPU-abc", "nvidia")},
		availableLightProbe, testVerificationImage, 5,
	)
	if !result.Succeeded {
		t.Fatalf("verification failed: %s: %s", result.ReasonCode, result.Message)
	}
	detail := result.Checks[2].Detail
	if strings.ContainsAny(detail, "\r\n") {
		t.Fatalf("gpu-visible detail spans several lines: %q", detail)
	}
	if !strings.Contains(detail, "/dev/nvidia0") || !strings.Contains(detail, "/dev/nvidia1") {
		t.Fatalf("gpu-visible detail = %q, want both device paths kept", detail)
	}
}

func TestVerificationDetailIsCappedAtTheRedactionDefaultWithTheReferenceSpelling(t *testing.T) {
	// Every check detail is one redacted line capped at the redaction
	// default 500, truncating with exactly "..." — not the socket trace's
	// 4000 limit, and never a "…(truncated)" suffix.
	client := &verificationDockerClient{
		pullError: fmt.Errorf("%s", strings.Repeat("y", 600)),
	}
	result := VerifyDockerContainers(
		context.Background(), client, "node-under-test",
		[]domain.ComputeDevice{gpuRequestDevice("GPU-abc", "nvidia")},
		availableLightProbe, testVerificationImage, 5,
	)
	if count := utf8.RuneCountInString(result.Message); count != redaction.DefaultDetailLineLimit {
		t.Fatalf("message is %d runes, want exactly %d", count, redaction.DefaultDetailLineLimit)
	}
	if !strings.HasSuffix(result.Message, "...") {
		t.Fatalf("message = %.60q…, want it to end in ...", result.Message)
	}
	if strings.Contains(result.Message, "…") || strings.Contains(result.Message, "(truncated)") {
		t.Fatalf("message = %.60q…, want the ... spelling only", result.Message)
	}
	if result.Checks[0].Detail != result.Message {
		t.Fatalf("check detail = %q, want the same redacted line as the message", result.Checks[0].Detail)
	}
}

// TestTheVerificationContainerIsNamedAndCarriesTheOwnershipLabel pins the
// review's debris finding: the verification container once had no name
// and no ownership labels, so a crash mid-verification left a container
// this node's own startup sweep could not list (it sweeps by the node's
// label) and an operator could not recognize in `docker ps`. The container
// carries both now, under the identity the caller passes.
func TestTheVerificationContainerIsNamedAndCarriesTheOwnershipLabel(t *testing.T) {
	client := &verificationDockerClient{logs: "/dev/nvidia0\n"}
	result := VerifyDockerContainers(
		context.Background(), client, "node-7",
		[]domain.ComputeDevice{gpuRequestDevice("GPU-abc", "nvidia")},
		availableLightProbe, testVerificationImage, 5,
	)
	if !result.Succeeded {
		t.Fatalf("verification failed: %s: %s", result.ReasonCode, result.Message)
	}
	if len(client.created) != 1 {
		t.Fatalf("the verification created %d containers, want one", len(client.created))
	}
	// Docker names a container by the create request's name query; a name
	// in the body names nothing.
	if client.created[0].containerName != "onprem-ai-verification" {
		t.Fatalf("the container's name = %q, want the node's own verification name", client.created[0].containerName)
	}
	payload := client.created[0].body
	if _, inBody := payload["name"]; inBody {
		t.Fatal("the create body carries a name, which Docker ignores")
	}
	labels, _ := payload["Labels"].(map[string]string)
	if labels["ai.onprem.inference-node-id"] != "node-7" {
		t.Fatalf("the container's labels = %v, want the node's ownership label the startup sweep lists by", labels)
	}
}
