// Ownership of a GPU occupant: what the evidence is, and what it may not
// claim. These tests fabricate a /proc tree
// rather than reading the host's, so every case is reachable on a machine
// with no GPU and no second node. The cases include an occupant filed as
// somebody else's because the node's own local state had been reset, and a
// PID that no longer exists being offered up as killable.
package computedeviceprocesses

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
)

const (
	ownPID            = 1000
	ownUID            = 1000
	testBootSeconds   = 1_700_000_000
	ourNodeID         = "11111111-1111-1111-1111-111111111111"
	otherNodeID       = "22222222-2222-2222-2222-222222222222"
	testContainerID   = "600f20aee466ee53b188b69bcfa2af9265549fef2cd4b1496f0a027716e8db95"
	testReplicaID     = "2970f9ee-de6c-4740-bb2e-52614a5d60c8"
	testInferenceSVC  = "167af34d-19c6-425e-a6fb-cc298601d84f"
	defaultCommand    = "python3 -m vllm.entrypoints.openai.api_server"
	testComputeDevice = "GPU-a"
)

// writeProcess fabricates one /proc entry: status, stat (with the
// kernel-thread flag at the index the
// parser reads), cmdline, and a cgroup that may place it in a container.
func writeProcess(
	t *testing.T,
	procRoot string,
	processID int,
	uid int,
	ppid int,
	command string,
	containerID string,
	kernelThread bool,
) {
	t.Helper()
	directory := filepath.Join(procRoot, fmt.Sprintf("%d", processID))
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatalf("could not fabricate /proc/%d: %v", processID, err)
	}
	status := fmt.Sprintf(
		"Name:\tengine\nPid:\t%d\nPPid:\t%d\nUid:\t%d\t%d\t%d\t%d\nGid:\t%d\t%d\t%d\t%d\n",
		processID, ppid, uid, uid, uid, uid, uid, uid, uid, uid)
	writeProcFile(t, filepath.Join(directory, "status"), status)
	// After the last ")": state, ppid, pgrp, session, tty, tpgid, flags, then
	// twelve fields before starttime at index 19.
	flag := 0
	if kernelThread {
		flag = pFKThread
	}
	afterCommand := []string{"S", fmt.Sprintf("%d", ppid), "0", "0", "0", "0", fmt.Sprintf("%d", flag)}
	for range 12 {
		afterCommand = append(afterCommand, "0")
	}
	afterCommand = append(afterCommand, "200")
	for range 30 {
		afterCommand = append(afterCommand, "0")
	}
	writeProcFile(t, filepath.Join(directory, "stat"),
		fmt.Sprintf("%d (engine) %s\n", processID, strings.Join(afterCommand, " ")))
	writeProcFile(t, filepath.Join(directory, "cmdline"), strings.ReplaceAll(command, " ", "\x00")+"\x00")
	cgroup := "0::/user.slice/app.service\n"
	if containerID != "" {
		cgroup = fmt.Sprintf("0::/system.slice/docker-%s.scope\n", containerID)
	}
	writeProcFile(t, filepath.Join(directory, "cgroup"), cgroup)
}

func writeProcFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("could not write %s: %v", path, err)
	}
}

// procRootFixture is the fabricated /proc tree every attribution test reads.
func procRootFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeProcFile(t, filepath.Join(root, "stat"), fmt.Sprintf("cpu  0 0 0 0\nbtime %d\n", testBootSeconds))
	writeProcess(t, root, ownPID, ownUID, 1, "lifecycle-manager", "", false)
	return root
}

func scanFor(processIDs ...int) ComputeDeviceProcessScan {
	memory := uint64(1 << 30)
	observations := make([]ComputeDeviceProcessObservation, 0, len(processIDs))
	for _, processID := range processIDs {
		observations = append(observations, ComputeDeviceProcessObservation{
			ComputeDeviceID:       testComputeDevice,
			Attribution:           AttributionCompute,
			ProcessID:             processID,
			UsedDeviceMemoryBytes: &memory,
		})
	}
	return ComputeDeviceProcessScan{Processes: observations}
}

