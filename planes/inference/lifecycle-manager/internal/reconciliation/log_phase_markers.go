// The log-phase markers: the workload's own log as phase evidence. The
// catalog declares, per engine, the lines that mean a phase — the line that
// ends MODEL_LOADING (a MODEL_STARTING match), and the lines that mean the
// engine died (a FAILED match, the engine's own fatal line or an uncaught
// Python traceback on stderr) — and while a replica is in MODEL_LOADING the
// node reads the log of every container that declares a marker and acts on
// the first match: an advance match is recorded per container and the wait
// ends when every marked container has matched, a failure match fails the
// replica at once with the matched line in the reason. The pattern is
// matched line by line against a truncated line, and
// never executed, logged, or shown beyond the matched line itself, which
// becomes the replica's status message (an advance match) or part of its
// failure reason (a failure match) after it is sanitized and cut to
// reportedLogLineMaxCharacters. A marker may narrow its match to one output
// stream: Docker's framing tags every delivered line as stdout or stderr,
// so a pattern can require, say, stderr — where a Python process's uncaught
// traceback lands — and never fire on the formatted log lines the engine
// prints for conditions it handled.
//
// Matching runs under Go's regexp, which is RE2: matching runs in linear
// time with no catastrophic backtracking, so there is no per-poll matching
// budget and no match-timeout code here — RE2's linear time makes them
// unnecessary. The RE2 dialect has no backreferences and no lookaround, so
// marker patterns are written for Go's regexp and differ from PCRE-style
// spellings where those features would apply. The patterns are this
// node's own (engineLogPhaseMarkers in deployment_plan.go), pinned by a
// test that compiles every one.

package reconciliation

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// logLineMaxCharacters is the line length beyond which a line is truncated
// before matching, keeping each individual match call cheap. It bounds
// neither total match time nor an adversarial pattern by itself -- RE2's
// linear time does that -- it only keeps one enormous ordinary line from
// being scanned in full.
const logLineMaxCharacters = 16384

// reportedLogLineMaxCharacters is what a matched line may still carry once
// it becomes the replica's status message or failure reason, which reaches
// the control plane, the snapshot, and the UI. That is a status line, not a
// log view, so it is far shorter than the match bound above and independent
// of it, and it is sanitized first: an engine that prints a credential must
// not put it on the wire.
const reportedLogLineMaxCharacters = 200

// containersWithAdvanceMarkers is every container that declares a
// MODEL_STARTING marker: the containers whose log ends MODEL_LOADING. A
// container with failure markers only (an engine the node knows no advance
// line for) is watched while they wait but never holds the wait open.
func containersWithAdvanceMarkers(containers []ContainerSpec) []ContainerSpec {
	var advancing []ContainerSpec
	for _, container := range containers {
		if slices.ContainsFunc(container.LogPhaseMarkers, func(marker logPhaseMarker) bool {
			return marker.Phase == phaseModelStarting
		}) {
			advancing = append(advancing, container)
		}
	}
	return advancing
}

// compiledLogPhaseMarker is one marker's pattern compiled once, with the
// phase a match evidences and the stream, in the log decode's own
// vocabulary, the line must have arrived on. The domain accepts only
// MODEL_STARTING and FAILED phases and only patterns that compile, so this
// never fails on a validated spec (MustCompile panics only on a spec
// validation already refused).
type compiledLogPhaseMarker struct {
	pattern *regexp.Regexp
	phase   string
	stream  containers.LogStream
}

// compiledLogPhaseMarkers is the container's markers, compiled once.
func compiledLogPhaseMarkers(container ContainerSpec) []compiledLogPhaseMarker {
	markers := make([]compiledLogPhaseMarker, 0, len(container.LogPhaseMarkers))
	for _, marker := range container.LogPhaseMarkers {
		markers = append(markers, compiledLogPhaseMarker{
			pattern: regexp.MustCompile(marker.LogPattern),
			phase:   marker.Phase,
			stream:  marker.Stream,
		})
	}
	return markers
}

// logPhaseMatch is one matching line with the phase the matching marker
// evidences.
type logPhaseMatch struct {
	Phase string
	Line  string
}

// firstLogPhaseMarkerMatch returns the first line, in log order, that
// matches any of the container's markers, with the phase that match
// evidences; matched is false when nothing matched. The first matching line
// wins, so a failure line printed before an advance line fails the replica
// even when a later line would have advanced it. A marker narrowed to one
// stream never matches a line that arrived on the other, nor a line whose
// origin the framing did not tag (a TTY container's raw text).
func firstLogPhaseMarkerMatch(
	markers []compiledLogPhaseMarker,
	lines []containers.LogLine,
) (logPhaseMatch, bool) {
	for _, line := range lines {
		bounded := cutToCharacters(line.Text, logLineMaxCharacters)
		for _, marker := range markers {
			if marker.stream != containers.LogStreamUnspecified && marker.stream != line.Stream {
				continue
			}
			if marker.pattern.MatchString(bounded) {
				return logPhaseMatch{Phase: marker.phase, Line: bounded}, true
			}
		}
	}
	return logPhaseMatch{}, false
}

