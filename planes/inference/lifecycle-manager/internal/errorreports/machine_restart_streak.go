// A machine that dies while it starts a model, again and again: the streak
// of unclean shutdowns, its one error report, and the stop at the third
// restart.
//
// Every start after an unclean shutdown is one death of a streak. The
// streak's first death writes the report (unclean-shutdown, or
// inference-node-restarted-out-of-memory when the kernel log names the
// cause); every further death counts on that same report and rewrites its
// message and context, so the one report tells the whole streak: the count,
// the first and the last time (the report's occurred_at and
// last_occurred_at), and for every death the boot and process that ended,
// the cause and the replicas that were starting, each with its phase.
//
// A death continues the streak when the process that ended is the one that
// recorded the death before it (same boot id, same process id): a clean
// stop in between starts a process that never recorded a death, so its own
// death opens a new streak. The streak also ends one hour after its last
// death (machineRestartStreakWindow).
//
// The replicas: when the machine restarted (the boot id changed) three
// times in a row while the same replica was in the same phase of its start
// with the same spec, the start that finds the third restart does not start
// that replica again. The decision rides the death in the streak, so a
// further death keeps the replica stopped. It ends when the operator
// restarts the replica or deploys it again (a new spec fingerprint or a new
// replica id, which the reconciler compares), when a boot ends cleanly (the
// streak ends), and when the replica reached READY before the machine died
// (it was no longer starting, so its run of restarts is broken).

package errorreports

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// machineRestartStreakWindow is how long after its last death a streak
// takes the next one. A machine that dies while it loads a model reboots,
// starts the inference node and dies again minutes later; the writer's
// 60-second window would make one report per death. A death more than this
// after the last one starts a new streak and a new report.
const machineRestartStreakWindow = time.Hour

// MachineRestartsBeforeStop is how many restarts in a row, with the same
// replica in the same phase of its start each time, stop that replica.
const MachineRestartsBeforeStop = 3

// machineRestartStreakDeathsKept bounds the deaths the report's context
// lists, newest last: the count and the first and last time stay exact on
// the report itself, and the stop needs only the last few.
const machineRestartStreakDeathsKept = 30

// StoppedReplicaIDsContextKey names the context entry of a streak report
// with the replicas the inference node no longer starts, comma-separated.
const StoppedReplicaIDsContextKey = "stopped_inference_service_replica_ids"

// machineRestartStreakOperation is the operation every death of a streak is
// reported under.
const machineRestartStreakOperation = "inference node process start"

// machineRestartStreakKey is the coalescing key every report of a machine
// restart streak is stored under, whatever its code: the domain and the
// operation only, so an unclean shutdown and an out-of-memory restart of one
// streak are found under one key.
func machineRestartStreakKey() string {
	return CoalescingKey(DomainInferenceNodes, machineRestartStreakOperation, "", "", "", 0, nil)
}

// ReplicaAtMachineRestart is a replica that was starting when the boot
// ended, as the node's own replica rows say before anything else reads them:
// its ids, the spec it was starting with and the phase it was in.
type ReplicaAtMachineRestart struct {
	InferenceServiceReplicaID string `json:"inference_service_replica_id"`
	InferenceServiceID        string `json:"inference_service_id"`
	// RoutingModelID is the model name the replica serves under, from the
	// desired state in force; empty when it has none.
	RoutingModelID  string `json:"routing_model_id,omitempty"`
	SpecFingerprint string `json:"spec_fingerprint"`
	Phase           string `json:"phase"`
}

// MachineRestartStop is a replica the inference node does not start again:
// the machine restarted MachineRestarts times in a row while it was in
// Phase with SpecFingerprint. ErrorReportID is the streak's report.
type MachineRestartStop struct {
	ReplicaAtMachineRestart
	MachineRestarts int    `json:"machine_restarts"`
	ErrorReportID   string `json:"-"`
}