type attributeCase struct {
	trackedContainerIDs map[string]bool
	containerOwners     map[string]*containerOwnership
	ownInferenceNodeID  *string
	// identityUnassigned runs the attribution with no node identity at
	// all (OwnInferenceNodeID nil), the state a node without
	// INFERENCE_NODE_ID and without a database identity is actually in —
	// every other case pins a non-nil id, so that path was structurally
	// untested.
	identityUnassigned bool
}

func attribute(t *testing.T, procRoot string, processIDs []int, options attributeCase) computeDeviceProcessInspection {
	t.Helper()
	ownNodeID := ourNodeID
	if options.ownInferenceNodeID != nil {
		ownNodeID = *options.ownInferenceNodeID
	}
	uid := ownUID
	var ownInferenceNodeID = &ownNodeID
	if options.identityUnassigned {
		ownInferenceNodeID = nil
	}
	return attributeComputeDeviceProcesses(scanFor(processIDs...), attributionOptions{
		ProcRoot:            procRoot,
		TrackedContainerIDs: options.trackedContainerIDs,
		OwnPID:              ownPID,
		OwnUID:              &uid,
		OwnInferenceNodeID:  ownInferenceNodeID,
		ContainerOwners:     options.containerOwners,
	})
}

// owner is the container this node created, carrying the labels it was
// created with.
func owner(overrides func(*containerOwnership)) *containerOwnership {
	name := "cool_williams"
	state := "running"
	nodeID := ourNodeID
	serviceID := testInferenceSVC
	replicaID := testReplicaID
	base := &containerOwnership{
		ContainerID:               testContainerID,
		ContainerName:             &name,
		State:                     &state,
		OwningInferenceNodeID:     &nodeID,
		InferenceServiceID:        &serviceID,
		InferenceServiceReplicaID: &replicaID,
	}
	if overrides != nil {
		overrides(base)
	}
	return base
}

func TestAttributeAContainerLabelledForThisNodeIsOursEvenAfterLocalStateLostIt(t *testing.T) {
	// The defect that started this feature: a node restarted against a fresh
	// database knows nothing about containers it absolutely did create.
	// Labels are the evidence that survives, and a tool that consulted only
	// local state called this node's own running replica "somebody else's
	// process" — and offered it as killable under that description.
	procRoot := procRootFixture(t)
	writeProcess(t, procRoot, 4124, 0, 1, defaultCommand, testContainerID, false)

	inspection := attribute(t, procRoot, []int{4124}, attributeCase{
		containerOwners: map[string]*containerOwnership{testContainerID: owner(nil)},
	})

	process := inspection.Processes[0]
	if process.Ownership != ownershipUntrackedByThisNode {
		t.Fatalf("ownership = %q, want untracked_by_this_node", process.Ownership)
	}
	if process.TerminationBlocker != nil {
		t.Fatalf("termination blocker = %q, want none", *process.TerminationBlocker)
	}
	if !strings.Contains(process.OwnershipEvidence, ourNodeID) {
		t.Fatalf("ownership evidence %q does not name this node", process.OwnershipEvidence)
	}
	if !strings.Contains(process.OwnershipEvidence, testReplicaID) {
		t.Fatalf("ownership evidence %q does not name the replica", process.OwnershipEvidence)
	}
	if process.ContainerName == nil || *process.ContainerName != "cool_williams" {
		t.Fatalf("container name = %v, want cool_williams", process.ContainerName)
	}
	if process.InferenceServiceReplicaID == nil || *process.InferenceServiceReplicaID != testReplicaID {
		t.Fatalf("inference service replica id = %v, want %s", process.InferenceServiceReplicaID, testReplicaID)
	}
}

func TestAttributeAContainerLocalStateRecordsIsOursAndIsNotStoppedWithoutForce(t *testing.T) {
	// Distinguishing an orphan from a supervised replica is the whole point.
	// The remedy for a supervised replica is undeploy, which is also the only
	// one that keeps the control plane and the gateway route in agreement
	// with the node.
	procRoot := procRootFixture(t)
	writeProcess(t, procRoot, 4124, 0, 1, defaultCommand, testContainerID, false)

	inspection := attribute(t, procRoot, []int{4124}, attributeCase{
		trackedContainerIDs: map[string]bool{testContainerID: true},
		containerOwners:     map[string]*containerOwnership{testContainerID: owner(nil)},
	})

	process := inspection.Processes[0]
	if process.Ownership != ownershipManagedByThisNode {
		t.Fatalf("ownership = %q, want managed_by_this_node", process.Ownership)
	}
	if process.TerminationBlocker == nil || !strings.Contains(strings.ToLower(*process.TerminationBlocker), "undeploy") {
		t.Fatalf("termination blocker = %v, want the undeploy remedy", process.TerminationBlocker)
	}
	if !process.ForceOverridable {
		t.Fatalf("force overridable = false, want true")
	}
}

