package reconciliation

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containerstats"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

const gibByte = uint64(1) << 30

// fakeKernel is a fabricated kernel for the host memory reads: the
// machine's meminfo, each process tree root's tree, each process's resident
// set, each container root's cgroup figure. A process absent from
// processes has exited.
type fakeKernel struct {
	machine         hardware.MachineMemory
	machineErr      error
	pressure        float64
	pressureErr     error
	trees           map[int][]int
	processes       map[int]processResidentMemory
	processErrors   map[int]error
	containerMemory map[int]uint64
	oomKills        map[int]uint64
}

// install replaces the host memory reads with the fake for one test. The
// tests that call it never run in parallel: the reads are package state.
func (k *fakeKernel) install(t *testing.T) {
	t.Helper()
	saved := hostMemoryReads
	t.Cleanup(func() { hostMemoryReads = saved })
	hostMemoryReads.machine = func() (hardware.MachineMemory, error) { return k.machine, k.machineErr }
	hostMemoryReads.memoryPressure = func() (float64, error) { return k.pressure, k.pressureErr }
	hostMemoryReads.processTree = func(root int) []int {
		if tree, ok := k.trees[root]; ok {
			return tree
		}
		return []int{root}
	}
	hostMemoryReads.processMemory = func(processID int) (processResidentMemory, error) {
		if err := k.processErrors[processID]; err != nil {
			return processResidentMemory{}, err
		}
		memory, ok := k.processes[processID]
		if !ok {
			return processResidentMemory{}, fmt.Errorf("could not read /proc/%d/status: %w", processID, fs.ErrNotExist)
		}
		return memory, nil
	}
	hostMemoryReads.containerMemory = func(processID int) (containerstats.Sample, error) {
		used, ok := k.containerMemory[processID]
		if !ok {
			return containerstats.Sample{}, fmt.Errorf("could not read the container's control group from /proc/%d/cgroup: %w", processID, fs.ErrNotExist)
		}
		sample := containerstats.Sample{MemoryUsedBytes: &used}
		if kills, counted := k.oomKills[processID]; counted {
			sample.OOMKills = &kills
		}
		return sample, nil
	}
}

// The incident: two replicas loaded weights at once on a 61.6 GiB machine,
// RAM and swap ran out, and the kernel killed one engine. The report's
// host_memory_at_failure carries the machine's RAM and swap and the host RAM
// each replica held, by full id, with the measure named; the killed
// replica's processes have exited, which the line says instead of a number.
func TestHostMemoryAtFailureCarriesTheMachineAndEveryReplica(t *testing.T) {
	kernel := &fakeKernel{
		machine: hardware.MachineMemory{
			AvailableBytes: 4 * gibByte / 10, TotalBytes: 616 * gibByte / 10,
			SwapFreeBytes: 0, SwapTotalBytes: 10 * gibByte,
		},
		trees: map[int][]int{200: {200, 201, 202}},
		processes: map[int]processResidentMemory{
			200: {residentBytes: 1 * gibByte, anonymousBytes: 1 * gibByte},
			201: {residentBytes: 20 * gibByte, anonymousBytes: 2 * gibByte, fileBytes: 18 * gibByte},
			202: {residentBytes: 10 * gibByte, anonymousBytes: 1 * gibByte, fileBytes: 8 * gibByte, sharedBytes: 1 * gibByte},
		},
		containerMemory: map[int]uint64{200: 4 * gibByte},
	}
	kernel.install(t)

	failed := &trackedReplica{
		spec:                &ReplicaSpec{InferenceServiceReplicaID: "replica-killed"},
		phase:               phaseModelLoading,
		containerProcessIDs: map[string]int{"engine": 100},
	}
	neighbour := &trackedReplica{
		spec:                     &ReplicaSpec{InferenceServiceReplicaID: "replica-neighbour"},
		phase:                    PhaseReady,
		containerProcessIDs:      map[string]int{"engine": 200},
		gpuAttributionProcessIDs: map[int]bool{200: true, 201: true},
	}
	starting := &trackedReplica{spec: &ReplicaSpec{InferenceServiceReplicaID: "replica-starting"}, phase: phaseModelStarting}
	reconciler := &ReplicaReconciler{trackedReplicas: map[string]*trackedReplica{
		"replica-killed": failed, "replica-neighbour": neighbour, "replica-starting": starting,
	}}

	for _, code := range []string{
		containerExitedCode, "inference-service-replica-gpu-out-of-memory",
		"inference-service-replica-container-start-failed", "inference-service-replica-engine-exited",
	} {
		evidence := reconciler.failureEvidence(failed, code, map[string]string{})
		want := "machine: 0.40 of 61.60 GiB available, swap 0.00 of 10.00 GiB free\n" +
			"replica replica-killed (" + phaseModelLoading + ", the failed replica): its 1 processes have exited\n" +
			"replica replica-neighbour (" + PhaseReady + "): resident 31.00 GiB (anonymous 4.00, file 26.00, shared 1.00) in 3 processes; container engine memory (cgroup) 4.00 GiB\n" +
			"replica replica-starting (" + phaseModelStarting + "): no running process was observed"
		if got := evidence[knownerrors.HostMemoryAtFailure]; got != want {
			t.Fatalf("%s: host_memory_at_failure =\n%s\nwant\n%s", code, got, want)
		}
	}
}

