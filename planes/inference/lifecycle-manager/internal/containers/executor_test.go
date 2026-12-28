package containers

import (
	"context"
	"errors"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/processgroup"
)

// fakeDockerClient is a controllable DockerClient for the executor tests.
type fakeDockerClient struct {
	networks   map[string]map[string]any // id → payload
	containers map[string]map[string]any // id → payload
	nextID     int
	// Behavior controls.
	startFailsFor map[string]error  // container id → start error
	inspectState  map[string]string // container id → state override
	exitedCode    map[string]int
	// startedAt is the State.StartedAt each container's inspect reports,
	// Docker's RFC 3339 spelling; absent means Docker reports none.
	startedAt map[string]string
	// daemonEvents is what the daemon answers for any window.
	daemonEvents []RuntimeEvent
	// oomKilled is the State.OOMKilled each container's inspect reports.
	oomKilled map[string]bool
	// finishedAt and stateError are the State.FinishedAt and State.Error
	// each container's inspect reports; absent is Docker's zero time and no
	// error text.
	finishedAt map[string]string
	stateError map[string]string
	// logLines, when set, is every container's log, one frame per line on
	// stderr: the engine output a start failure reads.
	logLines []string
	// statePid is the State.Pid every inspect reports — the daemon's own
	// name for the container's process, the root the host process tree is
	// walked from.
	statePid int
	// restartCount is how often the daemon restarted each container, at the
	// inspect document's top level, where Docker reports it.
	restartCount         map[string]int
	listNetworksResult   []ListedNetwork
	createHook           func(containerID string)
	createNetworkError   error
	createContainerError error
	// inspectImageError, when set, is the error every image inspect
	// answers with — the daemon-unreachable shape the missing-images
	// predicate must not fold into "missing".
	inspectImageError error
	// removeRefuses, when set, is the error every container and network
	// removal answers with — the cleanup-failure shape a torn start's
	// reporting must carry, never drop.
	removeRefuses error
}

func newFakeDockerClient() *fakeDockerClient {
	return &fakeDockerClient{
		networks:      map[string]map[string]any{},
		containers:    map[string]map[string]any{},
		startFailsFor: map[string]error{},
		inspectState:  map[string]string{},
		exitedCode:    map[string]int{},
		startedAt:     map[string]string{},
		oomKilled:     map[string]bool{},
		finishedAt:    map[string]string{},
		stateError:    map[string]string{},
		restartCount:  map[string]int{},
	}
}

func (c *fakeDockerClient) Ping(ctx context.Context) error { return nil }

func (c *fakeDockerClient) DaemonVersion(ctx context.Context) (DaemonVersion, error) {
	return decodeDaemonVersion(map[string]any{"ApiVersion": "1.45", "Version": "27.5.1"}), nil
}

func (c *fakeDockerClient) PullImage(ctx context.Context, reference string) ([]ImagePullEvent, error) {
	return nil, nil
}