func TestAttributeTheDeviceReportedPIDIsAttributedByContainerLabelBeforeUID(t *testing.T) {
	// A uid match is weaker evidence than a label, so it must not win. This
	// is the multi-node case: two nodes sharing one GPU both run as root.
	procRoot := procRootFixture(t)
	writeProcess(t, procRoot, 4124, ownUID, 1, defaultCommand, testContainerID, false)

	inspection := attribute(t, procRoot, []int{4124}, attributeCase{
		containerOwners: map[string]*containerOwnership{testContainerID: owner(func(o *containerOwnership) {
			nodeID := otherNodeID
			o.OwningInferenceNodeID = &nodeID
		})},
	})

	process := inspection.Processes[0]
	if process.Ownership != ownershipOtherNode {
		t.Fatalf("ownership = %q, want other_node", process.Ownership)
	}
	if process.TerminationBlocker == nil || !strings.Contains(*process.TerminationBlocker, otherNodeID) {
		t.Fatalf("termination blocker = %v, want it to name the other node", process.TerminationBlocker)
	}
	// The operator's other possibility is a re-created identity, and the text
	// says so: that is what an orphan from an earlier lifecycle manager looks
	// like here.
	if !strings.Contains(*process.TerminationBlocker, "INFERENCE_NODE_ID") {
		t.Fatalf("termination blocker %q does not mention INFERENCE_NODE_ID", *process.TerminationBlocker)
	}
}

// TestAttributeWithUnassignedIdentityALabelledContainerIsBlockedNotReclassified
// pins the defect this change fixes: with the node's identity unassigned
// and the standard shared service account, another node's labelled
// container once fell through to the uid branch — evidence that claimed
// "no container label accounts for it" when a label plainly exists, and a
// stoppable-without-force classification for what may be another node's
// replica. The unassigned identity is the blocker now, and it names the
// assignment step.
func TestAttributeWithUnassignedIdentityALabelledContainerIsBlockedNotReclassified(t *testing.T) {
	procRoot := procRootFixture(t)
	writeProcess(t, procRoot, 4124, ownUID, 1, defaultCommand, testContainerID, false)

	inspection := attribute(t, procRoot, []int{4124}, attributeCase{
		identityUnassigned: true,
		containerOwners: map[string]*containerOwnership{testContainerID: owner(func(o *containerOwnership) {
			nodeID := otherNodeID
			o.OwningInferenceNodeID = &nodeID
		})},
	})

	process := inspection.Processes[0]
	if process.TerminationBlocker == nil {
		t.Fatal("the labelled container under an unassigned identity carries no blocker; it once fell to the uid branch and was classified stoppable without force")
	}
	// The blocker names the missing identity and the assignment step, not
	// a privilege refusal or a phantom absence of labels.
	if !strings.Contains(*process.TerminationBlocker, "identity is not assigned") ||
		!strings.Contains(*process.TerminationBlocker, "INFERENCE_NODE_ID") {
		t.Fatalf("termination blocker = %q, want it to name the unassigned identity and the assignment step", *process.TerminationBlocker)
	}
	// The evidence tells the truth about the label: it exists, and this
	// node cannot say whose work it is.
	if !strings.Contains(process.OwnershipEvidence, "is labelled as belonging to inference node") ||
		!strings.Contains(process.OwnershipEvidence, "identity is not assigned") {
		t.Fatalf("ownership evidence = %q, want the label named and the unassigned identity stated", process.OwnershipEvidence)
	}
	if strings.Contains(process.OwnershipEvidence, "nor any container label accounts for it") {
		t.Fatalf("ownership evidence = %q claims no label accounts for the process; a label exists and must be named", process.OwnershipEvidence)
	}
	// An operator who knows the container is an orphan can still override.
	if !process.ForceOverridable {
		t.Fatal("force overridable = false, want true (the override remains for a known orphan)")
	}
}

