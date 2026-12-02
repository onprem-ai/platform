// The liveness evidence for a replica whose transition is still running:
// Docker's own state for the runtime's containers, read every poll of the
// MODEL_LOADING and MODEL_STARTING waits. A container that has exited or
// died while the replica is still starting fails the replica at once --
// nothing is going to answer on that port -- with the exit code and the
// freshest log output beside it: the same container-exited fact the READY
// demotion (status_reporter.go) acts on for a replica that already serves,
// applied to the starting window, where a container that crashed mid-load
// once sat undetected until the phase time limit expired while its log held
// the reason the whole time.

package reconciliation

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// exitedContainerOf returns the first container the runtime reports exited
// or dead, nil when every container is running, restarting, or created. A
// container Docker is restarting is left alone: Docker's own policy is
// bringing it back, and a restart is not yet a failure.
func exitedContainerOf(statuses []ContainerStatusObservation) *ContainerStatusObservation {
	for index := range statuses {
		if statuses[index].State == containerStateExited || statuses[index].State == containerStateDead {
			return &statuses[index]
		}
	}
	return nil
}

// containerExitedWhileStartingError is the failure for a container that
// exited while the replica was still starting: the exit code, where the
// complete output lives, and the freshest log output when the caller has it
// (in the context's log_output entry; empty omits it rather than inventing
// silence). It carries the container-exited code the start path and the
// READY demotion use: one fact, one code, whichever half of the
// reconciliation found it.
func containerExitedWhileStartingError(
	replicaID string,
	status ContainerStatusObservation,
	log exitedContainerLog,
) *replicaReconciliationError {
	reason := fmt.Sprintf(
		"The engine's container %q exited with code %d while starting.", status.Name, status.ExitCode)
	failureContext := map[string]string{
		"inference_service_replica_id": replicaID,
		"container_name":               status.Name,
		"exit_code":                    fmt.Sprintf("%d", status.ExitCode),
	}
	if status.State != "" {
		failureContext[knownerrors.ContainerState] = containerStateEvidence(status)
	}
	switch {
	case status.OOMKilled:
		reason += "\nCause: " + containers.OOMKilledCause
		if log.readFailed == "" {
			for key, value := range logEvidence(log.text) {
				failureContext[key] = value
			}
		}
	case log.readFailed != "":
		reason += "\nCause: " + redactSensitiveText(log.readFailed)
	default:
		evidence := logEvidence(log.text)
		for key, value := range evidence {
			failureContext[key] = value
		}
		if line := evidence[knownerrors.EngineErrorLine]; line != "" {
			reason += "\nCause: " + cutToCharacters(causeSentence(line), reportedLogLineMaxCharacters)
		}
	}
	return &replicaReconciliationError{
		Code:    failureCodeFromLog(containerExitedCode, log.text),
		Message: reason,
		Context: failureContext,
	}
}

// containerStateEvidence is the container_state evidence of one observed
// container: Docker's own state, exit code, OOMKilled flag, error text and
// when it finished, in the executor's one spelling.
func containerStateEvidence(status ContainerStatusObservation) string {
	exitCode := int(status.ExitCode)
	return containers.ContainerStateText(containers.ContainerStateFacts{
		State:      status.State,
		ExitCode:   &exitCode,
		OOMKilled:  status.OOMKilled,
		Error:      status.StateError,
		FinishedAt: status.FinishedAt,
	})
}

// startFailureFromExecutor is a container start failure the Docker executor
// reported, with the evidence every other start failure carries: the code an
// engine log line decides (the out-of-memory code when the log says the
// engine ran out of GPU memory), the engine's error line and the folded log
// tail from the container's whole log (read before the failed start's
// teardown removed the container), and the message's Cause line from the
// engine's error line when the executor named no cause itself. message is
// the failure's whole text (a cleanup failure wrapped around it included).
func startFailureFromExecutor(
	failure *containers.ExecutorError, message string,
) (code, operatorMessage string, failureContext map[string]string) {
	failureContext = maps.Clone(failure.Context)
	if failureContext == nil {
		failureContext = map[string]string{}
	}
	code = failure.Code
	if failure.LogText == "" {
		return code, message, failureContext
	}
	evidence := logEvidence(failure.LogText)
	for key, value := range evidence {
		failureContext[key] = value
	}
	code = failureCodeFromLog(code, failure.LogText)
	if line := evidence[knownerrors.EngineErrorLine]; line != "" && !strings.Contains(message, "\nCause: ") {
		message = withCauseLine(message, cutToCharacters(causeSentence(line), reportedLogLineMaxCharacters))
	}
	return code, message, failureContext
}

