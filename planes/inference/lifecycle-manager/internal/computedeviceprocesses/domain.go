// The compute-device process domain: who holds each compute device, and
// whether this node may tell them to leave. Ownership is the product, not the PID:
// every process carries evidence this node actually holds, and a process
// nobody can explain is reported as unexplained rather than filed under
// whichever class would make the output look tidy. Missing values are nil,
// never sentinel strings, and the enum vocabularies are fixed spellings that
// map one-to-one onto the management contract's enums.

package computedeviceprocesses

import "time"

// DeviceProcessAttribution says which kernel table named the process. Not
// cosmetic: MPS clients, desktop clients, and plain compute contexts hold
// device memory through different mechanisms, and the operator's remedy
// differs. A desktop occupant on an inference node usually means someone
// plugged a monitor in.
type DeviceProcessAttribution string

// The attribution values: a plain compute
// context, an MPS client, and a desktop graphics occupant.
const (
	AttributionCompute    DeviceProcessAttribution = "compute"
	AttributionMPSCompute DeviceProcessAttribution = "mps_compute"
	AttributionGraphics   DeviceProcessAttribution = "graphics"
)

// computeDeviceProcessOwnership is what this node can prove about a PID,
// from the evidence it can actually reach.
//
// ownershipUntrackedByThisNode is the orphan case, and it has two shapes
// that share an answer: a root-owned engine still inside a container whose
// labels name this node while local state knows nothing about it, and a bare
// process running as this service account that nothing accounts for. Both
// are things this node's own software started and nothing is supervising.
//
// ownershipOtherNode exists because a GPU can be shared: a replica belonging
// to a second inference node is nobody else's to stop, whatever it runs as.
//
// ownershipNotVisible is a distinct answer from "not running" and is never
// killable here, because a PID /proc does not know may already have been
// recycled — signalling it could kill an unrelated process.
type computeDeviceProcessOwnership string

// The ownership values; the type comment
// above is the contract for what each one means.
const (
	ownershipManagedByThisNode   computeDeviceProcessOwnership = "managed_by_this_node"
	ownershipUntrackedByThisNode computeDeviceProcessOwnership = "untracked_by_this_node"
	ownershipOtherNode           computeDeviceProcessOwnership = "other_node"
	ownershipOtherUser           computeDeviceProcessOwnership = "other_user"
	ownershipNotVisible          computeDeviceProcessOwnership = "not_visible"
)

// terminationMechanism is how the stop was delivered. A root-owned engine
// inside a container cannot be signalled by this node's service account at
// all, so the mechanism is part of the result rather than an implementation
// detail.
type terminationMechanism string

// The delivery mechanisms: nothing was sent, a POSIX signal, or a container
// stop.
const (
	mechanismNone      terminationMechanism = "none"
	mechanismSignal    terminationMechanism = "signal"
	mechanismContainer terminationMechanism = "container"
)

// terminationOutcome is the outcome of one stop attempt. Refused means
// nothing was signalled; Failed means a signal was attempted and did not
// land, or landed without effect.
type terminationOutcome string

// The stop outcomes; the type comment above
// is the contract for what each one means.
const (
	outcomeTerminated  terminationOutcome = "terminated"
	outcomeAlreadyGone terminationOutcome = "already_gone"
	outcomeRefused     terminationOutcome = "refused"
	outcomeFailed      terminationOutcome = "failed"
)

// processIdentity is what /proc/<pid> says about a PID: the evidence
// ownership is decided from. Every optional field is nil-able because /proc
// entries are racy by nature — a process can exit between the device sample
// and this read, and an unreadable field must not be reported as an absent
// one.
type processIdentity struct {
	ProcessID         int
	EffectiveUID      *int
	EffectiveUserName *string
	ParentProcessID   *int
	CommandLine       *string
	ContainerID       *string
	IsKernelThread    bool
	StartedAt         *time.Time
	// StartTicks is the raw /proc start identity (field 22): the token the
	// kernel never reuses, compared before any signal so a pid the kernel
	// handed to a different process can never be signalled as this one.
	StartTicks *int64
}

