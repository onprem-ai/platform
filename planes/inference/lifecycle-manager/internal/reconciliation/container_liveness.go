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
	if status.RuntimeContainerID != "" {
		failureContext["container_id"] = status.RuntimeContainerID
	}
	if status.State != "" {
		failureContext[knownerrors.ContainerState] = containerStateEvidence(status)
	}
	if log.readFailed != "" {
		reason += "\nCause: " + redactSensitiveText(log.readFailed)
	} else {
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
// container: Docker's own state, exit code, memory kill mark, error text and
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
