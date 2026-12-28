// The container replica executor: the Docker lifecycle operations (start
// with the orphaned-network sweep and teardown-on-failure, stop in reverse
// order, remove, inspect, logs).

package containers

import (
	"context"
	"errors"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"slices"
	"strings"
	"time"
)

// Executor constants.
const (
	ContainerStartTimeoutSeconds = 120.0
	containerStartPollSeconds    = 0.2
	// logWindowBytes is the log window one read returns: 256 KiB.
	logWindowBytes = 262144
	// EvidenceLogLines is how many of a container's newest log lines a
	// failure's evidence reads: the end of the log, where the cause is,
	// however long the container ran. The log window bounds the bytes.
	EvidenceLogLines = 5000
	// teardownTimeout bounds a failed start's cleanup: the containers and
	// network a failed start leaves must be removed even when the start
	// itself was cancelled, so the teardown runs on its own bounded
	// context rather than the cancelled one.
	teardownTimeout = 30 * time.Second

	// Error codes; stable contract vocabulary.
	ContainerStartFailedCode = "inference-service-replica-container-start-failed"
	containerExitedCode      = "inference-service-replica-container-exited"
	DockerCallFailedCode     = "inference-service-replica-docker-call-failed"
	ImagePullFailedCode      = "inference-service-replica-image-pull-failed"
	stopFailedCode           = "inference-service-replica-stop-timeout"
)

// Docker's OOMKilled mark in words. It is Docker's conclusion, not an
// observation, and Docker misses kills: of 20 containers the kernel killed at
// their memory limit, two at a time, it marked 7.
const (
	DockerReportsMemoryKill   = "Docker reports a memory kill"
	DockerReportsNoMemoryKill = "Docker reports no memory kill (it misses some)"
)

// ExecutorError is a replica operation failure; Code is stable, Message
// complete and sanitized, Context the identifiers an operator needs: for a
// container that did not start, its name, id, exit code and Docker's own state
// of it (container_state).
type ExecutorError struct {
	Code    string
	Message string
	Context map[string]string
	// LogText is the whole log of the container that did not start, read
	// before the failed start's teardown removed the container, windowed
	// like every log read; empty when none was read. It never reaches an
	// operator as it is: the replica's failure builds its evidence from it
	// (the engine's error line, the folded log tail, the code an engine log
	// line decides) and puts that in the context.
	LogText string
}

func (e *ExecutorError) Error() string { return e.Message }

// ContainerRecord is one created container.
type ContainerRecord struct {
	ContainerName string
	ContainerID   string
	StartOrder    int
}

// ReplicaRuntime is the running materialization.
type ReplicaRuntime struct {
	NetworkID       string
	Containers      []ContainerRecord
	PortAllocations []PortAllocation
}

// Executor owns the Docker lifecycle for replicas.
type Executor struct {
	client DockerClient
}

// NewExecutor creates the executor over the Docker client seam.
func NewExecutor(client DockerClient) *Executor {
	return &Executor{client: client}
}

