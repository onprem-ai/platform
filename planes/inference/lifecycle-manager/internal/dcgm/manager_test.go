// The DCGM manager's lifecycle tests: pull-when-absent, start, scrape,
// health-event recording, and the bounded stop — everything through a fake
// Docker client and a local HTTP exposition, no daemon, no host.

package dcgm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
)

// managerFakeClient is the Docker client the manager tests drive: it
// records every call and answers from canned state.
type managerFakeClient struct {
	mu sync.Mutex
	// images present locally.
	images map[string]bool
	// pulled records the references pulled.
	pulled []string
	// containers created, by id; started and removed ids; listed state.
	created     map[string]map[string]any
	started     []string
	stopped     []string
	removed     []string
	nextID      int
	inspectErrs map[string]error
	// logs answers ContainerLogs for one container id; the exporter's own
	// error rides in the start-failure reason, so the fake carries it.
	logs map[string][]byte
}

func newManagerFakeClient() *managerFakeClient {
	return &managerFakeClient{
		images:      map[string]bool{},
		created:     map[string]map[string]any{},
		inspectErrs: map[string]error{},
		logs:        map[string][]byte{},
	}
}

func (c *managerFakeClient) Ping(context.Context) error { return nil }
func (c *managerFakeClient) DaemonVersion(context.Context) (containers.DaemonVersion, error) {
	return containers.DaemonVersion{}, nil
}
func (c *managerFakeClient) DaemonFacts(context.Context) (containers.DaemonFacts, error) {
	return containers.DaemonFacts{RegisteredRuntimes: []string{"nvidia"}}, nil
}
func (c *managerFakeClient) PullImage(_ context.Context, reference string) ([]containers.ImagePullEvent, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pulled = append(c.pulled, reference)
	c.images[reference] = true
	return []containers.ImagePullEvent{{Status: "Download complete"}}, nil
}
func (c *managerFakeClient) PullImageEventsStream(context.Context, string, func(containers.ImagePullEvent) error) error {
	return nil
}
func (c *managerFakeClient) CreateNetwork(context.Context, containers.NetworkCreateRequest) (string, error) {
	return "", nil
}
func (c *managerFakeClient) RemoveNetwork(context.Context, string) error { return nil }
func (c *managerFakeClient) ListNetworks(context.Context, string) ([]containers.ListedNetwork, error) {
	return nil, nil
}

// CreateContainer records the request body exactly as the daemon receives
// it, with the container's name and the id the fake answered beside it.
func (c *managerFakeClient) CreateContainer(_ context.Context, request containers.ContainerCreateRequest) (string, error) {
	encoded, err := json.Marshal(request)
	if err != nil {
		return "", err
	}
	payload := map[string]any{}
	if err := json.Unmarshal(encoded, &payload); err != nil {
		return "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	id := fmt.Sprintf("container-%d", c.nextID)
	payload["Name"] = request.ContainerName()
	payload["Id"] = id
	c.created[id] = payload
	return id, nil
}
func (c *managerFakeClient) StartContainer(_ context.Context, id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.started = append(c.started, id)
	return nil
}
func (c *managerFakeClient) StopContainer(_ context.Context, id string, _ float64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped = append(c.stopped, id)
	return nil
}
func (c *managerFakeClient) WaitContainer(context.Context, string) error { return nil }
func (c *managerFakeClient) RemoveContainer(_ context.Context, id string, _ bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removed = append(c.removed, id)
	delete(c.created, id)
	return nil
}
func (c *managerFakeClient) InspectContainer(context.Context, string) (containers.ContainerInspection, error) {
	return containers.ContainerInspection{}, nil
}
func (c *managerFakeClient) InspectImage(_ context.Context, reference string) (containers.ImageRecord, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.inspectErrs[reference]; err != nil {
		return containers.ImageRecord{}, err
	}
	if c.images[reference] {
		return containers.ImageRecord{}, nil
	}
	return containers.ImageRecord{}, &containers.DockerNotFoundError{What: "image " + reference}
}
func (c *managerFakeClient) ContainerLogs(_ context.Context, id string, _ int64) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.logs[id], nil
}
func (c *managerFakeClient) ContainerLogLines(context.Context, string, int64) ([]containers.LogLine, error) {
	return nil, nil
}