func (c *fakeDockerClient) PullImageEventsStream(ctx context.Context, reference string, onEvent func(ImagePullEvent) error) error {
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

func (c *fakeDockerClient) DaemonFacts(ctx context.Context) (DaemonFacts, error) {
	return decodeDaemonFacts(map[string]any{}), nil
}

func (c *fakeDockerClient) CreateNetwork(ctx context.Context, request NetworkCreateRequest) (string, error) {
	if c.createNetworkError != nil {
		return "", c.createNetworkError
	}
	c.nextID++
	id := fmt.Sprintf("network-%d", c.nextID)
	c.networks[id] = request.body
	return id, nil
}

func (c *fakeDockerClient) RemoveNetwork(ctx context.Context, networkID string) error {
	if c.removeRefuses != nil {
		return c.removeRefuses
	}
	if _, ok := c.networks[networkID]; !ok {
		return &DockerNotFoundError{What: "network " + networkID}
	}
	delete(c.networks, networkID)
	return nil
}

func (c *fakeDockerClient) ListNetworks(ctx context.Context, label string) ([]ListedNetwork, error) {
	return c.listNetworksResult, nil
}

func (c *fakeDockerClient) CreateContainer(ctx context.Context, request ContainerCreateRequest) (string, error) {
	if c.createContainerError != nil {
		return "", c.createContainerError
	}
	c.nextID++
	id := fmt.Sprintf("container-%d", c.nextID)
	c.containers[id] = request.body
	if c.createHook != nil {
		c.createHook(id)
	}
	return id, nil
}

func (c *fakeDockerClient) StartContainer(ctx context.Context, containerID string) error {
	if err, ok := c.startFailsFor[containerID]; ok {
		return err
	}
	return nil
}

func (c *fakeDockerClient) StopContainer(ctx context.Context, containerID string, timeoutSeconds float64) error {
	if _, ok := c.containers[containerID]; !ok {
		return &DockerNotFoundError{What: "container " + containerID}
	}
	return nil
}

func (c *fakeDockerClient) WaitContainer(ctx context.Context, containerID string) error {
	if _, ok := c.containers[containerID]; !ok {
		return &DockerNotFoundError{What: "container " + containerID}
	}
	return nil
}

func (c *fakeDockerClient) RemoveContainer(ctx context.Context, containerID string, force bool) error {
	if c.removeRefuses != nil {
		return c.removeRefuses
	}
	if _, ok := c.containers[containerID]; !ok {
		return &DockerNotFoundError{What: "container " + containerID}
	}
	delete(c.containers, containerID)
	return nil
}

func (c *fakeDockerClient) InspectContainer(ctx context.Context, containerID string) (ContainerInspection, error) {
	payload, ok := c.containers[containerID]
	if !ok {
		return ContainerInspection{}, &DockerNotFoundError{What: "container " + containerID}
	}
	state := c.inspectState[containerID]
	if state == "" {
		state = "running"
	}
	exitCode := c.exitedCode[containerID]
	finishedAt := c.finishedAt[containerID]
	if finishedAt == "" {
		finishedAt = "0001-01-01T00:00:00Z"
	}
	return containerInspectionOf(map[string]any{
		"Id":           containerID,
		"RestartCount": c.restartCount[containerID],
		"Name":         "/onprem-ai-replica-" + containerID,
		"Image":        "sha256:" + strings.Repeat("ab", 32),
		"Path":         "vllm",
		"Args":         []any{"serve", "--port", "8080"},
		"State": map[string]any{
			"Status":     state,
			"ExitCode":   exitCode,
			"Pid":        c.statePid,
			"StartedAt":  c.startedAt[containerID],
			"FinishedAt": finishedAt,
			"OOMKilled":  c.oomKilled[containerID],
			"Error":      c.stateError[containerID],
		},
		"NetworkSettings": map[string]any{
			"Ports": map[string]any{
				"8080/tcp": []any{map[string]any{"HostIp": "127.0.0.1", "HostPort": "33123"}},
			},
			"Networks": map[string]any{"onprem-ai-net-b": map[string]any{}, "onprem-ai-net-a": map[string]any{}},
		},
		"Payload": payload,
	}), nil
}

func (c *fakeDockerClient) InspectImage(ctx context.Context, reference string) (ImageRecord, error) {
	// A daemon that cannot be asked: the transport-failure shape.
	if c.inspectImageError != nil {
		return ImageRecord{}, c.inspectImageError
	}
	// Every image exists unless the image reference says "missing".
	if strings.Contains(reference, "missing") {
		return ImageRecord{}, &DockerNotFoundError{What: "image " + reference}
	}
	return ImageRecord{}, nil
}

func (c *fakeDockerClient) ContainerLogs(ctx context.Context, containerID string, sinceUnixNanoseconds int64) ([]byte, error) {
	if c.logLines != nil {
		var payload []byte
		for _, line := range c.logLines {
			payload = append(payload, dockerLogFrame(2, line+"\n")...)
		}
		return payload, nil
	}
	// Framed the way the daemon frames a non-TTY container's log: one
	// stdout frame, one stderr frame, so the lines keep their origins.
	return append(
		dockerLogFrame(1, "engine log line\n"),
		dockerLogFrame(2, "engine warning line\n")...,
	), nil
}

func (c *fakeDockerClient) ContainerLogLines(ctx context.Context, containerID string, sinceUnixNanoseconds int64) ([]LogLine, error) {
	payload, err := c.ContainerLogs(ctx, containerID, sinceUnixNanoseconds)
	if err != nil {
		return nil, err
	}
	return DecodeDockerLogLines(payload), nil
}

func (c *fakeDockerClient) DaemonEvents(context.Context, int64, int64) ([]RuntimeEvent, error) {
	return c.daemonEvents, nil
}

func (c *fakeDockerClient) ContainerLogLinesTail(ctx context.Context, containerID string, lineCount int) ([]LogLine, error) {
	lines, err := c.ContainerLogLines(ctx, containerID, 0)
	if err != nil {
		return nil, err
	}
	return lines[max(0, len(lines)-lineCount):], nil
}

func (c *fakeDockerClient) ListContainers(ctx context.Context, label string) ([]ListedContainer, error) {
	return nil, nil
}

func executorTestInput() MaterializationInput {
	return MaterializationInput{
		InferenceServiceReplicaID: "replica-exec",
		InferenceServiceID:        "svc",
		InferenceNodeID:           "node",
		SpecFingerprint:           "fp",
		Containers: []ContainerPlanInput{{
			ContainerName: "engine",
			ModelImageID:  "img",
			Ports:         []ContainerPortInput{{ContainerPort: 8080, Protocol: "TRANSPORT_PROTOCOL_TCP"}},
		}},
		PinnedImageReferences:  map[string]string{"img": "registry/img@sha256:abc"},
		CachedFileSetDirectory: "/mw",
		HostMemoryBytes:        16 * 1024 * 1024 * 1024,
	}
}

func TestExecutorStartCreatesNetworkAndContainer(t *testing.T) {
	client := newFakeDockerClient()
	executor := NewExecutor(client)
	runtime, err := executor.Start(context.Background(), executorTestInput(), 5.0)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if runtime.NetworkID == "" {
		t.Fatal("no network was created")
	}
	if len(runtime.Containers) != 1 {
		t.Fatalf("containers = %d", len(runtime.Containers))
	}
	if runtime.Containers[0].ContainerName != "engine" {
		t.Fatalf("container name = %q", runtime.Containers[0].ContainerName)
	}
	// The port allocation was parsed from the inspect.
	if len(runtime.PortAllocations) != 1 || runtime.PortAllocations[0].HostPort != 33123 {
		t.Fatalf("ports = %v", runtime.PortAllocations)
	}
}

func TestExecutorStartSweepsOrphanedNetworks(t *testing.T) {
	client := newFakeDockerClient()
	// An orphaned network carrying the replica's label.
	client.networks["orphan-net-1"] = map[string]any{"Name": "old"}
	client.listNetworksResult = []ListedNetwork{{NetworkID: "orphan-net-1"}}
	executor := NewExecutor(client)
	runtime, err := executor.Start(context.Background(), executorTestInput(), 5.0)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	// The orphan was removed from the daemon.
	if _, stillThere := client.networks["orphan-net-1"]; stillThere {
		t.Fatal("the orphaned network was not removed")
	}
	// The new network was created.
	if runtime.NetworkID == "" {
		t.Fatal("no new network")
	}
}

func TestExecutorStartFailsWhenTheContainerExits(t *testing.T) {
	client := newFakeDockerClient()
	executor := NewExecutor(client)
	// Make the container exit during start: we need the container id, which
	// is assigned during CreateContainer. Use a hook: after creation, set
	// the state to exited.
	client.createHook = func(containerID string) {
		client.inspectState[containerID] = "exited"
		client.exitedCode[containerID] = 137
	}
	_, err := executor.Start(context.Background(), executorTestInput(), 5.0)
	if err == nil {
		t.Fatal("an exited container was accepted")
	}
	var executorErr *ExecutorError
	ok := errors.As(err, &executorErr)
	if !ok || executorErr.Code != containerExitedCode {
		t.Fatalf("error = %+v, want the container-exited code", err)
	}
	if !strings.Contains(executorErr.Message, "exited with code 137") {
		t.Fatalf("message = %q, want the exit code", executorErr.Message)
	}
	// The whole log rides for the replica's failure to build its evidence
	// from, read before the teardown removed the container.
	if executorErr.LogText != "engine log line\nengine warning line" {
		t.Fatalf("log text = %q, want the container's whole log", executorErr.LogText)
	}
	if executorErr.Context["container_name"] != "engine" || executorErr.Context["exit_code"] != "137" {
		t.Fatalf("context = %v, want the container's name and exit code", executorErr.Context)
	}
	// The failed start cleaned up: the container and network are gone.
	if len(client.containers) != 0 {
		t.Fatalf("containers after failed start = %d, want 0 (torn down)", len(client.containers))
	}
}

func TestExecutorStopAndRemove(t *testing.T) {
	client := newFakeDockerClient()
	executor := NewExecutor(client)
	runtime, err := executor.Start(context.Background(), executorTestInput(), 5.0)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	// Stop: the containers stop (the fake marks them stopped but keeps them).
	if err := executor.Stop(context.Background(), runtime, 10.0); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}

	// Remove: the containers and network are gone.
	if err := executor.Remove(context.Background(), runtime); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}
	if len(client.containers) != 0 {
		t.Fatalf("containers after remove = %d, want 0", len(client.containers))
	}
	if len(client.networks) != 0 {
		t.Fatalf("networks after remove = %d, want 0", len(client.networks))
	}
}