// Start creates the network and containers, waits for each to reach
// running, and parses the port allocations.
func (e *Executor) Start(
	ctx context.Context,
	input MaterializationInput,
	startTimeoutSeconds float64,
) (*ReplicaRuntime, error) {
	replicaID := input.InferenceServiceReplicaID

	// 1. The GPU host config is already in the input (prepared by the caller).
	// 2. The materialization plan.
	plan, err := materializeReplica(input)
	if err != nil {
		return nil, &ExecutorError{
			Code:    DockerCallFailedCode,
			Message: fmt.Sprintf("Inference service replica %q: could not prepare to start its containers: %s", replicaID, err.Error()),
		}
	}

	// 3. The orphaned-network sweep: any network carrying this replica's
	// label is orphaned by definition; remove it before creating a new one.
	networks, err := e.client.ListNetworks(ctx, LabelInferenceServiceReplicaID+"="+replicaID)
	if err != nil {
		return nil, &ExecutorError{
			Code:    DockerCallFailedCode,
			Message: fmt.Sprintf("Inference service replica %q: could not list this replica's leftover networks before starting: %s", replicaID, err.Error()),
		}
	}
	for _, network := range networks {
		orphanID := network.NetworkID
		if removeErr := e.client.RemoveNetwork(ctx, orphanID); removeErr != nil {
			if errors.As(removeErr, new(*DockerNotFoundError)) {
				continue
			}
			return nil, &ExecutorError{
				Code: DockerCallFailedCode,
				Message: fmt.Sprintf("Inference service replica %q: could not remove its orphaned network %s before starting: %s",
					replicaID, orphanID, removeErr.Error()),
			}
		}
	}

	// 4. Create the network.
	networkID, err := e.client.CreateNetwork(ctx, plan.NetworkRequest)
	if err != nil {
		return nil, &ExecutorError{
			Code:    ContainerStartFailedCode,
			Message: fmt.Sprintf("Inference service replica %q: Docker refused to create its network: %s", replicaID, err.Error()),
		}
	}

	// 5. Create and start each container in order.
	var created []ContainerRecord
	var allocations []PortAllocation
	for index, containerPlan := range plan.Containers {
		containerID, err := e.client.CreateContainer(ctx, containerPlan.Request)
		if err != nil {
			return nil, e.teardownAndWrap(ctx, replicaID, networkID, created,
				&ExecutorError{
					Code:    ContainerStartFailedCode,
					Message: fmt.Sprintf("Inference service replica %q: Docker refused to create container %q: %s", replicaID, containerPlan.containerName, err.Error()),
				})
		}
		record := ContainerRecord{
			ContainerName: containerPlan.containerName,
			ContainerID:   containerID,
			StartOrder:    index,
		}
		created = append(created, record)

		if err := e.client.StartContainer(ctx, containerID); err != nil {
			return nil, e.teardownAndWrap(ctx, replicaID, networkID, created,
				&ExecutorError{
					Code:    ContainerStartFailedCode,
					Message: fmt.Sprintf("Inference service replica %q: Docker refused to start container %q: %s", replicaID, containerPlan.containerName, err.Error()),
					Context: map[string]string{"container_name": containerPlan.containerName, "container_id": containerID},
				})
		}

		// Wait until running.
		inspect, waitErr := e.waitUntilRunning(ctx, containerPlan.containerName, containerID, startTimeoutSeconds)
		if waitErr != nil {
			return nil, e.teardownAndWrap(ctx, replicaID, networkID, created, waitErr)
		}

		// Parse the port allocations.
		allocations = append(allocations, portsFromInspect(inspect)...)
	}

	return &ReplicaRuntime{
		NetworkID:       networkID,
		Containers:      created,
		PortAllocations: allocations,
	}, nil
}

// waitUntilRunning polls until the container reaches running, with its
// own exited, restarting, and timeout cases.
func (e *Executor) waitUntilRunning(
	ctx context.Context,
	containerName, containerID string,
	timeoutSeconds float64,
) (ContainerInspection, error) {
	deadline := time.Now().Add(time.Duration(timeoutSeconds * float64(time.Second)))
	pollInterval := time.Duration(containerStartPollSeconds * float64(time.Second))
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ContainerInspection{}, ctx.Err()
		}
		inspect, err := e.client.InspectContainer(ctx, containerID)
		if err != nil {
			if errors.As(err, new(*DockerNotFoundError)) {
				return ContainerInspection{}, &ExecutorError{
					Code:    containerExitedCode,
					Message: fmt.Sprintf("Container %q no longer exists in Docker during start", containerName),
					Context: map[string]string{"container_name": containerName, "container_id": containerID},
				}
			}
			return ContainerInspection{}, &ExecutorError{
				Code:    DockerCallFailedCode,
				Message: fmt.Sprintf("Could not inspect container %q (%s) during start: %s", containerName, containerID, err.Error()),
			}
		}
		if !inspect.StateReported {
			return ContainerInspection{}, &ExecutorError{
				Code:    ContainerStartFailedCode,
				Message: fmt.Sprintf("Docker returned a malformed inspect response for container %q during start: the State field is missing or is not an object", containerName),
			}
		}
		status := inspect.StateWord
		restartCount := intOrZero(inspect.RestartCount)
		exitCode := intOrZero(inspect.ExitCode)

		if status == "running" && restartCount == 0 {
			return inspect, nil
		}
		if status == "exited" || status == "dead" {
			return ContainerInspection{}, e.startFailure(ctx, containerExitedCode, containerName, containerID, inspect,
				fmt.Sprintf("The engine's container %q exited with code %d while starting.", containerName, exitCode), "")
		}
		if status == "restarting" || restartCount > 0 {
			return ContainerInspection{}, e.startFailure(ctx, containerExitedCode, containerName, containerID, inspect,
				fmt.Sprintf("The engine's container %q is restarting after exit code %d while starting (restart count %d, Docker state %q).",
					containerName, exitCode, restartCount, status), "")
		}
		// The poll gap honours the caller's context: a cancelled start
		// stops within one interval instead of sleeping it out.
		select {
		case <-ctx.Done():
			return ContainerInspection{}, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
	// Timeout. The final state is enrichment, reported honestly: an
	// inspect that itself failed carries its reason, and an absent state
	// says it was not reported -- never a fabricated "Docker reports state
	// \"unknown\"" for a value Docker never sent.
	inspect, inspectErr := e.client.InspectContainer(ctx, containerID)
	stateText := ""
	if inspectErr == nil {
		stateText = inspect.StateWord
	}
	stateReport := fmt.Sprintf("Docker reports state %q", stateText)
	if inspectErr != nil {
		stateReport = fmt.Sprintf("the container's final state could not be read: %s", inspectErr.Error())
	} else if stateText == "" {
		stateReport = "the container's final state was not reported"
	}
	failure := e.startFailure(ctx, ContainerStartFailedCode, containerName, containerID, inspect,
		fmt.Sprintf("The engine's container %q did not reach running within %.0fs.", containerName, timeoutSeconds),
		stateReport)
	if inspectErr != nil {
		failure.Context[knownerrors.ContainerState] = stateReport
	}
	return ContainerInspection{}, failure
}

