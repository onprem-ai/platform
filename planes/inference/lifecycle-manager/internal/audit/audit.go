package audit

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// Action is one member of the closed action vocabulary: the node's
// state-machine vocabulary, validated on write. The values are the
// transition names of the state machines the wiring sites drive — a
// download job's lifecycle, a model-weight directory's presence, a
// replica's phase machine, a GPU allocation decision, the node's own
// restart bookkeeping.
type Action string

// The closed action vocabulary. Every name is the state-machine transition
// it records, in the vocabulary of the wiring site that records it; a new
// action joins this list in the same change that wires its site.
const (
	// The download job lifecycle (the durable download queue's nine-state
	// machine; these five are the transitions the node itself drives or
	// decides, the ones the 2026-09-11 incident's timeline needed).
	ActionDownloadEnqueued  Action = "download.enqueued"
	ActionDownloadClaimed   Action = "download.claimed"
	ActionDownloadCancelled Action = "download.cancelled"
	ActionDownloadDismissed Action = "download.dismissed"
	ActionDownloadFailed    Action = "download.failed"
	// The model-weight directory rows in the node's own database.
	ActionModelWeightAdded   Action = "model-weight.added"
	ActionModelWeightRemoved Action = "model-weight.removed"
	// The cached file set directory moved (an operator's request from the
	// control plane or the node's CLI).
	ActionCachedFileSetDirectoryChanged Action = "cached-file-set-directory.changed"

	// The software update's own lifecycle (the audit-and-reporting proposal):
	// the pin the control plane requested, the install beside the running
	// version, the switch that ends in a restart, the healthy start that
	// clears the marker, the rollback (after a never-healthy window), and the attempt that ended without a
	// switch.
	ActionSoftwareUpdatePinned     Action = "software-update.pinned"
	ActionSoftwareUpdateInstalled  Action = "software-update.installed"
	ActionSoftwareUpdateSwitched   Action = "software-update.switched"
	ActionSoftwareUpdateHealthy    Action = "software-update.healthy"
	ActionSoftwareUpdateRolledBack Action = "software-update.rolled-back"
	ActionSoftwareUpdateFailed     Action = "software-update.failed"
	ActionSoftwareUpdateRestored   Action = "software-update.restored"
	// ActionSoftwareUpdatePruned is the removal of software versions older
	// than the one kept for rollback, once a switch proved healthy.
	ActionSoftwareUpdatePruned Action = "software-update.pruned"
	// The replica phase machine (one row per transition, dual-written with
	// the outbox event that delivers it).
	ActionReplicaTransitioned Action = "replica.transitioned"
	// The GPU allocation and drain decisions of a replica's transition.
	ActionGpuAllocated Action = "gpu.allocated"
	ActionGpuDrained   Action = "gpu.drained"
	// A device health event the DCGM health monitoring detected on a GPU
	// (XID errors, row remapping, uncorrectable ECC — the failure classes
	// the health monitoring of docs/architecture/hardware-detection.md
	// reports on a scrape).
	ActionGpuHealthEventDetected Action = "gpu.health-event-detected"
	// The node's own restart bookkeeping: a workload that survived a
	// restart and was adopted (a replica's containers, or a direct-process
	// replica's engine process), and a previous process that died without
	// its shutdown.
	ActionNodeAdopted                 Action = "node.adopted"
	ActionNodeUncleanShutdownDetected Action = "node.unclean-shutdown-detected"
	// The node's connection to the control plane switched between the
	// addresses the control plane announces and the recovery list (the
	// addresses it used before): one row per switch, never per retry.
	ActionControlPlaneAddressSwitched Action = "control-plane-address.switched"
	// The node's maintenance: started (entering it), entered (the grace
	// period ended and what still ran was stopped), and ended.
	ActionMaintenanceStarted Action = "maintenance.started"
	ActionMaintenanceEntered Action = "maintenance.entered"
	ActionMaintenanceEnded   Action = "maintenance.ended"
)

