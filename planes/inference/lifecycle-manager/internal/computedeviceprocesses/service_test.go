// The service level: what the service adds around the attribution and
// termination cores — the
// no-device-occupant refusal, choosing the row that permits a stop when one
// pid holds several GPUs, the evidence sources that say which state database
// and which container runtime the verdicts were read from, and the provider
// scan round's notes and errors.
package computedeviceprocesses

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
)

// fakeStateStore is the local-state seam for service-level tests.
type fakeStateStore struct {
	trackedIDs []string
	nodeID     string
	listErr    error
}

func (s *fakeStateStore) ListTrackedInferenceServiceContainerIDs(context.Context) ([]string, error) {
	return s.trackedIDs, s.listErr
}

func (s *fakeStateStore) LoadInferenceNodeID(context.Context) (string, error) {
	return s.nodeID, nil
}

// unavailableProvider probes as unavailable, the way a provider does on a
// machine without its hardware.
type unavailableProvider struct {
	name string
}

func (p *unavailableProvider) ProviderName() string { return p.name }

func (p *unavailableProvider) Probe(context.Context) hardware.ProviderDetection {
	return hardware.ProviderDetection{ProviderName: p.name, Overall: hardware.DetectionStatusNotPresent}
}

func (p *unavailableProvider) Discover(context.Context, hardware.ProviderDetection) ([]domain.ComputeDeviceObservation, error) {
	return nil, nil
}

func (p *unavailableProvider) Sample(context.Context, hardware.ProviderDetection) ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error) {
	return nil, nil, nil
}

func (p *unavailableProvider) Close(context.Context) error { return nil }

// failingInspector probes available but fails its process inspection.
type failingInspector struct {
	fakeProvider
	err error
}

func (p *failingInspector) InspectDeviceProcesses(context.Context, hardware.ProviderDetection) (ComputeDeviceProcessScan, error) {
	return ComputeDeviceProcessScan{}, p.err
}

func serviceDeps(procRoot string, providers ...hardware.Provider) ServiceDependencies {
	// The service account's uid is pinned to the one the /proc fixtures
	// write: ownership is a fixture fact, not whatever machine the suite
	// happens to run on (the CI runner's account is not uid 1000, and a
	// fixture process written as uid 1000 must not become a cross-owner
	// refusal there).
	serviceAccountUID := ownUID
	return ServiceDependencies{
		Settings: Settings{
			InferenceNodeDatabasePath: "/var/lib/onprem-ai/inference-node.sqlite",
			Getenv:                    func(string) string { return "" },
			OwnUID:                    &serviceAccountUID,
		},
		State:     &fakeStateStore{nodeID: ourNodeID},
		Providers: func() []hardware.Provider { return providers },
		ProcRoot:  procRoot,
	}
}

func TestServiceTerminateRefusesAPidNoDeviceReports(t *testing.T) {
	// This command stops GPU holders; kill(1) already exists and does not
	// need a second one, and the refusal says exactly that with the
	// operator's next step in it.
	procRoot := procRootFixture(t)
	provider := &fakeProvider{name: "test-inspector", scan: scanFor(4124)}
	service := newComputeDeviceProcessService(serviceDeps(procRoot, provider))
	if err := service.Open(); err != nil {
		t.Fatalf("Open: %v", err)
	}

	report, err := service.Terminate(context.Background(), terminationRequest{ProcessID: 999})
	if err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if report.Result.Outcome != outcomeRefused {
		t.Fatalf("outcome = %q, want refused", report.Result.Outcome)
	}
	if report.Result.Mechanism != mechanismNone {
		t.Fatalf("mechanism = %q, want none", report.Result.Mechanism)
	}
	want := fmt.Sprintf(notADeviceOccupant, 999)
	if report.Result.Message != want {
		t.Fatalf("message = %q, want the verbatim refusal %q", report.Result.Message, want)
	}
	if report.DeviceAfter != nil {
		t.Fatalf("device after = %v, want none: nothing was attempted", report.DeviceAfter)
	}
}