func TestExecutorInspectReportsTheState(t *testing.T) {
	client := newFakeDockerClient()
	executor := NewExecutor(client)
	runtime, _ := executor.Start(context.Background(), executorTestInput(), 5.0)

	statuses, err := executor.Inspect(context.Background(), runtime)
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}
	if len(statuses) != 1 {
		t.Fatalf("statuses = %d", len(statuses))
	}
	if statuses[0].State != "CONTAINER_STATE_RUNNING" {
		t.Fatalf("state = %q", statuses[0].State)
	}
	if statuses[0].StatusMessage != "Docker state running" {
		t.Fatalf("message = %q", statuses[0].StatusMessage)
	}
	if statuses[0].StartedAt != nil {
		t.Fatalf("started_at = %v, want nil when Docker reports none", statuses[0].StartedAt)
	}

	// A removed container reports DEAD.
	_ = executor.Remove(context.Background(), runtime)
	statuses, err = executor.Inspect(context.Background(), runtime)
	if err != nil {
		t.Fatalf("Inspect() after remove error = %v", err)
	}
	if statuses[0].State != "CONTAINER_STATE_DEAD" {
		t.Fatalf("state after remove = %q, want DEAD", statuses[0].State)
	}
}

// TestExecutorInspectExposesTheHostProcessTreeBesideStatePid pins the
// executor's inspect surface: the status carries the daemon's State.Pid
// AND the full host process tree walked from it — the live scenario's
// shape, where the container's init process spawns the children that
// actually hold the VRAM. A daemon that names no process (Pid 0, a
// container that is not running) carries no tree.
func TestExecutorInspectExposesTheHostProcessTreeBesideStatePid(t *testing.T) {
	if _, err := os.Stat(defaultProcRoot); err != nil {
		t.Skipf("no %s on this platform, so the real kernel children files cannot be walked: %v", defaultProcRoot, err)
	}
	pidsDirectory := t.TempDir()
	// A real process tree standing in for the container's: a root shell
	// with a spawned child, the child itself spawning a grandchild. Each id
	// is written to a temporary file and published by rename, as
	// waitUntilSpawnedPIDFile requires: a file the shell writes in place is
	// visible, empty, before the id is in it.
	childFile := filepath.Join(pidsDirectory, "child")
	grandchildFile := filepath.Join(pidsDirectory, "grandchild")
	script := "sleep 30 & echo $! > " + childFile + ".tmp && mv " + childFile + ".tmp " + childFile +
		"; sh -c 'sleep 30 & echo $! > " + grandchildFile + ".tmp && mv " + grandchildFile + ".tmp " + grandchildFile +
		"; wait' & wait"
	//nolint:gosec,noctx // the test's own fixed script over /bin/sh; the tree deliberately outlives any launch context and is torn down by the process-group kill in the cleanup
	command := exec.Command("sh", "-c", script)
	command.SysProcAttr = processgroup.Attr()
	if err := command.Start(); err != nil {
		t.Fatalf("could not spawn the process tree: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		_ = command.Wait()
	})
	child := waitUntilSpawnedPIDFile(t, childFile)
	grandchild := waitUntilSpawnedPIDFile(t, grandchildFile)

	client := newFakeDockerClient()
	client.statePid = command.Process.Pid
	executor := NewExecutor(client)
	runtime, _ := executor.Start(context.Background(), executorTestInput(), 5.0)

	statuses, err := executor.Inspect(context.Background(), runtime)
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}
	if len(statuses) != 1 {
		t.Fatalf("statuses = %d, want one container", len(statuses))
	}
	if statuses[0].Pid != command.Process.Pid {
		t.Fatalf("pid = %d, want the daemon's State.Pid %d", statuses[0].Pid, command.Process.Pid)
	}
	treeByPID := map[int]bool{}
	for _, processID := range statuses[0].HostProcessTree {
		treeByPID[processID] = true
	}
	if !treeByPID[command.Process.Pid] || !treeByPID[child] || !treeByPID[grandchild] {
		t.Fatalf("host process tree = %v, want the root %d, the child %d, and the grandchild %d",
			statuses[0].HostProcessTree, command.Process.Pid, child, grandchild)
	}

	// A container the daemon names no process for carries no tree.
	client.statePid = 0
	statuses, err = executor.Inspect(context.Background(), runtime)
	if err != nil {
		t.Fatalf("Inspect() (not running) error = %v", err)
	}
	if statuses[0].Pid != 0 || statuses[0].HostProcessTree != nil {
		t.Fatalf("status = %+v, want no process and no tree for a container that is not running", statuses[0])
	}
}