// waitForLogPhaseMarkers drives a container replica's MODEL_LOADING wait.
// Every poll reads the log of each container that declares a marker and
// inspects every container of the runtime (container_liveness.go): the
// first FAILED-marker match fails the replica with the matched line in the
// reason -- the engine said it itself, and no amount of waiting changes it
// -- a container the runtime reports exited or dead fails the replica with
// its exit code and its freshest log output, and an advance-marker match
// (MODEL_STARTING) is recorded per container until every container that
// declares one has matched it. It returns immediately when no container
// declares an advance marker: the replica then stays in MODEL_LOADING until
// its health probe passes, and MODEL_STARTING is skipped. Each poll reports, per marked
// container, the matched line (once matched) or that it is still loading;
// the last such report is emitted after the final container matches.
// checkTimeLimit is the caller's phase timer; nil never fails. A readLogs
// or inspect failure propagates unchanged, complete reason included.
func waitForLogPhaseMarkers(
	ctx context.Context,
	replicaID string,
	containerSpecs []ContainerSpec,
	readLogs func(ctx context.Context, containerName string) ([]containers.LogLine, error),
	inspectContainers func(ctx context.Context) ([]ContainerStatusObservation, error),
	clock replicaClock,
	pollIntervalSeconds float64,
	reportStatus func(string),
	checkTimeLimit func() error,
) error {
	if clock == nil {
		clock = systemReplicaClock{}
	}
	if len(containersWithAdvanceMarkers(containerSpecs)) == 0 {
		return nil
	}
	var marked []ContainerSpec
	for _, container := range containerSpecs {
		if len(container.LogPhaseMarkers) > 0 {
			marked = append(marked, container)
		}
	}
	advancing := map[string]bool{}
	for _, container := range containersWithAdvanceMarkers(containerSpecs) {
		advancing[container.Name] = true
	}
	patterns := map[string][]compiledLogPhaseMarker{}
	for _, container := range marked {
		patterns[container.Name] = compiledLogPhaseMarkers(container)
	}
	matched := map[string]string{}
	// The freshest text each marked container's read produced, quoted in
	// the exit failure's reason.
	lastTextByContainer := map[string]string{}
	for {
		if checkTimeLimit != nil {
			if err := checkTimeLimit(); err != nil {
				return err
			}
		}
		for _, container := range marked {
			lines, err := readLogs(ctx, container.Name)
			if err != nil {
				return err
			}
			lastTextByContainer[container.Name] = logLinesText(lines)
			if _, done := matched[container.Name]; done {
				continue
			}
			if match, hit := firstLogPhaseMarkerMatch(patterns[container.Name], lines); hit {
				if match.Phase == phaseFailed {
					return engineLogDeclaredFailureError(
						replicaID, container.Name, match.Line, lastTextByContainer[container.Name])
				}
				// Sanitize the whole matched line before cutting it: cutting
				// first could split a credential and leave the head of it in
				// the status.
				matched[container.Name] = cutToCharacters(
					redactSensitiveText(match.Line), reportedLogLineMaxCharacters)
			}
		}
		if statuses, err := inspectContainers(ctx); err != nil {
			return err
		} else if exited := exitedContainerOf(statuses); exited != nil {
			return containerExitedWhileStartingError(replicaID, *exited,
				freshestLogText(ctx, exited.Name, lastTextByContainer, readLogs))
		}
		parts := make([]string, 0, len(advancing))
		for _, container := range marked {
			if !advancing[container.Name] {
				continue
			}
			if line, done := matched[container.Name]; done {
				parts = append(parts, fmt.Sprintf("%s: matched %q", container.Name, line))
			} else {
				parts = append(parts, container.Name+": loading")
			}
		}
		reportStatus("Loading model weights: " + strings.Join(parts, ", "))
		if len(matched) == len(advancing) {
			return nil
		}
		if err := clock.Sleep(ctx, secondsDuration(pollIntervalSeconds)); err != nil {
			return err
		}
	}
}