// machineRestartDeath is one death of a streak, as the start that found it
// recorded it.
type machineRestartDeath struct {
	FoundAt          time.Time                 `json:"found_at"`
	EndedBootID      string                    `json:"ended_boot_id"`
	EndedProcessID   int                       `json:"ended_process_id"`
	EndedStartedAt   time.Time                 `json:"ended_process_started_at"`
	FoundByBootID    string                    `json:"found_by_boot_id"`
	FoundByProcessID int                       `json:"found_by_process_id"`
	MachineRestarted bool                      `json:"machine_restarted"`
	Cause            string                    `json:"cause"`
	ReplicasStarting []ReplicaAtMachineRestart `json:"replicas_starting"`
	StoppedReplicas  []MachineRestartStop      `json:"stopped_replicas,omitempty"`
}

// starting returns the replica with this id among the ones starting, or nil.
func (d machineRestartDeath) starting(replicaID string) *ReplicaAtMachineRestart {
	for index := range d.ReplicasStarting {
		if d.ReplicasStarting[index].InferenceServiceReplicaID == replicaID {
			return &d.ReplicasStarting[index]
		}
	}
	return nil
}

// continuesStreak says whether this death follows the streak's last one
// directly: the process that ended is the one that recorded that death.
func continuesStreak(deaths []machineRestartDeath, marker *StartMarker) bool {
	if len(deaths) == 0 {
		return false
	}
	last := deaths[len(deaths)-1]
	return last.FoundByBootID == marker.BootID && last.FoundByProcessID == marker.PID
}

// parseMachineRestartStreak reads the deaths a streak report's context
// lists. A report without the entry, or with one this release cannot read,
// is no streak to continue: the death opens a new one.
func parseMachineRestartStreak(errorContext map[string]string) ([]machineRestartDeath, error) {
	text, ok := errorContext[knownerrors.MachineRestartStreak]
	if !ok {
		return nil, fmt.Errorf("the report has no %s entry", knownerrors.MachineRestartStreak)
	}
	var deaths []machineRestartDeath
	if err := json.Unmarshal([]byte(text), &deaths); err != nil {
		return nil, fmt.Errorf("its %s entry is not the list of deaths: %w", knownerrors.MachineRestartStreak, err)
	}
	return deaths, nil
}

// renderMachineRestartStreak is the context entry: the newest deaths, newest
// last.
func renderMachineRestartStreak(deaths []machineRestartDeath) (string, error) {
	if len(deaths) > machineRestartStreakDeathsKept {
		deaths = deaths[len(deaths)-machineRestartStreakDeathsKept:]
	}
	encoded, err := json.Marshal(deaths)
	if err != nil {
		return "", fmt.Errorf("could not render the machine restart streak: %w", err)
	}
	return string(encoded), nil
}

// machineRestartRuns counts, for each replica starting at this death, the
// machine restarts in a row with that replica in the same phase and with the
// same spec, this death included. A death where only the process stopped
// (the machine did not restart) is skipped: it neither counts nor breaks the
// run. A death where the replica was not starting, or was in another phase
// or with another spec, breaks it.
func machineRestartRuns(earlier []machineRestartDeath, current machineRestartDeath) map[string]int {
	runs := map[string]int{}
	if !current.MachineRestarted {
		return runs
	}
	for _, replica := range current.ReplicasStarting {
		count := 1
		for index := len(earlier) - 1; index >= 0; index-- {
			death := earlier[index]
			if !death.MachineRestarted {
				continue
			}
			before := death.starting(replica.InferenceServiceReplicaID)
			if before == nil || before.Phase != replica.Phase || before.SpecFingerprint != replica.SpecFingerprint {
				break
			}
			count++
		}
		runs[replica.InferenceServiceReplicaID] = count
	}
	return runs
}

// decideMachineRestartStops is the replicas this start does not start: the
// ones the previous death of the streak stopped, unless the replica was
// starting again with another spec (the operator restarted it or deployed
// it again), and the ones whose run of restarts reached
// MachineRestartsBeforeStop. Sorted by replica id.
func decideMachineRestartStops(
	earlier []machineRestartDeath, current machineRestartDeath, runs map[string]int,
) []MachineRestartStop {
	stops := map[string]MachineRestartStop{}
	if len(earlier) > 0 {
		for _, stop := range earlier[len(earlier)-1].StoppedReplicas {
			again := current.starting(stop.InferenceServiceReplicaID)
			if again != nil && again.SpecFingerprint != stop.SpecFingerprint {
				continue
			}
			stops[stop.InferenceServiceReplicaID] = stop
		}
	}
	for _, replica := range current.ReplicasStarting {
		if count := runs[replica.InferenceServiceReplicaID]; count >= MachineRestartsBeforeStop {
			stops[replica.InferenceServiceReplicaID] = MachineRestartStop{
				ReplicaAtMachineRestart: replica, MachineRestarts: count,
			}
		}
	}
	decided := make([]MachineRestartStop, 0, len(stops))
	for _, stop := range stops {
		decided = append(decided, stop)
	}
	sort.Slice(decided, func(i, j int) bool {
		return decided[i].InferenceServiceReplicaID < decided[j].InferenceServiceReplicaID
	})
	return decided
}