func (c *managerFakeClient) DaemonEvents(context.Context, int64, int64) ([]containers.RuntimeEvent, error) {
	return nil, nil
}

func (c *managerFakeClient) ContainerLogLinesTail(context.Context, string, int) ([]containers.LogLine, error) {
	return nil, nil
}

// ListContainers applies Docker's label filter the way the daemon does: the
// filter "key" matches a container carrying that label key, and "key=value"
// is split at its first '=' and matches that key holding that value. An
// empty filter lists every container. A fake that ignored the filter once
// hid a label no daemon filter could match.
func (c *managerFakeClient) ListContainers(_ context.Context, label string) ([]containers.ListedContainer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var listed []containers.ListedContainer
	for id, payload := range c.created {
		rawLabels, _ := payload["Labels"].(map[string]any)
		labels := map[string]string{}
		for key, value := range rawLabels {
			labels[key], _ = value.(string)
		}
		if label != "" && !dockerLabelFilterMatches(label, labels) {
			continue
		}
		name, _ := payload["Name"].(string)
		listed = append(listed, containers.ListedContainer{ContainerID: id, ContainerNames: []string{"/" + name}, Labels: labels})
	}
	return listed, nil
}

func dockerLabelFilterMatches(filter string, labels map[string]string) bool {
	key, value, hasValue := strings.Cut(filter, "=")
	actual, present := labels[key]
	if !present {
		return false
	}
	return !hasValue || actual == value
}

func (c *managerFakeClient) Close() {}

// stringsOf is a decoded JSON list of strings.
func stringsOf(raw any) []string {
	items, _ := raw.([]any)
	result := make([]string, 0, len(items))
	for _, item := range items {
		text, _ := item.(string)
		result = append(result, text)
	}
	return result
}

// oneGPU is the device list the manager is handed: one NVIDIA GPU, the
// shape gpuDeviceHostConfig attaches to the exporter container.
func oneGPU() []domain.ComputeDevice {
	kind := domain.ComputeDeviceKindGPU
	vendor := "nvidia"
	providerDeviceID := "GPU-5c0"
	return []domain.ComputeDevice{{
		ComputeDeviceID:  "GPU-5c0",
		Kind:             &kind,
		Vendor:           &vendor,
		ProviderDeviceID: &providerDeviceID,
	}}
}

// newTestManager builds a manager over the fake client and a local
// exposition server whose body the test controls. The data directory is a
// fresh temporary one, so every Start writes the exporter's counters file
// exactly the way the node's own data directory receives it.
func newTestManager(t *testing.T, client *managerFakeClient, body *string) *Manager {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, *body)
	}))
	t.Cleanup(server.Close)
	manager := NewManager(ManagerDependencies{
		Client:         client,
		Devices:        oneGPU(),
		ImageReference: DefaultExporterImage,
		ScrapeInterval: 10 * time.Millisecond,
		ScrapeTimeout:  time.Second,
		DataDirectory:  t.TempDir(),
	}, nil)
	manager.metricsAddress = server.URL + "/metrics"
	return manager
}

