//go:build gpuhost && linux

// The DCGM exporter drift guard: the node's counters.csv against the pinned
// exporter image, on a real Docker Engine and a real NVIDIA GPU. One counter
// field the pinned exporter does not know stops the whole exporter at startup
// with no alert and no error report (#105), and nothing else checks the two
// against each other: the pin and the file are maintained independently.
// This is the check — it runs the manager's own Start (pull, create with the
// GPUs attached, wait for the metrics port), so what it proves is exactly
// what a node boot proves.
package gpuhost

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/dcgm"
)

func TestDcgmCountersMatchThePinnedExporterImage(t *testing.T) {
	requireGPUHost(t)
	devices := discoverNvidiaDevices(t)
	settings, loadErr := config.Load(os.Getenv)
	if loadErr != nil {
		t.Fatalf("the node settings are invalid on this host: %v", loadErr)
	}
	client := dialDocker(t)

	manager := dcgm.NewManager(dcgm.ManagerDependencies{
		Client:         client,
		Devices:        devices,
		ImageReference: dcgm.ExporterImageOrDefault(settings.DcgmExporterImage),
		ScrapeInterval: 500 * time.Millisecond,
		ScrapeTimeout:  5 * time.Second,
		DataDirectory:  t.TempDir(),
	}, nil)
	t.Cleanup(func() {
		if err := manager.Stop(context.Background()); err != nil {
			t.Errorf("could not stop the DCGM exporter container after the check: %v", err)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := manager.Start(ctx); err != nil {
		t.Fatalf("the pinned DCGM exporter rejected the node's counters.csv: a field the pinned image does not know, or a start failure. The exporter's own error is in the reason; fix counters.csv or the pin: %v", err)
	}

	// The exporter answered its metrics port; one snapshot must carry every
	// GPU, so the check also proves the exporter states the families for the
	// cards this host runs, not only that it started.
	snapshot := manager.HealthSnapshot()
	if len(snapshot.Samples) != len(devices) {
		t.Fatalf("the exporter answered but carried %d of this host's %d GPUs: %+v",
			len(snapshot.Samples), len(devices), snapshot.Samples)
	}
}
