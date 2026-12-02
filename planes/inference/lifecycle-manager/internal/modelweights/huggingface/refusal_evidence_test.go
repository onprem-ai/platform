package huggingface

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
)

// A refusal of the hub carries where the request went, what the hub
// answered and the proxy it took, for the download's error report.
func TestAHubRefusalCarriesItsEvidence(t *testing.T) {
	hub := newFakeHub(t, "org/repo", jevLikeFiles())
	hub.treeStatus = http.StatusBadGateway
	client := newTestClient(t, hub)

	_, err := client.FetchHuggingFaceSnapshot(context.Background(), testSource("org/repo"))
	if err == nil {
		t.Fatal("the snapshot of a refused file list succeeded")
	}
	var carrier *modelweights.FailureEvidenceError
	if !errors.As(err, &carrier) {
		t.Fatalf("the refusal %v carries no evidence", err)
	}
	if got, want := carrier.Evidence[knownerrors.DownloadSource], hub.server.URL+"/api/models/org/repo/tree/"+testRevision; got != want {
		t.Errorf("download_source = %q, want %q (the query removed)", got, want)
	}
	if got, want := carrier.Evidence[knownerrors.DownloadHTTPResponse], `HTTP 502 Bad Gateway: {"error":"refused with 502"}`; got != want {
		t.Errorf("download_http_response = %q, want %q", got, want)
	}
	if got := carrier.Evidence[knownerrors.ProxyInUse]; !strings.HasPrefix(got, "none: ") {
		t.Errorf("proxy_in_use = %q, want that the request went direct", got)
	}
	var classified interface{ Retryable() bool }
	if !errors.As(err, &classified) || !classified.Retryable() {
		t.Error("the evidence changed the refusal's retry class")
	}
}
