// Turning "the device reports PID 41233" into "our own engine, still
// holding 91 GiB, unsupervised". Nothing here needs privilege: NVML reports
// host-wide PIDs, a normal Linux installation lets one user read another's
// /proc/<pid>, and the container runtime answers questions about labels over
// the socket this node already uses. hidepid=2 is the exception, and it
// surfaces as a not_visible row rather than as a conveniently empty list.
//
// Ownership is decided from three sources of evidence, strongest first: what
// the container runtime reports about the container the process sits in,
// what this node's local state records about the containers it created, and
// finally the uid. The order matters and is not an efficiency choice: a node
// restarted against a different database file has local state that knows
// nothing about containers it absolutely did create, and a tool that
// consulted only local state would file this node's own running replica
// under "someone else's process" and offer to kill it.

package computedeviceprocesses

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// defaultProcRoot is the running kernel's process tree.
	defaultProcRoot = "/proc"
	// containerIDLength is a container id's hex length.
	containerIDLength = 64
	// pFKThread is the kernel-thread flag in /proc/<pid>/stat's flags field.
	pFKThread = 0x00200000
	// parentWalkLimit bounds an ancestor walk: a parent chain that lies
	// about itself must not spin while an operator waits.
	parentWalkLimit = 64
	// clockTicksPerSecond is Linux's fixed CLK_TCK: glibc's _SC_CLK_TCK and
	// the ELF auxiliary vector's AT_CLKTCK are both 100 on every mainstream
	// Linux architecture, which is what /proc's starttime ticks divide by.
	clockTicksPerSecond = 100.0
)

// containerOwnerLookup asks the container runtime what it knows about one
// container id. A nil containerOwnership means the runtime knows no such
// container; an error
// carries its complete reason into the inspection's source notes.
type containerOwnerLookup func(ctx context.Context, containerID string) (*containerOwnership, error)

// inspectionOptions is what one attribution round needs beyond the scan.
type inspectionOptions struct {
	// ProcRoot is the /proc tree to read; empty means defaultProcRoot. Tests
	// fabricate one.
	ProcRoot string
	// TrackedContainerIDs is what this node's local state believes exists.
	TrackedContainerIDs map[string]bool
	// OwnPID is this lifecycle manager's pid; 0 means os.Getpid().
	OwnPID int
	// OwnUID is this service account's uid; nil means os.Geteuid().
	OwnUID *int
	// OwnInferenceNodeID is nil when this node's identity is not assigned
	// yet, so container labels cannot be matched to this node.
	OwnInferenceNodeID *string
	// ContainerOwner resolves one container id against the runtime; nil
	// means no container runtime was consulted.
	ContainerOwner containerOwnerLookup
	// EvidenceSources names where each verdict was read from, printed beside
	// the verdicts.
	EvidenceSources []string
}

// attributionOptions is what the pure attribution pass needs.
type attributionOptions struct {
	ProcRoot            string
	TrackedContainerIDs map[string]bool
	OwnPID              int
	OwnUID              *int
	OwnInferenceNodeID  *string
	// ContainerOwners maps a container id to what the runtime said about it.
	ContainerOwners map[string]*containerOwnership
	// Identities maps a reported pid to what /proc said about it; a present
	// nil value means /proc had no entry for it. Nil means read them here.
	Identities map[int]*processIdentity
}

