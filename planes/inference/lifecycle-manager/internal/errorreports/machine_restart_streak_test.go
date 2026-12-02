package errorreports

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// restartChain is a machine that dies and boots again: the process of each
// boot records the death of the boot before it, and its own marker is what
// the next boot finds. The clock moves 150 seconds per death, the
// incident's rhythm: far outside the writer's own 60-second window, inside
// the streak's.
type restartChain struct {
	t             *testing.T
	fixture       *seedTestWriter
	dataDirectory string
	now           time.Time
	boot          int
	processID     int
	kernelLog     string
}

func newRestartChain(t *testing.T) *restartChain {
	t.Helper()
	chain := &restartChain{
		t: t, dataDirectory: t.TempDir(), now: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC),
		boot: 1, processID: 5400, kernelLog: outOfMemoryPanicJournal,
	}
	chain.fixture = newSeedTestWriter(t, seedWriterOptions{clock: func() time.Time { return chain.now }})
	SetErrorReportWriter(chain.fixture.writer, false)
	t.Cleanup(func() { SetErrorReportWriter(nil, false) })
	stubPreviousBoot(t, chain.bootID(), func(previousBootID string, _ time.Time) (previousBootKernelLog, error) {
		return previousBootKernelLog{Text: chain.kernelLog, Source: "the journal of boot " + previousBootID}, nil
	})
	previousBootIDSource, previousProcessIDSource := currentBootID, currentProcessID
	currentBootID = func() (string, string) { return chain.bootID(), "" }
	currentProcessID = func() int { return chain.processID }
	t.Cleanup(func() { currentBootID, currentProcessID = previousBootIDSource, previousProcessIDSource })
	return chain
}

func (c *restartChain) bootID() string {
	return fmt.Sprintf("0b6e6c1e-4a52-4c39-9d43-%012d", c.boot)
}

// machineDies ends the current boot without a shutdown, boots the machine
// again and runs the next start with the replicas that were starting.
func (c *restartChain) machineDies(starting ...ReplicaAtMachineRestart) UncleanShutdownOutcome {
	c.t.Helper()
	writeLeftoverMarker(c.t, c.dataDirectory, c.processID, c.bootID(), "5.6.0")
	c.boot++
	c.processID++
	c.now = c.now.Add(150 * time.Second)
	return ReportUncleanShutdownIfMarked(c.dataDirectory, starting)
}

// processDies ends the current process without a shutdown; the machine
// keeps running.
func (c *restartChain) processDies(starting ...ReplicaAtMachineRestart) UncleanShutdownOutcome {
	c.t.Helper()
	writeLeftoverMarker(c.t, c.dataDirectory, c.processID, c.bootID(), "5.6.0")
	c.processID++
	c.now = c.now.Add(150 * time.Second)
	return ReportUncleanShutdownIfMarked(c.dataDirectory, starting)
}

// stopsCleanly ends the current process with its shutdown and starts the
// next one, which finds no marker.
func (c *restartChain) stopsCleanly() {
	c.t.Helper()
	c.processID++
	if outcome := ReportUncleanShutdownIfMarked(c.dataDirectory, nil); outcome.ErrorReportID != "" {
		c.t.Fatalf("a clean stop wrote error report %s", outcome.ErrorReportID)
	}
}

func (c *restartChain) streakOf(errorReportID string) []machineRestartDeath {
	c.t.Helper()
	deaths, err := parseMachineRestartStreak(c.fixture.store.row(errorReportID).Report.Error.Context)
	if err != nil {
		c.t.Fatalf("the report's streak could not be read: %v", err)
	}
	return deaths
}

func loadingReplica(replicaID, fingerprint string) ReplicaAtMachineRestart {
	return ReplicaAtMachineRestart{
		InferenceServiceReplicaID: replicaID, InferenceServiceID: "service-" + replicaID,
		RoutingModelID: "qwen-flash", SpecFingerprint: fingerprint,
		Phase: "INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING",
	}
}

