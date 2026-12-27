package reconciliation

import (
	"context"
	"errors"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
)

// fakeHealthProbe scripts the probe answers; it records every call so tests
// assert the exact target and effective timeout the loop used. The mutex
// keeps a test's mid-flight flips race-free against a transition or an
// observation probing concurrently.
type fakeHealthProbe struct {
	mu     sync.Mutex
	answer func(call probeCall) (bool, string)
	calls  []probeCall
}

type probeCall struct {
	kind        string
	hostAddress string
	hostPort    int
	path        string
	timeout     time.Duration
}

func (p *fakeHealthProbe) check(
	ctx context.Context, kind string, hostAddress string, hostPort int, path string, timeout time.Duration,
) (bool, string) {
	call := probeCall{kind: kind, hostAddress: hostAddress, hostPort: hostPort, path: path, timeout: timeout}
	p.mu.Lock()
	p.calls = append(p.calls, call)
	answer := p.answer
	p.mu.Unlock()
	return answer(call)
}

func TestEffectiveHealthCheckRetries(t *testing.T) {
	if got := effectiveHealthCheckRetries(nil); got != 3 {
		t.Fatalf("no health check = %d, want the default 3", got)
	}
	if got := effectiveHealthCheckRetries(&healthCheck{}); got != 3 {
		t.Fatalf("zero retries = %d, want the default 3", got)
	}
	if got := effectiveHealthCheckRetries(&healthCheck{Retries: 5}); got != 5 {
		t.Fatalf("declared retries = %d, want 5", got)
	}
}

func TestHealthCheckBudgetSeconds(t *testing.T) {
	// The budget is the max over containers of
	// start_period + effective_retries * (effective_interval + effective_timeout):
	// engine 30 + 3*(5+2) = 51, sidecar 0 + 3*(1+1) = 6 (floored interval
	// and timeout), a container without a check contributes nothing.
	containers := []ContainerSpec{
		{Name: "engine", healthCheck: &healthCheck{
			StartPeriodSeconds: 30, Retries: 3, IntervalSeconds: 5, TimeoutSeconds: 2,
		}},
		{Name: "sidecar", healthCheck: &healthCheck{}},
		{Name: "plain"},
	}
	if got := healthCheckBudgetSeconds(containers); got != 51 {
		t.Fatalf("budget = %f, want 51 (the max over containers, timeout included)", got)
	}
	if got := healthCheckBudgetSeconds(nil); got != 0 {
		t.Fatalf("budget without containers = %f, want 0", got)
	}
	if got := healthCheckBudgetSeconds([]ContainerSpec{{Name: "plain"}}); got != 0 {
		t.Fatalf("budget without any declared check = %f, want 0", got)
	}
}

func TestHealthProbeTarget(t *testing.T) {
	container := ContainerSpec{Name: "engine", healthCheck: &healthCheck{Port: 9090}}
	allocations := []PortAllocationBoundary{
		{ContainerPort: 8080, HostPort: 31234, HostAddress: "127.0.0.1"},
		{ContainerPort: 9090, HostPort: 31235, HostAddress: "127.0.0.1"},
	}
	target := healthProbeTarget(container, allocations)
	if target == nil || target.HostPort != 31235 {
		t.Fatalf("target = %+v, want the allocation for the health check port", target)
	}
	// No allocation for the port: nil.
	if healthProbeTarget(container, allocations[:1]) != nil {
		t.Fatal("target without a matching port = non-nil")
	}
	// No declared health check: nil.
	if healthProbeTarget(ContainerSpec{Name: "engine"}, allocations) != nil {
		t.Fatal("target without a health check = non-nil")
	}
}

func TestProbeContainerHealthyByDeclaration(t *testing.T) {
	health, detail, err := probeContainer(
		context.Background(), ContainerSpec{Name: "engine"}, nil, nil, "replica-1")
	if err != nil {
		t.Fatalf("probeContainer() = %v, want nil", err)
	}
	if health != "CONTAINER_HEALTH_HEALTHY" {
		t.Fatalf("health = %q, want CONTAINER_HEALTH_HEALTHY", health)
	}
	if detail != "Running; the catalog declares no health check" {
		t.Fatalf("detail = %q, want the declaration line verbatim", detail)
	}
}