// inspectComputeDeviceProcesses asks what the scan's providers observed and
// works out who owns it.
//
// One /proc read per reported pid, shared by label resolution and
// attribution: two passes would sample the same process at two instants and
// could disagree with itself about a process that exited in between.
func inspectComputeDeviceProcesses(
	ctx context.Context,
	scan ComputeDeviceProcessScan,
	options inspectionOptions,
) *computeDeviceProcessInspection {
	procRoot := options.ProcRoot
	if procRoot == "" {
		procRoot = defaultProcRoot
	}
	identities := map[int]*processIdentity{}
	for _, observation := range scan.Processes {
		if _, read := identities[observation.ProcessID]; !read {
			identities[observation.ProcessID] = readProcessIdentity(procRoot, observation.ProcessID)
		}
	}

	containerOwners := map[string]*containerOwnership{}
	notes := append([]string(nil), scan.SourceNotes...)
	observedContainerIDs := observedContainerIDs(identities)
	if options.ContainerOwner != nil {
		for _, containerID := range observedContainerIDs {
			owner, err := options.ContainerOwner(ctx, containerID)
			if err != nil {
				// The note carries the complete reason the runtime could not
				// answer; an operator deciding whether to stop the process
				// needs it as much as the verdict itself.
				notes = append(notes, fmt.Sprintf(
					"container %s: the container runtime could not say who owns it: %v",
					shortContainerID(containerID), err))
				continue
			}
			if owner != nil {
				containerOwners[containerID] = owner
			} else {
				notes = append(notes, fmt.Sprintf(
					"container %s: /proc places a process in it but the container runtime has no such container; its process outlived its container",
					shortContainerID(containerID)))
			}
		}
	} else if len(observedContainerIDs) > 0 {
		notes = append(notes, fmt.Sprintf(
			"no container runtime was consulted, so %d process(es) were not checked against container labels; ownership below rests on local state, /proc, and uid alone",
			len(observedContainerIDs)))
	}

	attributed := attributeComputeDeviceProcesses(scan, attributionOptions{
		ProcRoot:            procRoot,
		TrackedContainerIDs: options.TrackedContainerIDs,
		OwnPID:              options.OwnPID,
		OwnUID:              options.OwnUID,
		OwnInferenceNodeID:  options.OwnInferenceNodeID,
		ContainerOwners:     containerOwners,
		Identities:          identities,
	})
	return &computeDeviceProcessInspection{
		ObservedAt:      attributed.ObservedAt,
		Processes:       attributed.Processes,
		SourceNotes:     dedupeStrings(append(notes, attributed.SourceNotes...)),
		EvidenceSources: options.EvidenceSources,
	}
}

// attributeComputeDeviceProcesses pairs every device-reported PID with
// everything knowable about it. The sample can go stale between the
// device read and the /proc read; that is reported per row rather than
// treated as a failure, because the two samples are taken at different
// instants by design.
func attributeComputeDeviceProcesses(scan ComputeDeviceProcessScan, options attributionOptions) computeDeviceProcessInspection {
	procRoot := options.ProcRoot
	if procRoot == "" {
		procRoot = defaultProcRoot
	}
	resolvedUID := os.Geteuid()
	if options.OwnUID != nil {
		resolvedUID = *options.OwnUID
	}
	resolvedOwnPID := options.OwnPID
	if resolvedOwnPID == 0 {
		resolvedOwnPID = os.Getpid()
	}
	ownAncestors := ancestors(procRoot, resolvedOwnPID)
	identities := options.Identities
	if identities == nil {
		identities = map[int]*processIdentity{}
		for _, observation := range scan.Processes {
			if _, read := identities[observation.ProcessID]; !read {
				identities[observation.ProcessID] = readProcessIdentity(procRoot, observation.ProcessID)
			}
		}
	}

	processes := make([]computeDeviceProcess, 0, len(scan.Processes))
	for _, observation := range scan.Processes {
		identity := identities[observation.ProcessID]
		var containerOwner *containerOwnership
		if identity != nil && identity.ContainerID != nil {
			containerOwner = options.ContainerOwners[*identity.ContainerID]
		}
		processes = append(processes, attributeProcess(observation, identity, attributionContext{
			trackedContainerIDs: options.TrackedContainerIDs,
			ownPID:              resolvedOwnPID,
			ownAncestors:        ownAncestors,
			ownUID:              resolvedUID,
			ownInferenceNodeID:  options.OwnInferenceNodeID,
			procRoot:            procRoot,
		}, containerOwner))
	}
	slices.SortStableFunc(processes, func(left, right computeDeviceProcess) int {
		if device := cmp.Compare(left.ComputeDeviceID, right.ComputeDeviceID); device != 0 {
			return device
		}
		return cmp.Compare(left.ProcessID, right.ProcessID)
	})
	return computeDeviceProcessInspection{
		ObservedAt: time.Now().UTC(),
		Processes:  processes,
	}
}

// attributionContext carries the resolved evidence one attribution pass
// decided once for the whole scan: the service account's pid, uid, and
// ancestors, and the /proc tree they were read from.
type attributionContext struct {
	trackedContainerIDs map[string]bool
	ownPID              int
	ownAncestors        map[int]bool
	ownUID              int
	ownInferenceNodeID  *string
	procRoot            string
}