func TestAttributeAProcessOwnedByAnotherUserNamesThePrivilegeThatRefusesIt(t *testing.T) {
	// Not every occupant came from this node, and "permission denied" is only
	// actionable once it says whose permission and against what.
	procRoot := procRootFixture(t)
	writeProcess(t, procRoot, 4124, 0, 1, defaultCommand, "", false)

	inspection := attribute(t, procRoot, []int{4124}, attributeCase{})

	process := inspection.Processes[0]
	if process.Ownership != ownershipOtherUser {
		t.Fatalf("ownership = %q, want other_user", process.Ownership)
	}
	if process.EffectiveUID == nil || *process.EffectiveUID != 0 {
		t.Fatalf("effective uid = %v, want 0", process.EffectiveUID)
	}
	if process.TerminationBlocker == nil ||
		!strings.Contains(*process.TerminationBlocker, "uid 0") ||
		!strings.Contains(*process.TerminationBlocker, fmt.Sprintf("uid %d", ownUID)) {
		t.Fatalf("termination blocker = %v, want both uids", process.TerminationBlocker)
	}
	if !strings.Contains(process.OwnershipEvidence, "/proc attributes it to no container") {
		t.Fatalf("ownership evidence %q does not say no container", process.OwnershipEvidence)
	}
}

func TestAttributeAProcessInAContainerTheRuntimeDoesNotKnowSaysSo(t *testing.T) {
	// The process outlived its container. That is a different fact from "it
	// is not in a container", and it changes what the operator goes looking
	// for.
	procRoot := procRootFixture(t)
	writeProcess(t, procRoot, 4124, ownUID, 1, defaultCommand, testContainerID, false)

	inspection := attribute(t, procRoot, []int{4124}, attributeCase{})

	process := inspection.Processes[0]
	if process.Ownership != ownershipUntrackedByThisNode {
		t.Fatalf("ownership = %q, want untracked_by_this_node", process.Ownership)
	}
	if !strings.Contains(process.OwnershipEvidence, "outlived its container") {
		t.Fatalf("ownership evidence %q does not say the process outlived its container", process.OwnershipEvidence)
	}
}

func TestAttributeAPIDThatProcDoesNotKnowIsNeverOfferedAsKillable(t *testing.T) {
	// NotVisible is not "not running". The PID may already belong to an
	// unrelated process, and --force cannot make that safe, so
	// ForceOverridable is false.
	procRoot := procRootFixture(t)

	inspection := attribute(t, procRoot, []int{9999}, attributeCase{})

	process := inspection.Processes[0]
	if process.Ownership != ownershipNotVisible {
		t.Fatalf("ownership = %q, want not_visible", process.Ownership)
	}
	if process.ForceOverridable {
		t.Fatalf("force overridable = true, want false")
	}
	if process.TerminationBlocker == nil || !strings.Contains(*process.TerminationBlocker, "recycled") {
		t.Fatalf("termination blocker = %v, want the recycled-PID reason", process.TerminationBlocker)
	}
}

func TestAttributeAKernelThreadIsNotAProcessAnyoneStarted(t *testing.T) {
	procRoot := procRootFixture(t)
	writeProcess(t, procRoot, 4124, 0, 1, defaultCommand, "", true)

	inspection := attribute(t, procRoot, []int{4124}, attributeCase{})

	process := inspection.Processes[0]
	if !strings.Contains(process.OwnershipEvidence, "kernel thread") {
		t.Fatalf("ownership evidence %q does not say kernel thread", process.OwnershipEvidence)
	}
	if process.ForceOverridable {
		t.Fatalf("force overridable = true, want false")
	}
}

func TestAttributeThisLifecycleManagerRecognisesItself(t *testing.T) {
	// It may hold a context on the device — NVML will list it. Stopping it
	// would take the node down while it supervises every replica, and no flag
	// is allowed to permit that.
	procRoot := procRootFixture(t)

	inspection := attribute(t, procRoot, []int{ownPID}, attributeCase{})

	process := inspection.Processes[0]
	if process.Ownership != ownershipManagedByThisNode {
		t.Fatalf("ownership = %q, want managed_by_this_node", process.Ownership)
	}
	if process.TerminationBlocker == nil || !strings.Contains(*process.TerminationBlocker, "systemd") {
		t.Fatalf("termination blocker = %v, want the systemd remedy", process.TerminationBlocker)
	}
	if process.ForceOverridable {
		t.Fatalf("force overridable = true, want false")
	}
}