func TestProbeContainerPortNotPublished(t *testing.T) {
	container := ContainerSpec{Name: "engine", healthCheck: &healthCheck{Kind: "http", Port: 8080}}
	// With the replica id, the failure names the replica too.
	_, _, err := probeContainer(context.Background(), container, nil, nil, "replica-1")
	if err == nil {
		t.Fatal("a declared health check with no published port probed successfully")
	}
	var failure *replicaReconciliationError
	ok := errors.As(err, &failure)
	if !ok || failure.Code != portNotPublishedCode {
		t.Fatalf("error = %+v, want the port-not-published code", err)
	}
	want := `Inference service replica "replica-1" container "engine" declares a health check ` +
		`on container port 8080, but the container is not reachable on that port from this node: ` +
		`Docker did not expose it, so the node cannot probe it. This is a defect in the node's own ` +
		`container setup, not a slow start ` +
		`and not a configuration problem on your side; no operator action can fix it. An error ` +
		`report was generated for this failure; contact support with the error report id if ` +
		`it repeats`
	if failure.Message != want {
		t.Fatalf("message = %q, want %q", failure.Message, want)
	}
	if failure.Context["container_name"] != "engine" || failure.Context["inference_service_replica_id"] != "replica-1" {
		t.Fatalf("context = %v, want the container and replica ids", failure.Context)
	}
	// Without the replica id, the subject is the container alone and the
	// context carries only the container name.
	_, _, err = probeContainer(context.Background(), container, nil, nil, "")
	ok = errors.As(err, &failure)
	if !ok {
		t.Fatalf("error = %+v", err)
	}
	if !strings.HasPrefix(failure.Message, `Container "engine" declares a health check`) {
		t.Fatalf("message = %q, want the container subject", failure.Message)
	}
	if _, hasReplica := failure.Context["inference_service_replica_id"]; hasReplica {
		t.Fatalf("context = %v, want no replica id", failure.Context)
	}
}

func TestProbeContainerProbesThePublishedPortWithTheEffectiveTimeout(t *testing.T) {
	// The spec leaves the timeout at zero: the floored 1s applies.
	container := ContainerSpec{
		Name:        "engine",
		healthCheck: &healthCheck{Kind: "http", Path: "/health", Port: 8080, TimeoutSeconds: 0},
	}
	allocations := []PortAllocationBoundary{
		{ContainerPort: 8080, HostPort: 31234, HostAddress: "127.0.0.1"},
	}
	probe := &fakeHealthProbe{answer: func(call probeCall) (bool, string) {
		return true, "GET http://... returned HTTP 200"
	}}
	health, detail, err := probeContainer(context.Background(), container, allocations, probe, "replica-1")
	if err != nil || health != "CONTAINER_HEALTH_HEALTHY" {
		t.Fatalf("health = %q, err = %v", health, err)
	}
	if detail != "GET http://... returned HTTP 200" {
		t.Fatalf("detail = %q, want the probe's own detail", detail)
	}
	if len(probe.calls) != 1 {
		t.Fatalf("calls = %v, want one", probe.calls)
	}
	call := probe.calls[0]
	if call.kind != "http" || call.hostAddress != "127.0.0.1" || call.hostPort != 31234 || call.path != "/health" {
		t.Fatalf("call = %+v, want the published target and declared path", call)
	}
	if call.timeout != time.Second {
		t.Fatalf("timeout = %v, want the floored 1s", call.timeout)
	}
	// An unhealthy answer maps to CONTAINER_HEALTH_UNHEALTHY with the detail.
	probe = &fakeHealthProbe{answer: func(call probeCall) (bool, string) {
		return false, "connection refused"
	}}
	health, detail, err = probeContainer(context.Background(), container, allocations, probe, "replica-1")
	if err != nil || health != "CONTAINER_HEALTH_UNHEALTHY" || detail != "connection refused" {
		t.Fatalf("health = %q, detail = %q, err = %v", health, detail, err)
	}
}