func TestServiceTerminateReObservesTheTargetDeviceAfterAStop(t *testing.T) {
	// The second observation is scoped to the GPU that was acted on, and it
	// is part of the answer rather than a follow-up request: after a stop,
	// the operator's question is whether the GPU is free.
	procRoot := procRootFixture(t)
	writeProcess(t, procRoot, 4124, ownUID, 1, defaultCommand, "", false)
	provider := &fakeProvider{name: "test-inspector", scan: scanFor(4124)}
	service := newComputeDeviceProcessService(serviceDeps(procRoot, provider))
	if err := service.Open(); err != nil {
		t.Fatalf("Open: %v", err)
	}
	withFakedSignalProcess(t, func(int, syscall.Signal) error { return syscall.ESRCH })

	report, err := service.Terminate(context.Background(), terminationRequest{ProcessID: 4124})
	if err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if report.Result.Outcome != outcomeAlreadyGone {
		t.Fatalf("outcome = %q, want already_gone (%s)", report.Result.Outcome, report.Result.Message)
	}
	if report.DeviceAfter == nil {
		t.Fatalf("device after is nil, want the re-observed GPU")
	}
	for _, process := range report.DeviceAfter.Processes {
		if process.ComputeDeviceID != testComputeDevice {
			t.Fatalf("device after holds device %q, want only %s", process.ComputeDeviceID, testComputeDevice)
		}
	}
}

func TestChooseTerminationTargetPrefersTheRowThatPermitsTheStop(t *testing.T) {
	// A pid holding several GPUs produces one row per device, and those rows
	// can disagree — the permissive row describes the same process honestly,
	// and the blocking rows are still reported rather than dropped.
	blocked := "the kernel refuses to signal it across owners"
	permitted := computeDeviceProcess{ComputeDeviceID: "GPU-a", ProcessID: 4124, TerminationBlocker: nil}
	objecting := computeDeviceProcess{ComputeDeviceID: "GPU-b", ProcessID: 4124, TerminationBlocker: &blocked}

	if got := chooseTerminationTarget([]computeDeviceProcess{objecting, permitted}); got.ComputeDeviceID != "GPU-a" {
		t.Fatalf("chosen device = %q, want the permissive row GPU-a", got.ComputeDeviceID)
	}
	if got := chooseTerminationTarget([]computeDeviceProcess{objecting}); got.ComputeDeviceID != "GPU-b" {
		t.Fatalf("chosen device = %q, want the first row when none permits", got.ComputeDeviceID)
	}
}

func TestServiceEvidenceSourcesNameEveryAccountConsulted(t *testing.T) {
	// Both socket outcomes are pinned exactly, decided by the service's own
	// state rather than the machine's Docker installation, so the test never
	// depends on whether this host happens to have a Docker socket.
	deps := serviceDeps(procRootFixture(t), &fakeProvider{name: "test-inspector"})
	deps.State = &fakeStateStore{trackedIDs: []string{testContainerID}, nodeID: ourNodeID}

	withoutRuntime := newComputeDeviceProcessService(deps)
	withoutRuntime.dockerSocketPath = ""
	withoutRuntime.dockerClient = nil
	got := withoutRuntime.evidenceSources(ourNodeID, 1)
	want := []string{
		"state database /var/lib/onprem-ai/inference-node.sqlite (1 tracked container record(s))",
		"container runtime: no Docker socket found, so no container was checked against its labels",
		fmt.Sprintf("inference node id %s", ourNodeID),
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("evidence sources without a runtime = %v, want %v", got, want)
	}

	withRuntime := newComputeDeviceProcessService(deps)
	withRuntime.dockerSocketPath = "/var/run/docker.sock"
	got = withRuntime.evidenceSources(ourNodeID, 0)
	if got[1] != "container runtime /var/run/docker.sock" {
		t.Fatalf("evidence source with a runtime = %q, want the socket named", got[1])
	}
	if got[0] != "state database /var/lib/onprem-ai/inference-node.sqlite (0 tracked container record(s))" {
		t.Fatalf("evidence source = %q, want the tracked count", got[0])
	}

	unassigned := newComputeDeviceProcessService(deps)
	unassigned.dockerSocketPath = ""
	got = unassigned.evidenceSources("", 0)
	if got[2] != "inference node id: not assigned yet, so container labels could not be matched to this node" {
		t.Fatalf("evidence source without an identity = %q, want the not-assigned note", got[2])
	}
}