// startFailure is the failure of a container that did not start: the
// headline, then the Cause line when the executor knows it (the timeout's
// final state; otherwise the replica's failure concludes it from the
// evidence), the container's name, id, exit code and Docker's own state of it
// in the context, and its whole log in LogText
// for the replica's failure to build its evidence from. A log that could not
// be read, or that is empty, says so in log_output -- never a stand-in shown
// as if the container had printed it.
func (e *Executor) startFailure(
	ctx context.Context, code, containerName, containerID string,
	inspect ContainerInspection, headline, cause string,
) *ExecutorError {
	failureContext := map[string]string{
		"container_name":           containerName,
		"container_id":             containerID,
		knownerrors.ContainerState: ContainerStateText(containerStateFactsOf(inspect)),
	}
	if inspect.ExitCode != nil {
		failureContext["exit_code"] = fmt.Sprintf("%d", *inspect.ExitCode)
	}
	message := headline
	if cause != "" {
		message += "\nCause: " + cause
	}
	failure := &ExecutorError{Code: code, Message: message, Context: failureContext}
	lines, err := e.ReadContainerLogTail(ctx, containerID, EvidenceLogLines)
	switch {
	case err != nil:
		failureContext[knownerrors.LogOutput] = "the container's log could not be read: " + err.Error()
	case len(lines) == 0:
		failureContext[knownerrors.LogOutput] = "the container printed no log output"
	default:
		texts := make([]string, 0, len(lines))
		for _, line := range lines {
			texts = append(texts, line.Text)
		}
		failure.LogText = strings.Join(texts, "\n")
	}
	return failure
}

// ContainerStateFacts is Docker's own state of one container, as its
// inspect reports it.
type ContainerStateFacts struct {
	// State is Docker's state word (exited, dead, restarting, ...) or the
	// contract's state name.
	State string
	// ExitCode is nil when Docker reported none.
	ExitCode  *int
	OOMKilled bool
	// Error is Docker's own error text for the container (State.Error);
	// empty when it reported none.
	Error string
	// FinishedAt is nil while the container has not stopped.
	FinishedAt *time.Time
}

// ContainerStateText is the container_state evidence: Docker's own state of
// the failed container in one line, each fact Docker did not report said so.
func ContainerStateText(facts ContainerStateFacts) string {
	parts := []string{}
	if facts.State != "" {
		parts = append(parts, "state "+facts.State)
	} else {
		parts = append(parts, "state not reported")
	}
	if facts.ExitCode != nil {
		parts = append(parts, fmt.Sprintf("exit code %d", *facts.ExitCode))
	} else {
		parts = append(parts, "exit code not reported")
	}
	if facts.OOMKilled {
		parts = append(parts, DockerReportsMemoryKill)
	} else {
		parts = append(parts, DockerReportsNoMemoryKill)
	}
	if facts.Error != "" {
		parts = append(parts, fmt.Sprintf("error %q", facts.Error))
	} else {
		parts = append(parts, "no error text")
	}
	if facts.FinishedAt != nil {
		parts = append(parts, "finished at "+facts.FinishedAt.Format(time.RFC3339Nano))
	} else {
		parts = append(parts, "not finished")
	}
	return strings.Join(parts, ", ")
}