func TestWaitUntilHealthyReturnsImmediatelyWithoutProbes(t *testing.T) {
	containers := []ContainerSpec{
		{Name: "engine"},
		{Name: "router"},
	}
	probe := &fakeHealthProbe{answer: func(probeCall) (bool, string) { return false, "never called" }}
	clock := &scriptedReplicaClock{}
	health, err := waitUntilHealthy(context.Background(), containers, nil, probe, nil, nil, clock,
		func(string) {}, "replica-1", nil)
	if err != nil {
		t.Fatalf("waitUntilHealthy() = %v, want nil", err)
	}
	if len(health) != 2 || health["engine"] != "CONTAINER_HEALTH_HEALTHY" || health["router"] != "CONTAINER_HEALTH_HEALTHY" {
		t.Fatalf("health = %v, want both containers healthy by declaration", health)
	}
	if len(probe.calls) != 0 || len(clock.sleeps) != 0 {
		t.Fatalf("calls = %v sleeps = %v, want none", probe.calls, clock.sleeps)
	}
}

func TestWaitUntilHealthyProbesUntilHealthy(t *testing.T) {
	containers := []ContainerSpec{{
		Name: "engine",
		healthCheck: &healthCheck{
			Kind: "http", Port: 8080, IntervalSeconds: 2, TimeoutSeconds: 1,
			StartPeriodSeconds: 10, Retries: 3,
		},
	}}
	allocations := map[string][]PortAllocationBoundary{
		"engine": {{ContainerPort: 8080, HostPort: 31234, HostAddress: "127.0.0.1"}},
	}
	answers := []string{"connection refused", "connection refused", "GET http://... returned HTTP 200"}
	var probe *fakeHealthProbe
	probe = &fakeHealthProbe{answer: func(call probeCall) (bool, string) {
		detail := answers[len(probe.calls)-1]
		return strings.Contains(detail, "200"), detail
	}}
	var reported []string
	clock := &scriptedReplicaClock{}
	health, err := waitUntilHealthy(context.Background(), containers, allocations, probe, nil, nil, clock,
		func(message string) { reported = append(reported, message) }, "replica-1", nil)
	if err != nil {
		t.Fatalf("waitUntilHealthy() = %v, want nil", err)
	}
	if health["engine"] != "CONTAINER_HEALTH_HEALTHY" {
		t.Fatalf("health = %v", health)
	}
	if len(probe.calls) != 3 {
		t.Fatalf("calls = %d, want 3", len(probe.calls))
	}
	if len(reported) != 2 {
		t.Fatalf("reported = %v, want one line per unready round", reported)
	}
	want := "Waiting for health checks: engine: connection refused"
	if reported[0] != want {
		t.Fatalf("reported[0] = %q, want %q", reported[0], want)
	}
	// The poll interval is the minimum effective interval over probed
	// containers: the declared 2s.
	if len(clock.sleeps) != 2 || clock.sleeps[0] != 2.0 {
		t.Fatalf("sleeps = %v, want the effective interval", clock.sleeps)
	}
}

func TestWaitUntilHealthyFailsAfterRetriesWithTheLastProbeDetail(t *testing.T) {
	containers := []ContainerSpec{{
		Name: "engine",
		healthCheck: &healthCheck{
			Kind: "http", Port: 8080, IntervalSeconds: 1, TimeoutSeconds: 1,
			StartPeriodSeconds: 0, Retries: 2,
		},
	}}
	allocations := map[string][]PortAllocationBoundary{
		"engine": {{ContainerPort: 8080, HostPort: 31234, HostAddress: "127.0.0.1"}},
	}
	probe := &fakeHealthProbe{answer: func(call probeCall) (bool, string) {
		return false, "GET http://127.0.0.1:31234/ failed: connection refused"
	}}
	clock := &scriptedReplicaClock{}
	_, err := waitUntilHealthy(context.Background(), containers, allocations, probe, nil, nil, clock,
		func(string) {}, "replica-1", nil)
	if err == nil {
		t.Fatal("a container that never became healthy waited forever")
	}
	var failure *replicaReconciliationError
	ok := errors.As(err, &failure)
	if !ok || failure.Code != healthCheckTimeoutCode {
		t.Fatalf("error = %+v, want the health-check-timeout code", err)
	}
	// The message is what failed, then the Cause line with the last probe's
	// real reason, and no generic advice.
	want := `Inference service replica "replica-1" container "engine" failed its health check ` +
		`2 times in a row after its 0s start period.` + "\nCause: last probe: " +
		`GET http://127.0.0.1:31234/ failed: connection refused`
	if failure.Message != want {
		t.Fatalf("message = %q, want %q", failure.Message, want)
	}
	assertNoGenericAdvice(t, failure.Message)
	if failure.Context["inference_service_replica_id"] != "replica-1" || failure.Context["container_name"] != "engine" {
		t.Fatalf("context = %v, want the replica and container ids", failure.Context)
	}
}