func TestAStreakOfMachineRestartsIsOneReportWithACountAndEveryBoot(t *testing.T) {
	chain := newRestartChain(t)

	ids := map[string]bool{}
	for range 4 {
		ids[chain.machineDies().ErrorReportID] = true
	}

	if len(ids) != 1 || chain.fixture.store.count() != 1 {
		t.Fatalf("four restarts gave ids %v and %d rows, want one report", ids, chain.fixture.store.count())
	}
	for errorReportID := range ids {
		row := chain.fixture.store.row(errorReportID)
		if row.Report.OccurrenceCount != 4 {
			t.Fatalf("occurrence_count = %d, want 4", row.Report.OccurrenceCount)
		}
		if row.Report.Error.Code != CodeInferenceNodeRestartedOutOfMemory {
			t.Fatalf("error.code = %q", row.Report.Error.Code)
		}
		message := row.Report.Error.Message
		if !strings.HasPrefix(message, "The machine restarted 4 times in a row (first 2026-11-29T10:02:30") ||
			!strings.Contains(message, "\nCause:   Kernel panic - not syncing: Out of memory") ||
			!strings.Contains(message, "\nFix:     1. ") {
			t.Fatalf("error.message = %q", message)
		}
		deaths := chain.streakOf(errorReportID)
		if len(deaths) != 4 {
			t.Fatalf("the streak lists %d deaths, want 4", len(deaths))
		}
		for index, death := range deaths {
			// Every boot that ended, and the boot and process that found it.
			wantEnded := fmt.Sprintf("0b6e6c1e-4a52-4c39-9d43-%012d", index+1)
			if death.EndedBootID != wantEnded || death.FoundByProcessID != 5401+index ||
				!death.MachineRestarted || !strings.HasPrefix(death.Cause, "out of memory: ") {
				t.Fatalf("death %d = %+v", index, death)
			}
		}
	}

	// A restart more than the streak window after the last one is a new
	// streak and a new report.
	chain.now = chain.now.Add(machineRestartStreakWindow)
	if newID := chain.machineDies().ErrorReportID; ids[newID] {
		t.Fatalf("a restart after the streak window coalesced onto %s", newID)
	}
	if chain.fixture.store.count() != 2 {
		t.Fatalf("rows = %d, want 2", chain.fixture.store.count())
	}
}

func TestTheThirdRestartWhileLoadingOneReplicaStopsThatReplica(t *testing.T) {
	chain := newRestartChain(t)
	loading := loadingReplica("replica-a", "spec-1")

	first := chain.machineDies(loading)
	second := chain.machineDies(loading)
	if len(first.MachineRestartStops) != 0 || len(second.MachineRestartStops) != 0 {
		t.Fatalf("a replica was stopped before the third restart: %v, %v",
			first.MachineRestartStops, second.MachineRestartStops)
	}
	third := chain.machineDies(loading)

	if len(third.MachineRestartStops) != 1 {
		t.Fatalf("stops = %v, want replica-a", third.MachineRestartStops)
	}
	stop := third.MachineRestartStops[0]
	if stop.InferenceServiceReplicaID != "replica-a" || stop.MachineRestarts != 3 ||
		stop.ErrorReportID != first.ErrorReportID || stop.SpecFingerprint != "spec-1" {
		t.Fatalf("stop = %+v, want replica-a after 3 restarts naming report %s", stop, first.ErrorReportID)
	}
	row := chain.fixture.store.row(first.ErrorReportID)
	// The report escalates: it names the stopped replica.
	if !strings.Contains(row.Report.Error.Message,
		"\nStarting: model qwen-flash (replica replica-a), loading the model (MODEL_LOADING), at the last 3 restarts") ||
		!strings.Contains(row.Report.Error.Message,
			"\nStopped: the inference node does not start model qwen-flash (replica replica-a) again") ||
		!strings.Contains(row.Report.Error.Message, restartOrDeployAgainStep) {
		t.Fatalf("error.message = %q", row.Report.Error.Message)
	}
	if row.Report.Error.Context[StoppedReplicaIDsContextKey] != "replica-a" {
		t.Fatalf("context = %v", row.Report.Error.Context)
	}
	if row.Report.InvolvedObjectIDs["inference_service_replica_id"] != "replica-a" ||
		row.Report.InvolvedObjectIDs["inference_service_id"] != "service-replica-a" {
		t.Fatalf("involved_object_ids = %v, want the replica that was loading", row.Report.InvolvedObjectIDs)
	}
	if len([]rune(row.Report.Error.Message)) > 1000 {
		t.Fatalf("error.message is %d characters", len([]rune(row.Report.Error.Message)))
	}

	// A further death keeps the replica stopped: it was not starting, and
	// nobody restarted it.
	fourth := chain.machineDies()
	if len(fourth.MachineRestartStops) != 1 || fourth.MachineRestartStops[0].MachineRestarts != 3 {
		t.Fatalf("after a further restart, stops = %v, want replica-a kept", fourth.MachineRestartStops)
	}
}

func TestTheStopIsPerReplicaAndPerPhaseAndPerSpec(t *testing.T) {
	chain := newRestartChain(t)
	other := loadingReplica("replica-b", "spec-b")
	other.Phase = "INFERENCE_SERVICE_REPLICA_PHASE_CONTAINER_STARTING"

	chain.machineDies(loadingReplica("replica-a", "spec-1"), other)
	chain.machineDies(loadingReplica("replica-a", "spec-1"))
	// The operator restarted replica-a: a new spec fingerprint.
	restarted := chain.machineDies(loadingReplica("replica-a", "spec-2"))
	if len(restarted.MachineRestartStops) != 0 {
		t.Fatalf("a restarted replica was stopped: %v", restarted.MachineRestartStops)
	}
	chain.machineDies(loadingReplica("replica-a", "spec-2"))
	// Another phase breaks the run as well.
	moved := loadingReplica("replica-a", "spec-2")
	moved.Phase = "INFERENCE_SERVICE_REPLICA_PHASE_MODEL_STARTING"
	if outcome := chain.machineDies(moved); len(outcome.MachineRestartStops) != 0 {
		t.Fatalf("a replica in another phase was stopped: %v", outcome.MachineRestartStops)
	}
}

