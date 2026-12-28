// What ended an engine, concluded from the evidence of the failure's context
// and nothing else: whoever holds the error report can check the conclusion
// or draw another one. The evidence is read first and is the same for every
// engine that ended (contracts/error-codes/known-errors.yaml, engine_ended).
//
// One of three: not enough RAM, stopped from outside, or no conclusion. An
// engine's own error line is the engine's conclusion and stays its Cause.

package reconciliation

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// concludedFromContextKey is the context key of what the Cause of an engine's
// end rests on, and of what was looked at when there is no conclusion.
const concludedFromContextKey = "concluded_from"

var (
	// memoryKillLine is a log line that says a process was killed for lack of
	// memory: the kernel's, earlyoom's and systemd-oomd's. The kill lines
	// evidence holds only lines about this replica.
	memoryKillLine = regexp.MustCompile(`(?m)^.*(?:oom-kill:constraint=|Killed process \d+|sending SIG(?:TERM|KILL) to process|Killed /\S+ due to).*$`)
	// memoryLimitKill is a kernel line of a kill at a memory limit; any other
	// kill means that the machine's RAM ran out.
	memoryLimitKill = regexp.MustCompile(`constraint=CONSTRAINT_MEMCG|Memory cgroup out of memory`)
	// countedMemoryKill is a control group that counted a kill.
	countedMemoryKill = regexp.MustCompile(`counted [1-9]\d* memory kills`)
	// dockerStopSignal is Docker's event of an ending signal (SIGINT, SIGQUIT,
	// SIGKILL, SIGTERM) that somebody sent the container through Docker.
	dockerStopSignal = regexp.MustCompile(`kill, signal (2|3|9|15)\b`)
	// killLogNotRead is a log of the kernel or of an out-of-memory daemon that
	// was not read.
	killLogNotRead = regexp.MustCompile(`(?m)^not read|^(?:kernel|out-of-memory daemon) log.*: could not be read`)
)

// endingSignals are the exit codes of a process that a signal ended.
var endingSignals = map[string]string{"137": "SIGKILL", "143": "SIGTERM"}

// dockerSignals names the signals of dockerStopSignal: by name, because a
// restart streak ignores the numbers when it compares two causes.
var dockerSignals = map[string]string{"2": "SIGINT", "3": "SIGQUIT", "9": "SIGKILL", "15": "SIGTERM"}

// concludeEngineEnd is the code and the Cause of an engine that ended. An
// empty cause leaves the message as it is: the engine or Docker named one.
func concludeEngineEnd(code string, evidence map[string]string, limitBytes uint64, limitKnown bool) (string, string) {
	if code == gpuOutOfMemoryCode {
		return code, ""
	}
	kills := evidence[knownerrors.OutOfMemoryKillLines]
	machine, _, _ := strings.Cut(evidence[knownerrors.HostMemoryAtFailure], "\n")
	machine = "after the kill: " + strings.TrimPrefix(machine, "machine: ")
	limit := ""
	switch {
	case limitKnown && limitBytes == 0:
		limit = "the container has no memory limit; "
	case limitKnown:
		limit = "the container's memory limit is " + memoryLimitText(limitBytes) + "; "
	}
	killLine := memoryKillLine.FindString(kills)
	switch {
	case memoryLimitKill.MatchString(killLine) && limitBytes > 0:
		return hostOutOfMemoryCode, "the kernel killed an engine process for lack of RAM: the container reached its memory limit of " + memoryLimitText(limitBytes)
	case memoryLimitKill.MatchString(killLine):
		return hostOutOfMemoryCode, "the kernel killed an engine process for lack of RAM: a memory limit was reached that the deploy profile does not set"
	case strings.Contains(killLine, " kernel: "):
		return hostOutOfMemoryCode, "the kernel killed an engine process for lack of RAM: the machine's RAM ran out (" + machine + ")"
	case killLine != "":
		return hostOutOfMemoryCode, "an out-of-memory daemon of the machine killed an engine process because the machine's RAM ran low (" + machine + ")"
	case strings.Contains(evidence[knownerrors.ContainerState], containers.DockerReportsMemoryKill):
		return hostOutOfMemoryCode, "Docker reports that the engine was killed for lack of RAM (" + limit + machine + ")"
	case countedMemoryKill.MatchString(kills):
		return hostOutOfMemoryCode, "the container's control group counted a process killed for lack of RAM (" + limit + machine + ")"
	}

	if match := dockerStopSignal.FindStringSubmatch(evidence[knownerrors.ContainerEvents]); match != nil {
		return stoppedFromOutsideCode, "somebody or a program outside the engine stopped its container through Docker (" + dockerSignals[match[1]] + ")"
	}
	ownError := evidence[knownerrors.EngineErrorLine] != ""
	signal := endingSignals[evidence["exit_code"]]
	notRead := killLogNotRead.MatchString(kills)
	engineLog := engineLogWithoutError(evidence[knownerrors.LogOutput])
	switch {
	case ownError:
		return code, ""
	case signal != "" && !notRead:
		return stoppedFromOutsideCode, "something outside the engine ended it with " + signal + "; the kernel's log shows no memory kill of it"
	case signal != "":
		return code, "no conclusion: " + signal + " ended the engine, for lack of RAM or from outside. A log that would show a memory kill could not be read, so neither is ruled out"
	case code == containerExitedCode && notRead:
		return code, "no conclusion: " + engineLog + ". A log that would show a memory kill could not be read, so one is not ruled out"
	case code == containerExitedCode:
		return code, "no conclusion: " + engineLog + ", and the kernel's log shows no memory kill of it"
	}
	return code, ""
}

// concludedFrom is the evidence a conclusion rests on in short, one item per
// line, with what contradicts it and what could not be read.
func concludedFrom(evidence map[string]string) string {
	var lines []string
	if exitCode := evidence["exit_code"]; exitCode != "" {
		lines = append(lines, "exit code "+exitCode)
	}
	kills := evidence[knownerrors.OutOfMemoryKillLines]
	if killLine := memoryKillLine.FindString(kills); killLine != "" {
		kills = killLine
	}
	lines = append(lines, kills)
	for _, mark := range []string{containers.DockerReportsMemoryKill, containers.DockerReportsNoMemoryKill} {
		if strings.Contains(evidence[knownerrors.ContainerState], mark) {
			lines = append(lines, mark)
		}
	}
	if events := evidence[knownerrors.ContainerEvents]; events != "" {
		lines = append(lines, "Docker's events: "+strings.ReplaceAll(events, "\n", "; "))
	}
	if line := evidence[knownerrors.EngineErrorLine]; line != "" {
		lines = append(lines, "the engine's error line: "+line)
	} else {
		lines = append(lines, engineLogWithoutError(evidence[knownerrors.LogOutput]))
	}
	return strings.Join(lines, "\n")
}

// engineLogWithoutError says what the engine's log gave when no error line of
// the engine was found in it.
func engineLogWithoutError(logOutput string) string {
	switch {
	case logOutput == "":
		return "no log output of the engine was read"
	case logOutput == containerLogEmpty:
		return "the engine printed nothing"
	case strings.HasPrefix(logOutput, containerLogNotRead):
		return "the engine's log could not be read"
	}
	return "the engine's log names no error"
}

// memoryLimitText is a memory limit as an operator reads it: below 1 GiB in
// MB, where GiB with two decimals says too little.
func memoryLimitText(limitBytes uint64) string {
	if limitBytes < 1<<30 {
		return fmt.Sprintf("%d MB", limitBytes>>20)
	}
	return gibibytes(limitBytes) + " GiB"
}