// A read that fails is said, never replaced by a figure: the machine's RAM
// that could not be read, a process whose status could not be read, a
// container whose cgroup could not be read.
func TestHostMemoryAtFailureSaysWhyAReadFailed(t *testing.T) {
	kernel := &fakeKernel{
		machineErr: errors.New("could not read /proc/meminfo: permission denied"),
		trees:      map[int][]int{300: {300, 301}},
		processes:  map[int]processResidentMemory{300: {residentBytes: 2 * gibByte, anonymousBytes: 2 * gibByte}},
		processErrors: map[int]error{
			301: errors.New("could not read /proc/301/status: permission denied"),
		},
	}
	kernel.install(t)
	tracked := &trackedReplica{
		spec:                &ReplicaSpec{InferenceServiceReplicaID: "replica-1"},
		phase:               PhaseReady,
		containerProcessIDs: map[string]int{"engine": 300},
	}
	reconciler := &ReplicaReconciler{trackedReplicas: map[string]*trackedReplica{"replica-1": tracked}}
	evidence := reconciler.failureEvidence(tracked, containerExitedCode, map[string]string{})
	want := "machine: RAM and swap could not be read: could not read /proc/meminfo: permission denied\n" +
		"replica replica-1 (" + PhaseReady + ", the failed replica): resident 2.00 GiB (anonymous 2.00, file 0.00, shared 0.00) in 1 processes" +
		"; 1 processes could not be read: could not read /proc/301/status: permission denied" +
		"; container engine memory (cgroup) could not be read: could not read the container's control group from /proc/300/cgroup: file does not exist"
	if got := evidence[knownerrors.HostMemoryAtFailure]; got != want {
		t.Fatalf("host_memory_at_failure =\n%s\nwant\n%s", got, want)
	}
}

// A code whose known error does not name the key gets none.
func TestHostMemoryAtFailureOnlyForTheCodesThatNameIt(t *testing.T) {
	(&fakeKernel{}).install(t)
	tracked := &trackedReplica{spec: &ReplicaSpec{InferenceServiceReplicaID: "replica-1"}, phase: phaseModelStarting}
	reconciler := &ReplicaReconciler{trackedReplicas: map[string]*trackedReplica{"replica-1": tracked}}
	evidence := reconciler.failureEvidence(tracked, "inference-service-replica-port-not-published", map[string]string{})
	if _, present := evidence[knownerrors.HostMemoryAtFailure]; present {
		t.Fatalf("evidence = %v, carries host_memory_at_failure for a code that does not name it", evidence)
	}
}