func TestARestartAfterTheStopWithANewSpecLiftsIt(t *testing.T) {
	chain := newRestartChain(t)
	for range 3 {
		chain.machineDies(loadingReplica("replica-a", "spec-1"))
	}
	// The operator pressed Restart: the replica starts with a new spec, and
	// the machine dies again while it loads.
	outcome := chain.machineDies(loadingReplica("replica-a", "spec-2"))
	if len(outcome.MachineRestartStops) != 0 {
		t.Fatalf("stops = %v, want none after the operator restarted the replica", outcome.MachineRestartStops)
	}
}

func TestACleanStopEndsTheStreak(t *testing.T) {
	chain := newRestartChain(t)
	first := chain.machineDies(loadingReplica("replica-a", "spec-1"))
	chain.machineDies(loadingReplica("replica-a", "spec-1"))
	chain.stopsCleanly()

	again := chain.machineDies(loadingReplica("replica-a", "spec-1"))

	if again.ErrorReportID == first.ErrorReportID {
		t.Fatal("a death after a clean stop counted on the streak before it")
	}
	if len(again.MachineRestartStops) != 0 {
		t.Fatalf("stops = %v, want none: the count starts again after a clean stop", again.MachineRestartStops)
	}
}

func TestAProcessDeathWithoutAMachineRestartNeitherCountsNorBreaksTheRun(t *testing.T) {
	chain := newRestartChain(t)
	chain.machineDies(loadingReplica("replica-a", "spec-1"))
	chain.machineDies(loadingReplica("replica-a", "spec-1"))
	process := chain.processDies(loadingReplica("replica-a", "spec-1"))
	if len(process.MachineRestartStops) != 0 {
		t.Fatalf("a process death stopped a replica: %v", process.MachineRestartStops)
	}
	third := chain.machineDies(loadingReplica("replica-a", "spec-1"))
	if len(third.MachineRestartStops) != 1 || third.MachineRestartStops[0].MachineRestarts != 3 {
		t.Fatalf("stops = %v, want replica-a after its third machine restart", third.MachineRestartStops)
	}
	if deaths := chain.streakOf(third.ErrorReportID); len(deaths) != 4 || deaths[2].MachineRestarted {
		t.Fatalf("the streak = %+v, want 4 deaths with the process death third", deaths)
	}
}

func TestTheStoppedReplicaMessageNamesTheCountThePhaseAndTheNextStep(t *testing.T) {
	stop := MachineRestartStop{
		ReplicaAtMachineRestart: loadingReplica("replica-a", "spec-1"),
		MachineRestarts:         3,
		ErrorReportID:           "01a1e9c8-994f-7d2b-8328-3c895f72309c",
	}
	message := stop.StoppedReplicaMessage()
	want := "Stopped after repeated machine restarts.\n" +
		"Cause:   the machine restarted 3 times in a row while this replica was loading the model (MODEL_LOADING), " +
		"so the inference node no longer starts it, also after a further crash of the machine; " +
		"a clean reboot of the machine, or a clean stop and start of the inference node, starts it again.\n" +
		"Fix:     1. Check the machine's RAM, power supply and logs: the error report holds the kernel log of the " +
		"restart and every restart of the streak\n" +
		"         2. " + restartOrDeployAgainStep + "\n" +
		"Report:  01a1e9c8-994f-7d2b-8328-3c895f72309c"
	if message != want {
		t.Fatalf("message = %q\nwant      %q", message, want)
	}
	for _, internal := range []string{"lifecycle manager", "reconciler", "desired state"} {
		if strings.Contains(strings.ToLower(message), internal) {
			t.Fatalf("message names %q: %q", internal, message)
		}
	}
}

func TestTheStreakContextKeepsItsNewestDeaths(t *testing.T) {
	deaths := make([]machineRestartDeath, machineRestartStreakDeathsKept+5)
	for index := range deaths {
		deaths[index] = machineRestartDeath{EndedProcessID: index}
	}
	text, err := renderMachineRestartStreak(deaths)
	if err != nil {
		t.Fatal(err)
	}
	var kept []machineRestartDeath
	if err := json.Unmarshal([]byte(text), &kept); err != nil {
		t.Fatal(err)
	}
	if len(kept) != machineRestartStreakDeathsKept || kept[len(kept)-1].EndedProcessID != len(deaths)-1 {
		t.Fatalf("kept %d deaths ending with %d", len(kept), kept[len(kept)-1].EndedProcessID)
	}
}