func TestWaitUntilHealthyStartPeriodGrace(t *testing.T) {
	// Failures inside the start period do not count; the first failure after
	// it trips (retries 1).
	containers := []ContainerSpec{{
		Name: "engine",
		healthCheck: &healthCheck{
			Kind: "tcp", Port: 8080, IntervalSeconds: 1, TimeoutSeconds: 1,
			StartPeriodSeconds: 5, Retries: 1,
		},
	}}
	allocations := map[string][]PortAllocationBoundary{
		"engine": {{ContainerPort: 8080, HostPort: 31234, HostAddress: "127.0.0.1"}},
	}
	probe := &fakeHealthProbe{answer: func(call probeCall) (bool, string) {
		return false, "connection refused"
	}}
	clock := &scriptedReplicaClock{}
	_, err := waitUntilHealthy(context.Background(), containers, allocations, probe, nil, nil, clock,
		func(string) {}, "replica-1", nil)
	if err == nil {
		t.Fatal("the container waited forever")
	}
	var failure *replicaReconciliationError
	ok := errors.As(err, &failure)
	if !ok || failure.Code != healthCheckTimeoutCode {
		t.Fatalf("error = %+v, want the health-check-timeout code", err)
	}
	// Five probes inside the grace period (t=0..4) plus the tripping one at
	// t=5: the failure counts only the last.
	if len(probe.calls) != 6 {
		t.Fatalf("calls = %d, want 6 (five inside the start period, one after)", len(probe.calls))
	}
	if !strings.Contains(failure.Message, "failed its health check 1 times in a row after its 5s start period") {
		t.Fatalf("message = %q, want one counted failure after the 5s start period", failure.Message)
	}
}

// A container that exits during the health wait fails the replica at once,
// before any probe and without riding out the start period: the exit code
// is the reason, not a health-check timeout hiding it.
func TestWaitUntilHealthyFailsWhenAContainerExited(t *testing.T) {
	containers := []ContainerSpec{{
		Name: "engine",
		healthCheck: &healthCheck{
			// A start period long enough that the probe path alone would
			// not fail for 900s: the exit is what fails the replica.
			Kind: "http", Port: 8080, IntervalSeconds: 10, Retries: 3, StartPeriodSeconds: 900,
		},
	}}
	inspect := func(ctx context.Context) ([]ContainerStatusObservation, error) {
		return []ContainerStatusObservation{{
			Name:     "engine",
			State:    "CONTAINER_STATE_EXITED",
			ExitCode: 1,
		}}, nil
	}
	probe := &fakeHealthProbe{answer: func(call probeCall) (bool, string) {
		return false, "connection refused"
	}}
	clock := &scriptedReplicaClock{}
	_, err := waitUntilHealthy(context.Background(), containers, nil, probe, inspect, nil, clock,
		func(string) {}, "replica-1", nil)
	var failure *replicaReconciliationError
	if !errors.As(err, &failure) {
		t.Fatalf("waitUntilHealthy() = %v, want a reconciliation error", err)
	}
	if failure.Code != containerExitedCode {
		t.Fatalf("code = %q, want %q", failure.Code, containerExitedCode)
	}
	if !strings.Contains(failure.Message, `container "engine" exited with code 1`) {
		t.Fatalf("message = %q, want the exit code in the reason", failure.Message)
	}
	// The exit is detected before any probe runs.
	if len(probe.calls) != 0 {
		t.Fatalf("calls = %d, want none: the exit fails the replica first", len(probe.calls))
	}
	if len(clock.sleeps) != 0 {
		t.Fatalf("sleeps = %v, want none: the failure is immediate", clock.sleeps)
	}
}