func TestAttributeAChildOfThisProcessIsALiveReplicaAndNotAnOrphan(t *testing.T) {
	procRoot := procRootFixture(t)
	writeProcess(t, procRoot, 4124, ownUID, ownPID, defaultCommand, "", false)

	inspection := attribute(t, procRoot, []int{4124}, attributeCase{})

	process := inspection.Processes[0]
	if process.Ownership != ownershipManagedByThisNode {
		t.Fatalf("ownership = %q, want managed_by_this_node", process.Ownership)
	}
	if !strings.Contains(process.OwnershipEvidence, "was started by this node's own service process") {
		t.Fatalf("ownership evidence %q does not name the node's own service process as the starter", process.OwnershipEvidence)
	}
	if process.TerminationBlocker == nil || !strings.Contains(strings.ToLower(*process.TerminationBlocker), "undeploy") {
		t.Fatalf("termination blocker = %v, want the undeploy remedy", process.TerminationBlocker)
	}
}

func TestAttributeTheStartTimeAndDeviceMemoryReachTheOperator(t *testing.T) {
	// Age is how an orphan is recognised at all — a two-day-old engine on a
	// node that started an hour ago needs no further diagnosis.
	procRoot := procRootFixture(t)
	writeProcess(t, procRoot, 4124, ownUID, 1, defaultCommand, "", false)

	process := attribute(t, procRoot, []int{4124}, attributeCase{}).Processes[0]

	if process.StartedAt == nil {
		t.Fatalf("started at is nil, want the fabricated start time")
	}
	if process.StartedAt.Unix() <= testBootSeconds {
		t.Fatalf("started at %v is not after boot %d", process.StartedAt, testBootSeconds)
	}
	if !strings.Contains(process.OwnershipEvidence, "MiB of device memory") {
		t.Fatalf("ownership evidence %q does not carry the device memory", process.OwnershipEvidence)
	}
}

func TestAttributeBothContainerIDFormsAreRecognised(t *testing.T) {
	// cgroup v1 puts the id after "docker/"; cgroup v2 puts it in
	// "docker-<id>.scope". Reading only one of them silently reports a
	// containerised engine as a bare process.
	procRoot := procRootFixture(t)
	writeProcess(t, procRoot, 4124, ownUID, 1, defaultCommand, "", false)
	writeProcFile(t, filepath.Join(procRoot, "4124", "cgroup"),
		fmt.Sprintf("1:name=systemd:/docker/%s\n", testContainerID))

	inspection := attribute(t, procRoot, []int{4124}, attributeCase{})

	if inspection.Processes[0].ContainerID == nil || *inspection.Processes[0].ContainerID != testContainerID {
		t.Fatalf("container id = %v, want the cgroup-v1 form parsed", inspection.Processes[0].ContainerID)
	}
}

func TestAttributeAContainerTheRuntimeNeverAnsweredForIsNotReportedAsUncontainerised(t *testing.T) {
	// "Nobody was asked" and "the container belongs to nobody" look identical
	// in an output that has an ownership column and nothing else, and only
	// one of them means it is safe to kill. With no lookup supplied at all,
	// the process is still named by container.
	procRoot := procRootFixture(t)
	writeProcess(t, procRoot, 4124, ownUID, 1, defaultCommand, testContainerID, false)

	inspection := attribute(t, procRoot, []int{4124}, attributeCase{})

	process := inspection.Processes[0]
	if process.ContainerID == nil || *process.ContainerID != testContainerID {
		t.Fatalf("container id = %v, want %s", process.ContainerID, testContainerID)
	}
	if !strings.Contains(process.OwnershipEvidence, "the container runtime does not recognise") {
		t.Fatalf("ownership evidence %q does not say the runtime did not recognise the container", process.OwnershipEvidence)
	}
}

// fakeProvider is a hardware provider for the scan-round tests: it probes
// available and answers the process inspection with a canned scan.
type fakeProvider struct {
	name string
	scan ComputeDeviceProcessScan
}

func (p *fakeProvider) ProviderName() string { return p.name }