// actions is the closed set. A map (not a slice scan) so the write-path
// validation is one lookup, and so an action that is not here is not
// anywhere.
var actions = map[Action]bool{
	ActionDownloadEnqueued:              true,
	ActionDownloadClaimed:               true,
	ActionDownloadCancelled:             true,
	ActionDownloadDismissed:             true,
	ActionDownloadFailed:                true,
	ActionModelWeightAdded:              true,
	ActionModelWeightRemoved:            true,
	ActionCachedFileSetDirectoryChanged: true,
	ActionReplicaTransitioned:           true,
	ActionGpuAllocated:                  true,
	ActionGpuDrained:                    true,
	ActionGpuHealthEventDetected:        true,
	ActionNodeAdopted:                   true,
	ActionNodeUncleanShutdownDetected:   true,
	ActionControlPlaneAddressSwitched:   true,
	ActionMaintenanceStarted:            true,
	ActionMaintenanceEntered:            true,
	ActionMaintenanceEnded:              true,
	ActionSoftwareUpdatePinned:          true,
	ActionSoftwareUpdateInstalled:       true,
	ActionSoftwareUpdateSwitched:        true,
	ActionSoftwareUpdateHealthy:         true,
	ActionSoftwareUpdateRolledBack:      true,
	ActionSoftwareUpdateFailed:          true,
	ActionSoftwareUpdateRestored:        true,
	ActionSoftwareUpdatePruned:          true,
}

// actions is the closed vocabulary, in a stable order, for the messages
// that name it (an unknown action's refusal lists it; the CLI's
// --filter-action help lists it).
func actionList() []Action {
	return []Action{
		ActionDownloadEnqueued,
		ActionDownloadClaimed,
		ActionDownloadCancelled,
		ActionDownloadDismissed,
		ActionDownloadFailed,
		ActionModelWeightAdded,
		ActionModelWeightRemoved,
		ActionCachedFileSetDirectoryChanged,
		ActionReplicaTransitioned,
		ActionGpuAllocated,
		ActionGpuDrained,
		ActionGpuHealthEventDetected,
		ActionNodeAdopted,
		ActionNodeUncleanShutdownDetected,
		ActionControlPlaneAddressSwitched,
		ActionMaintenanceStarted,
		ActionMaintenanceEntered,
		ActionMaintenanceEnded,
		ActionSoftwareUpdatePinned,
		ActionSoftwareUpdateInstalled,
		ActionSoftwareUpdateSwitched,
		ActionSoftwareUpdateHealthy,
		ActionSoftwareUpdateRolledBack,
		ActionSoftwareUpdateFailed,
		ActionSoftwareUpdateRestored,
		ActionSoftwareUpdatePruned,
	}
}

// ActionsContains reports whether one action is a member of the closed
// vocabulary — the CLI's --filter-action filter validates with it, so a typo
// refuses with the vocabulary listed instead of silently matching nothing.
func ActionsContains(action Action) bool {
	return actions[action]
}

// ActionNames is the closed vocabulary as a comma-joined list, the one
// spelling for the messages that name it.
func ActionNames() string {
	names := make([]string, 0, len(actions))
	for _, action := range actionList() {
		names = append(names, string(action))
	}
	return strings.Join(names, ", ")
}

// actionNames is ActionNames for this package's own refusal messages.
func actionNames() string {
	return ActionNames()
}

// triggerKind is what fired an action: the desired-state revision the
// control plane sent (the actor joins at that revision, in the control
// plane's own ledger), or a node-internal function that decided on its
// own.
type triggerKind string

// The trigger kinds: what fired an action, the discriminator every
// record's trigger carries.
const (
	TriggerKindDesiredStateRevision triggerKind = "desired-state-revision"
	TriggerKindInternal             triggerKind = "internal"
)

// Trigger is what fired an action — the how-and-where, kept out of the
// action name so the vocabulary stays clean. The JSON shape is the one
// docs/architecture/audit-log.md names: the kind discriminator rides both the column and the object.
type Trigger struct {
	Kind triggerKind `json:"kind"`
	// Revision is the desired-state revision that caused the action, for a
	// desired-state-revision trigger; 0 for an internal one.
	Revision uint64 `json:"revision,omitempty"`
	// Function is the code pointer for an internal trigger — the
	// module.function spelling, so a non-revision action can be followed to
	// its source the way a revision action is followed to its actor.
	Function string `json:"function,omitempty"`
}

// DesiredStateRevisionTrigger attributes an action to the desired-state
// revision that caused it.
func DesiredStateRevisionTrigger(revision uint64) Trigger {
	return Trigger{Kind: TriggerKindDesiredStateRevision, Revision: revision}
}

// InternalTrigger attributes an action to the node-internal function that
// decided it, by its module.function pointer.
func InternalTrigger(function string) Trigger {
	return Trigger{Kind: TriggerKindInternal, Function: function}
}