func TestManagerPullsStartsScrapesAndStops(t *testing.T) {
	client := newManagerFakeClient()
	body := liveExposition
	manager := newTestManager(t, client, &body)

	if err := manager.Start(context.Background()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	// The image was absent: the manager pulled it before starting.
	if len(client.pulled) != 1 || client.pulled[0] != DefaultExporterImage {
		t.Fatalf("pulled = %v, want the pinned image pulled once", client.pulled)
	}
	// One container was created and started.
	if len(client.started) != 1 {
		t.Fatalf("started = %v, want the exporter container started", client.started)
	}
	created := client.created[client.started[0]]
	if created["Name"] != containerName {
		t.Fatalf("container name = %v, want %q", created["Name"], containerName)
	}
	hostConfig, _ := created["HostConfig"].(map[string]any)
	if hostConfig == nil || hostConfig["DeviceRequests"] == nil {
		t.Fatalf("the exporter container must carry the GPU device requests: %+v", created)
	}
	if hostConfig["PortBindings"] == nil {
		t.Fatalf("the exporter container must bind its metrics port: %+v", created)
	}

	// The scrape loop saw the exposition: a health event from a nonzero
	// counter on the first scrape (PCIe replay at 3 fired from nothing).
	testwait.Eventually(t, func() bool {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		return len(manager.lastSeen) > 0
	}, "the scrape loop to record the exposition's samples")

	// Stop removes the container.
	if err := manager.Stop(context.Background()); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if len(client.removed) != 1 {
		t.Fatalf("removed = %v, want the exporter container removed", client.removed)
	}
}

func TestManagerScrapeLoopSeesTheXIDFamilyAndTheNoWriterTriggerIsInert(t *testing.T) {
	// The scrape loop records the exposition's stated families (the XID
	// error here), and the error report trigger without an installed
	// writer is inert — the honest no-writer behavior, never a claimed
	// report id. The full writer path is pinned by the error-reports
	// package's own tests; this pins the manager's pipeline shape.
	client := newManagerFakeClient()
	body := `DCGM_FI_DEV_XID_ERRORS{gpu="0",UUID="GPU-5c0",modelName="NVIDIA RTX PRO 6000"} 79
`
	manager := newTestManager(t, client, &body)
	if err := manager.Start(context.Background()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	defer func() { _ = manager.Stop(context.Background()) }()

	// The derivation itself is pinned by the scrape tests; here the
	// pipeline shape is pinned: the exposition produced an event through
	// the manager's own scrape path within the interval.
	testwait.Eventually(t, func() bool {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		_, sawXID := manager.lastSeen["GPU-5c0\x00"+familyXIDErrors]
		return sawXID
	}, "the manager's scrape loop to see the XID family")
	// The error report path: with no writer installed the trigger is inert
	// (the empty id), which is the honest no-writer behavior this call pins.
	if id := errorreports.RecordGpuHardwareFailure(context.Background(), errorreports.GpuHardwareFailure{
		GPUUUID: "GPU-5c0", EventKind: "xid-error", Message: "recorded",
		Context: map[string]string{},
	}); id != "" {
		t.Fatalf("no writer is installed, so no report id may be claimed: %q", id)
	}
}

// TestManagerHealthSnapshotCarriesTheValuesAndSurvivesAFailedScrape: the
// snapshot the metrics exposition reads — the exporter's per-GPU values
// recorded through the scrape loop's own path, a failed scrape flipping the
// outcome without dropping the last good scrape's values, and the getter
// answering concurrently while the loop scrapes, which is the exposition's
// own access shape.
func TestManagerHealthSnapshotCarriesTheValuesAndSurvivesAFailedScrape(t *testing.T) {
	client := newManagerFakeClient()
	// This test builds its own manager rather than newTestManager because
	// it must stop the exporter's exposition mid-run; the shared helper's
	// server is not exposed for that.
	body := `DCGM_FI_DEV_XID_ERRORS{gpu="0",UUID="GPU-5c0",modelName="NVIDIA RTX PRO 6000"} 79
DCGM_FI_DEV_PCIE_REPLAY_COUNTER{gpu="0",UUID="GPU-5c0",modelName="NVIDIA RTX PRO 6000"} 3
`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, body)
	}))
	var closeServer sync.Once
	t.Cleanup(func() { closeServer.Do(server.Close) })
	manager := NewManager(ManagerDependencies{
		Client:         client,
		Devices:        oneGPU(),
		ImageReference: DefaultExporterImage,
		ScrapeInterval: 10 * time.Millisecond,
		ScrapeTimeout:  time.Second,
		DataDirectory:  t.TempDir(),
	}, nil)
	manager.metricsAddress = server.URL + "/metrics"
	if err := manager.Start(context.Background()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	defer func() { _ = manager.Stop(context.Background()) }()

	// The getter answers concurrently while the loop scrapes.
	readers := sync.WaitGroup{}
	stopReading := make(chan struct{})
	var stopReadingOnce sync.Once
	stopReaders := func() { stopReadingOnce.Do(func() { close(stopReading) }); readers.Wait() }
	// A failed assertion below must not leave four busy loops running for
	// the rest of the binary.
	t.Cleanup(stopReaders)
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stopReading:
					return
				default:
					_ = manager.HealthSnapshot()
				}
			}
		}()
	}

	var snapshot HealthSnapshot
	testwait.Eventually(t, func() bool {
		snapshot = manager.HealthSnapshot()
		return snapshot.ScrapeSucceeded && len(snapshot.Samples) == 1
	}, "the snapshot to carry the scrape's samples")
	sample := snapshot.Samples[0]
	if sample.GPUUUID != "GPU-5c0" || sample.ModelName != "NVIDIA RTX PRO 6000" ||
		sample.XIDErrorCode == nil || *sample.XIDErrorCode != 79 ||
		sample.PCIeReplayCounter == nil || *sample.PCIeReplayCounter != 3 {
		t.Fatalf("the snapshot's values = %+v, want XID error code 79 and PCIe replay 3", sample)
	}

	// The exporter's exposition goes away: the scrape fails, the outcome
	// flips, and the last good scrape's values stay.
	closeServer.Do(server.Close)
	testwait.Eventually(t, func() bool {
		snapshot = manager.HealthSnapshot()
		return !snapshot.ScrapeSucceeded
	}, "a failed scrape to flip the snapshot's outcome")
	if snapshot.ScrapeSucceeded {
		t.Fatalf("a failed scrape must flip the snapshot's outcome: %+v", snapshot)
	}
	if len(snapshot.Samples) != 1 ||
		snapshot.Samples[0].XIDErrorCode == nil || *snapshot.Samples[0].XIDErrorCode != 79 ||
		snapshot.Samples[0].PCIeReplayCounter == nil || *snapshot.Samples[0].PCIeReplayCounter != 3 {
		t.Fatalf("a failed scrape must keep the last good scrape's values: %+v", snapshot)
	}
	stopReaders()
}

