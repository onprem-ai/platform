package opaimodels

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
)

// The download client answers which proxy a request takes through its
// wrapping transports, so a failed download's report names the proxy
// (credentials removed) or that the request went direct.
func TestTheDownloadClientNamesTheProxyARequestTakes(t *testing.T) {
	proxy, err := outboundproxy.New(outboundproxy.ConfigurationFile, "http://___probe___user:___probe___password@proxy.example:3128", "direct.example")
	if err != nil {
		t.Fatal(err)
	}
	client := NewHTTPClient(time.Minute, proxy)

	throughProxy, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://storage.example/bucket/model.bin?X-Amz-Signature=___probe___signature", nil)
	if err != nil {
		t.Fatal(err)
	}
	named, known := modelweights.ProxyInUse(client, throughProxy)
	if !known || !strings.Contains(named, "proxy.example:3128") {
		t.Fatalf("proxy_in_use = %q (known %v), want the proxy's address", named, known)
	}
	if strings.Contains(named, "___probe___password") || strings.Contains(named, "___probe___user") {
		t.Fatalf("proxy_in_use carries the proxy's credentials: %q", named)
	}

	direct, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://direct.example/bucket/model.bin", nil)
	if err != nil {
		t.Fatal(err)
	}
	if named, known := modelweights.ProxyInUse(client, direct); !known || !strings.HasPrefix(named, "none: the request to direct.example goes direct") {
		t.Fatalf("proxy_in_use for a NO_PROXY host = %q (known %v), want that it went direct", named, known)
	}

	withoutProxy := NewHTTPClient(time.Minute, nil)
	if named, known := modelweights.ProxyInUse(withoutProxy, throughProxy); !known || !strings.HasPrefix(named, "none: ") {
		t.Fatalf("proxy_in_use without a proxy = %q (known %v), want that no proxy is configured", named, known)
	}
}