// TestWaitUntilHealthyQuotesTheEnginesLastWordsWhenItExits is the operator's
// deploy whose message said only "exited with code 0" while the engine's log
// held the whole reason: an engine that exits during MODEL_STARTING has its
// final log lines quoted in the failure, so the operator reads why without
// opening the console log or the error report package.
func TestWaitUntilHealthyQuotesTheEnginesLastWordsWhenItExits(t *testing.T) {
	specs := []ContainerSpec{{
		Name: "inference",
		healthCheck: &healthCheck{
			Kind: "http", Port: 8080, IntervalSeconds: 10, Retries: 3, StartPeriodSeconds: 900,
		},
	}}
	inspect := func(ctx context.Context) ([]ContainerStatusObservation, error) {
		return []ContainerStatusObservation{{Name: "inference", State: "CONTAINER_STATE_EXITED", ExitCode: 0}}, nil
	}
	var readFor []string
	readLogs := func(ctx context.Context, containerName string) ([]containers.LogLine, error) {
		readFor = append(readFor, containerName)
		return []containers.LogLine{
			{Text: "Load weight end. avail mem=18.16 GB, mem usage=65.02 GB."},
			{Text: "ValueError: Loaded weights leave no GPU memory for the KV cache under --mem-fraction-static=0.79. Raise --mem-fraction-static above 0.783"},
		}, nil
	}
	_, err := waitUntilHealthy(context.Background(), specs, nil, &fakeHealthProbe{}, inspect, readLogs,
		&scriptedReplicaClock{}, func(string) {}, "replica-1", nil)
	var failure *replicaReconciliationError
	if !errors.As(err, &failure) || failure.Code != containerExitedCode {
		t.Fatalf("waitUntilHealthy() = %v, want the container-exited failure", err)
	}
	for _, want := range []string{
		`container "inference" exited with code 0`,
	} {
		if !strings.Contains(failure.Message, want) {
			t.Fatalf("message = %q, want it to carry %q", failure.Message, want)
		}
	}
	if quote := failure.Context[knownerrors.LogOutput]; !strings.Contains(quote, "Loaded weights leave no GPU memory for the KV cache") {
		t.Fatalf("log output = %q, want the engine's reason", quote)
	}
	if len(readFor) != 1 || readFor[0] != "inference" {
		t.Fatalf("log reads = %v, want one read of the exited container", readFor)
	}
}

// A log that cannot be read is named in the failure instead of the quote, so
// the operator learns why there is no quote.
func TestWaitUntilHealthyNamesAnUnreadableLogWhenTheEngineExits(t *testing.T) {
	specs := []ContainerSpec{{
		Name:        "inference",
		healthCheck: &healthCheck{Kind: "http", Port: 8080, IntervalSeconds: 10, Retries: 3},
	}}
	inspect := func(ctx context.Context) ([]ContainerStatusObservation, error) {
		return []ContainerStatusObservation{{Name: "inference", State: "CONTAINER_STATE_EXITED", ExitCode: 1}}, nil
	}
	readLogs := func(ctx context.Context, containerName string) ([]containers.LogLine, error) {
		return nil, errors.New("Docker API GET /containers/abc/logs returned HTTP 500")
	}
	_, err := waitUntilHealthy(context.Background(), specs, nil, &fakeHealthProbe{}, inspect, readLogs,
		&scriptedReplicaClock{}, func(string) {}, "replica-1", nil)
	if err == nil || !strings.Contains(err.Error(), "its log could not be read: Docker API GET /containers/abc/logs returned HTTP 500") {
		t.Fatalf("waitUntilHealthy() = %v, want the unreadable log named", err)
	}
}

func TestWaitUntilHealthyPortNotPublishedPropagatesImmediately(t *testing.T) {
	containers := []ContainerSpec{{
		Name: "engine",
		healthCheck: &healthCheck{
			Kind: "http", Port: 8080, IntervalSeconds: 1, Retries: 3, StartPeriodSeconds: 0,
		},
	}}
	// No port allocations at all: the executor published nothing.
	clock := &scriptedReplicaClock{}
	_, err := waitUntilHealthy(context.Background(), containers, nil, nil, nil, nil, clock,
		func(string) {}, "replica-1", nil)
	if err == nil {
		t.Fatal("a missing published port was retried")
	}
	var failure *replicaReconciliationError
	ok := errors.As(err, &failure)
	if !ok || failure.Code != portNotPublishedCode {
		t.Fatalf("error = %+v, want the port-not-published code", err)
	}
	if len(clock.sleeps) != 0 {
		t.Fatalf("sleeps = %v, want none: the failure is immediate", clock.sleeps)
	}
}

