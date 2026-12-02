package diagnostics

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func serveTestServer(t *testing.T, snapshot Snapshot, version string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(New(
		func() Snapshot { return snapshot },
		func() ([]byte, bool) {
			return []byte("# HELP onprem_ai_inference_node_cpu_utilization_percent Current inference-node CPU utilization percentage.\n# TYPE onprem_ai_inference_node_cpu_utilization_percent gauge\nonprem_ai_inference_node_cpu_utilization_percent{inference_node_id=\"x\"} 1\n"), true
		},
		version, nil).Handler())
	t.Cleanup(server.Close)
	return server
}

func getBody(t *testing.T, url string) (int, string, http.Header) {
	t.Helper()
	request, requestErr := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if requestErr != nil {
		t.Fatalf("building the GET %s request: %v", url, requestErr)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	// Nothing actionable remains: the body is read in full below; a Close
	// error after EOF has nothing left to report.
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("reading the response body: %v", err)
	}
	return response.StatusCode, string(body), response.Header
}

func TestHealthIsAlwaysHealthy(t *testing.T) {
	server := serveTestServer(t, Snapshot{}, "3.1.0-test")
	status, body, _ := getBody(t, server.URL+"/healthz")
	if status != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", status)
	}
	var parsed healthBody
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("/healthz body %q is not JSON: %v", body, err)
	}
	if parsed.Status != "healthy" {
		t.Fatalf("/healthz status field = %q, want healthy", parsed.Status)
	}
}

func TestReadinessFollowsTheConnectionState(t *testing.T) {
	server := serveTestServer(t, Snapshot{ManagementConnected: false}, "3.1.0-test")
	status, body, _ := getBody(t, server.URL+"/readyz")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("/readyz status while disconnected = %d, want 503", status)
	}
	var disconnected readinessBody
	if err := json.Unmarshal([]byte(body), &disconnected); err != nil {
		t.Fatalf("/readyz body %q is not JSON: %v", body, err)
	}
	if disconnected.Status != "not ready" || disconnected.ManagementConnected {
		t.Fatalf("/readyz body while disconnected = %+v", disconnected)
	}
	if disconnected.ControlPlaneAddress != nil {
		t.Fatalf("/readyz control_plane_address before the first connection = %q, want null", *disconnected.ControlPlaneAddress)
	}

	connectedAddress := "192.168.0.241:8451"
	server = serveTestServer(t, Snapshot{
		ManagementConnected: true,
		Initialized:         true,
		ControlPlaneAddress: &connectedAddress,
	}, "3.1.0-test")
	status, body, _ = getBody(t, server.URL+"/readyz")
	if status != http.StatusOK {
		t.Fatalf("/readyz status while connected = %d, want 200", status)
	}
	var connected readinessBody
	if err := json.Unmarshal([]byte(body), &connected); err != nil {
		t.Fatalf("/readyz body %q is not JSON: %v", body, err)
	}
	if connected.Status != "ready" || !connected.ManagementConnected {
		t.Fatalf("/readyz body while connected = %+v", connected)
	}
	if connected.ControlPlaneAddress == nil || *connected.ControlPlaneAddress != connectedAddress {
		t.Fatalf("/readyz control_plane_address while connected = %+v, want %q", connected.ControlPlaneAddress, connectedAddress)
	}

	// After a disconnect the address stays at the last connected control
	// plane: readiness says not ready, and the address still says to whom.
	server = serveTestServer(t, Snapshot{
		ManagementConnected: false,
		Initialized:         true,
		ControlPlaneAddress: &connectedAddress,
	}, "3.1.0-test")
	status, body, _ = getBody(t, server.URL+"/readyz")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("/readyz status after a disconnect = %d, want 503", status)
	}
	var afterDisconnect readinessBody
	if err := json.Unmarshal([]byte(body), &afterDisconnect); err != nil {
		t.Fatalf("/readyz body %q is not JSON: %v", body, err)
	}
	if afterDisconnect.ControlPlaneAddress == nil || *afterDisconnect.ControlPlaneAddress != connectedAddress {
		t.Fatalf("/readyz control_plane_address after a disconnect = %+v, want the last address %q", afterDisconnect.ControlPlaneAddress, connectedAddress)
	}
}

