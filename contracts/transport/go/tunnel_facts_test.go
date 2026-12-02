package transport

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// goingAwayNode is a node whose HTTP/2 server answers one request, then is
// shut down gracefully: it sends GOAWAY, and its connection stays up but
// takes no new stream, the way an inference API tunnel became unusable on
// the dev stack (#159). shutDown starts the shutdown; done is closed when the
// server let go of the connection.
func goingAwayNode(t *testing.T) (tunnel *TunnelTransport, shutDown func(), conn net.Conn) {
	t.Helper()
	nodeSide, controlPlaneSide := net.Pipe()
	protocols := &http.Protocols{}
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{Protocols: protocols, Handler: http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(writer, "ok")
	})}
	listener := &pipeListener{conn: nodeSide, next: make(chan net.Conn, 1), done: make(chan struct{})}
	listener.next <- nodeSide
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	tunnel = NewTunnelTransport(controlPlaneSide)
	t.Cleanup(tunnel.CloseIdleConnections)
	shutDown = func() {
		// Shutdown sends GOAWAY and waits for the connection to become idle;
		// the control plane's side keeps its end open until it closes it.
		go func() { _ = server.Shutdown(context.Background()) }()
	}
	return tunnel, shutDown, controlPlaneSide
}

func getThrough(tunnel http.RoundTripper) (string, error) {
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://inference-node/x", nil)
	if err != nil {
		return "", err
	}
	response, err := tunnel.RoundTrip(request)
	if err != nil {
		return "", err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	return string(body), err
}

// A tunnel connection that takes no new request while it is still up is
// closed, so the node reconnects; the failed request's error, and the
// connection's facts, say what happened to it.
func TestATunnelThatTakesNoRequestsIsClosedWithItsFacts(t *testing.T) {
	tunnel, shutDown, conn := goingAwayNode(t)
	if body, err := getThrough(tunnel); err != nil || body != "ok" {
		t.Fatalf("the first request answered %q, %v", body, err)
	}
	shutDown()

	var failure error
	for failure == nil {
		// Each attempt is joined; the GOAWAY lands between two of them.
		_, failure = getThrough(tunnel)
	}
	for _, want := range []string{"requests sent", "1 failed", "1 in a row", "last answered", "closed for the node to reconnect"} {
		if !strings.Contains(failure.Error(), want) {
			t.Fatalf("the failure %q does not say %q", failure, want)
		}
	}
	facts := tunnel.Facts()
	if facts.TakesRequests || facts.UnusableAt == nil || facts.Unusable == "" || facts.LastSucceededAt == nil ||
		facts.RequestsFailed != 1 || facts.FailingSince == nil {
		t.Fatalf("facts after the connection became unusable: %+v", facts)
	}
	// The connection was closed for the node: reading from it ends.
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("the unusable connection is still open")
	}
}

func TestTheHubKeepsTheFactsOfAnEndedConnection(t *testing.T) {
	hub := NewTunnelHub()
	tunnel := echoNode(t)
	withdraw := hub.Register("node-1", tunnel)
	if _, err := getThrough(tunnel); err != nil {
		t.Fatal(err)
	}
	facts := hub.Facts()
	if len(facts) != 1 || facts[0].Current == nil || facts[0].Current.RequestsSent != 1 || len(facts[0].Ended) != 0 {
		t.Fatalf("facts of a connected node: %+v", facts)
	}
	withdraw()
	facts = hub.Facts()
	if len(facts) != 1 || facts[0].Current != nil || len(facts[0].Ended) != 1 {
		t.Fatalf("facts after the connection ended: %+v", facts)
	}
	ended := facts[0].Ended[0]
	if ended.InferenceNodeID != "node-1" || ended.EndedAt == nil || ended.Ended == "" || ended.RequestsSent != 1 {
		t.Fatalf("the ended connection's facts: %+v", ended)
	}
	for range endedTunnelsKept + 2 {
		hub.Register("node-1", echoNode(t))()
	}
	if kept := len(hub.Facts()[0].Ended); kept != endedTunnelsKept {
		t.Fatalf("the hub keeps %d ended connections, want %d", kept, endedTunnelsKept)
	}
}

func TestTheHubAnswersItsFactsAsJSON(t *testing.T) {
	hub := NewTunnelHub()
	hub.Register("node-1", echoNode(t))
	recorder := httptest.NewRecorder()
	hub.ServeFacts(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodGet, TunnelFactsPath, nil))
	var facts []TunnelNodeFacts
	if err := json.NewDecoder(recorder.Body).Decode(&facts); err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 || facts[0].InferenceNodeID != "node-1" || facts[0].Current == nil || !facts[0].Current.TakesRequests {
		t.Fatalf("the hub answered %+v", facts)
	}
}