// containerStateFactsOf is the state facts of one inspect.
func containerStateFactsOf(inspect ContainerInspection) ContainerStateFacts {
	state := inspect.state()
	return ContainerStateFacts{
		State:      inspect.StateWord,
		ExitCode:   inspect.ExitCode,
		OOMKilled:  boolField(state, "OOMKilled"),
		Error:      inspect.StateError,
		FinishedAt: dockerTimestamp(state, "FinishedAt"),
	}
}

// Stop stops the containers in reverse start order (dependents first).
func (e *Executor) Stop(ctx context.Context, runtime *ReplicaRuntime, timeoutSeconds float64) error {
	var failures []string
	for i := len(runtime.Containers) - 1; i >= 0; i-- {
		record := runtime.Containers[i]
		if err := e.client.StopContainer(ctx, record.ContainerID, timeoutSeconds); err != nil {
			if errors.As(err, new(*DockerNotFoundError)) {
				continue
			}
			failures = append(failures, fmt.Sprintf("container %q (%s): %s", record.ContainerName, record.ContainerID, err.Error()))
			continue
		}
		if err := e.client.WaitContainer(ctx, record.ContainerID); err != nil {
			if errors.As(err, new(*DockerNotFoundError)) {
				continue
			}
			failures = append(failures, fmt.Sprintf("waiting for container %q (%s): %s", record.ContainerName, record.ContainerID, err.Error()))
		}
	}
	if len(failures) > 0 {
		return &ExecutorError{
			Code:    stopFailedCode,
			Message: "Stopping inference service replica containers failed: " + strings.Join(failures, "; "),
		}
	}
	return nil
}

// Remove tears down the containers (reverse order, force) and the network.
func (e *Executor) Remove(ctx context.Context, runtime *ReplicaRuntime) error {
	var failures []string
	for i := len(runtime.Containers) - 1; i >= 0; i-- {
		record := runtime.Containers[i]
		if err := e.client.RemoveContainer(ctx, record.ContainerID, true); err != nil {
			if errors.As(err, new(*DockerNotFoundError)) {
				continue
			}
			failures = append(failures, fmt.Sprintf("container %q (%s): %s", record.ContainerName, record.ContainerID, err.Error()))
		}
	}
	if err := e.client.RemoveNetwork(ctx, runtime.NetworkID); err != nil {
		if !errors.As(err, new(*DockerNotFoundError)) {
			failures = append(failures, fmt.Sprintf("network %s: %s", runtime.NetworkID, err.Error()))
		}
	}
	if len(failures) > 0 {
		return &ExecutorError{
			Code:    DockerCallFailedCode,
			Message: "Removing inference service replica containers/network failed: " + strings.Join(failures, "; "),
		}
	}
	return nil
}

// teardownAndWrap cleans up after a failed start and wraps the error with
// the cleanup detail. The teardown runs on a fresh bounded context: the
// caller's context may be the very thing that failed the start (a
// cancellation, a deadline), and removing what was created through it once
// failed every call with the same cancellation — leaving the containers
// and network in place while the reason they were left was silently
// discarded. The cleanup failures ride along on ANY original error now,
// not only the executor's own: a start cancelled by its context deserves
// to say its cleanup failed exactly as much as a refused start does.
func (e *Executor) teardownAndWrap(
	ctx context.Context,
	replicaID, networkID string,
	created []ContainerRecord,
	original error,
) error {
	teardownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), teardownTimeout)
	defer cancel()
	var cleanupFailures []string
	for i := len(created) - 1; i >= 0; i-- {
		if err := e.client.RemoveContainer(teardownCtx, created[i].ContainerID, true); err != nil {
			if !errors.As(err, new(*DockerNotFoundError)) {
				cleanupFailures = append(cleanupFailures, err.Error())
			}
		}
	}
	if err := e.client.RemoveNetwork(teardownCtx, networkID); err != nil {
		if !errors.As(err, new(*DockerNotFoundError)) {
			cleanupFailures = append(cleanupFailures, err.Error())
		}
	}
	if len(cleanupFailures) > 0 {
		var executorErr *ExecutorError
		if errors.As(original, &executorErr) {
			// The failure's own context and log stay: the cleanup's failure is
			// added to it, never instead of it.
			return &ExecutorError{
				Code: executorErr.Code,
				Message: executorErr.Message +
					"\nCleanup after this failure also failed to remove: " + strings.Join(cleanupFailures, "; "),
				Context: executorErr.Context,
				LogText: executorErr.LogText,
			}
		}
		return fmt.Errorf(
			"%w. The cleanup after this failure also failed to remove: %s; the containers and network it names are still on this node",
			original, strings.Join(cleanupFailures, "; "))
	}
	return original
}

