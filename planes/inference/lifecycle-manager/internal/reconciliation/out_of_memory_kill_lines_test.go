package reconciliation

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hostlog"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// killedContainerID is the failed replica's container, as Docker names it
// and the kernel's memory cgroup path carries it.
const killedContainerID = "3f1c2b9a8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6c5b4a3928170f6e5d4c"

// The kernel's and earlyoom's real lines of the incident in #349 (07:51 to
// 07:52 UTC), as the node's journal reader writes them, and lines about other
// processes around them.
const (
	incidentKernelJournal = `2026-12-01T07:51:52.000000Z kernel: Out of memory: Killed process 1540464 (systemd) total-vm:22148kB, anon-rss:1024kB, file-rss:0kB, shmem-rss:0kB, UID:1000 pgtables:88kB oom_score_adj:100
2026-12-01T07:52:33.000000Z kernel: VLLM::Worker_TP invoked oom-killer: gfp_mask=0x140cca(GFP_HIGHUSER_MOVABLE|__GFP_COMP), order=0, oom_score_adj=0
2026-12-01T07:52:33.000000Z kernel: CPU: 7 PID: 3051524 Comm: VLLM::Worker_TP Not tainted 6.12.0
2026-12-01T07:52:33.000000Z kernel: oom-kill:constraint=CONSTRAINT_NONE,nodemask=(null),cpuset=docker-` + killedContainerID + `.scope,mems_allowed=0,global_oom,task_memcg=/system.slice/docker-` + killedContainerID + `.scope,task=VLLM::Worker_TP,pid=3051524,uid=0
2026-12-01T07:52:33.000000Z kernel: Out of memory: Killed process 3051524 (VLLM::Worker_TP) total-vm:216912905kB, anon-rss:4897192kB, file-rss:12557912kB, shmem-rss:12556152kB, UID:0 pgtables:52000kB oom_score_adj:0
2026-12-01T07:52:33.000000Z kernel: audit: type=1400 audit(1764575553.000:812): apparmor="DENIED" operation="open" pid=3051524 comm="VLLM::Worker_TP"
2026-12-01T07:52:34.000000Z kernel: oom_reaper: reaped process 3051524 (VLLM::Worker_TP), now anon-rss:0kB, file-rss:0kB, shmem-rss:0kB`
	incidentDaemonJournal = `2026-12-01T07:51:20.000000Z earlyoom[912]: sending SIGTERM to process 3515806 uid 0 "VLLM::EngineCor": oom_score 1203, VmRSS 26011 MiB, cmdline "VLLM::EngineCore"
2026-12-01T07:51:43.000000Z earlyoom[912]: sending SIGKILL to process 3515806 uid 0 "VLLM::EngineCor": oom_score 1203, VmRSS 26011 MiB
2026-12-01T07:52:31.000000Z earlyoom[912]: sending SIGTERM to process 3051524 uid 0 "VLLM::Worker_TP": oom_score 1100, VmRSS 17000 MiB`
)

// journalAnswer is what the stubbed journal answers for one read: its lines,
// one per line of text, or its failure.
type journalAnswer struct {
	text string
	err  error
}

// stubOutOfMemoryJournal answers the kernel's and the daemons' journal
// reads, on a machine with earlyoom installed.
func stubOutOfMemoryJournal(t *testing.T, kernel, daemons journalAnswer) {
	t.Helper()
	savedRead, savedDaemons := readJournal, installedOutOfMemoryDaemons
	t.Cleanup(func() { readJournal, installedOutOfMemoryDaemons = savedRead, savedDaemons })
	installedOutOfMemoryDaemons = func(context.Context) ([]string, error) { return []string{"earlyoom.service"}, nil }
	readJournal = func(_ context.Context, query hostlog.JournalQuery) (hostlog.JournalLines, error) {
		answer := daemons
		if slices.Contains(query.Selection, hostlog.KernelSelection) {
			answer = kernel
		} else if !slices.Equal(query.Selection, []string{"--unit=earlyoom.service"}) {
			t.Errorf("selection = %v, want the kernel's or the installed daemon's", query.Selection)
		}
		if answer.err != nil {
			return hostlog.JournalLines{}, answer.err
		}
		if answer.text == "" {
			return hostlog.JournalLines{}, nil
		}
		return hostlog.JournalLines{Lines: strings.Split(answer.text, "\n")}, nil
	}
}

// TestTheKillLinesAreTheOnesThatNameTheReplica: the kernel's out-of-memory
// lines of the killed replica's process and container, and earlyoom's line
// about it; never another process's kill, and never a kernel line that
// names the process for another reason.
func TestTheKillLinesAreTheOnesThatNameTheReplica(t *testing.T) {
	stubOutOfMemoryJournal(t, journalAnswer{text: incidentKernelJournal}, journalAnswer{text: incidentDaemonJournal})
	replica := replicaProcessesAndContainers{processIDs: []int{3051500, 3051524}, containerIDs: []string{killedContainerID}}

	evidence := outOfMemoryKillLines(context.Background(), replica, time.Date(2026, 12, 1, 7, 53, 0, 0, time.UTC))

	for _, want := range []string{
		"kernel log: 3 lines name this replica's processes\n",
		"task_memcg=/system.slice/docker-" + killedContainerID + ".scope",
		"Out of memory: Killed process 3051524 (VLLM::Worker_TP)",
		"oom_reaper: reaped process 3051524",
		"out-of-memory daemon log (earlyoom.service): 1 lines name this replica's processes\n",
		`sending SIGTERM to process 3051524 uid 0 "VLLM::Worker_TP"`,
	} {
		if !strings.Contains(evidence, want) {
			t.Fatalf("the kill lines lack %q:\n%s", want, evidence)
		}
	}
	for _, unwanted := range []string{"Killed process 1540464", "process 3515806", "apparmor", "invoked oom-killer"} {
		if strings.Contains(evidence, unwanted) {
			t.Fatalf("the kill lines carry %q, which names no process of this replica:\n%s", unwanted, evidence)
		}
	}
}

