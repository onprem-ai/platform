// Tests for the collector's read-only Docker surface, over the same
// unix-socket test daemon the engine tests use: the tail query parameter and
// the streaming bound on one side, the closed event window and the
// unparseable-line rule on the other.
package containers

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestContainerLogsTailSendsTheTailParameter(t *testing.T) {
	var seenQuery urlQuery
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.44/containers/c1/logs" && r.URL.Path != "/containers/c1/logs" {
			t.Errorf("path = %q, want /containers/c1/logs", r.URL.Path)
		}
		seenQuery = urlQuery{values: r.URL.Query()}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("line one\nline two\n"))
	})
	payload, err := client.ContainerLogsTail(context.Background(), "c1", 5000)
	if err != nil {
		t.Fatalf("ContainerLogsTail() error = %v", err)
	}
	if seenQuery.value("tail") != "5000" {
		t.Fatalf("tail = %q, want 5000", seenQuery.value("tail"))
	}
	if seenQuery.value("stdout") != "1" || seenQuery.value("stderr") != "1" {
		t.Fatalf("query = %s, want stdout=1 and stderr=1", seenQuery.raw())
	}
	if string(payload) != "line one\nline two\n" {
		t.Fatalf("payload = %q, want the body as it was sent, framing included", payload)
	}
}

func TestContainerLogsTailKeepsTheBoundWhileStreaming(t *testing.T) {
	chunk := strings.Repeat("x", logTailChunkBytes)
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		// Far more than the limit: the read must stop at the bound, not
		// buffer the whole stream and cut it afterwards.
		for written := 0; written < ContainerLogLimitBytes+3*logTailChunkBytes; written += len(chunk) {
			_, _ = w.Write([]byte(chunk))
		}
	})
	payload, err := client.ContainerLogsTail(context.Background(), "c1", 5000)
	if err != nil {
		t.Fatalf("ContainerLogsTail() error = %v", err)
	}
	if len(payload) != ContainerLogLimitBytes {
		t.Fatalf("len(payload) = %d, want exactly the %d-byte bound", len(payload), ContainerLogLimitBytes)
	}
}

func TestContainerLogsTailCarriesStatusAndBodyOnRefusal(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("daemon is confused"))
	})
	_, err := client.ContainerLogsTail(context.Background(), "c1", 5000)
	if err == nil {
		t.Fatal("ContainerLogsTail() should fail on HTTP 500")
	}
	if !strings.Contains(err.Error(), "HTTP 500") || !strings.Contains(err.Error(), "daemon is confused") {
		t.Fatalf("error = %q, want the status and Docker's complete response body", err)
	}
}

func TestDaemonEventsSendsTheClosedWindow(t *testing.T) {
	var seenQuery urlQuery
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.44/events" && r.URL.Path != "/events" {
			t.Errorf("path = %q, want /events", r.URL.Path)
		}
		seenQuery = urlQuery{values: r.URL.Query()}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(
			`{"Type":"container","Action":"die","Actor":{"Attributes":{"name":"vllm"}},"time":1700000000}` + "\n" +
				`{"Type":"network","Action":"destroy","time":1700000060}` + "\n",
		))
	})
	events, err := client.DaemonEvents(context.Background(), 1700000000, 1700000900)
	if err != nil {
		t.Fatalf("DaemonEvents() error = %v", err)
	}
	if seenQuery.value("since") != "1700000000" || seenQuery.value("until") != "1700000900" {
		t.Fatalf("query = %s, want since and until", seenQuery.raw())
	}
	if len(events) != 2 {
		t.Fatalf("len(events) = %d, want 2", len(events))
	}
	if events[0].Action != "die" || events[0].Type != "container" || events[0].ActorName != "vllm" ||
		events[0].OccurredAt == nil || events[0].OccurredAt.Unix() != 1700000000 {
		t.Fatalf("first event = %v, want the die event with its own time", events[0])
	}
}

func TestDaemonEventsTurnsAMalformedLineIntoAnEvent(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{\"Type\":\"container\",\"Action\":\"die\",\"time\":7}\nnot json at all\n"))
	})
	events, err := client.DaemonEvents(context.Background(), 1700000000, 1700000900)
	if err != nil {
		t.Fatalf("DaemonEvents() error = %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("len(events) = %d, want the parsed event and the unparseable one", len(events))
	}
	unparseable := events[1]
	if unparseable.Type != "unparseable" {
		t.Fatalf("Type = %v, want unparseable", unparseable.Type)
	}
	action := unparseable.Action
	// The unparseable event carries the parser's own reason
	// (type and message), exactly as a guarded error does.
	if !strings.Contains(action, "json.SyntaxError") || !strings.Contains(action, "invalid character") {
		t.Fatalf("Action = %q, want the parser's complete reason the line did not parse", action)
	}
	if unparseable.OccurredAt == nil || unparseable.OccurredAt.Unix() != 1700000000 {
		t.Fatalf("time = %v, want the window's start", unparseable.OccurredAt)
	}
}

func TestDaemonEventsNamesANonObjectLine(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("[1, 2, 3]\n"))
	})
	events, err := client.DaemonEvents(context.Background(), 1700000000, 1700000900)
	if err != nil {
		t.Fatalf("DaemonEvents() error = %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("len(events) = %d, want one event", len(events))
	}
	action := events[0].Action
	if !strings.Contains(action, "not an object") || !strings.Contains(action, "[1, 2, 3]") {
		t.Fatalf("Action = %q, want the line named as a non-object", action)
	}
}

func TestDaemonEventsCarriesStatusAndBodyOnRefusal(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("you may not watch events"))
	})
	_, err := client.DaemonEvents(context.Background(), 1700000000, 1700000900)
	if err == nil {
		t.Fatal("DaemonEvents() should fail on HTTP 403")
	}
	if !strings.Contains(err.Error(), "HTTP 403") || !strings.Contains(err.Error(), "you may not watch events") {
		t.Fatalf("error = %q, want the status and Docker's complete response body", err)
	}
}

// urlQuery records one request's query parameters without importing net/url
// at every assertion site.
type urlQuery struct{ values map[string][]string }

func (q urlQuery) value(name string) string {
	if q.values == nil || len(q.values[name]) == 0 {
		return ""
	}
	return q.values[name][0]
}

func (q urlQuery) raw() string {
	rendered := ""
	for name, values := range q.values {
		for _, value := range values {
			if rendered != "" {
				rendered += "&"
			}
			rendered += fmt.Sprintf("%s=%s", name, value)
		}
	}
	return rendered
}