func TestServiceEvidenceSourcesNameTheContainerRuntimeWhenThereIsOne(t *testing.T) {
	procRoot := procRootFixture(t)
	provider := &fakeProvider{name: "test-inspector", scan: scanFor(4124)}
	deps := serviceDeps(procRoot, provider)
	// A fabricated socket file, so the test never depends on this machine's
	// Docker state; the service only dials lazily.
	socketPath := filepath.Join(t.TempDir(), "docker.sock")
	if err := os.WriteFile(socketPath, []byte{}, 0o644); err != nil {
		t.Fatalf("could not fabricate a Docker socket path: %v", err)
	}
	deps.Settings.Getenv = func(name string) string {
		if name == "DOCKER_API_SOCKET_PATH" {
			return socketPath
		}
		return ""
	}
	service := newComputeDeviceProcessService(deps)
	if err := service.Open(); err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Nothing actionable remains: this service's Close only releases the
	// lazily-dialed container client and always returns nil.
	defer func() { _ = service.Close() }()
	inspection, err := service.Inspect(context.Background(), "")
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	found := false
	for _, source := range inspection.EvidenceSources {
		if source == fmt.Sprintf("container runtime %s", socketPath) {
			found = true
		}
	}
	if !found {
		t.Fatalf("evidence sources = %v, want the container runtime named", inspection.EvidenceSources)
	}
}

func TestServiceInspectPropagatesTheStateErrors(t *testing.T) {
	procRoot := procRootFixture(t)
	provider := &fakeProvider{name: "test-inspector", scan: scanFor(4124)}
	deps := serviceDeps(procRoot, provider)
	deps.State = &fakeStateStore{listErr: errors.New("the database is locked")}
	service := newComputeDeviceProcessService(deps)

	_, err := service.Inspect(context.Background(), "")
	if err == nil || !strings.Contains(err.Error(), "the database is locked") {
		t.Fatalf("Inspect error = %v, want the state read's complete reason", err)
	}
}

func TestServiceInspectFiltersToTheRequestedDevice(t *testing.T) {
	procRoot := procRootFixture(t)
	writeProcess(t, procRoot, 4124, ownUID, 1, defaultCommand, "", false)
	memory := uint64(1 << 30)
	scan := ComputeDeviceProcessScan{Processes: []ComputeDeviceProcessObservation{
		{ComputeDeviceID: "GPU-a", Attribution: AttributionCompute, ProcessID: 4124, UsedDeviceMemoryBytes: &memory},
		{ComputeDeviceID: "GPU-b", Attribution: AttributionCompute, ProcessID: 4125, UsedDeviceMemoryBytes: &memory},
	}}
	provider := &fakeProvider{name: "test-inspector", scan: scan}
	service := newComputeDeviceProcessService(serviceDeps(procRoot, provider))
	if err := service.Open(); err != nil {
		t.Fatalf("Open: %v", err)
	}

	inspection, err := service.Inspect(context.Background(), "GPU-b")
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if len(inspection.Processes) != 1 || inspection.Processes[0].ComputeDeviceID != "GPU-b" {
		t.Fatalf("processes = %v, want only GPU-b's row", inspection.Processes)
	}
}

func TestScanDeviceProcessesErrorsWhenNoProviderIsAvailable(t *testing.T) {
	// An inspection with no available provider is an error, not an empty
	// list: the empty answer would mean nothing, and the operator would be
	// deciding "nobody holds this GPU" from silence.
	_, err := scanDeviceProcesses(context.Background(), nil, []hardware.Provider{
		&unavailableProvider{name: "nvidia"},
	})
	if err == nil || !strings.Contains(err.Error(), "GPUs are not usable right now") {
		t.Fatalf("scanDeviceProcesses error = %v, want the no-provider refusal in operator words", err)
	}
}

func TestScanDeviceProcessesNotesAProviderWhoseInspectionFailed(t *testing.T) {
	scan, err := scanDeviceProcesses(context.Background(), nil, []hardware.Provider{
		&failingInspector{
			fakeProvider: fakeProvider{name: "test-inspector"},
			err:          errors.New("NVML could not be initialized twice"),
		},
	})
	if err != nil {
		t.Fatalf("scanDeviceProcesses: %v", err)
	}
	if len(scan.SourceNotes) != 1 || !strings.Contains(scan.SourceNotes[0], "test-inspector process inspection failed: NVML could not be initialized twice") {
		t.Fatalf("source notes = %v, want the inspection failure note", scan.SourceNotes)
	}
	if len(scan.Processes) != 0 {
		t.Fatalf("processes = %v, want none from a failed inspection", scan.Processes)
	}
}