// startingPhaseWords are the phases of a replica's start, past PENDING's
// queue and before READY (the phases a machine restart interrupts a start
// in), each with the operator words the control plane's phase pill shows
// for it (PHASE_WORDS in control_plane/replica_deploy_stages.py; a test
// fails when the two differ). The phase's own name follows the words in
// brackets.
var startingPhaseWords = map[string]string{
	"PENDING":              "queued",
	"DEPENDENCIES_LOADING": "preparing",
	"DEPENDENCIES_BLOCKED": "blocked",
	"IMAGE_PULLING":        "pulling the image",
	"WAITING_FOR_GPUS":     "waiting for GPUs",
	"STOPPING_PREDECESSOR": "stopping the previous replica",
	"DRAINING_VRAM":        "freeing GPU memory",
	"CONTAINER_STARTING":   "starting containers",
	"MODEL_LOADING":        "loading the model",
	"MODEL_STARTING":       "starting the inference engine",
}

// replicaPhasePrefix is the contract's prefix of every replica phase.
const replicaPhasePrefix = "INFERENCE_SERVICE_REPLICA_PHASE_"

// IsStartingPhase says whether a replica in this phase (the contract's
// name) was starting: one of startingPhaseWords.
func IsStartingPhase(phase string) bool {
	_, starting := startingPhaseWords[strings.TrimPrefix(phase, replicaPhasePrefix)]
	return starting && strings.HasPrefix(phase, replicaPhasePrefix)
}

// DescribePhase is a replica phase in operator words with its short name:
// "loading the model (MODEL_LOADING)".
func DescribePhase(phase string) string {
	short := strings.TrimPrefix(phase, replicaPhasePrefix)
	if words, ok := startingPhaseWords[short]; ok {
		return words + " (" + short + ")"
	}
	return "in phase " + short
}

// replicaName names a replica in a message: its model and its id.
func replicaName(replica ReplicaAtMachineRestart) string {
	if replica.RoutingModelID == "" {
		return "replica " + replica.InferenceServiceReplicaID
	}
	return fmt.Sprintf("model %s (replica %s)", replica.RoutingModelID, replica.InferenceServiceReplicaID)
}

// replicasNamedInAMessage bounds the replicas one message line names.
const replicasNamedInAMessage = 3

// startingText is the message's Starting: line, naming the replicas that
// were starting when the boot ended, with how many restarts in a row each
// was in that phase; empty when none was starting.
func startingText(replicas []ReplicaAtMachineRestart, runs map[string]int) string {
	if len(replicas) == 0 {
		return ""
	}
	named := make([]string, 0, len(replicas))
	for index, replica := range replicas {
		if index == replicasNamedInAMessage {
			named = append(named, fmt.Sprintf("%d more", len(replicas)-index))
			break
		}
		entry := replicaName(replica) + ", " + DescribePhase(replica.Phase)
		if count := runs[replica.InferenceServiceReplicaID]; count > 1 {
			entry += fmt.Sprintf(", at the last %d restarts", count)
		}
		named = append(named, entry)
	}
	return strings.Join(named, "; ")
}

// stoppedText is the message's Stopped: line, naming the replicas the
// inference node no longer starts; empty when it stops none.
func stoppedText(stops []MachineRestartStop) string {
	if len(stops) == 0 {
		return ""
	}
	named := make([]string, 0, len(stops))
	for index, stop := range stops {
		if index == replicasNamedInAMessage {
			named = append(named, fmt.Sprintf("%d more", len(stops)-index))
			break
		}
		named = append(named, replicaName(stop.ReplicaAtMachineRestart))
	}
	return "the inference node does not start " + strings.Join(named, "; ") +
		" again until it is restarted or deployed again"
}