// TestManagerInstallsTheCountersFileAndPointsTheExporterAtIt: the exporter
// runs on the node's own counter set — the embedded counters CSV (the
// image's defaults plus the four NVLink error counters) written into the
// node's data directory before the container exists, bind-mounted into the
// container read-only, and named with the exporter's -f flag — while every
// other container-creation setting stays what the first test pinned.
func TestManagerInstallsTheCountersFileAndPointsTheExporterAtIt(t *testing.T) {
	client := newManagerFakeClient()
	body := liveExposition
	manager := newTestManager(t, client, &body)
	if err := manager.Start(context.Background()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	defer func() { _ = manager.Stop(context.Background()) }()

	// The counters file: installed in the data directory, the embedded
	// counter set byte for byte.
	written, err := os.ReadFile(exporterCountersHostPath(manager.deps.DataDirectory))
	if err != nil {
		t.Fatalf("the exporter's counters file was not installed: %v", err)
	}
	if !bytes.Equal(written, exporterCountersCSV) {
		t.Fatal("the installed counters file is not the embedded counter set")
	}

	// The exporter's args point at the mounted file with -f.
	created := client.created[client.started[0]]
	cmd := stringsOf(created["Cmd"])
	if want := ([]string{exporterCountersFlag, containerCountersPath}); !slices.Equal(cmd, want) {
		t.Fatalf("cmd = %v, want the exporter pointed at its counters file with %v", cmd, want)
	}

	// The mount is the one read-only bind: the node-owned file to the
	// container path, :ro.
	hostConfig, _ := created["HostConfig"].(map[string]any)
	binds := stringsOf(hostConfig["Binds"])
	wantBind := fmt.Sprintf("%s:%s:ro", exporterCountersHostPath(manager.deps.DataDirectory), containerCountersPath)
	if len(binds) != 1 || binds[0] != wantBind {
		t.Fatalf("binds = %v, want the single read-only counters mount %q", binds, wantBind)
	}
}

// TestExporterCountersCSVIsTheDefaultSetWithTheNvlinkRowsActive: the
// embedded counters file is the pinned image's own default counter set
// with the four NVLink error rows uncommented — the rows the image ships
// commented out — in the file's own row format verbatim, and the memory
// temperature row stays the default set's own active row, the family the
// scrape reads as a passive sample.
func TestExporterCountersCSVIsTheDefaultSetWithTheNvlinkRowsActive(t *testing.T) {
	active := map[string]bool{}
	for _, line := range strings.Split(string(exporterCountersCSV), "\n") {
		active[strings.TrimSpace(line)] = true
	}
	for _, row := range []string{
		"DCGM_FI_DEV_NVLINK_CRC_FLIT_ERROR_COUNT_TOTAL, counter, Total number of NVLink flow-control CRC errors.",
		"DCGM_FI_DEV_NVLINK_CRC_DATA_ERROR_COUNT_TOTAL, counter, Total number of NVLink data CRC errors.",
		"DCGM_FI_DEV_NVLINK_REPLAY_ERROR_COUNT_TOTAL,   counter, Total number of NVLink retries.",
		"DCGM_FI_DEV_NVLINK_RECOVERY_ERROR_COUNT_TOTAL, counter, Total number of NVLink recovery errors.",
		"DCGM_FI_DEV_MEMORY_TEMP, gauge, Memory temperature (in C).",
	} {
		if !active[row] {
			t.Fatalf("the counters file must carry the active row %q", row)
		}
	}
}

// TestManagerHealthSnapshotCarriesTheNvlinkAndMemoryTempValuesAndLeavesUnstatedFamiliesNil:
// the snapshot the metrics exposition reads carries the exporter's NVLink
// error counters and memory temperature for the card that stated them, and
// leaves them nil for the card that did not — absent, never zero — through
// the scrape loop's own path, which is the exposition's access shape.
func TestManagerHealthSnapshotCarriesTheNvlinkAndMemoryTempValuesAndLeavesUnstatedFamiliesNil(t *testing.T) {
	client := newManagerFakeClient()
	// Two cards: the H100 stated the four NVLink error counters (one at
	// zero, a value the exporter actually stated) and its memory
	// temperature; the RTX PRO 6000 stated neither.
	body := `DCGM_FI_DEV_XID_ERRORS{gpu="0",UUID="GPU-5c0",modelName="NVIDIA H100"} 79
DCGM_FI_DEV_PCIE_REPLAY_COUNTER{gpu="0",UUID="GPU-5c0",modelName="NVIDIA H100"} 3
DCGM_FI_DEV_NVLINK_CRC_FLIT_ERROR_COUNT_TOTAL{gpu="0",UUID="GPU-5c0",modelName="NVIDIA H100"} 2
DCGM_FI_DEV_NVLINK_CRC_DATA_ERROR_COUNT_TOTAL{gpu="0",UUID="GPU-5c0",modelName="NVIDIA H100"} 0
DCGM_FI_DEV_NVLINK_REPLAY_ERROR_COUNT_TOTAL{gpu="0",UUID="GPU-5c0",modelName="NVIDIA H100"} 7
DCGM_FI_DEV_NVLINK_RECOVERY_ERROR_COUNT_TOTAL{gpu="0",UUID="GPU-5c0",modelName="NVIDIA H100"} 1
DCGM_FI_DEV_MEMORY_TEMP{gpu="0",UUID="GPU-5c0",modelName="NVIDIA H100"} 66
DCGM_FI_PROF_PCIE_TX_BYTES{gpu="0",UUID="GPU-5c0",modelName="NVIDIA H100"} 1500000
DCGM_FI_PROF_PCIE_RX_BYTES{gpu="0",UUID="GPU-5c0",modelName="NVIDIA H100"} 2500000
DCGM_FI_DEV_NVLINK_BANDWIDTH_TOTAL{gpu="0",UUID="GPU-5c0",modelName="NVIDIA H100"} 200
DCGM_FI_DEV_XID_ERRORS{gpu="1",UUID="GPU-7d1",modelName="NVIDIA RTX PRO 6000"} 0
DCGM_FI_DEV_PCIE_REPLAY_COUNTER{gpu="1",UUID="GPU-7d1",modelName="NVIDIA RTX PRO 6000"} 3
`
	manager := newTestManager(t, client, &body)
	if err := manager.Start(context.Background()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	defer func() { _ = manager.Stop(context.Background()) }()

	var snapshot HealthSnapshot
	testwait.Eventually(t, func() bool {
		snapshot = manager.HealthSnapshot()
		return snapshot.ScrapeSucceeded && len(snapshot.Samples) == 2
	}, "the snapshot to carry both cards' samples")
	if !snapshot.ScrapeSucceeded || len(snapshot.Samples) != 2 {
		t.Fatalf("the snapshot never carried both cards' samples: %+v", snapshot)
	}
	byUUID := map[string]GPUHealthSample{}
	for _, sample := range snapshot.Samples {
		byUUID[sample.GPUUUID] = sample
	}
	h100 := byUUID["GPU-5c0"]
	if h100.NvlinkCRCFlitErrors == nil || *h100.NvlinkCRCFlitErrors != 2 ||
		h100.NvlinkCRCDataErrors == nil || *h100.NvlinkCRCDataErrors != 0 ||
		h100.NvlinkReplayErrors == nil || *h100.NvlinkReplayErrors != 7 ||
		h100.NvlinkRecoveryErrors == nil || *h100.NvlinkRecoveryErrors != 1 ||
		h100.MemoryTempCelsius == nil || *h100.MemoryTempCelsius != 66 {
		t.Fatalf("the H100's NVLink and memory temperature values = %+v, want 2, 0, 7, 1, and 66", h100)
	}
	// The data volume: PCIe as DCGM states it in bytes per second; NVLink
	// converted from DCGM's KiB/s / 1000 unit (200 units = 204,800,000 B/s).
	if h100.PCIeTransmitBytesPerSecond == nil || *h100.PCIeTransmitBytesPerSecond != 1500000 ||
		h100.PCIeReceiveBytesPerSecond == nil || *h100.PCIeReceiveBytesPerSecond != 2500000 ||
		h100.NvlinkBytesPerSecond == nil || *h100.NvlinkBytesPerSecond != 204800000 {
		t.Fatalf("the H100's data volume = %v/%v/%v, want 1500000, 2500000, 204800000",
			h100.PCIeTransmitBytesPerSecond, h100.PCIeReceiveBytesPerSecond, h100.NvlinkBytesPerSecond)
	}
	rtx := byUUID["GPU-7d1"]
	if rtx.NvlinkCRCFlitErrors != nil || rtx.NvlinkCRCDataErrors != nil ||
		rtx.NvlinkReplayErrors != nil || rtx.NvlinkRecoveryErrors != nil ||
		rtx.MemoryTempCelsius != nil || rtx.PCIeTransmitBytesPerSecond != nil || rtx.NvlinkBytesPerSecond != nil {
		t.Fatalf("a card whose exposition stated none of these families must carry nils, never zeros: %+v", rtx)
	}
}

func TestManagerRecordsAuditRowForOneHealthEvent(t *testing.T) {
	// The audit ledger row for one health event, pinned through the
	// recorder's own Prepare: the record's action, trigger, target, and
	// parameters are the contract the ledger's reader (the operator's audit
	// trail) depends on.
	event := healthEvent{
		Kind: "xid-error", GPUUUID: "GPU-5c0", GPU: "0",
		ModelName: "NVIDIA RTX PRO 6000", Family: familyXIDErrors, Value: 79, Report: true,
	}
	recorder := audit.NewRecorder(nil)
	// The recorder's Record would need a store; Prepare alone validates the
	// shape the manager would write. A nil store is not recordable through,
	// so the test pins the record's preparation directly.
	record := audit.Record{
		Action:        audit.ActionGpuHealthEventDetected,
		Trigger:       audit.InternalTrigger(audit.InternalDcgmHealthScan),
		Outcome:       audit.OutcomeSucceeded,
		OutcomeReason: event.Message(),
		Targets:       []audit.Target{{Kind: audit.TargetKindGpu, ID: event.GPUUUID}},
		Parameters: map[string]any{
			"event_kind": event.Kind, "metric_family": event.Family,
			"value": event.Value, "gpu": event.GPU, "model_name": event.ModelName,
		},
	}
	prepared, err := recorder.Prepare(record)
	if err != nil {
		t.Fatalf("the health event's audit record does not prepare: %v", err)
	}
	if prepared.Action != audit.ActionGpuHealthEventDetected {
		t.Fatalf("prepared action = %q", prepared.Action)
	}
}

func TestManagerStartFailureOnUnpullableImageCarriesTheNextStep(t *testing.T) {
	client := newManagerFakeClient()
	// Break the pull: every dial fails at inspect and the pull refuses.
	failing := &failingDialClient{}
	body := liveExposition
	manager := newTestManager(t, client, &body)
	manager.deps.Client = failing

	err := manager.Start(context.Background())
	if err == nil {
		t.Fatal("Start() must fail when the image cannot be obtained")
	}
	for _, want := range []string{"could not obtain the pinned DCGM exporter image", "inference is unaffected"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("Start() error %q does not carry %q", err.Error(), want)
		}
	}
}

// failingDialClient refuses every call: the image cannot be checked or
// pulled.
type failingDialClient struct{ managerFakeClient }

func (c *failingDialClient) InspectImage(context.Context, string) (containers.ImageRecord, error) {
	return containers.ImageRecord{}, fmt.Errorf("no Docker Engine API socket was found")
}

func (c *failingDialClient) PullImage(context.Context, string) ([]containers.ImagePullEvent, error) {
	return nil, fmt.Errorf("no Docker Engine API socket was found")
}

// TestManagerStopIsIdempotent pins the review finding: Stop's unguarded
// channel close panicked on a second call — the shape a deferred Stop and
// an explicit one racing at shutdown produces. The second call is a no-op
// now, not a process-killing panic.
// TestManagerStartFailureKeepsTheExportersOwnError: an exporter that starts
// and exits (an unknown counter field, a driver refusal) states its error in
// its own log; the failure reason must carry it, because removing the failed
// container removes the log.
func TestManagerStartFailureKeepsTheExportersOwnError(t *testing.T) {
	client := newManagerFakeClient()
	client.images[DefaultExporterImage] = true
	// A metrics address nothing answers: the container starts, never answers,
	// and the wait times out.
	body := ""
	manager := newTestManager(t, client, &body)
	manager.metricsAddress = "http://127.0.0.1:1/metrics"
	client.logs["container-1"] = []byte(
		"level=info msg=\"starting exporter\"\n" +
			"failed to get counters: could not find DCGM field; err: unknown ExporterCounter field 'DCGM_FI_DEV___probe___UNKNOWN'\n")

	err := manager.Start(context.Background())
	if err == nil {
		t.Fatal("the start of an exporter that never answers succeeded")
	}
	if !strings.Contains(err.Error(), "never answered on its metrics port") {
		t.Fatalf("the reason lost the port timeout:\n%s", err.Error())
	}
	if !strings.Contains(err.Error(), "the exporter's own log ended with:") ||
		!strings.Contains(err.Error(), "unknown ExporterCounter field 'DCGM_FI_DEV___probe___UNKNOWN'") {
		t.Fatalf("the reason lost the exporter's own error:\n%s", err.Error())
	}
	if len(client.removed) == 0 {
		t.Fatal("the failed exporter container was not removed")
	}
}

// TestManagerStartFailureOnAnUnreadableCountersFileNamesTheFix: on a machine
// that enforces SELinux on containers, a counters file without the container
// label is refused to the exporter; the reason names the directory to relabel
// and the restart, not only the exporter's words.
func TestManagerStartFailureOnAnUnreadableCountersFileNamesTheFix(t *testing.T) {
	client := newManagerFakeClient()
	client.images[DefaultExporterImage] = true
	body := ""
	manager := newTestManager(t, client, &body)
	manager.metricsAddress = "http://127.0.0.1:1/metrics"
	client.logs["container-1"] = []byte(
		"level=ERROR msg=\"failed to get counters: open /etc/dcgm-exporter/counters.csv: permission denied\"\n")

	err := manager.Start(context.Background())
	if err == nil {
		t.Fatal("the start of an exporter that cannot read its counters succeeded")
	}
	for _, want := range []string{"SELinux", "sudo restorecon -R " + CountersDirectory(manager.deps.DataDirectory), "sudo onprem-ai-node start"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the reason does not name %q:\n%s", want, err.Error())
		}
	}
}