// attributeProcess decides one row's ownership. The order of these branches
// is the classification: each returns as soon as it has evidence, so the
// strongest explanation wins — the container's own labels beat a matching
// uid, and a matching uid beats concluding the process belongs to somebody
// else.
func attributeProcess(
	observation ComputeDeviceProcessObservation,
	identity *processIdentity,
	context attributionContext,
	containerOwner *containerOwnership,
) computeDeviceProcess {
	description := processDescription(observation, identity)

	if identity == nil {
		return buildProcess(observation, nil, nil,
			ownershipNotVisible,
			fmt.Sprintf("the device reported pid %d but /proc has no entry for it", observation.ProcessID),
			fmt.Sprintf(
				"pid %d is not visible in /proc. It exited between the device sample and this read, or hidepid hides its owner, or the PID has already been recycled for another process. Signalling a recycled PID can kill something unrelated, so this tool refuses it",
				observation.ProcessID),
			false,
		)
	}

	if identity.IsKernelThread {
		return buildProcess(observation, identity, nil,
			ownershipOtherUser,
			fmt.Sprintf("pid %d is a kernel thread (PF_KTHREAD is set)", identity.ProcessID),
			fmt.Sprintf(
				"pid %d is a kernel thread, not a process anyone started. Device memory held on its behalf goes away with its driver context, not with a signal",
				identity.ProcessID),
			false,
		)
	}

	if identity.ProcessID == context.ownPID {
		return buildProcess(observation, identity, nil,
			ownershipManagedByThisNode,
			fmt.Sprintf("pid %d is this node's own service process", identity.ProcessID),
			"this is the inference node's own service process; stopping it stops the node while it holds every workload it supervises. Stop the service through systemd",
			false,
		)
	}

	if context.ownAncestors[identity.ProcessID] {
		return buildProcess(observation, identity, nil,
			ownershipManagedByThisNode,
			fmt.Sprintf("pid %d started this node's own service process (pid %d)", identity.ProcessID, context.ownPID),
			"this process started the inference node's service, so signalling it takes the node down with it. Restart the service through systemd",
			false,
		)
	}

	if ancestors(context.procRoot, identity.ProcessID)[context.ownPID] {
		return buildProcess(observation, identity, containerOwner,
			ownershipManagedByThisNode,
			fmt.Sprintf("pid %d was started by this node's own service process (pid %d)%s", identity.ProcessID, context.ownPID, description),
			"this process was started by the inference node's running service, so it is a live inference service replica and not an orphan. Undeploy the replica instead: that stops the container, releases its GPUs, and leaves the control plane and the API gateway route in agreement with the node",
			true,
		)
	}

	if identity.ContainerID != nil && context.trackedContainerIDs[*identity.ContainerID] {
		return buildProcess(observation, identity, containerOwner,
			ownershipManagedByThisNode,
			fmt.Sprintf(
				"pid %d runs in container %s%s, which this node's local state records as a container of a replica it reconciles%s",
				identity.ProcessID, shortContainerID(*identity.ContainerID), containerNameNote(containerOwner), description),
			"this process belongs to a replica this node tracks. Undeploy the inference service replica so the container stops and its route is withdrawn; killing the process directly leaves the control plane holding a replica it believes is running",
			true,
		)
	}

	if containerOwner != nil && context.ownInferenceNodeID != nil &&
		containerOwner.OwningInferenceNodeID != nil &&
		*containerOwner.OwningInferenceNodeID == *context.ownInferenceNodeID {
		// This node created it; nothing here is supervising it. The labels
		// are what make this claim without local state, which is exactly the
		// case worth getting right: the lifecycle manager that started it is
		// gone, and so is the state it had.
		return buildProcess(observation, identity, containerOwner,
			ownershipUntrackedByThisNode,
			fmt.Sprintf(
				"container %s carries this node's own label (inference node %s%s) and is %s%s, but nothing in local state accounts for it",
				shortContainerID(*identity.ContainerID), *containerOwner.OwningInferenceNodeID,
				identityNote(containerOwner), containerStateText(containerOwner), description),
			"",
			true,
		)
	}

	if containerOwner != nil && containerOwner.OwningInferenceNodeID != nil && context.ownInferenceNodeID == nil {
		// The node's identity is unassigned and the container's label
		// names an owner: this node cannot say whether that label is its
		// own past work or another node's, and the honest classification
		// is the blocker that names the missing identity. This branch
		// once did not exist: with the standard shared service account
		// the process fell through to the uid branch, which claimed "no
		// container label accounts for it" — a label does exist — and
		// classified what may be another node's replica as stoppable
		// without force.
		return buildProcess(observation, identity, containerOwner,
			ownershipUntrackedByThisNode,
			fmt.Sprintf(
				"container %s is labelled as belonging to inference node %s, and this node's own identity is not assigned, so it cannot tell whether the container is its own or another node's%s%s",
				shortContainerID(*identity.ContainerID), *containerOwner.OwningInferenceNodeID,
				identityNote(containerOwner), description),
			"this inference node's identity is not assigned (no INFERENCE_NODE_ID is set and its database holds none), so it cannot safely classify this labelled container: the label may name this node's own past self or another node that shares this GPU. Assign this node's identity first -- set INFERENCE_NODE_ID or restore the node's database -- then ask again; an override stops the container (`--force` on the command line, the override control in the control plane) if you know it is an orphan",
			true,
		)
	}

	if containerOwner != nil && containerOwner.OwningInferenceNodeID != nil && context.ownInferenceNodeID != nil &&
		*containerOwner.OwningInferenceNodeID != *context.ownInferenceNodeID {
		// The replica reference: the label names one or it does not, and
		// the message says which — a placeholder "unknown" once read as a
		// replica id that could genuinely exist.
		replicaTail := "; the container's labels carry no replica id, so nothing on this node can be referring to it"
		if containerOwner.InferenceServiceReplicaID != nil {
			replicaTail = fmt.Sprintf(
				", and the replica list on this node shows whether anything here still refers to replica %s",
				*containerOwner.InferenceServiceReplicaID)
		}
		return buildProcess(observation, identity, containerOwner,
			ownershipOtherNode,
			fmt.Sprintf(
				"container %s is labelled as belonging to inference node %s, not this node (%s)%s%s",
				shortContainerID(*identity.ContainerID), *containerOwner.OwningInferenceNodeID,
				*context.ownInferenceNodeID, identityNote(containerOwner), description),
			fmt.Sprintf(
				"this container belongs to inference node %s and not to this node (%s). If a second inference node really shares this GPU, stopping this process takes down a replica this node neither supervises nor can repair. If this node's identity was re-created instead -- a new database, a new INFERENCE_NODE_ID -- then that label is this node's own past self and the process is an orphan. An override stops the container (`--force` on the command line, the override control in the control plane)%s",
				*containerOwner.OwningInferenceNodeID, *context.ownInferenceNodeID, replicaTail),
			true,
		)
	}

	if identity.EffectiveUID != nil && *identity.EffectiveUID == context.ownUID {
		return buildProcess(observation, identity, containerOwner,
			ownershipUntrackedByThisNode,
			fmt.Sprintf(
				"uid %s (%s) is this service account's own uid, and neither local state nor the process tree nor any container label accounts for it%s%s",
				uidText(identity.EffectiveUID), nameOrNote(identity.EffectiveUserName), description,
				containerNote(identity.ContainerID, containerOwner)),
			"",
			true,
		)
	}

	blocker := fmt.Sprintf(
		"pid %d runs as uid %s%s and this node's service account is uid %d, so the kernel refuses to signal it across owners.",
		identity.ProcessID, uidText(identity.EffectiveUID), userNameSuffix(identity.EffectiveUserName), context.ownUID)
	if identity.ContainerID != nil {
		blocker += fmt.Sprintf(
			" It runs inside container %s%s, which the container runtime can stop: pass a client for it and this tool will stop the container instead",
			shortContainerID(*identity.ContainerID), containerNameNote(containerOwner))
	} else {
		blocker += " Stop it as that account, or give this node the privileged helper it does not yet have"
	}
	return buildProcess(observation, identity, containerOwner,
		ownershipOtherUser,
		fmt.Sprintf(
			"uid %s (%s) differs from this service account's uid %d%s%s",
			uidText(identity.EffectiveUID), nameOrNote(identity.EffectiveUserName), context.ownUID, description,
			containerNote(identity.ContainerID, containerOwner)),
		blocker,
		true,
	)
}

