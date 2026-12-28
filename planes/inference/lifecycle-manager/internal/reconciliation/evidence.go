// The evidence a replica failure's error report carries, so the report alone
// holds the cause (docs/architecture/error-reports.md):
// the engine's own error line, the log before it, the GPUs' memory and the
// other replicas on them at the failure, the engine's command and image.
// Which keys a code needs is the known errors' list
// (contracts/error-codes/known-errors.yaml, evidence). Everything here is
// read at the moment the failure is decided, from what the node already
// holds; nothing waits on the control plane.

package reconciliation

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// reportLogTailMaxCharacters bounds the log tail a report carries. An
// engine's traceback across eight tensor-parallel workers is often 60 to 100
// lines; the complete log stays in the error report package.
const reportLogTailMaxCharacters = 10000

// engineErrorLineMaxCharacters bounds the engine's error line.
const engineErrorLineMaxCharacters = 1000

// engineCommandMaxCharacters bounds the engine command a report carries.
const engineCommandMaxCharacters = 4000

// evidenceReadTimeout bounds the reads the evidence takes (the GPU reading
// and one container log): a failure is reported late rather than never.
const evidenceReadTimeout = 5 * time.Second

// repeatedLineNumbers are the parts of a line that differ between the
// workers of one engine printing the same message: process ids, tensor-,
// data-, pipeline- and expert-parallel ranks. Lines equal but for them are
// one line repeated.
var repeatedLineNumbers = regexp.MustCompile(`(pid=|rank=|rank |_TP|_DP|_PP|_EP|TP|DP)\d+`)

// pythonExceptionLine is the last line of a Python traceback: the
// exception's class and its message ("ValueError: Free memory on device
// ...", "torch.OutOfMemoryError: CUDA out of memory ...").
var pythonExceptionLine = regexp.MustCompile(`\b[A-Za-z_][\w.]*(Error|Exception|Exit)\b: \S`)

// errorLogLine is a line an engine logged at error level.
var errorLogLine = regexp.MustCompile(`\bERROR\b|\b[Ee]rror: \S`)

// genericEndLine matches the lines an engine prints after every failed
// start whatever the cause: they say that it failed, not why.
var genericEndLine = regexp.MustCompile(
	`EngineCore failed to start|Traceback \(most recent call last\)|` +
		`Engine core initialization failed|process exited with status`)

// reportLogTail is the log tail a report carries: the log's lines with
// identical lines in a row folded into one with a count, cropped by
// errorreports.LogTail to reportLogTailMaxCharacters with the newest kept.
func reportLogTail(text string) string {
	return errorreports.LogTail(foldedLogLines(text), reportLogTailMaxCharacters)
}

// foldedLogLines is the log's non-empty lines, a carriage-return progress
// line reduced to its last state, and runs of lines equal but for their
// workers' numbers folded into one line with "(x N)".
func foldedLogLines(text string) []string {
	var folded []string
	previousKey := ""
	repeats := 0
	flush := func() {
		if repeats > 1 {
			folded[len(folded)-1] += fmt.Sprintf(" (x %d)", repeats)
		}
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		if index := strings.LastIndex(line, "\r"); index >= 0 {
			line = line[index+1:]
		}
		line = strings.TrimRight(line, " \t")
		if strings.TrimSpace(line) == "" {
			continue
		}
		key := repeatedLineNumbers.ReplaceAllString(line, "${1}*")
		if key == previousKey && len(folded) > 0 {
			repeats++
			continue
		}
		flush()
		folded = append(folded, line)
		previousKey = key
		repeats = 1
	}
	flush()
	return folded
}