func TestWaitUntilHealthyPropagatesThePhaseLimit(t *testing.T) {
	containers := []ContainerSpec{{
		Name: "engine",
		healthCheck: &healthCheck{
			Kind: "http", Port: 8080, IntervalSeconds: 1, Retries: 3, StartPeriodSeconds: 0,
		},
	}}
	limitErr := errors.New("phase time limit exceeded")
	clock := &scriptedReplicaClock{}
	_, err := waitUntilHealthy(context.Background(), containers, nil, nil, nil, nil, clock,
		func(string) {}, "replica-1", func() error { return limitErr })
	if !errors.Is(err, limitErr) {
		t.Fatalf("waitUntilHealthy() = %v, want the phase-limit error", err)
	}
}

func TestWaitUntilHealthyReportsEveryPendingContainerSorted(t *testing.T) {
	containers := []ContainerSpec{
		{Name: "zeta", healthCheck: &healthCheck{Kind: "tcp", Port: 9002, IntervalSeconds: 1, Retries: 9, StartPeriodSeconds: 100}},
		{Name: "alpha", healthCheck: &healthCheck{Kind: "tcp", Port: 9001, IntervalSeconds: 1, Retries: 9, StartPeriodSeconds: 100}},
		{Name: "plain"},
	}
	allocations := map[string][]PortAllocationBoundary{
		"zeta":  {{ContainerPort: 9002, HostPort: 31236, HostAddress: "127.0.0.1"}},
		"alpha": {{ContainerPort: 9001, HostPort: 31235, HostAddress: "127.0.0.1"}},
	}
	// Both probed containers fail once, then succeed: the first round's line
	// lists them sorted by name with their details.
	var probe *fakeHealthProbe
	probe = &fakeHealthProbe{answer: func(call probeCall) (bool, string) {
		if len(probe.calls) <= 2 {
			return false, fmt.Sprintf("no listener on %d", call.hostPort)
		}
		return true, "connected"
	}}
	var reported []string
	clock := &scriptedReplicaClock{}
	health, err := waitUntilHealthy(context.Background(), containers, allocations, probe, nil, nil, clock,
		func(message string) { reported = append(reported, message) }, "replica-1", nil)
	if err != nil {
		t.Fatalf("waitUntilHealthy() = %v, want nil", err)
	}
	if health["plain"] != "CONTAINER_HEALTH_HEALTHY" || health["alpha"] != "CONTAINER_HEALTH_HEALTHY" {
		t.Fatalf("health = %v, want every container healthy", health)
	}
	want := "Waiting for health checks: alpha: no listener on 31235, zeta: no listener on 31236"
	if len(reported) != 1 || reported[0] != want {
		t.Fatalf("reported = %v, want exactly %q", reported, want)
	}
}

func TestHostHealthProbeHTTP(t *testing.T) {
	probe := NewHostHealthProbe()
	defer probe.Close()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusOK)
		case "/redirect":
			w.Header().Set("Location", "/ok")
			w.WriteHeader(http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	address := server.Listener.Addr().(*net.TCPAddr)
	healthy, detail := probe.check(context.Background(), "http", "127.0.0.1", address.Port, "/ok", time.Second)
	if !healthy {
		t.Fatalf("healthy = false, detail = %q", detail)
	}
	if detail != fmt.Sprintf("GET http://127.0.0.1:%d/ok returned HTTP 200", address.Port) {
		t.Fatalf("detail = %q, want the 200 line", detail)
	}

	// A 3xx is healthy and is the answer itself: the probe does not follow
	// the redirect.
	healthy, detail = probe.check(context.Background(), "http", "127.0.0.1", address.Port, "/redirect", time.Second)
	if !healthy || detail != fmt.Sprintf("GET http://127.0.0.1:%d/redirect returned HTTP 302", address.Port) {
		t.Fatalf("healthy = %v, detail = %q, want the 302 answer itself", healthy, detail)
	}

	// A 4xx is unhealthy, detail kept.
	healthy, detail = probe.check(context.Background(), "http", "127.0.0.1", address.Port, "/missing", time.Second)
	if healthy || detail != fmt.Sprintf("GET http://127.0.0.1:%d/missing returned HTTP 404", address.Port) {
		t.Fatalf("healthy = %v, detail = %q, want the 404 answer", healthy, detail)
	}

	// A refused connection is the answer, kept in full with the error type.
	healthy, detail = probe.check(context.Background(), "http", "127.0.0.1", 1, "/ok", 100*time.Millisecond)
	if healthy {
		t.Fatal("a refused connection was healthy")
	}
	if !strings.HasPrefix(detail, "GET http://127.0.0.1:1/ok failed (") || !strings.Contains(detail, "connection refused") {
		t.Fatalf("detail = %q, want the complete failure with its type", detail)
	}

	// An empty path means "/".
	healthy, detail = probe.check(context.Background(), "http", "127.0.0.1", address.Port, "", time.Second)
	if healthy || detail != fmt.Sprintf("GET http://127.0.0.1:%d/ returned HTTP 404", address.Port) {
		t.Fatalf("healthy = %v, detail = %q, want the empty path to mean /", healthy, detail)
	}
}