func TestExecutorMissingImages(t *testing.T) {
	client := newFakeDockerClient()
	executor := NewExecutor(client)
	missing, err := executor.MissingImages(context.Background(), map[string]string{
		"img-1": "registry/present@sha256:aaa",
		"img-2": "registry/missing@sha256:bbb",
	})
	if err != nil {
		t.Fatalf("MissingImages() error = %v, want nil", err)
	}
	if len(missing) != 1 || missing[0] != "registry/missing@sha256:bbb" {
		t.Fatalf("missing = %v", missing)
	}
}

// TestExecutorMissingImagesRefusesToFoldAnUnaskableDaemonIntoMissing pins
// the defect this change fixes: any image-inspect error — a daemon
// outage, a permission refusal, a timeout — once counted the image as
// missing, driving the replica into IMAGE_PULLING re-download work while
// hiding the reason an operator could act on. Only a 404 is a missing
// image; everything else is the check's own failure with its reason.
func TestExecutorMissingImagesRefusesToFoldAnUnaskableDaemonIntoMissing(t *testing.T) {
	client := newFakeDockerClient()
	client.inspectImageError = errors.New("dial unix /var/run/docker.sock: connect: connection refused")
	executor := NewExecutor(client)

	missing, err := executor.MissingImages(context.Background(), map[string]string{
		"img-1": "registry/present@sha256:aaa",
	})
	if err == nil {
		t.Fatal("MissingImages() of an unaskable daemon = nil error, want the inspect's complete reason")
	}
	if !strings.Contains(err.Error(), "registry/present@sha256:aaa") ||
		!strings.Contains(err.Error(), "\nCause: dial unix /var/run/docker.sock: connect: connection refused") {
		t.Fatalf("the refusal = %v, want it to name the image and preserve the inspect's reason", err)
	}
	// Docker's failure keeps Docker's code: the replica reports a Docker
	// error with the image, never the reconciler's own internal error.
	var executorErr *ExecutorError
	if !errors.As(err, &executorErr) || executorErr.Code != DockerCallFailedCode ||
		executorErr.Context[knownerrors.ImageReference] != "registry/present@sha256:aaa" {
		t.Fatalf("the refusal = %#v, want the docker-call-failed code with the image reference", err)
	}
	if len(missing) != 0 {
		t.Fatalf("missing = %v, want none: an unaskable daemon is not evidence any image is absent", missing)
	}
}

func TestExecutorReadContainerLogs(t *testing.T) {
	client := newFakeDockerClient()
	executor := NewExecutor(client)
	logs, err := executor.ReadContainerLogs(context.Background(), "any", 1731626511123456789)
	if err != nil {
		t.Fatalf("ReadContainerLogs() error = %v", err)
	}
	want := []LogLine{
		{Stream: LogStreamStdout, Text: "engine log line"},
		{Stream: LogStreamStderr, Text: "engine warning line"},
	}
	if len(logs) != len(want) {
		t.Fatalf("logs = %v, want %v", logs, want)
	}
	for index, line := range want {
		if logs[index] != line {
			t.Fatalf("logs[%d] = %v, want %v (the stream each line arrived on is kept)", index, logs[index], line)
		}
	}
}

