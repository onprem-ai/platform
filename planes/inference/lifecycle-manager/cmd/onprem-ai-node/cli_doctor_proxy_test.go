package main

import (
	"context"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
)

func doctorProxySettings(t *testing.T, httpsProxy, noProxy string, addresses ...string) config.Settings {
	t.Helper()
	proxy, err := outboundproxy.New(outboundproxy.ConfigurationFile, httpsProxy, noProxy)
	if err != nil {
		t.Fatal(err)
	}
	return config.Settings{
		OutboundProxy:                  proxy,
		BootstrapControlPlaneAddresses: addresses,
		InferenceNodeDataDirectory:     t.TempDir(),
	}
}

func withDoctorProxyCheck(t *testing.T, answer error) *[]string {
	t.Helper()
	checked := &[]string{}
	original := doctorProxyCheck
	doctorProxyCheck = func(_ context.Context, _ *nodeidentity.Material, address string, _ *outboundproxy.Proxy) error {
		*checked = append(*checked, address)
		return answer
	}
	t.Cleanup(func() { doctorProxyCheck = original })
	return checked
}

func TestTheDoctorShowsTheProxyRedactedAndTheControlPlaneReachableThroughIt(t *testing.T) {
	checked := withDoctorProxyCheck(t, nil)
	settings := doctorProxySettings(t, "http://proxyuser:___probe___secret@10.0.0.9:3128", ".corp.example", "203.0.113.7:443")

	row := doctorProxyOf(context.Background(), settings)

	if !row.InUse || *row.Address != "http://[REDACTED]@10.0.0.9:3128" || !row.ThroughProxy || !*row.Reachable {
		t.Fatalf("row = %+v", row)
	}
	if len(*checked) != 1 || (*checked)[0] != "203.0.113.7:443" {
		t.Fatalf("checked = %v", *checked)
	}
	lines := strings.Join(doctorProxyLines(row), "\n")
	for _, want := range []string{"Proxy: http://[REDACTED]@10.0.0.9:3128 (not for: .corp.example).",
		"Control plane reachable through the proxy: yes, 203.0.113.7:443 answered."} {
		if !strings.Contains(lines, want) {
			t.Fatalf("lines =\n%s\nwant %q", lines, want)
		}
	}
	if strings.Contains(lines, "___probe___secret") {
		t.Fatalf("the doctor printed the proxy password:\n%s", lines)
	}
}

func TestTheDoctorNamesWhyTheControlPlaneIsNotReachableThroughTheProxy(t *testing.T) {
	refusal := &outboundproxy.RefusedError{Proxy: "http://10.0.0.9:3128", Target: "203.0.113.7:443",
		Status: "403 Forbidden", StatusCode: 403, Detail: "blocked"}
	withDoctorProxyCheck(t, refusal)
	settings := doctorProxySettings(t, "http://10.0.0.9:3128", "", "203.0.113.7:443")

	lines := strings.Join(doctorProxyLines(doctorProxyOf(context.Background(), settings)), "\n")

	if !strings.Contains(lines, "Control plane reachable through the proxy: no. "+refusal.Error()) {
		t.Fatalf("lines =\n%s", lines)
	}
}

func TestTheDoctorSaysWhenNoProxyIsInUseOrTheAddressIsExempted(t *testing.T) {
	withDoctorProxyCheck(t, nil)
	direct := strings.Join(doctorProxyLines(doctorProxyOf(context.Background(),
		doctorProxySettings(t, "", "", "203.0.113.7:443"))), "\n")
	if !strings.Contains(direct, "Proxy: none, every connection goes directly.") ||
		!strings.Contains(direct, "Control plane reachable directly: yes") {
		t.Fatalf("lines =\n%s", direct)
	}
	exempted := doctorProxyOf(context.Background(), doctorProxySettings(t, "http://10.0.0.9:3128", "203.0.113.7", "203.0.113.7:443"))
	if exempted.ThroughProxy || !strings.Contains(strings.Join(doctorProxyLines(exempted), "\n"), "reachable directly") {
		t.Fatalf("an exempted address must be checked directly: %+v", exempted)
	}
	none := doctorProxyLines(doctorProxyOf(context.Background(), doctorProxySettings(t, "", "")))
	if !strings.Contains(strings.Join(none, "\n"), "not checked, no control-plane address is configured") {
		t.Fatalf("lines = %v", none)
	}
}
