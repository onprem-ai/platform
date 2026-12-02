package publicaddress

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func echoServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server
}

func TestAskAnswersTheEchoedAddress(t *testing.T) {
	server := echoServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != sourceAddressPath || r.Method != http.MethodGet {
			t.Errorf("asked %s %s, want GET %s", r.Method, r.URL.Path, sourceAddressPath)
		}
		_, _ = w.Write([]byte(`{"source_address":"198.51.100.20","family":"ipv4"}`))
	})
	address, err := New(server.URL+"/", nil, nil).ask(context.Background())
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if address.String() != "198.51.100.20" {
		t.Fatalf("address = %s, want 198.51.100.20", address)
	}
}

func TestAskUnmapsAnIPv4MappedAddress(t *testing.T) {
	server := echoServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"source_address":"::ffff:203.0.113.9"}`))
	})
	address, err := New(server.URL, nil, nil).ask(context.Background())
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if address.String() != "203.0.113.9" {
		t.Fatalf("address = %s, want 203.0.113.9", address)
	}
}

func TestAskRefusesAnAddressThatIsNotPublic(t *testing.T) {
	// 10.0.0.203 is what a license server behind an untrusted reverse proxy
	// answers for every caller: its own proxy, never this node.
	for _, echoed := range []string{"10.0.0.203", "192.168.0.147", "127.0.0.1", "fe80::1", "100.64.0.9", "::ffff:10.0.0.203"} {
		server := echoServer(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"source_address":"` + echoed + `","family":"ipv4"}`))
		})
		address, err := New(server.URL, nil, nil).ask(context.Background())
		if err == nil {
			t.Errorf("echoed %s: Ask answered %s, want a refusal", echoed, address)
			continue
		}
		if !strings.Contains(err.Error(), "not a public address") {
			t.Errorf("echoed %s: error %q does not say why", echoed, err)
		}
	}
}

func TestAskKeepsTheStatusAndTheResponseDetail(t *testing.T) {
	server := echoServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"detail":"Not Found"}`))
	})
	_, err := New(server.URL, nil, nil).ask(context.Background())
	if err == nil {
		t.Fatal("Ask succeeded against a 404")
	}
	for _, want := range []string{sourceAddressPath, "HTTP 404", `"detail":"Not Found"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

func TestAskRefusesAnAnswerThatIsNotAnAddress(t *testing.T) {
	for _, body := range []string{`{"source_address":"unknown"}`, `{}`, `not json`} {
		server := echoServer(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		})
		if address, err := New(server.URL, nil, nil).ask(context.Background()); err == nil {
			t.Errorf("body %s: Ask answered %s, want an error", body, address)
		}
	}
}

func TestAskRedactsCredentialsInTheResponseDetail(t *testing.T) {
	server := echoServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`upstream said Authorization: Bearer abc.def.ghi`))
	})
	_, err := New(server.URL, nil, nil).ask(context.Background())
	if err == nil {
		t.Fatal("Ask succeeded against a 502")
	}
	if strings.Contains(err.Error(), "abc.def.ghi") {
		t.Fatalf("error %q leaks the bearer token", err)
	}
	if !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("error %q lost the status", err)
	}
}

// syncBuffer is a log sink the observer's goroutine and the test share.
type syncBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

// roundTripFunc answers requests in-process, so the observer's loop runs
// inside a synctest bubble with no real network.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func answer(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{},
	}
}

func TestRunKeepsTheLatestAnswerAndLogsARepeatedFailureOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type scripted struct {
			status int
			body   string
		}
		var mu sync.Mutex
		script := []scripted{
			{http.StatusNotFound, `{"detail":"Not Found"}`},
			{http.StatusNotFound, `{"detail":"Not Found"}`},
			{http.StatusOK, `{"source_address":"198.51.100.20","family":"ipv4"}`},
			{http.StatusServiceUnavailable, `down`},
		}
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			next := script[0]
			if len(script) > 1 {
				script = script[1:]
			}
			return answer(next.status, next.body), nil
		})}
		logs := &syncBuffer{}
		observer := New("https://license.invalid", client, slog.New(slog.NewTextHandler(logs, nil)))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go observer.Run(ctx)

		synctest.Wait()
		if got := observer.ObservedPublicAddress(); got != nil {
			t.Fatalf("after a failure the address is %v, want none", got)
		}
		time.Sleep(defaultInterval)
		synctest.Wait()
		if count := strings.Count(logs.String(), "could not learn"); count != 1 {
			t.Fatalf("a repeated failure logged %d times, want once:\n%s", count, logs)
		}

		time.Sleep(defaultInterval)
		synctest.Wait()
		observed := observer.ObservedPublicAddress()
		if observed == nil || observed.GetAddress() != "198.51.100.20" {
			t.Fatalf("observed = %v, want 198.51.100.20", observed)
		}
		observedAt := observed.GetObservedAt().AsTime()

		// A later failure keeps the previous answer; its time says how old it is.
		time.Sleep(defaultInterval)
		synctest.Wait()
		kept := observer.ObservedPublicAddress()
		if kept == nil || kept.GetAddress() != "198.51.100.20" || !kept.GetObservedAt().AsTime().Equal(observedAt) {
			t.Fatalf("after a failure the answer became %v, want the previous one kept", kept)
		}
		cancel()
		synctest.Wait()
	})
}