// ComputeDeviceProcessObservation is one process one compute device
// reported, before ownership is worked out.
type ComputeDeviceProcessObservation struct {
	ComputeDeviceID       string
	Attribution           DeviceProcessAttribution
	ProcessID             int
	UsedDeviceMemoryBytes *uint64
	ReportedProcessName   *string
	// The process's utilization sample on this device (the per-process
	// counterpart of the device-level utilization rates): the share of the
	// sample period its kernels kept the SMs, the memory bus, and the
	// encode/decode engines busy. Nil when this sample carries none for the
	// process — a process with no activity in the sample window has no
	// sample, which is a different fact from a zero one.
	SMUtilizationPercent              *float64
	MemoryBandwidthUtilizationPercent *float64
	EncoderUtilizationPercent         *float64
	DecoderUtilizationPercent         *float64
}

// ComputeDeviceProcessScan is the raw device-process association for a whole
// provider. SourceNotes carries what the provider could not ask: an empty
// process list accompanied by a note is a different fact from an empty
// process list on its own, and collapsing them is how a tool teaches an
// operator to distrust it.
type ComputeDeviceProcessScan struct {
	Processes   []ComputeDeviceProcessObservation
	SourceNotes []string
}

// computeDeviceProcess is a device occupant with ownership worked out, and
// whether it may be signalled.
//
// TerminationBlocker is nil only when this process could try to stop it. It
// is not a UI hint: the reason is printed whether or not anything renders
// it, because "cannot be killed" with no reason next to it is the complaint
// this whole module exists to end.
//
// ForceOverridable is false only for the cases no operator flag makes safe:
// a kernel thread, this service process or its supervisor, and a PID /proc
// cannot see — where the number may already belong to an unrelated process.
// Force overrides a policy decision, not arithmetic.
type computeDeviceProcess struct {
	ComputeDeviceID           string
	Attribution               DeviceProcessAttribution
	ProcessID                 int
	UsedDeviceMemoryBytes     *uint64
	ReportedProcessName       *string
	EffectiveUID              *int
	EffectiveUserName         *string
	ParentProcessID           *int
	CommandLine               *string
	ContainerID               *string
	ContainerName             *string
	ContainerState            *string
	InferenceServiceReplicaID *string
	StartedAt                 *time.Time
	// StartTicks is the raw /proc start identity (field 22), the token the
	// signal path re-verifies before SIGTERM and SIGKILL: a pid alone
	// names whichever process the kernel most recently handed that number.
	StartTicks         *int64
	Ownership          computeDeviceProcessOwnership
	OwnershipEvidence  string
	TerminationBlocker *string
	ForceOverridable   bool
}

// containerOwnership is what the container runtime says about the container
// a process sits in. The labels are authoritative in a way local state is
// not: they were written by whoever created the container, and they survive
// the lifecycle manager that wrote them being restarted, replaced, or
// pointed at a different database file. Local state alone cannot tell an
// operator whether a container is an orphan or this node's own running
// replica; the labels can.
type containerOwnership struct {
	ContainerID               string
	ContainerName             *string
	State                     *string
	OwningInferenceNodeID     *string
	InferenceServiceID        *string
	InferenceServiceReplicaID *string
}

// computeDeviceProcessInspection is the attributed answer for one sample,
// with everything that could not be asked.
//
// EvidenceSources names the state database and the container runtime the
// ownership verdicts were read from. An invocation that forgets the
// service's environment opens a different database and reaches different
// conclusions, and an operator has to be able to see which account was
// consulted rather than infer it from a verdict that looks authoritative
// either way.
type computeDeviceProcessInspection struct {
	ObservedAt      time.Time
	Processes       []computeDeviceProcess
	SourceNotes     []string
	EvidenceSources []string
}

// computeDeviceProcessTerminationResult is what was attempted, what was
// sent, and what came back — including the raw OS error text when the
// kernel said no.
type computeDeviceProcessTerminationResult struct {
	ProcessID     int
	Outcome       terminationOutcome
	Mechanism     terminationMechanism
	SignalsSent   []string
	Message       string
	WaitedSeconds *float64
	Note          *string
}

// computeDeviceProcessTerminationReport is the stop and the device as it
// looks afterwards. The second observation is part of the answer rather than
// a follow-up request: after a stop, the operator's question is whether the
// GPU is free, and a delivered signal is evidence about a system call, not
// about the device.
type computeDeviceProcessTerminationReport struct {
	Result      computeDeviceProcessTerminationResult
	DeviceAfter *computeDeviceProcessInspection
}