// restartOrDeployAgainStep is the fix step that ends a stop.
const restartOrDeployAgainStep = "Then restart the model on the Deployments page (Restart), or deploy it again: " +
	"the inference node then starts it again"

// streakMessage is the message of a streak of two or more deaths: the count
// and the first and last time, then the newest death's own cause, the
// replicas starting and stopped, and the fix, with the step that ends a stop
// when there is one.
func streakMessage(
	newest operatormessage.Message, newestDeath machineRestartDeath, count int, firstAt, lastAt time.Time,
	runs map[string]int, stops []MachineRestartStop,
) string {
	what := fmt.Sprintf("The machine restarted %d times in a row (first %s, last %s).",
		count, timestampISOFormat(firstAt), timestampISOFormat(lastAt))
	if !newestDeath.MachineRestarted {
		what = fmt.Sprintf("The inference node stopped %d times in a row without shutting down cleanly "+
			"(first %s, last %s).", count, timestampISOFormat(firstAt), timestampISOFormat(lastAt))
	}
	message := newest
	message.What = what
	message = withStreakLines(message, newestDeath.ReplicasStarting, runs, stops)
	return message.String()
}

// StoppedReplicaMessage is the operator message of a replica the inference
// node no longer starts, naming the count, the phase and the next step, and
// the streak's report.
func (s MachineRestartStop) StoppedReplicaMessage() string {
	return operatormessage.Message{
		What: "Stopped after repeated machine restarts.",
		Cause: []string{fmt.Sprintf(
			"the machine restarted %d times in a row while this replica was %s, "+
				"so the inference node no longer starts it, also after a further crash of the machine; "+
				"a clean reboot of the machine, or a clean stop and start of the inference node, starts it again.",
			s.MachineRestarts, DescribePhase(s.Phase))},
		Fix: []string{
			"Check the machine's RAM, power supply and logs: the error report holds the kernel log " +
				"of the restart and every restart of the streak",
			restartOrDeployAgainStep,
		},
		Report: s.ErrorReportID,
	}.String()
}

// withStreakLines adds the Starting: and Stopped: lines of one death to its
// message, and the step that ends a stop when it stops a replica.
func withStreakLines(
	message operatormessage.Message, starting []ReplicaAtMachineRestart, runs map[string]int,
	stops []MachineRestartStop,
) operatormessage.Message {
	message = message.WithDetail("Starting", startingText(starting, runs)).WithDetail("Stopped", stoppedText(stops))
	if len(stops) > 0 {
		message = message.WithFix(restartOrDeployAgainStep)
	}
	return message
}

// machineRestartStreakContext adds the streak's entries to one death's
// context: the deaths, and the replicas the inference node stopped.
func machineRestartStreakContext(
	errorContext map[string]string, deaths []machineRestartDeath, stops []MachineRestartStop,
) (map[string]string, error) {
	streak, err := renderMachineRestartStreak(deaths)
	if err != nil {
		return nil, err
	}
	withStreak := make(map[string]string, len(errorContext)+2)
	for key, value := range errorContext {
		withStreak[key] = value
	}
	withStreak[knownerrors.MachineRestartStreak] = streak
	if len(stops) > 0 {
		ids := make([]string, 0, len(stops))
		for _, stop := range stops {
			ids = append(ids, stop.InferenceServiceReplicaID)
		}
		withStreak[StoppedReplicaIDsContextKey] = strings.Join(ids, ",")
	}
	return withStreak, nil
}

// streakInvolvedObjectIDs are the ids a streak report names: the replica
// that was starting at its first death, so the report is found under the
// replica and the model it was loading. None when no replica was starting.
func streakInvolvedObjectIDs(replicas []ReplicaAtMachineRestart) map[string]string {
	if len(replicas) == 0 {
		return map[string]string{}
	}
	first := replicas[0]
	involved := map[string]string{"inference_service_replica_id": first.InferenceServiceReplicaID}
	if first.InferenceServiceID != "" {
		involved["inference_service_id"] = first.InferenceServiceID
	}
	return involved
}