func TestWindowLogLinesKeepsTheNewestLinesThatFit(t *testing.T) {
	lines := []LogLine{
		{Stream: LogStreamStdout, Text: strings.Repeat("a", 600)},
		{Stream: LogStreamStdout, Text: strings.Repeat("b", 600)},
		{Stream: LogStreamStderr, Text: strings.Repeat("c", 300)},
	}
	// A window neither line of the first pair fits into alone with the
	// third: the newest two survive, whole lines, never a torn one.
	windowed := windowLogLines(lines, 1000)
	if len(windowed) != 2 || windowed[0].Text != strings.Repeat("b", 600) || windowed[1].Text != strings.Repeat("c", 300) {
		t.Fatalf("windowed = %v, want the newest two whole lines", windowed)
	}
	// A window everything fits into returns everything.
	if all := windowLogLines(lines, 1500); len(all) != 3 {
		t.Fatalf("windowed = %v, want every line", all)
	}
}

func TestExecutorInspectPortAllocationsPerContainer(t *testing.T) {
	client := newFakeDockerClient()
	executor := NewExecutor(client)
	runtime, _ := executor.Start(context.Background(), executorTestInput(), 5.0)
	allocations, err := executor.InspectPortAllocations(context.Background(), runtime)
	if err != nil {
		t.Fatalf("InspectPortAllocations() error = %v", err)
	}
	if len(allocations) != 1 {
		t.Fatalf("allocations = %v", allocations)
	}
	if ports, ok := allocations["engine"]; !ok || len(ports) != 1 || ports[0].HostPort != 33123 {
		t.Fatalf("engine ports = %v", allocations["engine"])
	}
}

func TestContainerNameBuilder(t *testing.T) {
	if got := containerName("replica-1", "engine"); got != "onprem-ai-replica-replica-1-engine" {
		t.Fatalf("containerName = %q", got)
	}
	if got := networkName("replica-1"); got != "onprem-ai-replica-replica-1" {
		t.Fatalf("networkName = %q", got)
	}
}

func TestExecutorErrorMessages(t *testing.T) {
	err := &ExecutorError{Code: ContainerStartFailedCode, Message: "start failed"}
	if err.Error() != "start failed" {
		t.Fatalf("Error() = %q", err)
	}
	notFound := &DockerNotFoundError{What: "container abc"}
	if notFound.Error() != "container abc not found" {
		t.Fatalf("Error() = %q", notFound.Error())
	}
}

func TestExecutorWaitUntilRunningTimesOut(t *testing.T) {
	client := newFakeDockerClient()
	// The container stays "created" forever: the wait times out.
	client.createHook = func(containerID string) {
		client.inspectState[containerID] = "created"
	}
	executor := NewExecutor(client)
	input := executorTestInput()
	input.InferenceServiceReplicaID = "timeout-replica"
	_, err := executor.Start(context.Background(), input, 0.3) // very short timeout
	if err == nil {
		t.Fatal("a stuck container was accepted")
	}
	var executorErr *ExecutorError
	ok := errors.As(err, &executorErr)
	if !ok || executorErr.Code != ContainerStartFailedCode {
		t.Fatalf("error = %+v, want the start-failed code", err)
	}
	if !strings.Contains(executorErr.Message, "did not reach running") {
		t.Fatalf("message = %q", executorErr.Message)
	}
}

// TestExecutorWaitUntilRunningCatchesARunningContainerThatRestarted: Docker
// reports a container that crashed and was restarted as running between two
// polls, with its restart count at the inspect document's top level. The
// start wait reads that count, so a crash loop is not taken for a start.
func TestExecutorWaitUntilRunningCatchesARunningContainerThatRestarted(t *testing.T) {
	client := newFakeDockerClient()
	client.createHook = func(containerID string) {
		client.inspectState[containerID] = "running"
		client.restartCount[containerID] = 2
		client.exitedCode[containerID] = 137
	}
	executor := NewExecutor(client)
	input := executorTestInput()
	input.InferenceServiceReplicaID = "restarted-replica"
	_, err := executor.Start(context.Background(), input, 5.0)
	var executorErr *ExecutorError
	if !errors.As(err, &executorErr) || executorErr.Code != containerExitedCode {
		t.Fatalf("error = %+v, want the container-exited code for a container that restarted", err)
	}
	if !strings.Contains(executorErr.Message, "restart count 2") {
		t.Fatalf("message = %q, want the restart count Docker reported", executorErr.Message)
	}
}