func TestHostHealthProbeTCP(t *testing.T) {
	probe := NewHostHealthProbe()
	defer probe.Close()

	listenConfig := net.ListenConfig{}
	listener, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	// Nothing actionable remains: the test listener is discarded with the test.
	defer func() { _ = listener.Close() }()
	port := listener.Addr().(*net.TCPAddr).Port

	healthy, detail := probe.check(context.Background(), "tcp", "127.0.0.1", port, "", time.Second)
	if !healthy {
		t.Fatalf("healthy = false, detail = %q", detail)
	}
	if detail != fmt.Sprintf("TCP connect to 127.0.0.1:%d succeeded", port) {
		t.Fatalf("detail = %q, want the success line", detail)
	}

	// Nothing listens here: the failure is the answer, kept in full.
	healthy, detail = probe.check(context.Background(), "tcp", "127.0.0.1", 1, "", 100*time.Millisecond)
	if healthy {
		t.Fatal("a refused connect was healthy")
	}
	if !strings.HasPrefix(detail, "TCP connect to 127.0.0.1:1 failed (") || !strings.Contains(detail, "connection refused") {
		t.Fatalf("detail = %q, want the complete failure with its type", detail)
	}
}

func TestRedactSensitiveText(t *testing.T) {
	cases := map[string]struct{ input, want string }{
		"bearer token": {
			input: "auth failed: Bearer eyJhbGciOi.abc.def",
			want:  "auth failed: Bearer [REDACTED]",
		},
		"authorization header": {
			input: "Authorization: Basic dXNlcjpwYXNz",
			want:  "Authorization: Basic [REDACTED]",
		},
		"secret assignment": {
			input: "engine failed (RuntimeError): HF_TOKEN=hf_abc123, tokenizer=v3",
			want:  "engine failed (RuntimeError): HF_TOKEN=[REDACTED], tokenizer=v3",
		},
		"non-secret detail survives": {
			input: "the tokenizer loaded 3 shards on GPU GPU-abc",
			want:  "the tokenizer loaded 3 shards on GPU GPU-abc",
		},
		"url userinfo": {
			input: "pulling from postgres://user:secretpw@registry.example.com/db",
			want:  "pulling from postgres://[REDACTED]@registry.example.com/db",
		},
		"url userinfo with an @ in the password": {
			input: "through HTTP://user:p@ss@word@proxy.example.com:3128",
			want:  "through http://[REDACTED]@proxy.example.com:3128",
		},
		"signed url parameter": {
			input: "download from https://files.example.com/w?X-Amz-Signature=abc&sig=def&ok=1",
			want:  "download from https://files.example.com/w?X-Amz-Signature=[REDACTED]&ok=1&sig=[REDACTED]",
		},
	}
	for name, testCase := range cases {
		if got := redactSensitiveText(testCase.input); got != testCase.want {
			t.Errorf("%s: redactSensitiveText(%q) = %q, want %q", name, testCase.input, got, testCase.want)
		}
	}
}

func TestRedactSensitiveTextBoundsTheResult(t *testing.T) {
	long := strings.Repeat("x", redactionTextLimit+1000)
	redacted := redactSensitiveText(long)
	if len([]rune(redacted)) > redactionTextLimit {
		t.Fatalf("len = %d, want at most %d", len([]rune(redacted)), redactionTextLimit)
	}
	if !strings.HasSuffix(redacted, "...") {
		t.Fatal("the bounded result should end with an ellipsis")
	}
}

func TestRedactSensitiveTextKeepsNonSecretDetail(t *testing.T) {
	message := "GET http://127.0.0.1:31234/health failed (*url.Error): dial tcp 127.0.0.1:31234: connection refused"
	if got := redactSensitiveText(message); got != message {
		t.Fatalf("redactSensitiveText() = %q, want unchanged (no secret shapes)", got)
	}
}