// buildProcess assembles one attributed row: identity fields only when
// /proc produced them, container fields
// only when the runtime answered for that container. An empty
// terminationBlocker means no blocker — none of the blocker texts is ever
// empty.
func buildProcess(
	observation ComputeDeviceProcessObservation,
	identity *processIdentity,
	containerOwner *containerOwnership,
	ownership computeDeviceProcessOwnership,
	ownershipEvidence string,
	terminationBlocker string,
	forceOverridable bool,
) computeDeviceProcess {
	var blocker *string
	if terminationBlocker != "" {
		blocker = stringPointer(terminationBlocker)
	}
	process := computeDeviceProcess{
		ComputeDeviceID:       observation.ComputeDeviceID,
		Attribution:           observation.Attribution,
		ProcessID:             observation.ProcessID,
		UsedDeviceMemoryBytes: observation.UsedDeviceMemoryBytes,
		ReportedProcessName:   observation.ReportedProcessName,
		Ownership:             ownership,
		OwnershipEvidence:     ownershipEvidence,
		TerminationBlocker:    blocker,
		ForceOverridable:      forceOverridable,
	}
	if identity != nil {
		process.EffectiveUID = identity.EffectiveUID
		process.EffectiveUserName = identity.EffectiveUserName
		process.ParentProcessID = identity.ParentProcessID
		process.CommandLine = identity.CommandLine
		process.ContainerID = identity.ContainerID
		process.StartedAt = identity.StartedAt
		process.StartTicks = identity.StartTicks
	}
	if containerOwner != nil {
		process.ContainerName = containerOwner.ContainerName
		process.ContainerState = containerOwner.State
		process.InferenceServiceReplicaID = containerOwner.InferenceServiceReplicaID
	}
	return process
}