// engineLogDeclaredFailureError is the failure for a FAILED-marker match:
// the engine's own line, sanitized and bounded, carried whole in the reason
// and in the context, with the next step an operator can act on. logText is
// the container's log as read in the same poll: when it shows the engine ran
// out of GPU memory, the failure carries gpuOutOfMemoryCode.
func engineLogDeclaredFailureError(
	replicaID, containerName, line, logText string,
) *replicaReconciliationError {
	quoted := cutToCharacters(redactSensitiveText(line), reportedLogLineMaxCharacters)
	failureContext := map[string]string{
		"inference_service_replica_id": replicaID,
		"container_name":               containerName,
		"matched_line":                 quoted,
	}
	for key, value := range logEvidence(logText) {
		failureContext[key] = value
	}
	// The line that names the cause, when the log has one: the matched line
	// is often the engine's generic last line ("EngineCore failed to
	// start."), which names none. An engine process that ended without an
	// error of its own was stopped from outside: the Cause says so rather
	// than quote a traceback that only reports the loss (the failure's
	// classification names the out-of-memory kill when the evidence shows it).
	cause := quoted
	if errorLine := failureContext[knownerrors.EngineErrorLine]; errorLine != "" {
		cause = cutToCharacters(causeSentence(errorLine), reportedLogLineMaxCharacters)
	} else if engineDiedWithoutOwnError(logText) {
		cause = engineEndedWithoutOwnErrorCause
	}
	return &replicaReconciliationError{
		Code:    failureCodeFromLog(engineLogDeclaredFailureCode, logText),
		Message: "The engine failed while loading the model.\nCause: " + cause,
		Context: failureContext,
	}
}

// withWholeLogEvidence rebuilds a start failure from the failing container's
// whole log since it started. The marker wait reads the log incrementally, so
// the lines it hands a failure are only the last poll's: the engine's error
// line, printed a moment earlier, may be missing from them, and the tail would
// start in the middle of a traceback. The failure's container, matched line
// and exit code are kept; the code, the engine's error line, the log tail and
// the message's quoted cause come from the whole log. A whole-log read that
// fails leaves the failure as it was: the evidence from the last poll is still
// better than none.
func withWholeLogEvidence(
	ctx context.Context,
	err error,
	replicaID string,
	readWholeLog func(ctx context.Context, containerName string) ([]containers.LogLine, error),
) error {
	var failure *replicaReconciliationError
	if !errors.As(err, &failure) || readWholeLog == nil {
		return err
	}
	containerName := failure.Context["container_name"]
	if containerName == "" {
		return err
	}
	switch {
	case failure.Context["matched_line"] != "":
		lines, readErr := readWholeLog(ctx, containerName)
		if readErr != nil {
			return err
		}
		return engineLogDeclaredFailureError(
			replicaID, containerName, failure.Context["matched_line"], logLinesText(lines))
	case failure.Code == containerExitedCode || failure.Context["exit_code"] != "":
		exitCode, parseErr := strconv.ParseInt(failure.Context["exit_code"], 10, 32)
		if parseErr != nil {
			return err
		}
		lines, readErr := readWholeLog(ctx, containerName)
		if readErr != nil {
			return err
		}
		// Docker's own state of the container stays as the failure read it:
		// the rebuild only replaces what the whole log decides.
		rebuilt := containerExitedWhileStartingError(replicaID,
			ContainerStatusObservation{
				Name:      containerName,
				ExitCode:  int32(exitCode),
				OOMKilled: strings.Contains(failure.Message, containers.OOMKilledCause),
			},
			exitedContainerLog{text: logLinesText(lines)})
		if state := failure.Context[knownerrors.ContainerState]; state != "" {
			rebuilt.Context[knownerrors.ContainerState] = state
		}
		return rebuilt
	}
	return err
}

// exitedContainerLog is what an exit failure knows of the container's log:
// the text to quote, or why it could not be read. The two never mix: a read
// failure is part of the failure's sentence, never shown as log output.
type exitedContainerLog struct {
	text       string
	readFailed string
}

// freshestLogText is the log an exit failure quotes: the text this poll's
// read produced for the container when there is any, else one read now --
// the exited container may be one that declared no marker, so the marker
// loop never read its log. A read that cannot be done names why rather than
// silently omitting the output.
func freshestLogText(
	ctx context.Context,
	containerName string,
	lastTextByContainer map[string]string,
	readLogs func(ctx context.Context, containerName string) ([]containers.LogLine, error),
) exitedContainerLog {
	if text := lastTextByContainer[containerName]; text != "" {
		return exitedContainerLog{text: text}
	}
	lines, err := readLogs(ctx, containerName)
	if err != nil {
		return exitedContainerLog{readFailed: "its log could not be read: " + err.Error()}
	}
	return exitedContainerLog{text: logLinesText(lines)}
}

// logLinesText joins lines back into the text a failure reason quotes,
// newest last.
func logLinesText(lines []containers.LogLine) string {
	var builder strings.Builder
	for _, line := range lines {
		if builder.Len() > 0 {
			builder.WriteByte('\n')
		}
		builder.WriteString(line.Text)
	}
	return builder.String()
}

// failureCodeFromLog is the code of a start failure: the code of the known
// error whose engine log lines match the engine's log
// (contracts/error-codes/known-errors.yaml, engine_log_lines), else the
// failure's own code. Only the code changes; the message and its quoted log
// stay as they are.
func failureCodeFromLog(code, logText string) string {
	if known, ok := knownerrors.CodeForStartLog(logText); ok {
		return known
	}
	return code
}