// TestReadinessReportsARemovedNode: a node the control plane removed is not
// ready, and readiness carries the stable code and the operator's next step.
func TestReadinessReportsARemovedNode(t *testing.T) {
	message := "This inference node was removed from the control plane. To add it again, run onprem-ai-node connect with a new join token (Servers, Add Inference Node)."
	server := serveTestServer(t, Snapshot{
		Initialized: true,
		Membership:  &Membership{Code: "inference-node-removed", Message: message},
	}, "3.1.0-test")
	status, body, _ := getBody(t, server.URL+"/readyz")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("/readyz status for a removed node = %d, want 503", status)
	}
	var parsed readinessBody
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("/readyz body %q is not JSON: %v", body, err)
	}
	if parsed.Membership == nil || parsed.Membership.Code != "inference-node-removed" || parsed.Membership.Message != message {
		t.Fatalf("/readyz membership = %+v", parsed.Membership)
	}
	if !strings.Contains(body, `"membership":{"code":"inference-node-removed"`) {
		t.Fatalf("/readyz body lacks the membership field: %s", body)
	}
}

func TestVersionReportsTheNodeIdentity(t *testing.T) {
	server := serveTestServer(t, Snapshot{
		ManagementConnected:  true,
		InferenceNodeID:      "00000000-0000-4000-8000-0000000000f1",
		DisplayName:          "test-node",
		DesiredStateRevision: 0,
	}, "3.1.0-test")
	status, body, _ := getBody(t, server.URL+"/version")
	if status != http.StatusOK {
		t.Fatalf("/version status = %d, want 200", status)
	}
	var parsed versionBody
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("/version body %q is not JSON: %v", body, err)
	}
	if parsed.InferenceNodeID != "00000000-0000-4000-8000-0000000000f1" ||
		parsed.InferenceNodeDisplayName != "test-node" ||
		parsed.Version != "3.1.0-test" ||
		!parsed.ManagementConnected ||
		parsed.DesiredStateRevision != 0 {
		t.Fatalf("/version body = %+v", parsed)
	}
}

func TestVersionCarriesTheControlPlaneAdminAddressOrNull(t *testing.T) {
	adminAddress := "https://10.0.4.10:3443"
	for _, testCase := range []struct {
		snapshot Snapshot
		want     string
	}{
		{Snapshot{ControlPlaneAPIURL: &adminAddress}, `"control_plane_api_url":"https://10.0.4.10:3443"`},
		// No address named yet: null, never an empty string standing in for one.
		{Snapshot{}, `"control_plane_api_url":null`},
	} {
		server := serveTestServer(t, testCase.snapshot, "3.1.0-test")
		_, body, _ := getBody(t, server.URL+"/version")
		if !strings.Contains(body, testCase.want) {
			t.Errorf("/version body %s does not carry %s", body, testCase.want)
		}
	}
}

func TestMetricsServesTheExpositionVerbatim(t *testing.T) {
	server := serveTestServer(t, Snapshot{ManagementConnected: true, Initialized: true}, "3.1.0-test")
	status, body, headers := getBody(t, server.URL+"/metrics")
	if status != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", status)
	}
	if got := headers.Get("Content-Type"); got != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("/metrics content type = %q, want the Prometheus exposition type", got)
	}
	if !strings.Contains(body, "onprem_ai_inference_node_cpu_utilization_percent") {
		t.Fatalf("/metrics body = %q, want the exposition served verbatim", body)
	}
}

func TestMetricsServesNotReadyWhenNoSourceExists(t *testing.T) {
	server := httptest.NewServer(New(
		func() Snapshot { return Snapshot{} }, nil, "3.1.0-test", nil).Handler())
	t.Cleanup(server.Close)
	status, _, _ := getBody(t, server.URL+"/metrics")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("/metrics status without a source = %d, want 503", status)
	}
}

func TestReadinessNamesTheRecoveryFallback(t *testing.T) {
	address := "192.168.0.10:443"
	server := serveTestServer(t, Snapshot{
		Initialized: true, ManagementConnected: true, ControlPlaneAddress: &address,
		RecoveryFallback: &RecoveryFallback{
			UnreachableAnnouncedAddresses: []string{"203.0.113.7:443"},
			UnreachableSince:              "2026-10-08T09:30:00Z",
		},
	}, "3.1.0-test")
	_, body, _ := getBody(t, server.URL+"/readyz")
	var parsed readinessBody
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("/readyz body %q is not JSON: %v", body, err)
	}
	if parsed.RecoveryFallback == nil || parsed.RecoveryFallback.UnreachableAnnouncedAddresses[0] != "203.0.113.7:443" ||
		parsed.RecoveryFallback.UnreachableSince != "2026-10-08T09:30:00Z" {
		t.Fatalf("/readyz recovery_fallback = %+v", parsed.RecoveryFallback)
	}

	onAnnounced := serveTestServer(t, Snapshot{Initialized: true, ManagementConnected: true, ControlPlaneAddress: &address}, "3.1.0-test")
	_, body, _ = getBody(t, onAnnounced.URL+"/readyz")
	if !strings.Contains(body, `"recovery_fallback":null`) {
		t.Fatalf("/readyz body = %s, want recovery_fallback null on an announced address", body)
	}
}