// recordMachineRestartDeath records one death: it opens a streak report, or
// counts on the open streak's report and rewrites its message and context,
// and returns the report's id and the replicas this start does not start.
func recordMachineRestartDeath(
	writer *Writer, marker *StartMarker, death machineRestartDeath, request recordRequest,
	newest operatormessage.Message,
) (string, []MachineRestartStop) {
	ctx := context.Background()
	key := machineRestartStreakKey()
	var earlier []machineRestartDeath
	var existing *LocalRecord
	if writer.store != nil {
		found, err := writer.store.FindCoalescableErrorReport(ctx, key, death.FoundAt.Add(-machineRestartStreakWindow))
		switch {
		case err != nil:
			// A new report is written: the operator sees this death rather
			// than nothing, at the cost of a second report and a count
			// that starts again.
			logStepFailure(writer.log, "look for the error report of the current machine restart streak", err)
		case found != nil:
			deaths, parseErr := parseMachineRestartStreak(found.Report.Error.Context)
			if parseErr != nil {
				writer.log.Warn(fmt.Sprintf(
					"The error report %s of the last machine restart streak could not be continued (%v); "+
						"this death opens a new streak", found.Report.ErrorReportID, parseErr))
			} else if continuesStreak(deaths, marker) {
				earlier, existing = deaths, found
			}
		}
	}
	runs := machineRestartRuns(earlier, death)
	stops := decideMachineRestartStops(earlier, death, runs)
	death.StoppedReplicas = stops
	deaths := append(append([]machineRestartDeath{}, earlier...), death)
	errorContext, err := machineRestartStreakContext(request.Error.Context, deaths, stops)
	if err != nil {
		logStepFailure(writer.log, "add the machine restart streak to its error report", err)
		errorContext = request.Error.Context
	}
	if existing != nil {
		errorReportID := existing.Report.ErrorReportID
		message := streakMessage(newest, death, existing.OccurrenceCount()+1,
			existing.Report.OccurredAt, death.FoundAt, runs, stops)
		writer.coalesceWithDetail(ctx, errorReportID, death.FoundAt,
			redaction.RedactSensitiveText(message, redaction.ErrorMessageLimitBytes), errorContext)
		return errorReportID, withErrorReportID(stops, errorReportID)
	}
	request.Error.Context = errorContext
	request.Error.Message = withStreakLines(newest, death.ReplicasStarting, runs, stops).String()
	request.InvolvedObjectIDs = streakInvolvedObjectIDs(death.ReplicasStarting)
	request.StreakCoalescingKey = key
	errorReportID := writer.RecordErrorReport(ctx, request)
	// The row exists for whatever reads it next, notably the collector
	// child this seed launched.
	writer.Drain(ctx, 0)
	return errorReportID, withErrorReportID(stops, errorReportID)
}

// withErrorReportID names the streak's report on every stop.
func withErrorReportID(stops []MachineRestartStop, errorReportID string) []MachineRestartStop {
	named := make([]MachineRestartStop, len(stops))
	for index, stop := range stops {
		stop.ErrorReportID = errorReportID
		named[index] = stop
	}
	return named
}

// deathOf is the death a start found: the marker of the process that ended,
// this boot and process, whether the machine restarted, its cause and the
// replicas that were starting.
func deathOf(
	marker *StartMarker, foundAt time.Time, bootID string, processID int, machineRestarted bool,
	cause string, replicasStarting []ReplicaAtMachineRestart,
) machineRestartDeath {
	if replicasStarting == nil {
		replicasStarting = []ReplicaAtMachineRestart{}
	}
	return machineRestartDeath{
		FoundAt:          foundAt,
		EndedBootID:      marker.BootID,
		EndedProcessID:   marker.PID,
		EndedStartedAt:   marker.StartedAt,
		FoundByBootID:    bootID,
		FoundByProcessID: processID,
		MachineRestarted: machineRestarted,
		Cause:            cause,
		ReplicasStarting: replicasStarting,
	}
}

// previousProcessContext is the context entries that name the process that
// ended: they differ at every death, so they are context, never involved
// ids (which would make every death of one streak a report of its own).
func previousProcessContext(marker *StartMarker) map[string]string {
	return map[string]string{
		"previous_process_id": strconv.Itoa(marker.PID),
		"previous_boot_id":    marker.BootID,
		"previous_version":    marker.Version,
		"previous_started_at": timestampISOFormat(marker.StartedAt),
	}
}