// withCauseLine puts the Cause line right after the message's first line, so
// the headline and its cause stay together above anything the message adds
// later (a cleanup failure).
func withCauseLine(message, cause string) string {
	first, rest, found := strings.Cut(message, "\n")
	if !found {
		return first + "\nCause: " + cause
	}
	return first + "\nCause: " + cause + "\n" + rest
}

// exitedContainerByEngineLog is a container-exited failure (after READY, or
// while starting without a cause yet) reclassified and explained by the
// engine's own log, which the failure's
// evidence read: the out-of-memory code when the log says the engine ran out
// of GPU memory, and the Cause line from the engine's error line when the
// message names no cause yet. Any other failure passes unchanged.
func exitedContainerByEngineLog(code, message string, failureContext map[string]string) (string, string) {
	if code != containerExitedCode {
		return code, message
	}
	if logText := failureContext[knownerrors.LogOutput]; logText != "" {
		code = failureCodeFromLog(code, logText)
	}
	if line := failureContext[knownerrors.EngineErrorLine]; line != "" && !strings.Contains(message, "\nCause: ") {
		message = strings.TrimRight(message, " ") + "\nCause: " +
			cutToCharacters(causeSentence(line), reportedLogLineMaxCharacters)
	}
	return code, message
}

// explainedByEngineLog reads the exited container's log now and applies
// exitedContainerByEngineLog to the failure: the code (the out-of-memory
// code when the log says so), the Cause line, and the log evidence in the
// context. The log is read only when the failure carries none and the
// replica has a runtime to read it from. The failure's classification
// (classifyFailure) calls it before any other evidence is read, so the
// evidence and a restart streak's grouping follow the failure's real cause;
// any other failure passes unchanged.
func (r *ReplicaReconciler) explainedByEngineLog(
	tracked *trackedReplica, code, message string, failureContext map[string]string,
) (string, string, map[string]string) {
	if code != containerExitedCode {
		return code, message, failureContext
	}
	failureContext = r.withEngineLogEvidence(tracked, failureContext)
	code, message = exitedContainerByEngineLog(code, message, failureContext)
	return code, message, failureContext
}

// withEngineLogEvidence adds the engine's log evidence (the log tail and the
// engine's error line) to a failure that carries none, read now from the
// replica's containers. A failure that carries a log, or a replica without
// containers to read, passes unchanged.
func (r *ReplicaReconciler) withEngineLogEvidence(
	tracked *trackedReplica, failureContext map[string]string,
) map[string]string {
	r.mu.Lock()
	runtime := tracked.runtime
	spec := tracked.spec
	executor := r.containerExecutor
	r.mu.Unlock()
	_, hasLog := failureContext[knownerrors.LogOutput]
	if hasLog || runtime == nil || executor == nil || spec == nil {
		return failureContext
	}
	ctx, cancel := context.WithTimeout(context.Background(), evidenceReadTimeout)
	defer cancel()
	evidence := containerLogEvidence(ctx, executor, runtime, spec, failureContext["container_name"])
	return withEvidence(failureContext, evidence)
}

// exitedContainerLogText is the log text an exit failure quotes when the
// wait that noticed the exit kept no log of its own (the health-probe wait):
// the container's output since the transition started it, read once. The
// engine's final lines are usually the whole reason (SGLang's "no GPU memory
// left for the KV cache", a Python traceback), and a message without them
// leaves the operator with only an exit code. nil readLogs quotes nothing; a
// read that fails says so instead of the quote.
func exitedContainerLogText(
	ctx context.Context,
	containerName string,
	readLogs func(ctx context.Context, containerName string) ([]containers.LogLine, error),
) exitedContainerLog {
	if readLogs == nil {
		return exitedContainerLog{}
	}
	return freshestLogText(ctx, containerName, nil, readLogs)
}