// processDescription is what the process appears to be, appended to every
// ownership claim. The device's own
// name for the process survives a vanished /proc entry, and "the orphan"
// turning out to be nvidia-smi is worth seeing before anything is signalled.
func processDescription(observation ComputeDeviceProcessObservation, identity *processIdentity) string {
	shown := observation.ReportedProcessName
	if identity != nil && identity.CommandLine != nil {
		shown = identity.CommandLine
	}
	var parts []string
	if shown != nil && *shown != "" {
		shortened := *shown
		if len([]rune(shortened)) > 200 {
			shortened = string([]rune(shortened)[:200]) + "..."
		}
		parts = append(parts, fmt.Sprintf("command line %q", shortened))
	}
	if identity != nil && identity.StartedAt != nil {
		parts = append(parts, fmt.Sprintf("started %s", identity.StartedAt.UTC().Format("2006-01-02T15:04:05-07:00")))
	}
	if observation.UsedDeviceMemoryBytes != nil {
		parts = append(parts, fmt.Sprintf(
			"holding %.0f MiB of device memory", float64(*observation.UsedDeviceMemoryBytes)/(1024*1024)))
	}
	if len(parts) == 0 {
		return ""
	}
	return "; " + strings.Join(parts, "; ")
}

func containerNote(containerID *string, owner *containerOwnership) string {
	if containerID == nil {
		return "; /proc attributes it to no container"
	}
	if owner == nil {
		return fmt.Sprintf(
			"; /proc places it in container %s, which the container runtime does not recognise -- the process outlived its container",
			shortContainerID(*containerID))
	}
	return "; it runs in container " + containerNameNote(owner)
}

// containerNameNote is the runtime's own name for the container, in
// parentheses, when it gave one.
func containerNameNote(owner *containerOwnership) string {
	if owner != nil && owner.ContainerName != nil && *owner.ContainerName != "" {
		return fmt.Sprintf(" (%s)", *owner.ContainerName)
	}
	return ""
}

// identityNote names the replica the container's labels carry.
func identityNote(owner *containerOwnership) string {
	if owner.InferenceServiceReplicaID == nil {
		return ""
	}
	return fmt.Sprintf(", inference service replica %s", *owner.InferenceServiceReplicaID)
}

func containerStateText(owner *containerOwnership) string {
	if owner.State != nil && *owner.State != "" {
		return *owner.State
	}
	return "in a state the runtime did not name"
}

func nameOrNote(userName *string) string {
	// No passwd entry is normal in container builds and says nothing about
	// the process.
	if userName != nil && *userName != "" {
		return *userName
	}
	return "no passwd entry for this uid"
}