// TestARefusedOrEmptyJournalReadIsSaid: a read the journal refused is said
// with its reason and the one fix, and one that matched nothing says what
// it was matched against.
func TestARefusedOrEmptyJournalReadIsSaid(t *testing.T) {
	stubOutOfMemoryJournal(t,
		journalAnswer{err: &hostlog.JournalAccessDeniedError{
			Account: "onprem-ai", Notice: "Hint: You are currently not seeing messages from other users and the system.",
		}},
		journalAnswer{})
	replica := replicaProcessesAndContainers{processIDs: []int{4242}, containerIDs: []string{killedContainerID}}

	evidence := outOfMemoryKillLines(context.Background(), replica, time.Now())

	for _, want := range []string{
		"kernel log: could not be read: the service account onprem-ai may not read the system journal",
		"To let the inference node read it: Run the install command from Servers, Add Inference Node",
		"--if-installed reinstall",
		"out-of-memory daemon log (earlyoom.service): no line names this replica's processes " +
			"(process ids 4242; containers 3f1c2b9a8e7d)",
	} {
		if !strings.Contains(evidence, want) {
			t.Fatalf("the kill lines lack %q:\n%s", want, evidence)
		}
	}
}

// TestAMachineWithoutAnOutOfMemoryDaemonSaysSo: the daemons' journal is not
// read where none is installed, and the evidence says why it has no lines.
func TestAMachineWithoutAnOutOfMemoryDaemonSaysSo(t *testing.T) {
	stubOutOfMemoryJournal(t, journalAnswer{text: incidentKernelJournal}, journalAnswer{})
	installedOutOfMemoryDaemons = func(context.Context) ([]string, error) { return []string{}, nil }
	replica := replicaProcessesAndContainers{processIDs: []int{3051524}}

	evidence := outOfMemoryKillLines(context.Background(), replica, time.Now())

	if !strings.Contains(evidence, "kernel log: 3 lines name this replica's processes") ||
		!strings.HasSuffix(evidence, "\nout-of-memory daemon log: not read: no out-of-memory daemon "+
			"(earlyoom, systemd-oomd) is installed on this machine") {
		t.Fatalf("evidence = %s", evidence)
	}
}

func TestAReplicaWithNoObservedProcessReadsNoJournal(t *testing.T) {
	stubOutOfMemoryJournal(t, journalAnswer{text: incidentKernelJournal}, journalAnswer{})
	readJournal = func(context.Context, hostlog.JournalQuery) (hostlog.JournalLines, error) {
		t.Error("the journal was read for a replica no line can be matched to")
		return hostlog.JournalLines{}, nil
	}
	evidence := outOfMemoryKillLines(context.Background(), replicaProcessesAndContainers{}, time.Now())
	if !strings.HasPrefix(evidence, "not read: no process id and no container of this replica was observed") {
		t.Fatalf("evidence = %q", evidence)
	}
}

// TestAHostOutOfMemoryReportCarriesTheKillLines: the replica the kernel
// killed for lack of RAM gets the kill lines in its report's context,
// matched by its container and the processes the last observation joined.
func TestAHostOutOfMemoryReportCarriesTheKillLines(t *testing.T) {
	kernel := &fakeKernel{
		machine: hardware.MachineMemory{AvailableBytes: 4 * gibByte / 10, TotalBytes: 616 * gibByte / 10},
	}
	kernel.install(t)
	stubOutOfMemoryJournal(t, journalAnswer{text: incidentKernelJournal}, journalAnswer{text: incidentDaemonJournal})
	var reportedCode string
	var reportedContext map[string]string
	tracked := &trackedReplica{
		spec:                     &ReplicaSpec{InferenceServiceReplicaID: "replica-1", Containers: &containerExecution{Containers: []ContainerSpec{{Name: "engine"}}}},
		phase:                    PhaseReady,
		runtime:                  &ContainerRuntime{Containers: []containerRecordBoundary{{ContainerName: "engine", ContainerID: killedContainerID}}},
		gpuAttributionProcessIDs: map[int]bool{3051524: true},
	}
	reconciler := &ReplicaReconciler{
		trackedReplicas: map[string]*trackedReplica{"replica-1": tracked},
		recordErrorReport: func(code string, _ string, _ bool, errorContext map[string]string) string {
			reportedCode, reportedContext = code, errorContext
			return "___probe___error-report"
		},
		recordEventSink: discardReplicaEvent,
	}
	demotion := reconciler.failWhenNoLongerServing(tracked, []ContainerStatusObservation{{
		Name: "engine", State: containerStateExited, ExitCode: 137, OOMKilled: true,
	}})
	reconciler.failReplica(tracked, demotion.code, demotion.message, demotion.failureContext)
	if reportedCode != hostOutOfMemoryCode {
		t.Fatalf("report code = %q, want %q", reportedCode, hostOutOfMemoryCode)
	}
	lines := reportedContext[knownerrors.OutOfMemoryKillLines]
	if !strings.Contains(lines, "Out of memory: Killed process 3051524 (VLLM::Worker_TP)") ||
		!strings.Contains(lines, `sending SIGTERM to process 3051524`) {
		t.Fatalf("%s = %q, want the kernel's and earlyoom's lines about the replica", knownerrors.OutOfMemoryKillLines, lines)
	}
	if strings.Contains(containers.OOMKilledCause, "journal") {
		t.Fatal("the Cause line must stay the kill, the lines are evidence")
	}
}