func TestExecutorWaitUntilRunningCatchesRestarting(t *testing.T) {
	client := newFakeDockerClient()
	client.createHook = func(containerID string) {
		client.inspectState[containerID] = "restarting"
		client.exitedCode[containerID] = 1
	}
	executor := NewExecutor(client)
	input := executorTestInput()
	input.InferenceServiceReplicaID = "restart-replica"
	_, err := executor.Start(context.Background(), input, 5.0)
	if err == nil {
		t.Fatal("a restarting container was accepted")
	}
	var executorErr *ExecutorError
	ok := errors.As(err, &executorErr)
	if !ok || executorErr.Code != containerExitedCode {
		t.Fatalf("error = %+v, want the container-exited code", err)
	}
	if !strings.Contains(executorErr.Message, "is restarting") {
		t.Fatalf("message = %q", executorErr.Message)
	}
	if !strings.Contains(executorErr.Message, "restart count") {
		t.Fatalf("message = %q, want the restart count", executorErr.Message)
	}
	// The log output rides the context, never the sentence: the sentence
	// stays a sentence, and the replica card draws the log as log output.
	if strings.Contains(executorErr.Message, "engine log line") {
		t.Fatalf("message = %q, want no log output in the sentence", executorErr.Message)
	}
	if !strings.Contains(executorErr.LogText, "engine log line") {
		t.Fatalf("log text = %q, want the container's log", executorErr.LogText)
	}
}

func TestExecutorStopContinuesPastFailures(t *testing.T) {
	client := newFakeDockerClient()
	executor := NewExecutor(client)
	runtime, _ := executor.Start(context.Background(), executorTestInput(), 5.0)

	// Make the container disappear between stop and wait: the 404 is skipped.
	_ = executor.Remove(context.Background(), runtime)
	// Stop the now-empty runtime: 404s are skipped, no error.
	if err := executor.Stop(context.Background(), runtime, 10.0); err != nil {
		t.Fatalf("Stop() with 404s error = %v, want nil", err)
	}
}

func TestExecutorRemoveContinuesPastFailures(t *testing.T) {
	client := newFakeDockerClient()
	executor := NewExecutor(client)
	runtime, _ := executor.Start(context.Background(), executorTestInput(), 5.0)
	// Remove twice: the second is all-404s, still nil.
	if err := executor.Remove(context.Background(), runtime); err != nil {
		t.Fatalf("first Remove() = %v", err)
	}
	if err := executor.Remove(context.Background(), runtime); err != nil {
		t.Fatalf("second Remove() (all 404s) = %v, want nil", err)
	}
}

func TestExecutorStartFailsWhenDockerRefusesNetworkCreation(t *testing.T) {
	client := newFakeDockerClient()
	client.createNetworkError = fmt.Errorf("daemon refused")
	executor := NewExecutor(client)
	_, err := executor.Start(context.Background(), executorTestInput(), 5.0)
	if err == nil {
		t.Fatal("a network creation failure was accepted")
	}
	var executorErr *ExecutorError
	ok := errors.As(err, &executorErr)
	if !ok || executorErr.Code != ContainerStartFailedCode {
		t.Fatalf("error = %+v", err)
	}
	if !strings.Contains(executorErr.Message, "refused to create its network") {
		t.Fatalf("message = %q", executorErr.Message)
	}
}

func TestExecutorStartFailsWhenDockerRefusesContainerCreation(t *testing.T) {
	client := newFakeDockerClient()
	client.createContainerError = fmt.Errorf("name conflict")
	executor := NewExecutor(client)
	_, err := executor.Start(context.Background(), executorTestInput(), 5.0)
	if err == nil {
		t.Fatal("a container creation failure was accepted")
	}
	var executorErr *ExecutorError
	ok := errors.As(err, &executorErr)
	if !ok || executorErr.Code != ContainerStartFailedCode {
		t.Fatalf("error = %+v", err)
	}
	// The teardown ran: the network was removed.
	if len(client.networks) != 0 {
		t.Fatalf("networks after failed start = %d, want 0 (torn down)", len(client.networks))
	}
}

func TestToIntHandlesAllTypes(t *testing.T) {
	cases := map[any]int{
		42: 42, int64(42): 42, float64(4.2): 4, "42": 42, "x": 0, nil: 0,
	}
	for value, want := range cases {
		if got := toInt(value); got != want {
			t.Fatalf("toInt(%v) = %d, want %d", value, got, want)
		}
	}
}

func TestExecutorInspectReportsExitCodeAndError(t *testing.T) {
	client := newFakeDockerClient()
	executor := NewExecutor(client)
	runtime, _ := executor.Start(context.Background(), executorTestInput(), 5.0)

	// Make the container exited with an error message.
	containerID := runtime.Containers[0].ContainerID
	client.inspectState[containerID] = "exited"
	client.exitedCode[containerID] = 42

	statuses, err := executor.Inspect(context.Background(), runtime)
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}
	if statuses[0].State != "CONTAINER_STATE_EXITED" {
		t.Fatalf("state = %q", statuses[0].State)
	}
	if statuses[0].ExitCode != 42 {
		t.Fatalf("exit code = %d", statuses[0].ExitCode)
	}
	if !strings.Contains(statuses[0].StatusMessage, "exit code 42") {
		t.Fatalf("message = %q", statuses[0].StatusMessage)
	}
}

