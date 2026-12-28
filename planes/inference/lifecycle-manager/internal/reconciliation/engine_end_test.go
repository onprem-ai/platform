package reconciliation

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hostlog"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// The kernel's real lines of an engine killed at its container's memory limit
// of 64 MB. The second names the process only.
const limitKillJournal = `2026-12-28T08:00:01.000000Z kernel: oom-kill:constraint=CONSTRAINT_MEMCG,nodemask=(null),cpuset=docker-` + killedContainerID + `.scope,mems_allowed=0,oom_memcg=/system.slice/docker-` + killedContainerID + `.scope,task_memcg=/system.slice/docker-` + killedContainerID + `.scope,task=llama-server,pid=4711,uid=0
2026-12-28T08:00:01.000000Z kernel: Memory cgroup out of memory: Killed process 4711 (llama-server) total-vm:402100kB, anon-rss:64512kB, file-rss:0kB, shmem-rss:0kB, UID:0 pgtables:300kB oom_score_adj:1000`

// neighbourKillJournal is a kill of another container's process while the
// replica's container asked for memory.
const neighbourKillJournal = `2026-12-28T08:00:01.000000Z kernel: oom-kill:constraint=CONSTRAINT_NONE,nodemask=(null),cpuset=docker-` + killedContainerID + `.scope,mems_allowed=0,global_oom,task_memcg=/system.slice/docker-0000.scope,task=other,pid=99,uid=0`