// Inspect returns every container's status, each carrying its own process
// id and the full host process tree walked from it — the join keys the
// per-replica GPU attribution reads.
func (e *Executor) Inspect(ctx context.Context, runtime *ReplicaRuntime) ([]ContainerStatus, error) {
	var result []ContainerStatus
	for _, record := range runtime.Containers {
		inspect, err := e.client.InspectContainer(ctx, record.ContainerID)
		if err != nil {
			if errors.As(err, new(*DockerNotFoundError)) {
				result = append(result, ContainerStatus{
					Name:               record.ContainerName,
					State:              "CONTAINER_STATE_DEAD",
					ExitCode:           -1,
					StatusMessage:      fmt.Sprintf("Container %s no longer exists in Docker", shortID(record.ContainerID)),
					RuntimeContainerID: record.ContainerID,
				})
				continue
			}
			return nil, &ExecutorError{
				Code: DockerCallFailedCode,
				Message: fmt.Sprintf("Could not inspect container %q (%s): %s",
					record.ContainerName, record.ContainerID, err.Error()),
			}
		}
		if !inspect.StateReported {
			return nil, &ExecutorError{
				Code: DockerCallFailedCode,
				Message: fmt.Sprintf("Docker returned a malformed inspect response for container %q: the State field is missing or is not an object",
					record.ContainerName),
			}
		}
		dockerStatus := inspect.StateWord
		contractState, mapped := dockerStates[dockerStatus]
		if !mapped {
			contractState = "CONTAINER_STATE_UNSPECIFIED"
		}
		exitCode := intOrZero(inspect.ExitCode)
		restartCount := intOrZero(inspect.RestartCount)
		statusMessage := fmt.Sprintf("Docker state %s", dockerStatus)
		if dockerStatus == "exited" || dockerStatus == "dead" {
			statusMessage = fmt.Sprintf("Container exited with exit code %d", exitCode)
			if inspect.StateError != "" {
				statusMessage += ": " + inspect.StateError
			}
		}
		state := inspect.state()
		startedAt := dockerStartedAt(state)
		pid := toInt(state["Pid"])
		// The published ports ride with the state, read from the same
		// inspect: Docker's restart policy rebinds a NEW ephemeral host
		// port on every restart, so a port map read once goes stale
		// exactly when the container restarts underneath it -- a caller
		// that refreshes per poll gets the port the container is actually
		// listening on.
		result = append(result, ContainerStatus{
			Name:                 record.ContainerName,
			State:                contractState,
			ExitCode:             exitCode,
			RestartCount:         restartCount,
			Pid:                  pid,
			HostProcessTree:      HostProcessTree(pid, nil),
			StartedAt:            startedAt,
			PortAllocations:      portsFromInspect(inspect),
			StatusMessage:        statusMessage,
			RuntimeContainerName: strings.TrimPrefix(stringField(inspect.document["Name"]), "/"),
			RuntimeContainerID:   record.ContainerID,
			RuntimeImageID:       stringField(inspect.document["Image"]),
			FinishedAt:           dockerTimestamp(state, "FinishedAt"),
			OOMKilled:            boolField(state, "OOMKilled"),
			StateError:           inspect.StateError,
		})
	}
	return result, nil
}

// boolField is one boolean field of a Docker inspect object; false when absent.
func boolField(object map[string]any, key string) bool {
	value, _ := object[key].(bool)
	return value
}