func (p *fakeProvider) Probe(context.Context) hardware.ProviderDetection {
	return hardware.ProviderDetection{
		ProviderName:  p.name,
		Overall:       hardware.DetectionStatusFullyCapable,
		AccessBackend: "test",
	}
}

func (p *fakeProvider) Discover(context.Context, hardware.ProviderDetection) ([]domain.ComputeDeviceObservation, error) {
	return nil, nil
}

func (p *fakeProvider) Sample(context.Context, hardware.ProviderDetection) ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error) {
	return nil, nil, nil
}

func (p *fakeProvider) Close(context.Context) error { return nil }

func (p *fakeProvider) InspectDeviceProcesses(context.Context, hardware.ProviderDetection) (ComputeDeviceProcessScan, error) {
	return p.scan, nil
}

// blindProvider probes available but omits the process-inspection capability
// entirely, which is why the capability is a separate interface: the scan
// must say so instead of reporting silence as an empty list.
type blindProvider struct {
	name string
}

func (p *blindProvider) ProviderName() string { return p.name }

func (p *blindProvider) Probe(context.Context) hardware.ProviderDetection {
	return hardware.ProviderDetection{
		ProviderName:  p.name,
		Overall:       hardware.DetectionStatusFullyCapable,
		AccessBackend: "test",
	}
}

func (p *blindProvider) Discover(context.Context, hardware.ProviderDetection) ([]domain.ComputeDeviceObservation, error) {
	return nil, nil
}

func (p *blindProvider) Sample(context.Context, hardware.ProviderDetection) ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error) {
	return nil, nil, nil
}

func (p *blindProvider) Close(context.Context) error { return nil }

func TestScanAProviderThatCannotNameProcessesSaysSoInsteadOfReportingNone(t *testing.T) {
	// An empty list from a provider that never looked is the failure mode
	// this whole module is built to avoid.
	scan, err := scanDeviceProcesses(context.Background(), nil, []hardware.Provider{&blindProvider{name: "blind-provider"}})
	if err != nil {
		t.Fatalf("scanDeviceProcesses: %v", err)
	}
	if len(scan.Processes) != 0 {
		t.Fatalf("processes = %v, want none", scan.Processes)
	}
	if len(scan.SourceNotes) == 0 || !strings.Contains(scan.SourceNotes[0], "blind-provider cannot attribute processes") {
		t.Fatalf("source notes = %v, want the blind-provider note", scan.SourceNotes)
	}
}

func TestInspectTheContainerLookupFailureKeepsTheReasonItFailed(t *testing.T) {
	procRoot := procRootFixture(t)
	writeProcess(t, procRoot, 4124, ownUID, 1, defaultCommand, testContainerID, false)
	nodeID := ourNodeID

	inspection := inspectComputeDeviceProcesses(context.Background(), scanFor(4124), inspectionOptions{
		ProcRoot:           procRoot,
		OwnPID:             ownPID,
		OwnInferenceNodeID: &nodeID,
		ContainerOwner: func(context.Context, string) (*containerOwnership, error) {
			return nil, errors.New("docker daemon did not answer within 5s")
		},
	})

	found := false
	for _, note := range inspection.SourceNotes {
		if strings.Contains(note, "docker daemon did not answer within 5s") {
			found = true
		}
	}
	if !found {
		t.Fatalf("source notes = %v, want the lookup failure reason kept", inspection.SourceNotes)
	}
	if inspection.Processes[0].Ownership == ownershipManagedByThisNode {
		t.Fatalf("ownership = managed_by_this_node, want anything but that without the runtime's answer")
	}
}

func TestInspectNoContainerRuntimeProducesANoteOnlyWhenItMattered(t *testing.T) {
	// Noisy when it could have changed an answer, silent when nothing sat in
	// a container — a note that always fires is a note that gets ignored.
	procRoot := procRootFixture(t)
	writeProcess(t, procRoot, 4124, ownUID, 1, defaultCommand, "", false)

	inspection := inspectComputeDeviceProcesses(context.Background(), scanFor(4124), inspectionOptions{
		ProcRoot: procRoot,
		OwnPID:   ownPID,
	})

	if len(inspection.SourceNotes) != 0 {
		t.Fatalf("source notes = %v, want none: nothing sat in a container", inspection.SourceNotes)
	}
}