// engineErrorLine is the line of the log that names the cause: the last
// Python exception line, else the last line logged at error level, leaving
// out the lines an engine prints after every failure whatever its cause.
// An error-level line is left out too when the process that printed it
// logged an ordinary line afterwards: the process went on, so the line did
// not end it (transformers prints "[ERROR] `max_frames` is part of ...,
// but not documented" at every start of some images, and the engine loads
// on). Empty when the log names none.
func engineErrorLine(text string) string {
	lines := strings.Split(text, "\n")
	fallback := ""
	continued := map[string]bool{}
	for index := len(lines) - 1; index >= 0; index-- {
		line := strings.TrimSpace(strings.TrimRight(lines[index], "\r"))
		if line == "" || genericEndLine.MatchString(line) {
			continue
		}
		if pythonExceptionLine.MatchString(line) {
			return cutToCharacters(line, engineErrorLineMaxCharacters)
		}
		process := logLineProcess(line)
		if !errorLogLine.MatchString(line) {
			if process != "" {
				continued[process] = true
			}
			continue
		}
		if fallback == "" && (process == "" || !continued[process]) {
			fallback = line
		}
	}
	return cutToCharacters(fallback, engineErrorLineMaxCharacters)
}

// logLineProcessTag is the process tag an engine puts before each line of
// its multi-process log: vLLM's "(EngineCore pid=352)", "(APIServer pid=1)",
// "(VllmWorker TP0 pid=405)".
var logLineProcessTag = regexp.MustCompile(`^\(([A-Za-z][\w:]*(?: [A-Za-z]+\d+)?) pid=(\d+)\)`)

// logLineProcess is the process a log line names in its tag, empty for a
// line without one.
func logLineProcess(line string) string {
	match := logLineProcessTag.FindStringSubmatch(line)
	if match == nil {
		return ""
	}
	return match[1] + " " + match[2]
}

// engineProcessEndedLine is a line an engine's parent process prints when
// one of its child processes is gone: vLLM's API server finding its engine
// core dead, a worker that "died unexpectedly", SGLang's parent receiving
// SIGQUIT from a child that died. vLLM's "EngineCore failed to start." is
// not one: the engine core prints it itself when it caught its own error.
var engineProcessEndedLine = regexp.MustCompile(
	`Engine core initialization failed|Failed core proc\(s\)|` +
		`died unexpectedly|SIGQUIT received|Received sigquit from a child process`)

// engineEndedWithoutOwnErrorCause is the Cause line of an engine whose log
// shows one of its processes ended without an error of its own, when nothing
// shows why.
const engineEndedWithoutOwnErrorCause = "an engine process ended and printed no error of its own"

// engineDiedWithoutOwnError reports whether the log shows an engine process
// that ended without an error of its own: a line saying a process of the
// engine ended, and no exception or error-level line that names a cause
// (engineErrorLine finds none). That is how a process killed from outside
// looks, by a signal it cannot catch (SIGKILL from the kernel's or a
// userspace out-of-memory killer).
func engineDiedWithoutOwnError(text string) bool {
	return engineProcessEndedLine.MatchString(text) && engineErrorLine(text) == ""
}

// newestLogText is the newest whole lines of a log text that fit the
// redaction bound. Redaction crops its input from the front, and a log's
// cause is at its end, so the log is cut to its end before it is redacted.
func newestLogText(text string) string {
	if len(text) <= redactionTextLimit {
		return text
	}
	tail := errorreports.TailOfCharacters(text, redactionTextLimit)
	if tail == text {
		return text
	}
	// The cut lands inside a line: the evidence starts at the next whole one.
	if index := strings.IndexByte(tail, '\n'); index >= 0 && index+1 < len(tail) {
		tail = tail[index+1:]
	}
	return tail
}

// logEvidence is the log tail and the engine's error line of one log text.
func logEvidence(text string) map[string]string {
	evidence := map[string]string{}
	redacted := redactSensitiveText(newestLogText(text))
	if tail := reportLogTail(redacted); tail != "" {
		evidence[knownerrors.LogOutput] = tail
	}
	if line := engineErrorLine(redacted); line != "" {
		evidence[knownerrors.EngineErrorLine] = line
	}
	return evidence
}