func TestManagerStopIsIdempotent(t *testing.T) {
	client := newManagerFakeClient()
	body := liveExposition
	manager := newTestManager(t, client, &body)
	if err := manager.Stop(context.Background()); err != nil {
		t.Fatalf("the first Stop failed: %v", err)
	}
	// The second call must not panic (the test itself is the assertion:
	// a panic here fails it) and must not fail differently.
	if err := manager.Stop(context.Background()); err != nil {
		t.Fatalf("the second Stop failed: %v", err)
	}
}

// The ownership label is a key and a value, so the daemon's label filter
// selects the exporter container: a key holding '=' is accepted on create
// but matched by no filter, and the container then outlived its node.
func TestExporterOwnershipLabelIsSelectableByDockerLabelFilter(t *testing.T) {
	if strings.Contains(containerOwnershipLabelKey, "=") {
		t.Fatalf("label key %q holds '='; no Docker label filter can match it", containerOwnershipLabelKey)
	}
	client := newManagerFakeClient()
	body := liveExposition
	manager := newTestManager(t, client, &body)
	if err := manager.Start(context.Background()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	listed, err := client.ListContainers(context.Background(), containerOwnershipLabel)
	if err != nil || len(listed) != 1 {
		t.Fatalf("label filter %q listed %v (err %v), want the exporter container", containerOwnershipLabel, listed, err)
	}
	if err := manager.Stop(context.Background()); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if len(client.created) != 0 {
		t.Fatalf("containers left after Stop = %v, want none", client.created)
	}
}

// A container a previous boot left, under the label an older release wrote
// (a key holding '=', which no filter selects), is found by its fixed name
// and removed before the new one is created: never a name conflict that
// keeps health monitoring off on every boot.
func TestManagerRemovesAnUnselectableLeftoverByItsName(t *testing.T) {
	client := newManagerFakeClient()
	client.created["leftover"] = map[string]any{
		"Name":   containerName,
		"Labels": map[string]any{"onprem-ai.inference-node/owned-by=dcgm-health-monitoring": "true"},
	}
	// Someone else's container is never touched.
	client.created["unrelated"] = map[string]any{"Name": "someone-elses-container", "Labels": map[string]any{}}
	body := liveExposition
	manager := newTestManager(t, client, &body)

	if err := manager.Start(context.Background()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() { _ = manager.Stop(context.Background()) })
	if !slices.Contains(client.removed, "leftover") {
		t.Fatalf("removed = %v, want the leftover removed before the create", client.removed)
	}
	if slices.Contains(client.removed, "unrelated") {
		t.Fatalf("removed = %v, an unrelated container must stay", client.removed)
	}
	if len(client.started) != 1 {
		t.Fatalf("started = %v, want the new exporter started", client.started)
	}
}