func userNameSuffix(userName *string) string {
	if userName != nil && *userName != "" {
		return fmt.Sprintf(" (%s)", *userName)
	}
	return ""
}

// uidText renders a uid for the evidence strings: the decimal uid, or an
// explicit note when /proc reported no uid for a process it can otherwise
// see.
func uidText(uid *int) string {
	if uid == nil {
		return "no uid this node could read"
	}
	return strconv.Itoa(*uid)
}

func shortContainerID(containerID string) string {
	if len(containerID) <= 12 {
		return containerID
	}
	return containerID[:12]
}

func observedContainerIDs(identities map[int]*processIdentity) []string {
	seen := map[string]bool{}
	var ids []string
	for _, identity := range identities {
		if identity == nil || identity.ContainerID == nil {
			continue
		}
		if !seen[*identity.ContainerID] {
			seen[*identity.ContainerID] = true
			ids = append(ids, *identity.ContainerID)
		}
	}
	sort.Strings(ids)
	return ids
}

// readProcessIdentity reads what /proc/<pid> says about one PID; nil when
// /proc has no entry for it. Unreadable yields nil, never an empty string:
// the callers distinguish "not there" from "empty", and collapsing them
// would turn a hidden process into a nonexistent one.
func readProcessIdentity(procRoot string, processID int) *processIdentity {
	status, ok := readProcFile(procRoot, processID, "status")
	if !ok {
		return nil
	}
	statText, _ := readProcFile(procRoot, processID, "stat")
	parentProcessID, isKernelThread, startTicks := parseStat(statText)
	rawCommandLine, _ := readProcFile(procRoot, processID, "cmdline")
	commandLine := ""
	if rawCommandLine != "" {
		commandLine = strings.TrimSpace(strings.ReplaceAll(rawCommandLine, "\x00", " "))
	}
	cgroupText, _ := readProcFile(procRoot, processID, "cgroup")
	var reportedName *string
	if commandLine != "" {
		reportedName = &commandLine
	}
	effectiveUIDValue := effectiveUID(status)
	return &processIdentity{
		ProcessID:         processID,
		EffectiveUID:      effectiveUIDValue,
		EffectiveUserName: userName(effectiveUIDValue),
		ParentProcessID:   parentProcessID,
		CommandLine:       reportedName,
		ContainerID:       containerIDFromCgroup(cgroupText),
		IsKernelThread:    isKernelThread,
		StartedAt:         startedAt(procRoot, startTicks),
		StartTicks:        int64Pointer(startTicks),
	}
}

// effectiveUID reads the effective uid — the second of the four Uid fields —
// because that is the one the kernel compares when deciding whether this
// process may be signalled.
func effectiveUID(status string) *int {
	for _, line := range strings.Split(status, "\n") {
		if !strings.HasPrefix(line, "Uid:") {
			continue
		}
		fields := strings.Fields(line)
		// "Uid:" then real, effective, saved set, filesystem.
		if len(fields) >= 3 && allDigits(fields[2]) {
			value, err := strconv.Atoi(fields[2])
			if err == nil {
				return &value
			}
		}
		return nil
	}
	return nil
}

// parseStat extracts the parent pid, the kernel-thread flag, and the start
// ticks from /proc/<pid>/stat. "(comm)" may contain spaces and parentheses,
// so the fields after it are located relative to the last ")" rather than
// counted from the start: fields[0] is state (stat field 3), so ppid is
// field 4 at index 1, flags field 9 at index 6, and starttime field 22 at
// index 19.
func parseStat(statText string) (*int, bool, *int) {
	closing := strings.LastIndex(statText, ")")
	if closing == -1 {
		return nil, false, nil
	}
	fields := strings.Fields(statText[closing+1:])
	parent := ""
	if len(fields) > 1 {
		parent = fields[1]
	}
	flags := ""
	if len(fields) > 6 {
		flags = fields[6]
	}
	starttime := ""
	if len(fields) > 19 {
		starttime = fields[19]
	}
	var parentProcessID *int
	if allDigits(strings.TrimLeft(parent, "-")) {
		if value, err := strconv.Atoi(parent); err == nil {
			parentProcessID = &value
		}
	}
	isKernelThread := false
	if allDigits(flags) {
		value, err := strconv.Atoi(flags)
		isKernelThread = err == nil && value&pFKThread > 0
	}
	var startTicks *int
	if allDigits(starttime) {
		if value, err := strconv.Atoi(starttime); err == nil {
			startTicks = &value
		}
	}
	return parentProcessID, isKernelThread, startTicks
}

