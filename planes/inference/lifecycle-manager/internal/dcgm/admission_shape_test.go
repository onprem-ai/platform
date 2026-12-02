package dcgm

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The GPU metrics exporter's create request, checked against the
// container-admission-control's test data (planes/inference/container-admission-control/testdata),
// which the proxy's admission tests replay. The counters file lives in the
// node's data directory, written here as the proxy's tests lay it out.
const proxyShapeFile = "../../../container-admission-control/testdata/node-create-request-gpu-metrics-exporter.json"

func TestTheGPUMetricsExportersCreateRequestIsInTheProxysTestData(t *testing.T) {
	client := newManagerFakeClient()
	body := liveExposition
	// The test manager answers its metrics from a local server, so Start does not
	// wait for a real exporter's port.
	manager := newTestManager(t, client, &body)
	data := manager.deps.DataDirectory
	if err := manager.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = manager.Stop(context.Background()) }()
	created := client.created[client.started[0]]
	delete(created, "Name") // the engine client moves it to the query
	delete(created, "Id")   // the fake client's own record of the id it answered
	encoded, err := json.MarshalIndent(created, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	// The data directory as the proxy's tests name it.
	encoded = []byte(strings.ReplaceAll(string(encoded), data, "/var/lib/onprem-ai/inference-node"))
	encoded = append(encoded, '\n')
	path := filepath.Clean(proxyShapeFile)
	if os.Getenv("UPDATE_PROXY_SHAPES") == "1" {
		if err := os.WriteFile(path, encoded, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	current, err := os.ReadFile(path) //nolint:gosec // the proxy's checked-in test data
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if !bytes.Equal(current, encoded) {
		t.Fatalf("the GPU metrics exporter's create request changed, so the container-admission-control's admission check may refuse it. " +
			"Review planes/inference/container-admission-control/admission.go, then regenerate: UPDATE_PROXY_SHAPES=1 go test ./internal/dcgm -run TestTheGPUMetricsExportersCreateRequestIsInTheProxysTestData")
	}
}