// MissingImages returns the pinned references the daemon does not hold. A
// reference the daemon could not be asked about is an error, never a
// missing image: a daemon outage once counted every image as missing and
// drove the replica into IMAGE_PULLING re-download work while hiding the
// reason an operator could act on (the predicate rule: a probe returns
// its negative only when failure is genuinely equivalent to the negative
// result).
func (e *Executor) MissingImages(ctx context.Context, pinnedReferences map[string]string) ([]string, error) {
	var missing []string
	for _, reference := range pinnedReferences {
		if _, err := e.client.InspectImage(ctx, reference); err != nil {
			var notFound *DockerNotFoundError
			if errors.As(err, &notFound) {
				missing = append(missing, reference)
				continue
			}
			// Docker's own answer: the daemon could not be asked, which is
			// Docker's failure with its text, never the reconciler's own.
			return nil, &ExecutorError{
				Code: DockerCallFailedCode,
				Message: fmt.Sprintf("Docker could not say whether it holds the container image %q.\nCause: %s",
					reference, err.Error()),
				Context: map[string]string{knownerrors.ImageReference: reference},
			}
		}
	}
	return missing, nil
}

// ReadContainerLogs returns the container's log lines since a wall-clock
// nanosecond, each carrying the stream it arrived on, windowed to the last
// logWindowBytes of text so an engine that logs without bound cannot make
// the log-phase marker matcher hold an unbounded slice. The cursor is
// sub-second because a log follower's next read must start at the exact
// moment its previous read began: a whole-second cursor re-serves every
// line written in the second a read started, and a stream built on it
// would duplicate each such batch.
func (e *Executor) ReadContainerLogs(ctx context.Context, containerID string, sinceUnixNanoseconds int64) ([]LogLine, error) {
	lines, err := e.client.ContainerLogLines(ctx, containerID, sinceUnixNanoseconds)
	if err != nil {
		return nil, &ExecutorError{
			Code:    DockerCallFailedCode,
			Message: fmt.Sprintf("Could not read the log of container %s: %s", containerID, err.Error()),
		}
	}
	return windowLogLines(lines, logWindowBytes), nil
}

// ReadContainerLogTail returns the container's newest lineCount log lines,
// each carrying the stream it arrived on, windowed like ReadContainerLogs:
// the end of the log, for a failure's evidence. ReadContainerLogs since the
// start of a log that outgrew the read bound would answer with its head.
func (e *Executor) ReadContainerLogTail(ctx context.Context, containerID string, lineCount int) ([]LogLine, error) {
	lines, err := e.client.ContainerLogLinesTail(ctx, containerID, lineCount)
	if err != nil {
		return nil, &ExecutorError{
			Code:    DockerCallFailedCode,
			Message: fmt.Sprintf("Could not read the end of the log of container %s: %s", containerID, err.Error()),
		}
	}
	return windowLogLines(lines, logWindowBytes), nil
}

// ContainerEvents returns Docker's own events for one container in a closed
// window, without the exec events of its health check. Docker answers for a
// removed container too, and keeps only its newest events.
func (e *Executor) ContainerEvents(ctx context.Context, containerID string, since, until time.Time) ([]RuntimeEvent, error) {
	// The window's end is exclusive and in whole seconds: one second more
	// holds the event that has just happened.
	events, err := e.client.DaemonEvents(ctx, since.Unix(), until.Unix()+1)
	if err != nil {
		return nil, &ExecutorError{
			Code:    DockerCallFailedCode,
			Message: fmt.Sprintf("Could not read Docker's events for container %s: %s", containerID, err.Error()),
		}
	}
	return slices.DeleteFunc(events, func(event RuntimeEvent) bool {
		return event.ActorID != containerID || strings.HasPrefix(event.Action, "exec_")
	}), nil
}

// windowLogLines keeps the newest lines whose combined text fits the byte
// window: the bound the byte-cut window held, at line granularity, so the
// matcher and the failure reasons see whole lines and never a torn one.
func windowLogLines(lines []LogLine, windowBytes int) []LogLine {
	total := 0
	for _, line := range lines {
		total += len(line.Text)
	}
	if total <= windowBytes {
		return lines
	}
	kept := 0
	for index := len(lines) - 1; index >= 0; index-- {
		kept += len(lines[index].Text)
		if kept > windowBytes {
			// This line does not fit: the window is the lines after it.
			return lines[index+1:]
		}
	}
	return lines
}