// failureEvidence is the evidence the failure's code names that its context
// does not hold yet. A code the known errors do not list gets none. A read
// that fails is evidence too: the key then says why it is missing.
func (r *ReplicaReconciler) failureEvidence(
	tracked *trackedReplica, code string, failureContext map[string]string,
) map[string]string {
	keys, known := knownerrors.Evidence(code)
	if !known {
		return nil
	}
	missing := func(key string) bool {
		_, present := failureContext[key]
		return slices.Contains(keys, key) && !present
	}
	ctx, cancel := context.WithTimeout(context.Background(), evidenceReadTimeout)
	defer cancel()

	r.mu.Lock()
	spec := tracked.spec
	runtime := tracked.runtime
	pinned := tracked.pinnedImageReferences
	replicaID := spec.InferenceServiceReplicaID
	others := r.otherReplicasOnGPUsLocked(replicaID, spec.GPU.GPUUUIDs)
	hardwareSample := r.hardwareSample
	executor := r.containerExecutor
	phase := tracked.phase
	statusMessage := tracked.statusMessage
	var hostProcesses []replicaHostProcesses
	if missing(knownerrors.HostMemoryAtFailure) {
		hostProcesses = r.replicaHostProcessesLocked(replicaID)
	}
	containerID := failureContext["container_id"]
	failed := failedReplicaProcessesLocked(tracked, containerID)
	containerRoots := maps.Clone(tracked.containerProcessIDs)
	r.mu.Unlock()

	evidence := map[string]string{}
	if missing(knownerrors.OutOfMemoryKillLines) {
		// A context of its own: the journal reads must not take the time
		// the Docker reads below need, or the other way round.
		evidence[knownerrors.OutOfMemoryKillLines] = outOfMemoryKillLines(context.Background(), failed, time.Now()) +
			controlGroupKillText(containerRoots)
	}
	if missing(knownerrors.LastStatus) {
		evidence[knownerrors.LastStatus] = lastStatusEvidence(phase, statusMessage)
	}
	if missing(knownerrors.ContainerState) && runtime != nil && executor != nil {
		evidence[knownerrors.ContainerState] = containerStateNow(ctx, executor, runtime, failureContext["container_name"])
	}
	if missing(knownerrors.GPUMemoryAtFailure) {
		evidence[knownerrors.GPUMemoryAtFailure] = gpuMemoryEvidence(ctx, hardwareSample, spec.GPU.GPUUUIDs)
	}
	if missing(knownerrors.OtherReplicasOnGPUsAtFailure) {
		evidence[knownerrors.OtherReplicasOnGPUsAtFailure] = others
	}
	if missing(knownerrors.HostMemoryAtFailure) {
		evidence[knownerrors.HostMemoryAtFailure] = hostMemoryEvidence(readMachineMemoryNow(), hostProcesses)
	}
	if spec.Containers != nil {
		if missing(knownerrors.EngineCommand) {
			evidence[knownerrors.EngineCommand] = engineCommandEvidence(spec.Containers.Containers)
		}
		if missing(knownerrors.ImageReference) {
			evidence[knownerrors.ImageReference] = imageReferenceEvidence(spec.Containers.Containers, pinned)
		}
	}
	if (missing(knownerrors.LogOutput) || missing(knownerrors.EngineErrorLine)) && runtime != nil && executor != nil {
		for key, value := range containerLogEvidence(ctx, executor, runtime, spec, failureContext["container_name"]) {
			if missing(key) {
				evidence[key] = value
			}
		}
	}
	// Last: Docker answers up to a second later, when the window has closed.
	if missing(knownerrors.ContainerEvents) && executor != nil {
		containerIDs := failed.containerIDs
		if containerID != "" {
			containerIDs = []string{containerID}
		}
		evidence[knownerrors.ContainerEvents] = containerEventsEvidence(ctx, executor, containerIDs, time.Now())
	}
	return evidence
}

// lastStatusEvidence is the last_status evidence: the phase the replica was
// in and the status line it last reported there, which says what it was
// waiting for. A phase that reported no line says so.
func lastStatusEvidence(phase, statusMessage string) string {
	if statusMessage == "" {
		return phase + ": no status line was reported in this phase"
	}
	return phase + ": " + cutToCharacters(redactSensitiveText(statusMessage), engineErrorLineMaxCharacters)
}

