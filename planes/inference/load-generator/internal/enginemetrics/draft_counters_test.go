package enginemetrics

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const vllmExposition = `# HELP vllm:spec_decode_num_drafts_total Number of spec decoding drafts.
# TYPE vllm:spec_decode_num_drafts_total counter
vllm:spec_decode_num_drafts_total{engine="0",model_name="m"} 100.0
vllm:spec_decode_num_drafts_total{engine="1",model_name="m"} 50.0
vllm:spec_decode_num_draft_tokens_total{engine="0",model_name="m"} 450.0
vllm:spec_decode_num_accepted_tokens_total{engine="0",model_name="m"} 300.0
vllm:spec_decode_num_accepted_tokens_per_pos_total{engine="0",model_name="m",position="0"} 140.0
vllm:num_requests_running{engine="0",model_name="m"} 4.0
`

func TestTheCountersAreSummedOverTheEngines(t *testing.T) {
	counters, err := parseDraftCounters(strings.NewReader(vllmExposition))
	if err != nil {
		t.Fatal(err)
	}
	if counters.Drafts != 150 || counters.DraftTokens != 450 || counters.AcceptedTokens != 300 {
		t.Fatalf("counters %+v", counters)
	}
}

func TestAcceptanceIsTheDifferenceBetweenTwoReadings(t *testing.T) {
	before := DraftCounters{Drafts: 100, DraftTokens: 300, AcceptedTokens: 150}
	after := DraftCounters{Drafts: 200, DraftTokens: 600, AcceptedTokens: 330}
	rate, length, ok := Acceptance(before, after)
	if !ok || math.Abs(rate-0.6) > 1e-9 || math.Abs(length-2.8) > 1e-9 {
		t.Fatalf("rate %v, length %v, ok %v", rate, length, ok)
	}
	if _, _, ok := Acceptance(after, after); ok {
		t.Fatal("no draft between two equal readings answered an acceptance")
	}
}

func TestAnEngineWithoutTheCountersIsUnavailable(t *testing.T) {
	_, err := parseDraftCounters(strings.NewReader("sglang:spec_accept_length{model_name=\"m\"} 2.5\n"))
	var unavailable *Unavailable
	if !errors.As(err, &unavailable) || !strings.Contains(err.Error(), "vllm:spec_decode_num_drafts_total") {
		t.Fatalf("err %v", err)
	}
}

func TestAnEndpointWithoutMetricsIsUnavailableWithItsStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer ___probe___-key" {
			t.Errorf("authorization %q", request.Header.Get("Authorization"))
		}
		http.NotFound(writer, request)
	}))
	defer server.Close()
	_, err := ReadDraftCounters(context.Background(), server.Client(), server.URL+"/metrics", "___probe___-key")
	var unavailable *Unavailable
	if !errors.As(err, &unavailable) || !strings.Contains(err.Error(), "404") {
		t.Fatalf("err %v", err)
	}
}

func TestTheCountersAreReadFromTheEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(writer, vllmExposition)
	}))
	defer server.Close()
	counters, err := ReadDraftCounters(context.Background(), server.Client(), server.URL+"/metrics", "")
	if err != nil || counters.AcceptedTokens != 300 {
		t.Fatalf("counters %+v, err %v", counters, err)
	}
}