// PullImageEvents pulls one image, invoking onEvent for every progress
// event as it arrives — the IMAGE_PULLING fallback's stream.
func (e *Executor) PullImageEvents(ctx context.Context, reference string, onEvent func(ImagePullEvent) error) error {
	return e.client.PullImageEventsStream(ctx, reference, onEvent)
}

// ImageHeld reports whether the daemon holds the reference; a missing image
// is false, not an error.
func (e *Executor) ImageHeld(ctx context.Context, reference string) (bool, error) {
	_, err := e.client.InspectImage(ctx, reference)
	if err != nil {
		if errors.As(err, new(*DockerNotFoundError)) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// DaemonFacts returns the daemon's own facts: which GPU routes (registered
// runtime, CDI) it has, which the GPU device mapping is built for.
func (e *Executor) DaemonFacts(ctx context.Context) (DaemonFacts, error) {
	return e.client.DaemonFacts(ctx)
}

// ListOwnedContainers returns every container (running or not) carrying
// this inference node's ownership label, with the replica, the container
// name and the spec fingerprint its labels name.
func (e *Executor) ListOwnedContainers(ctx context.Context, inferenceNodeID string) ([]OwnedContainer, error) {
	listed, err := e.client.ListContainers(ctx, LabelInferenceNodeID+"="+inferenceNodeID)
	if err != nil {
		return nil, err
	}
	owned := make([]OwnedContainer, 0, len(listed))
	for _, container := range listed {
		owned = append(owned, OwnedContainer{
			ContainerID:               container.ContainerID,
			InferenceServiceReplicaID: container.Labels[LabelInferenceServiceReplicaID],
			ContainerName:             container.Labels[LabelContainerName],
			SpecFingerprint:           container.Labels[LabelSpecFingerprint],
			// The list endpoint's own state word: "running", not the
			// inspect shape.
			Running: container.StateWord == "running",
		})
	}
	return owned, nil
}

// ListOwnedNetworks returns every network carrying this inference node's
// ownership label, with the replica its label names.
func (e *Executor) ListOwnedNetworks(ctx context.Context, inferenceNodeID string) ([]OwnedNetwork, error) {
	listed, err := e.client.ListNetworks(ctx, LabelInferenceNodeID+"="+inferenceNodeID)
	if err != nil {
		return nil, err
	}
	owned := make([]OwnedNetwork, 0, len(listed))
	for _, network := range listed {
		owned = append(owned, OwnedNetwork{
			NetworkID:                 network.NetworkID,
			InferenceServiceReplicaID: network.Labels[LabelInferenceServiceReplicaID],
		})
	}
	return owned, nil
}

// InspectPortAllocations returns the per-container port allocations.
func (e *Executor) InspectPortAllocations(ctx context.Context, runtime *ReplicaRuntime) (map[string][]PortAllocation, error) {
	result := map[string][]PortAllocation{}
	for _, record := range runtime.Containers {
		inspect, err := e.client.InspectContainer(ctx, record.ContainerID)
		if err != nil {
			return nil, &ExecutorError{
				Code: DockerCallFailedCode,
				Message: fmt.Sprintf("Could not read the published ports of container %q (%s): %s",
					record.ContainerName, record.ContainerID, err.Error()),
			}
		}
		result[record.ContainerName] = portsFromInspect(inspect)
	}
	return result, nil
}

// dockerStartedAt is when Docker last started the container, from the
// inspect's State.StartedAt (RFC 3339 with nanoseconds). Nil when the value is
// absent, unparseable, or Docker's zero time (0001-01-01T00:00:00Z), which is
// what a container that never started carries: no start time is reported
// rather than one two thousand years ago.
func dockerStartedAt(state map[string]any) *time.Time {
	return dockerTimestamp(state, "StartedAt")
}

// dockerTimestamp is one of Docker's State timestamps; nil when absent,
// unparsable, or Docker's zero time ("0001-01-01T00:00:00Z", which it reports
// for a moment that has not happened).
func dockerTimestamp(state map[string]any, key string) *time.Time {
	raw, _ := state[key].(string)
	if raw == "" {
		return nil
	}
	moment, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || moment.IsZero() || moment.Year() <= 1 {
		return nil
	}
	moment = moment.UTC()
	return &moment
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