// The internal trigger function pointers, the module.function
// spelling of the wiring sites that decide without a revision.
const (
	InternalDownloadClaim          = "modelweights.manager.claim"
	InternalDownloadCancelDecision = "modelweights.manager.cancel-classification"
	InternalDownloadFailure        = "modelweights.manager.terminal-failure"
	InternalAdoption               = "reconciliation.adoption"
	InternalUncleanShutdown        = "errorreports.start-marker"
	InternalDcgmHealthScan         = "dcgm.health-scan"
	InternalUpdateConsumer         = "updater.consumer"
	InternalUpdateWatch            = "updater.pending-switch-watch"
	InternalCachedFileSetDirectory = "modelweights.change-directory"
	// InternalMaintenance is the node's maintenance controller.
	InternalMaintenance = "maintenance.controller"
	// InternalControlPlaneAddressSelection is the connection loop's endpoint
	// selection: the switch to the recovery list and the switch back.
	InternalControlPlaneAddressSelection = "managementstream.endpoint-selection"
)

// Outcome is what the action came to.
type outcome string

// The outcomes an action came to.
const (
	OutcomeSucceeded outcome = "succeeded"
	OutcomeRefused   outcome = "refused"
	OutcomeFailed    outcome = "failed"
)

// Target is one thing an action happened to: the kind names the concept in
// the node's vocabulary, the id is the concept's own identifier.
type Target struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// The target kinds, the same words the concepts carry everywhere else.
const (
	TargetKindModelWeight             = "model-weight"
	TargetKindDownloadJob             = "download-job"
	TargetKindInferenceServiceReplica = "inference-service-replica"
	TargetKindGpu                     = "gpu"
	TargetKindInferenceNode           = "inference-node"
	TargetKindErrorReport             = "error-report"
	TargetKindSoftwareUpdate          = "software-update"
	TargetKindCachedFileSetDirectory  = "cached-file-set-directory"
	TargetKindControlPlaneAddress     = "control-plane-address"
)

// Record is one audit record before it is prepared: what the wiring site
// knows at the moment of the state change. OccurredAt and AuditLogID are
// minted at preparation when the site leaves them zero/empty.
type Record struct {
	AuditLogID    string
	OccurredAt    time.Time
	Action        Action
	Trigger       Trigger
	Outcome       outcome
	OutcomeReason string
	Targets       []Target
	// Parameters is the action's input — whatever the origin, redacted and
	// bounded at preparation per
	// docs/architecture/audit-log.md; nil carries no auditable content.
	Parameters any
}

// PreparedRecord is one validated, sanitized record ready to insert: the
// shape the ledger stores, and the shape a state change's transaction
// carries so the row and the change commit together.
type PreparedRecord struct {
	AuditLogID    string
	OccurredAt    time.Time
	Action        Action
	Trigger       Trigger
	Outcome       outcome
	OutcomeReason string
	Targets       []Target
	// Parameters is the redacted, bounded JSON of the action's inputs; nil
	// when the record carries no auditable content.
	Parameters []byte
}

// parametersLimitBytes bounds the serialized parameter snapshot: 16 KiB per
// docs/architecture/audit-log.md, mirroring the node's detail limits — the trail cannot become a DoS
// vector or a data leak.
const parametersLimitBytes = 16 * 1024

// truncationMarker is appended when the parameter snapshot is bounded: the
// marker docs/architecture/audit-log.md names, so an operator reading the row knows the snapshot
// was cut and not silently lost.
const truncationMarker = "…(truncated)"

// maxParameterNesting bounds the parameter tree walk: an audit record's
// inputs nest a few levels at most, and the bound keeps a pathologically
// nested payload from recursing without limit.
const maxParameterNesting = 64