// containerStateNow is the container_state evidence read now: Docker's own
// state of the container the failure names, else of the first container
// that exited or died, else of the first. An inspect that fails says why.
func containerStateNow(
	ctx context.Context, executor ContainerRuntimeExecutor, runtime *ContainerRuntime, containerName string,
) string {
	statuses, err := executor.Inspect(ctx, runtime)
	if err != nil {
		return "Docker's state of the containers could not be read: " + err.Error()
	}
	if len(statuses) == 0 {
		return "the replica has no container"
	}
	chosen := &statuses[0]
	if exited := exitedContainerOf(statuses); exited != nil {
		chosen = exited
	}
	for index := range statuses {
		if containerName != "" && statuses[index].Name == containerName {
			chosen = &statuses[index]
			break
		}
	}
	return chosen.Name + ": " + containerStateEvidence(*chosen)
}

// containerEventsEvidence is the container_events evidence: Docker's own
// events for the containers in the capture window, oldest first.
func containerEventsEvidence(
	ctx context.Context, executor ContainerRuntimeExecutor, containerIDs []string, now time.Time,
) string {
	if len(containerIDs) == 0 {
		return "not read: this replica had no container"
	}
	var lines []string
	for _, containerID := range containerIDs {
		events, err := executor.ContainerEvents(ctx, containerID, now.Add(-errorreports.CaptureWindowSeconds*time.Second), now)
		if err != nil {
			return "Docker's events could not be read: " + err.Error()
		}
		for _, event := range events {
			line := event.Action
			if event.OccurredAt != nil {
				line = event.OccurredAt.Format(time.RFC3339) + " " + line
			}
			if event.Signal != "" {
				line += ", signal " + event.Signal
			}
			if event.ExitCode != "" {
				line += ", exit code " + event.ExitCode
			}
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return "none: the newest events Docker keeps name no container of this replica"
	}
	return strings.Join(lines, "\n")
}

// otherReplicasOnGPUsLocked names the other tracked replicas that hold any
// of the GPUs, by full id, with their phase and the GPUs they share. Callers
// hold r.mu.
func (r *ReplicaReconciler) otherReplicasOnGPUsLocked(replicaID string, gpuUUIDs []string) string {
	var lines []string
	for otherID, other := range r.trackedReplicas {
		if otherID == replicaID || other.spec == nil {
			continue
		}
		var shared []string
		for _, uuid := range other.spec.GPU.GPUUUIDs {
			if slices.Contains(gpuUUIDs, uuid) {
				shared = append(shared, uuid)
			}
		}
		if len(shared) > 0 {
			lines = append(lines, fmt.Sprintf("%s (%s) on %s", otherID, other.phase, strings.Join(shared, ", ")))
		}
	}
	if len(lines) == 0 {
		return "none"
	}
	slices.Sort(lines)
	return strings.Join(lines, "; ")
}

// gpuMemoryEvidence is each GPU's used and total memory from one hardware
// reading now, by full GPU id.
func gpuMemoryEvidence(ctx context.Context, sample HardwareSample, gpuUUIDs []string) string {
	if len(gpuUUIDs) == 0 {
		return "the replica holds no GPU"
	}
	if sample == nil {
		return "this inference node has no GPU reading"
	}
	devices, telemetry, err := sample(ctx)
	if err != nil {
		return "the GPU reading failed: " + err.Error()
	}
	type memory struct{ used, total *uint64 }
	byUUID := map[string]memory{}
	uuidByDevice := map[string]string{}
	for _, device := range devices {
		provider := ""
		if device.ProviderDeviceID != nil {
			provider = *device.ProviderDeviceID
		}
		uuidByDevice[device.ComputeDeviceID] = gpuUUIDOf(computeDeviceForGPU{
			ComputeDeviceID: device.ComputeDeviceID, ProviderDeviceID: provider,
		})
	}
	for _, entry := range telemetry {
		if uuid, ok := uuidByDevice[entry.ComputeDeviceID]; ok {
			byUUID[uuid] = memory{used: entry.MemoryUsedBytes, total: entry.MemoryCapacityBytes}
		}
	}
	lines := make([]string, 0, len(gpuUUIDs))
	for _, uuid := range gpuUUIDs {
		reading, ok := byUUID[uuid]
		switch {
		case !ok || reading.used == nil:
			lines = append(lines, uuid+": not reported")
		case reading.total == nil:
			lines = append(lines, fmt.Sprintf("%s: %s GiB used", uuid, gibibytes(*reading.used)))
		default:
			lines = append(lines, fmt.Sprintf("%s: %s of %s GiB used", uuid, gibibytes(*reading.used), gibibytes(*reading.total)))
		}
	}
	return strings.Join(lines, "; ")
}

func gibibytes(bytes uint64) string {
	return fmt.Sprintf("%.2f", float64(bytes)/float64(1<<30))
}

// engineCommandEvidence is each container's entrypoint and command.
func engineCommandEvidence(specs []ContainerSpec) string {
	lines := make([]string, 0, len(specs))
	for _, container := range specs {
		words := append(slices.Clone(container.Entrypoint), container.Command...)
		lines = append(lines, container.Name+": "+strings.Join(words, " "))
	}
	return cutToCharacters(redactSensitiveText(strings.Join(lines, "\n")), engineCommandMaxCharacters)
}

// imageReferenceEvidence is each container's image, pinned by digest where
// the desired state pinned it.
func imageReferenceEvidence(specs []ContainerSpec, pinned map[string]string) string {
	lines := make([]string, 0, len(specs))
	for _, container := range specs {
		reference := pinned[container.ModelImageID]
		if reference == "" {
			reference = container.ModelImageID
		}
		lines = append(lines, container.Name+": "+reference)
	}
	return strings.Join(lines, "\n")
}

// containerLogNotRead begins a log_output that says why there is no log;
// containerLogEmpty is the log_output of a container that printed nothing.
const (
	containerLogNotRead = "the container's log could not be read: "
	containerLogEmpty   = "the container printed nothing"
)

// containerLogEvidence reads the failing container's log now: the container
// the failure names, else the first that declares log-phase markers (the
// engine), else the first. A read that fails says so in log_output.
func containerLogEvidence(
	ctx context.Context, executor ContainerRuntimeExecutor, runtime *ContainerRuntime,
	spec *ReplicaSpec, containerName string,
) map[string]string {
	if containerName == "" && spec.Containers != nil {
		for _, container := range spec.Containers.Containers {
			if len(container.LogPhaseMarkers) > 0 {
				containerName = container.Name
				break
			}
		}
	}
	containerID := ""
	for _, record := range runtime.Containers {
		if containerName == "" || record.ContainerName == containerName {
			containerID = record.ContainerID
			break
		}
	}
	if containerID == "" {
		return nil
	}
	lines, err := executor.ReadContainerLogTail(ctx, containerID, containers.EvidenceLogLines)
	if err != nil {
		return map[string]string{knownerrors.LogOutput: containerLogNotRead + err.Error()}
	}
	if len(lines) == 0 {
		return map[string]string{knownerrors.LogOutput: containerLogEmpty}
	}
	return logEvidence(logLinesText(lines))
}

// withEvidence is the failure's context with the evidence added; the
// failure's own values win.
func withEvidence(failureContext, evidence map[string]string) map[string]string {
	merged := make(map[string]string, len(failureContext)+len(evidence))
	for key, value := range evidence {
		merged[key] = value
	}
	for key, value := range failureContext {
		merged[key] = value
	}
	return merged
}

// causeSentence is the first sentence of an engine's error line: the part
// that names what went wrong. Engines often append their own advice ("Decrease
// GPU memory utilization or ..."), which is a guess about the fix, not the
// cause, so the operator message's Cause line stops before it. The whole line
// stays in the failure's engine_error_line and log tail. engineSays marks it as
// the engine's words: an engine can be wrong about its own end. A sentence ends at a
// period followed by a space and an upper-case letter, so "0.92" or "(12.4/95.6
// GiB)" never split it.
func causeSentence(line string) string {
	return engineSays + firstSentence(line)
}

// engineSays starts a Cause that only the engine's log names.
const engineSays = "the engine says: "

func firstSentence(line string) string {
	runes := []rune(line)
	for index := 0; index+2 < len(runes); index++ {
		if runes[index] == '.' && runes[index+1] == ' ' && unicode.IsUpper(runes[index+2]) {
			return string(runes[:index+1])
		}
	}
	return line
}