// TestATornStartTeardownRunsOnItsOwnContextAndReportsItsFailures pins the
// review finding this change fixes: a start cancelled by its own context
// once ran its cleanup through that SAME context, so every container and
// network removal failed with "context canceled" — the debris stayed on
// the node — and because the original error was a bare context error
// rather than an executor error, the cleanup failures were dropped
// entirely: neither cleaned up nor reported. The teardown runs on its own
// bounded context now and its failures ride along on any error shape.
func TestATornStartTeardownRunsOnItsOwnContextAndReportsItsFailures(t *testing.T) {
	client := newFakeDockerClient()
	// The daemon refuses every removal: the cleanup-failure reporting is
	// what this test asserts, and a successful removal would hide it.
	client.removeRefuses = errors.New("the daemon is paused for backup")
	executor := NewExecutor(client)

	// One created container and network, the state a start reaches before
	// its context is cancelled mid-wait.
	cancelled, cancel := context.WithCancel(context.Background())
	created := []ContainerRecord{{ContainerName: "engine", ContainerID: "container-1", StartOrder: 0}}
	client.containers["container-1"] = map[string]any{}
	client.networks["network-1"] = map[string]any{}
	cancel()

	err := executor.teardownAndWrap(cancelled, "replica-1", "network-1", created, context.Canceled)
	if err == nil {
		t.Fatal("the cancelled start's teardown reported no error; the cleanup failures must ride along")
	}
	// The original cancellation is preserved (the caller classifies it),
	// and the cleanup failure is named beside it — not dropped because the
	// original was not an executor error.
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the teardown's error = %v, want the original cancellation preserved", err)
	}
	if !strings.Contains(err.Error(), "the daemon is paused for backup") ||
		!strings.Contains(err.Error(), "still on this node") {
		t.Fatalf("the teardown's error = %v, want the cleanup failure named with the leftover warning", err)
	}
}

// TestACancelledStartStillCleansUpWhatItCreated pins the teardown's other
// half: with the daemon cooperating, a start cancelled by its context
// still removes the containers and network it created — the teardown's own
// context is not the cancelled one.
func TestACancelledStartStillCleansUpWhatItCreated(t *testing.T) {
	client := newFakeDockerClient()
	executor := NewExecutor(client)
	cancelled, cancel := context.WithCancel(context.Background())
	created := []ContainerRecord{{ContainerName: "engine", ContainerID: "container-1", StartOrder: 0}}
	client.containers["container-1"] = map[string]any{}
	client.networks["network-1"] = map[string]any{}
	cancel()

	if err := executor.teardownAndWrap(cancelled, "replica-1", "network-1", created, context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("the teardown's error = %v, want the original cancellation returned whole", err)
	}
	if _, stillHeld := client.containers["container-1"]; stillHeld {
		t.Fatal("the cancelled start left its container on the node; the teardown must remove it through its own context")
	}
	if _, stillHeld := client.networks["network-1"]; stillHeld {
		t.Fatal("the cancelled start left its network on the node; the teardown must remove it through its own context")
	}
}

// TestExecutorInspectReportsWhenDockerStartedTheContainer pins the start
// time the uptime on the Servers page is computed from: Docker's
// State.StartedAt, parsed and in UTC. Docker's zero time, which a container
// that never started carries, is no start time at all.
func TestExecutorInspectReportsWhenDockerStartedTheContainer(t *testing.T) {
	client := newFakeDockerClient()
	executor := NewExecutor(client)
	runtime, err := executor.Start(context.Background(), executorTestInput(), 5.0)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	containerID := runtime.Containers[0].ContainerID

	client.startedAt[containerID] = "2026-09-27T08:14:03.123456789+02:00"
	statuses, err := executor.Inspect(context.Background(), runtime)
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}
	want := time.Date(2026, 9, 27, 6, 14, 3, 123456789, time.UTC)
	if statuses[0].StartedAt == nil || !statuses[0].StartedAt.Equal(want) || statuses[0].StartedAt.Location() != time.UTC {
		t.Fatalf("started_at = %v, want %v in UTC", statuses[0].StartedAt, want)
	}

	client.startedAt[containerID] = "0001-01-01T00:00:00Z"
	statuses, err = executor.Inspect(context.Background(), runtime)
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}
	if statuses[0].StartedAt != nil {
		t.Fatalf("started_at = %v, want nil for Docker's zero time", statuses[0].StartedAt)
	}
}

// TestExecutorInspectReportsWhatDockerCallsTheContainer pins the facts an
// operator reads on the node: Docker's own name (without its leading "/") and
// full id, the image id, whether it was killed for memory, and no finish time
// while Docker reports its zero time.
func TestExecutorInspectReportsWhatDockerCallsTheContainer(t *testing.T) {
	client := newFakeDockerClient()
	executor := NewExecutor(client)
	runtime, err := executor.Start(context.Background(), executorTestInput(), 5.0)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	containerID := runtime.Containers[0].ContainerID
	client.oomKilled[containerID] = true

	statuses, err := executor.Inspect(context.Background(), runtime)
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}
	status := statuses[0]
	if status.RuntimeContainerName != "onprem-ai-replica-"+containerID {
		t.Fatalf("RuntimeContainerName = %q", status.RuntimeContainerName)
	}
	if status.RuntimeContainerID != containerID {
		t.Fatalf("RuntimeContainerID = %q, want %q", status.RuntimeContainerID, containerID)
	}
	if status.RuntimeImageID != "sha256:"+strings.Repeat("ab", 32) {
		t.Fatalf("RuntimeImageID = %q", status.RuntimeImageID)
	}
	if !status.OOMKilled {
		t.Fatal("OOMKilled = false, want true")
	}
	if status.FinishedAt != nil {
		t.Fatalf("FinishedAt = %v, want nil for Docker's zero time", status.FinishedAt)
	}

	// Gone from Docker: the id stays the record's, the name is unknown.
	_ = executor.Remove(context.Background(), runtime)
	statuses, err = executor.Inspect(context.Background(), runtime)
	if err != nil {
		t.Fatalf("Inspect() after remove error = %v", err)
	}
	if statuses[0].RuntimeContainerID != containerID || statuses[0].RuntimeContainerName != "" {
		t.Fatalf("after remove: RuntimeContainerID = %q RuntimeContainerName = %q", statuses[0].RuntimeContainerID, statuses[0].RuntimeContainerName)
	}
}