// Prepare validates and sanitizes one record into what the ledger stores:
// the closed vocabulary, the trigger model, and the outcome are validated
// (an unknown value fails loudly, naming the vocabulary), the id and
// timestamp are minted when absent, and the parameters are redacted and
// bounded. Nothing about a record reaches the ledger unvalidated.
func Prepare(record Record, now time.Time) (PreparedRecord, error) {
	if !actions[record.Action] {
		return PreparedRecord{}, fmt.Errorf(
			"the audit log carries only %s, and action %q names none; a new action is "+
				"added to the vocabulary deliberately, in the change that introduces it",
			actionNames(), record.Action)
	}
	if err := validateTrigger(record.Trigger); err != nil {
		return PreparedRecord{}, fmt.Errorf("the audit record for action %q has an invalid trigger: %w", record.Action, err)
	}
	switch record.Outcome {
	case OutcomeSucceeded, OutcomeRefused, OutcomeFailed:
	default:
		return PreparedRecord{}, fmt.Errorf(
			"the audit record for action %q carries outcome %q; the outcomes are %q, %q and %q",
			record.Action, record.Outcome, OutcomeSucceeded, OutcomeRefused, OutcomeFailed)
	}
	auditLogID := record.AuditLogID
	if auditLogID == "" {
		auditLogID = uuid.NewString()
	} else if _, err := uuid.Parse(auditLogID); err != nil {
		return PreparedRecord{}, fmt.Errorf(
			"the audit record for action %q carries audit_log_id %q, which is not a UUID: %w",
			record.Action, auditLogID, err)
	}
	occurredAt := record.OccurredAt
	if occurredAt.IsZero() {
		occurredAt = now.UTC()
	}
	parameters, err := sanitizeParameters(record.Parameters)
	if err != nil {
		return PreparedRecord{}, fmt.Errorf("the audit record for action %q: %w", record.Action, err)
	}
	targets := record.Targets
	if targets == nil {
		targets = []Target{}
	}
	return PreparedRecord{
		AuditLogID:    auditLogID,
		OccurredAt:    occurredAt,
		Action:        record.Action,
		Trigger:       record.Trigger,
		Outcome:       record.Outcome,
		OutcomeReason: redaction.RedactSensitiveText(record.OutcomeReason, redaction.DefaultTextLimit),
		Targets:       targets,
		Parameters:    parameters,
	}, nil
}

// validateTrigger refuses a trigger that cannot be followed: an unknown
// kind, a desired-state-revision trigger without its revision, or an
// internal trigger without its code pointer. A record whose trigger names
// nothing is a defect, never a valid state.
func validateTrigger(trigger Trigger) error {
	switch trigger.Kind {
	case TriggerKindDesiredStateRevision:
		if trigger.Revision == 0 {
			return fmt.Errorf(
				"a desired-state-revision trigger carries the revision that caused the action; revision 0 names none")
		}
		if trigger.Function != "" {
			return fmt.Errorf(
				"a desired-state-revision trigger carries its revision, not a function pointer; %q names both",
				trigger.Function)
		}
	case TriggerKindInternal:
		if trigger.Function == "" {
			return fmt.Errorf(
				"an internal trigger carries the module.function pointer that decided the action; the record names none")
		}
		if trigger.Revision != 0 {
			return fmt.Errorf(
				"an internal trigger carries its function pointer, not a revision; revision %d names both",
				trigger.Revision)
		}
	default:
		return fmt.Errorf(
			"trigger kind %q is not one of %q or %q",
			trigger.Kind, TriggerKindDesiredStateRevision, TriggerKindInternal)
	}
	return nil
}

// sanitizeParameters turns the action's inputs into what the ledger may
// store: credential-named fields dropped entirely (docs/architecture/audit-log.md, "Parameters: dropped, redacted, bounded"), the
// remaining secret shapes redacted through the error-report redaction
// family, and the serialized snapshot bounded at parametersLimitBytes with
// the truncation marker appended. Nil answers nil — no auditable content.
func sanitizeParameters(parameters any) ([]byte, error) {
	if parameters == nil {
		return nil, nil
	}
	raw, err := json.Marshal(parameters)
	if err != nil {
		return nil, fmt.Errorf("could not serialize the audit parameters: %w", err)
	}
	return sanitizeParameterJSON(raw)
}

// sanitizeParameterJSON is sanitizeParameters over the already-serialized
// form — the write path and the delivery path share it, so a record that
// arrives as bytes is sanitized by exactly the rules a record that arrives
// as a value is. Empty bytes answer empty bytes: no auditable content.
func sanitizeParameterJSON(raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var tree any
	if err := json.Unmarshal(raw, &tree); err != nil {
		return nil, fmt.Errorf("could not read the audit parameters as JSON: %w", err)
	}
	sanitized, err := sanitizeValue(tree, 0)
	if err != nil {
		return nil, err
	}
	bounded, err := json.Marshal(sanitized)
	if err != nil {
		return nil, fmt.Errorf("could not serialize the sanitized audit parameters: %w", err)
	}
	if len(bounded) <= parametersLimitBytes {
		return bounded, nil
	}
	return boundSanitizedParameters(sanitized, bounded, parametersLimitBytes)
}