// containerIDFromCgroup finds the container id in a cgroup file, in either
// the docker/<id> or the cgroup-v2 docker-<id>.scope form, without assuming
// a particular runtime.
func containerIDFromCgroup(cgroupText string) *string {
	for _, line := range strings.Split(cgroupText, "\n") {
		parts := strings.SplitN(line, ":", 3)
		path := parts[len(parts)-1]
		segments := strings.Split(strings.ReplaceAll(path, ".scope", "/"), "/")
		for index := len(segments) - 1; index >= 0; index-- {
			dashSegments := strings.Split(segments[index], "-")
			candidate := strings.ToLower(dashSegments[len(dashSegments)-1])
			if len(candidate) == containerIDLength && allHexDigits(candidate) {
				return &candidate
			}
		}
	}
	return nil
}

func startedAt(procRoot string, startTicks *int) *time.Time {
	if startTicks == nil {
		return nil
	}
	bootSeconds, ok := bootSeconds(procRoot)
	if !ok {
		return nil
	}
	seconds := float64(bootSeconds) + float64(*startTicks)/clockTicksPerSecond
	whole, fraction := math.Modf(seconds)
	started := time.Unix(int64(whole), int64(fraction*1e9)).UTC()
	return &started
}

// bootSeconds reads btime from the same root the PIDs were read from, so a
// fabricated /proc in a test yields a start time instead of silently losing
// one.
func bootSeconds(procRoot string) (int, bool) {
	statText, ok := readFileText(filepath.Join(procRoot, "stat"))
	if !ok {
		return 0, false
	}
	for _, line := range strings.Split(statText, "\n") {
		if !strings.HasPrefix(line, "btime ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) > 1 && allDigits(fields[1]) {
			value, err := strconv.Atoi(fields[1])
			if err == nil {
				return value, true
			}
		}
		return 0, false
	}
	return 0, false
}

// userName resolves a uid through the passwd database; nil when there is no
// entry, which is normal in container builds and says nothing about the
// process.
func userName(uid *int) *string {
	if uid == nil {
		return nil
	}
	entry, err := user.LookupId(strconv.Itoa(*uid))
	if err != nil || entry.Username == "" {
		return nil
	}
	name := entry.Username
	return &name
}

// ancestors returns every ancestor of processID, bounded: a parent chain
// that lies about itself must not spin here while an operator waits.
func ancestors(procRoot string, processID int) map[int]bool {
	ancestors := map[int]bool{}
	current := processID
	for range parentWalkLimit {
		parent := parentOf(procRoot, current)
		if parent == nil || *parent <= 0 || ancestors[*parent] {
			break
		}
		ancestors[*parent] = true
		current = *parent
	}
	return ancestors
}

func parentOf(procRoot string, processID int) *int {
	status, ok := readProcFile(procRoot, processID, "status")
	if !ok {
		return nil
	}
	for _, line := range strings.Split(status, "\n") {
		if !strings.HasPrefix(line, "PPid:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) > 1 && allDigits(strings.TrimLeft(fields[1], "-")) {
			if value, err := strconv.Atoi(fields[1]); err == nil {
				return &value
			}
		}
		return nil
	}
	return nil
}

func readProcFile(procRoot string, processID int, name string) (string, bool) {
	return readFileText(filepath.Join(procRoot, strconv.Itoa(processID), name))
}

func readFileText(path string) (string, bool) {
	// The path is a /proc entry (or a test fixture tree under it): a
	// configured root, a numeric pid, and a fixed file name — nothing
	// operator-supplied to sanitize.
	content, err := os.ReadFile(path) //nolint:gosec // /proc path built from a configured root, a numeric pid, and a fixed file name.
	if err != nil {
		return "", false
	}
	return string(content), true
}

func allDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}

func allHexDigits(value string) bool {
	for _, character := range value {
		if !strings.ContainsRune("0123456789abcdef", character) {
			return false
		}
	}
	return true
}

// dedupeStrings keeps the first occurrence of each note, in order.
func dedupeStrings(values []string) []string {
	seen := map[string]bool{}
	var result []string
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}