// TestExecutorStartFailureCarriesDockersStateOfTheContainer: a container
// that exited while starting carries Docker's own state of it
// (container_state: exit code, Docker's memory kill mark, its error text, when
// it finished) and the container's id, and names no cause: the evidence is
// not complete yet.
func TestExecutorStartFailureCarriesDockersStateOfTheContainer(t *testing.T) {
	client := newFakeDockerClient()
	client.createHook = func(containerID string) {
		client.inspectState[containerID] = "exited"
		client.exitedCode[containerID] = 137
		client.oomKilled[containerID] = true
		client.stateError[containerID] = "container killed: out of memory"
		client.finishedAt[containerID] = "2026-11-30T10:15:00.5Z"
	}
	_, err := NewExecutor(client).Start(context.Background(), executorTestInput(), 5.0)
	var executorErr *ExecutorError
	if !errors.As(err, &executorErr) {
		t.Fatalf("error = %v, want an executor error", err)
	}
	want := `state exited, exit code 137, Docker reports a memory kill, error "container killed: out of memory", finished at 2026-11-30T10:15:00.5Z`
	if got := executorErr.Context[knownerrors.ContainerState]; got != want {
		t.Fatalf("container_state = %q, want %q", got, want)
	}
	if executorErr.Message != "The engine's container \"engine\" exited with code 137 while starting." {
		t.Fatalf("message = %q, want the headline alone", executorErr.Message)
	}
	if client.exitedCode[executorErr.Context["container_id"]] != 137 {
		t.Fatalf("container_id = %q, want the failed container's", executorErr.Context["container_id"])
	}
}

// TestExecutorStartFailureSaysWhenTheContainerPrintedNothing: an empty log
// is said in log_output, never left for a reader to guess.
func TestExecutorStartFailureSaysWhenTheContainerPrintedNothing(t *testing.T) {
	client := newFakeDockerClient()
	client.logLines = []string{}
	client.createHook = func(containerID string) {
		client.inspectState[containerID] = "exited"
		client.exitedCode[containerID] = 1
	}
	_, err := NewExecutor(client).Start(context.Background(), executorTestInput(), 5.0)
	var executorErr *ExecutorError
	if !errors.As(err, &executorErr) {
		t.Fatalf("error = %v, want an executor error", err)
	}
	if executorErr.LogText != "" || executorErr.Context[knownerrors.LogOutput] != "the container printed no log output" {
		t.Fatalf("failure = %#v, want the empty log said in log_output", executorErr)
	}
}

// TestExecutorTornStartKeepsTheFailuresContext: when the teardown after a
// failed start cannot remove what it created, the failure keeps its own
// context and log beside the cleanup's failure.
func TestExecutorTornStartKeepsTheFailuresContext(t *testing.T) {
	client := newFakeDockerClient()
	client.removeRefuses = errors.New("device or resource busy")
	client.createHook = func(containerID string) {
		client.inspectState[containerID] = "exited"
		client.exitedCode[containerID] = 1
	}
	_, err := NewExecutor(client).Start(context.Background(), executorTestInput(), 5.0)
	var executorErr *ExecutorError
	if !errors.As(err, &executorErr) {
		t.Fatalf("error = %v, want an executor error", err)
	}
	if !strings.Contains(executorErr.Message, "Cleanup after this failure also failed to remove: device or resource busy") {
		t.Fatalf("message = %q, want the cleanup failure", executorErr.Message)
	}
	if executorErr.Context["container_name"] != "engine" || executorErr.Context[knownerrors.ContainerState] == "" ||
		!strings.Contains(executorErr.LogText, "engine log line") {
		t.Fatalf("failure = %#v, want its context and log kept", executorErr)
	}
}

// Docker's events of one container: another container's and the exec events of
// a health check are left out.
func TestContainerEventsAreTheContainersOwn(t *testing.T) {
	client := newFakeDockerClient()
	client.daemonEvents = []RuntimeEvent{
		{Action: "kill", ActorID: "container-1", Signal: "15"},
		{Action: "exec_die", ActorID: "container-1", ExitCode: "0"},
		{Action: "die", ActorID: "container-2", ExitCode: "1"},
		{Action: "die", ActorID: "container-1", ExitCode: "143"},
	}
	events, err := NewExecutor(client).ContainerEvents(context.Background(), "container-1", time.Unix(0, 0), time.Unix(60, 0))
	if err != nil || len(events) != 2 || events[0].Signal != "15" || events[1].ExitCode != "143" {
		t.Fatalf("events = %+v, %v; want the container's kill and die", events, err)
	}
}