// Every engine that ended is concluded from the same evidence, whatever
// Docker's mark says: a memory kill, a stop from outside, or no conclusion.
func TestAnEnginesEndIsConcludedFromItsEvidence(t *testing.T) {
	(&fakeKernel{machine: hardware.MachineMemory{AvailableBytes: 2 * gibByte, TotalBytes: 3 * gibByte}}).install(t)
	noDaemon := func(context.Context) ([]string, error) { return []string{}, nil }
	journalDenied := errors.New("permission denied")
	dockerKill := []containers.RuntimeEvent{{Action: "kill", Signal: "9"}, {Action: "die", ExitCode: "137"}}
	dockerStop := []containers.RuntimeEvent{{Action: "kill", Signal: "15"}, {Action: "die", ExitCode: "0"}}
	missedMark := containers.DockerReportsNoMemoryKill
	atTheLimit := "the kernel killed an engine process for lack of RAM: the container reached its memory limit of 64 MB"
	cases := []struct {
		name      string
		exitCode  string
		mark      string
		kernel    journalAnswer
		events    []containers.RuntimeEvent
		errorLine string
		code      string
		cause     string
		from      []string
	}{
		{"a kill Docker missed", "137", missedMark, journalAnswer{text: limitKillJournal}, nil, "",
			hostOutOfMemoryCode, atTheLimit, []string{"exit code 137", "constraint=CONSTRAINT_MEMCG", missedMark}},
		{"a kill Docker marked", "137", containers.DockerReportsMemoryKill, journalAnswer{text: limitKillJournal}, nil, "",
			hostOutOfMemoryCode, atTheLimit, []string{containers.DockerReportsMemoryKill}},
		{"only Docker's mark, the journal not readable", "137", containers.DockerReportsMemoryKill, journalAnswer{err: journalDenied}, nil, "",
			hostOutOfMemoryCode, "Docker reports that the engine was killed for lack of RAM (the container's memory limit is 64 MB; after the kill: 2.00 of 3.00 GiB available, no swap configured)",
			[]string{"kernel log: could not be read: permission denied"}},
		{"137 without a kernel line", "137", missedMark, journalAnswer{}, nil, "",
			stoppedFromOutsideCode, "something outside the engine ended it with SIGKILL; the kernel's log shows no memory kill of it",
			[]string{"kernel log: no line names this replica's processes", missedMark}},
		{"another container was killed", "137", missedMark, journalAnswer{text: neighbourKillJournal}, nil, "",
			stoppedFromOutsideCode, "something outside the engine ended it with SIGKILL", nil},
		{"143", "143", missedMark, journalAnswer{}, nil, "",
			stoppedFromOutsideCode, "something outside the engine ended it with SIGTERM", nil},
		{"docker kill, the journal not readable", "137", missedMark, journalAnswer{err: journalDenied}, dockerKill, "",
			stoppedFromOutsideCode, "somebody or a program outside the engine stopped its container through Docker (SIGKILL)",
			[]string{"Docker's events: kill, signal 9; die, exit code 137"}},
		{"docker stop of an engine that ends in order", "0", missedMark, journalAnswer{}, dockerStop, "",
			stoppedFromOutsideCode, "somebody or a program outside the engine stopped its container through Docker (SIGTERM)", nil},
		{"137, the journal not readable", "137", missedMark, journalAnswer{err: journalDenied}, nil, "",
			containerExitedCode, "no conclusion: SIGKILL ended the engine, for lack of RAM or from outside. A log that would show a memory kill could not be read, so neither is ruled out",
			[]string{"kernel log: could not be read: permission denied"}},
		{"an engine that ended without a word", "1", missedMark, journalAnswer{}, nil, "",
			containerExitedCode, "no conclusion: the engine's log names no error, and the kernel's log shows no memory kill of it",
			[]string{"exit code 1", "the engine's log names no error"}},
		{"an engine that killed itself after its own error", "137", missedMark, journalAnswer{}, nil, "ValueError: bad",
			containerExitedCode, "the engine says: ValueError: bad", []string{"the engine's error line: ValueError: bad"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubOutOfMemoryJournal(t, tc.kernel, journalAnswer{})
			installedOutOfMemoryDaemons = noDaemon
			var report recordedReport
			// An early start failure: no runtime record and no process id, only
			// the container's id in the failure.
			tracked := &trackedReplica{
				spec: &ReplicaSpec{InferenceServiceReplicaID: "replica-1", Containers: &containerExecution{Containers: []ContainerSpec{
					{Name: "engine", Resources: &containerResources{MemoryLimitBytes: 64 << 20}},
				}}},
				phase: phaseModelLoading,
			}
			reconciler := reconcilerRecording(tracked, &report)
			reconciler.containerExecutor = &fakeContainerExecutor{events: tc.events}
			failureContext := map[string]string{
				"container_name": "engine", "container_id": killedContainerID, "exit_code": tc.exitCode,
				knownerrors.ContainerState: "state exited, " + tc.mark, knownerrors.LogOutput: "loading the model",
			}
			if tc.errorLine != "" {
				failureContext[knownerrors.EngineErrorLine] = tc.errorLine
			}
			reconciler.failReplica(tracked, containerExitedCode, "The engine's container \"engine\" exited.", failureContext)
			if report.code != tc.code || !strings.HasPrefix(report.message, "The engine's container \"engine\" exited.\nCause: "+tc.cause) {
				t.Fatalf("report = %s %q, want %s with the Cause %q", report.code, report.message, tc.code, tc.cause)
			}
			for _, want := range tc.from {
				if !strings.Contains(report.context[concludedFromContextKey], want) {
					t.Fatalf("concluded from:\n%s\nlacks %q", report.context[concludedFromContextKey], want)
				}
			}
		})
	}
}

// The line that says what a killed process held names it by its process id
// only; the container's line before it gives the id.
func TestTheKillLinesFollowTheKilledProcess(t *testing.T) {
	stubOutOfMemoryJournal(t, journalAnswer{text: limitKillJournal}, journalAnswer{})
	section := outOfMemoryKillSection("kernel log", hostlog.JournalLines{Lines: strings.Split(limitKillJournal, "\n")}, nil, true,
		replicaProcessesAndContainers{containerIDs: []string{killedContainerID}})
	if !strings.Contains(section, "anon-rss:64512kB") {
		t.Fatalf("section = %s, want the line with what the process held", section)
	}
}

// Every code an engine's end arrives or is reported with names the same
// evidence: the suspected cause never decides what is collected.
func TestEveryEngineEndNamesTheSameEvidence(t *testing.T) {
	want, _ := knownerrors.Evidence(containerExitedCode)
	for _, code := range []string{
		containers.ContainerStartFailedCode, engineLogDeclaredFailureCode, observationHealthCheckTimeoutCode,
		gpuOutOfMemoryCode, hostOutOfMemoryCode, stoppedFromOutsideCode,
	} {
		if got, _ := knownerrors.Evidence(code); strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("%s names %v, want %v", code, got, want)
		}
	}
}