// The resident set is read from /proc/<pid>/status; a process that exited
// answers fs.ErrNotExist, and a status without VmRSS is an error, never zero.
func TestReadProcessResidentMemoryFromAFabricatedProc(t *testing.T) {
	procRoot := t.TempDir()
	write := func(processID int, content string) {
		directory := filepath.Join(procRoot, fmt.Sprint(processID))
		if err := os.MkdirAll(directory, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "status"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(10, "Name:\tpython3\nVmRSS:\t 2097152 kB\nRssAnon:\t 1048576 kB\nRssFile:\t 1048576 kB\nRssShmem:\t       0 kB\n")
	write(11, "Name:\tkthreadd\nState:\tS (sleeping)\n")
	memory, err := readProcessResidentMemory(procRoot, 10)
	if err != nil {
		t.Fatal(err)
	}
	if memory != (processResidentMemory{residentBytes: 2 * gibByte, anonymousBytes: gibByte, fileBytes: gibByte}) {
		t.Fatalf("memory = %+v", memory)
	}
	if _, err := readProcessResidentMemory(procRoot, 11); err == nil || !strings.Contains(err.Error(), "names no VmRSS line") {
		t.Fatalf("err = %v, want the missing VmRSS named", err)
	}
	if _, err := readProcessResidentMemory(procRoot, 12); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want fs.ErrNotExist for an exited process", err)
	}
}

// The OOMKilled Cause line says which memory ran out: no limit means the
// machine's, a limit is named, and the machine's RAM and swap follow. What
// could not be read is left out, never invented, and completing twice
// changes nothing.
func TestTheOOMKilledCauseSaysWhichMemoryRanOut(t *testing.T) {
	headline := "The engine's container \"engine\" exited with code 137 while starting."
	bare := headline + "\nCause: " + containers.OOMKilledCause
	machine := machineMemoryReading{memory: hardware.MachineMemory{
		AvailableBytes: 4 * gibByte / 10, TotalBytes: 616 * gibByte / 10, SwapFreeBytes: 0, SwapTotalBytes: 10 * gibByte,
	}}
	unreadable := machineMemoryReading{err: errors.New("could not read /proc/meminfo")}

	cases := []struct {
		name       string
		message    string
		limitBytes uint64
		limitKnown bool
		machine    machineMemoryReading
		want       string
	}{
		{"no limit", bare, 0, true, machine, bare +
			"; the container has no memory limit, so the machine's memory ran out" +
			"; after the kill the machine had 0.40 of 61.60 GiB RAM available and 0.00 of 10.00 GiB swap free"},
		{"a limit", bare + "\nCleanup: removed", 48 * gibByte, true, machine, bare +
			"; the container's memory limit is 48.00 GiB" +
			"; after the kill the machine had 0.40 of 61.60 GiB RAM available and 0.00 of 10.00 GiB swap free\nCleanup: removed"},
		{"no swap", bare, 0, false, machineMemoryReading{memory: hardware.MachineMemory{AvailableBytes: gibByte, TotalBytes: 2 * gibByte}},
			bare + "; after the kill the machine had 1.00 of 2.00 GiB RAM available and no swap"},
		{"nothing readable", bare, 0, false, unreadable, bare},
		{"limit only", bare, 0, true, unreadable, bare + "; the container has no memory limit, so the machine's memory ran out"},
		{"not OOMKilled", headline + "\nCause: ValueError: bad", 0, true, machine, headline + "\nCause: ValueError: bad"},
	}
	for _, tc := range cases {
		got := withOOMKilledFacts(tc.message, tc.limitBytes, tc.limitKnown, tc.machine)
		if got != tc.want {
			t.Fatalf("%s: message =\n%q\nwant\n%q", tc.name, got, tc.want)
		}
		if again := withOOMKilledFacts(got, tc.limitBytes, tc.limitKnown, tc.machine); again != got {
			t.Fatalf("%s: completing twice changed the message to %q", tc.name, again)
		}
	}
}

// The container's memory limit comes from the plan's container the failure
// names (the value the executor gave Docker as HostConfig.Memory); a
// failure that names no container the plan holds knows no limit.
func TestContainerMemoryLimitIsThePlansValue(t *testing.T) {
	spec := &ReplicaSpec{Containers: &containerExecution{Containers: []ContainerSpec{
		{Name: "engine", Resources: &containerResources{MemoryLimitBytes: 48 * gibByte}},
		{Name: "proxy"},
	}}}
	if limit, known := containerMemoryLimit(spec, "engine"); !known || limit != 48*gibByte {
		t.Fatalf("engine: %d %t", limit, known)
	}
	if limit, known := containerMemoryLimit(spec, "proxy"); !known || limit != 0 {
		t.Fatalf("proxy: %d %t, want known with no limit", limit, known)
	}
	if _, known := containerMemoryLimit(spec, ""); known {
		t.Fatal("an unnamed container of two is known")
	}
	if _, known := containerMemoryLimit(spec, "missing"); known {
		t.Fatal("a container the plan does not hold is known")
	}
}

// End to end through the replica's failure: an OOMKilled exit after READY
// reaches the error report with the Cause naming the machine's memory and
// the report's context carrying host_memory_at_failure.
func TestAnOOMKilledFailureReportsTheMachinesMemory(t *testing.T) {
	kernel := &fakeKernel{
		machine: hardware.MachineMemory{AvailableBytes: 4 * gibByte / 10, TotalBytes: 616 * gibByte / 10, SwapTotalBytes: 10 * gibByte},
	}
	kernel.install(t)
	var reportedCode, reportedMessage string
	var reportedContext map[string]string
	tracked := &trackedReplica{
		spec:  &ReplicaSpec{InferenceServiceReplicaID: "replica-1", Containers: &containerExecution{Containers: []ContainerSpec{{Name: "engine"}}}},
		phase: PhaseReady,
	}
	reconciler := &ReplicaReconciler{
		trackedReplicas: map[string]*trackedReplica{"replica-1": tracked},
		recordErrorReport: func(code string, message string, _ bool, errorContext map[string]string) string {
			reportedCode, reportedMessage, reportedContext = code, message, errorContext
			return "___probe___error-report"
		},
		recordEventSink: discardReplicaEvent,
	}
	demotion := reconciler.failWhenNoLongerServing(tracked, []ContainerStatusObservation{{
		Name: "engine", State: containerStateExited, ExitCode: 137, OOMKilled: true,
	}})
	reconciler.failReplica(tracked, demotion.code, demotion.message, demotion.failureContext)
	wantCause := "\nCause: " + containers.OOMKilledCause +
		"; the container has no memory limit, so the machine's memory ran out" +
		"; after the kill the machine had 0.40 of 61.60 GiB RAM available and 0.00 of 10.00 GiB swap free"
	if !strings.Contains(reportedMessage, wantCause) {
		t.Fatalf("report message = %q, want the Cause %q", reportedMessage, wantCause)
	}
	// Not an engine crash: its own code, "Not enough RAM", expected.
	if reportedCode != hostOutOfMemoryCode {
		t.Fatalf("report code = %q, want %q", reportedCode, hostOutOfMemoryCode)
	}
	if !strings.HasPrefix(reportedContext[knownerrors.HostMemoryAtFailure], "machine: 0.40 of 61.60 GiB available, swap 0.00 of 10.00 GiB free\n") {
		t.Fatalf("host_memory_at_failure = %q", reportedContext[knownerrors.HostMemoryAtFailure])
	}
}