// boundSanitizedParameters bounds an oversized parameter tree while keeping
// it valid JSON (docs/architecture/audit-log.md, "Parameters: dropped, redacted, bounded"). An arbitrary byte cut once stored invalid JSON -- a
// record that failed the whole CLI listing's marshal and would be refused
// by the delivery append -- so the bound is structural, never a byte
// slice: first string leaves are clipped at a shrinking cap, each clipped
// leaf carrying the truncation marker; if the entry count alone still
// overflows, arrays keep their head at a shrinking breadth and name the
// cut with a final marker element; only a tree that fits neither way
// collapses to an honest marker document that still carries the marker.
func boundSanitizedParameters(tree any, unbounded []byte, limit int) ([]byte, error) {
	for leafCap := limit / 4; leafCap > 0; leafCap /= 2 {
		bounded, err := json.Marshal(clipParameterStrings(tree, leafCap))
		if err != nil {
			return nil, fmt.Errorf("could not serialize the bounded audit parameters: %w", err)
		}
		if len(bounded) <= limit {
			return bounded, nil
		}
	}
	for breadth := 1024; breadth > 0; breadth /= 2 {
		bounded, err := json.Marshal(clipParameterArrays(tree, breadth))
		if err != nil {
			return nil, fmt.Errorf("could not serialize the bounded audit parameters: %w", err)
		}
		if len(bounded) <= limit {
			return bounded, nil
		}
	}
	return json.Marshal(map[string]any{
		"parameters_truncated":      truncationMarker,
		"original_serialized_bytes": len(unbounded),
	})
}

// clipParameterStrings returns the tree with every string leaf longer than
// leafCap runes clipped to it, the truncation marker appended to each
// clipped leaf so a reader sees the cut in the value itself.
func clipParameterStrings(value any, leafCap int) any {
	switch typed := value.(type) {
	case map[string]any:
		clipped := make(map[string]any, len(typed))
		for key, nested := range typed {
			clipped[key] = clipParameterStrings(nested, leafCap)
		}
		return clipped
	case []any:
		clipped := make([]any, 0, len(typed))
		for _, nested := range typed {
			clipped = append(clipped, clipParameterStrings(nested, leafCap))
		}
		return clipped
	case string:
		return clipParameterString(typed, leafCap)
	default:
		return typed
	}
}

// clipParameterArrays bounds the breadth: every array longer than breadth
// keeps its first entries and names the cut with a final marker element,
// so a tree of very many entries carries its head and the marker instead
// of collapsing to nothing.
func clipParameterArrays(value any, breadth int) any {
	switch typed := value.(type) {
	case map[string]any:
		clipped := make(map[string]any, len(typed))
		for key, nested := range typed {
			clipped[key] = clipParameterArrays(nested, breadth)
		}
		return clipped
	case []any:
		entries := typed
		if len(entries) > breadth {
			entries = append(append([]any{}, typed[:breadth]...), truncationMarker)
		}
		clipped := make([]any, 0, len(entries))
		for _, nested := range entries {
			clipped = append(clipped, clipParameterArrays(nested, breadth))
		}
		return clipped
	default:
		return value
	}
}

// clipParameterString clips one string leaf on a rune boundary, never a
// byte boundary: the stored bytes stay valid UTF-8 as well as valid JSON.
func clipParameterString(value string, leafCap int) string {
	runes := []rune(value)
	if len(runes) <= leafCap {
		return value
	}
	keep := leafCap - len([]rune(truncationMarker))
	if keep < 0 {
		keep = 0
	}
	return string(runes[:keep]) + truncationMarker
}

// sanitizeValue walks one parameter value: a credential-named field is
// dropped (never redacted in place), a string value is redacted through the
// error-report family, and objects and arrays are walked in order.
func sanitizeValue(value any, depth int) (any, error) {
	if depth > maxParameterNesting {
		return nil, fmt.Errorf(
			"the audit parameters nest deeper than %d levels; a snapshot that deep is not auditable content",
			maxParameterNesting)
	}
	switch typed := value.(type) {
	case map[string]any:
		sanitized := make(map[string]any, len(typed))
		for key, nested := range typed {
			if redaction.SecretNamePattern.MatchString(key) {
				// Dropped entirely, not redacted in place: a redacted
				// password field still confirms the field existed and
				// invites probing; an absent one says nothing (docs/architecture/audit-log.md).
				continue
			}
			clean, err := sanitizeValue(nested, depth+1)
			if err != nil {
				return nil, err
			}
			sanitized[key] = clean
		}
		return sanitized, nil
	case []any:
		sanitized := make([]any, 0, len(typed))
		for _, nested := range typed {
			clean, err := sanitizeValue(nested, depth+1)
			if err != nil {
				return nil, err
			}
			sanitized = append(sanitized, clean)
		}
		return sanitized, nil
	case string:
		return redaction.RedactSensitiveText(typed, redaction.DefaultTextLimit), nil
	default:
		return typed, nil
	}
}
