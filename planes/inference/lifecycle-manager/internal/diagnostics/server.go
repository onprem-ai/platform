// Package diagnostics serves the inference node's health, readiness,
// version, and metrics endpoints on a Unix socket in the node's data
// directory, and is the one place that says how a program on the same
// machine reaches them.
package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"syscall"
	"time"
)

// Snapshot is the runtime state the endpoints report. It is read on every
// request, so implementations must return consistent values cheaply.
type Snapshot struct {
	ManagementConnected bool
	// ControlPlaneAddress is the control plane the management stream is
	// connected to; after a disconnect it stays at the last connected
	// address, and it is nil only before the first connection. Readiness
	// reporting without it sent operators hunting the wrong control plane.
	ControlPlaneAddress *string
	// Initialized is the startup term: the node has loaded its identity and
	// its durable state. Readiness requires it, so a node that cannot finish
	// starting never reports ready.
	Initialized            bool
	InferenceNodeID        string
	DisplayName            string
	DesiredStateRevision   uint64
	MetricsForwarding      *string
	MetricsForwardingError *string
	// ControlPlaneAPIURL is the control plane's admin address from the desired
	// state in force (https://<address>[:port]); nil while the desired state
	// names none. The node never dials it: `onprem-ai-ctl login`
	// reads it as its default address.
	ControlPlaneAPIURL *string
	// Membership is why this node stopped connecting to the control plane
	// for good (the control plane removed it, or it never joined one), as
	// a stable code and the operator's next step; nil while it is a member.
	Membership *Membership
	// ConnectionRefusal is the operator wording of the control plane's
	// last coded refusal of this node's connection; nil when there is none.
	ConnectionRefusal *string
	// RecoveryFallback is why the management stream is connected through
	// an address of the recovery list; nil while it is connected through an
	// announced address (or not connected).
	RecoveryFallback *RecoveryFallback
}

// RecoveryFallback names the announced control-plane addresses this node
// could not reach, and since when, while its connection runs through an
// address it used before.
type RecoveryFallback struct {
	UnreachableAnnouncedAddresses []string `json:"unreachable_announced_addresses"`
	UnreachableSince              string   `json:"unreachable_since"`
}

// Membership is a membership state that stopped the node's connection.
type Membership struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// metricsSource renders the Prometheus exposition, or reports not-ready with
// its reason; ok false — the state before the metrics registry exists —
// serves 503.
type metricsSource func() (body []byte, ok bool)

// Server serves the diagnostics endpoints on one Unix socket.
type Server struct {
	snapshot     func() Snapshot
	metricsValue metricsSource
	version      string
	logger       *slog.Logger
	listener     net.Listener
	http         *http.Server
	maintenance  maintenanceSlot
}

// New creates a server reporting the given snapshot source, metrics source,
// and version.
func New(snapshot func() Snapshot, metrics metricsSource, version string, logger *slog.Logger) *Server {
	if metrics == nil {
		metrics = func() ([]byte, bool) { return nil, false }
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Server{snapshot: snapshot, metricsValue: metrics, version: version, logger: logger}
}

// Listen binds the diagnostics socket at socketPath. The start guard
// (nodeexclusivity) has already removed a socket file a stopped node left
// and refused a live one, so a file still there is a defect the bind names.
// The socket file is readable and writable by its owner only: the service
// account, and root, which connects to any socket. Closing the listener
// removes the file.
func (s *Server) Listen(socketPath string) error {
	if limit := len(syscall.RawSockaddrUnix{}.Path); len(socketPath) >= limit {
		return fmt.Errorf(
			"could not listen on the Unix socket %s for the inference node's health and status endpoints: "+
				"the path is %d characters long, and this operating system allows at most %d; "+
				"set INFERENCE_NODE_DATA_DIRECTORY to a shorter directory",
			socketPath, len(socketPath), limit-1)
	}
	// The bind happens once at startup, before Serve's context exists, so
	// the listen carries the background context through the
	// context-accepting API.
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", socketPath)
	if err != nil {
		return fmt.Errorf("could not listen on the Unix socket %s for the inference node's health and status endpoints: %w", socketPath, err)
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		_ = listener.Close()
		return fmt.Errorf("could not restrict the inference node's health and status socket %s to its owner: %w", socketPath, err)
	}
	s.listener = listener
	return nil
}

// Serve runs the diagnostics endpoints until the context ends, then shuts
// down gracefully with a bounded wait.
func (s *Server) Serve(ctx context.Context) error {
	s.http = &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}

	serveError := make(chan error, 1)
	go func() { serveError <- s.http.Serve(s.listener) }()

	select {
	case <-ctx.Done():
		shutdownContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.http.Shutdown(shutdownContext); err != nil {
			return fmt.Errorf("could not shut down the inference node diagnostics endpoints cleanly: %w", err)
		}
		return nil
	case err := <-serveError:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("the inference node diagnostics endpoints stopped: %w", err)
	}
}

// Handler builds the diagnostics routes. Serve uses it, and tests exercise it.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/readyz", s.handleReadiness)
	mux.HandleFunc("/version", s.handleVersion)
	mux.HandleFunc("/metrics", s.handleMetrics)
	mux.HandleFunc(MaintenanceRequestPath, s.handleMaintenanceRequest)
	mux.HandleFunc(MaintenanceStatusPath, s.handleMaintenanceStatus)
	return withErrorReporting(mux, s.logger)
}

func (s *Server) handleHealth(writer http.ResponseWriter, _ *http.Request) {
	writeJSON(writer, http.StatusOK, healthBody{Status: "healthy"})
}

func (s *Server) handleReadiness(writer http.ResponseWriter, _ *http.Request) {
	snapshot := s.snapshot()
	ready := snapshot.Initialized &&
		snapshot.ManagementConnected && !metricsForwardingFailed(snapshot.MetricsForwarding)
	status := http.StatusServiceUnavailable
	statusText := "not ready"
	if ready {
		status = http.StatusOK
		statusText = "ready"
	}
	writeJSON(writer, status, readinessBody{
		Status:                 statusText,
		Initialized:            snapshot.Initialized,
		ManagementConnected:    snapshot.ManagementConnected,
		ControlPlaneAddress:    snapshot.ControlPlaneAddress,
		MetricsForwarding:      snapshot.MetricsForwarding,
		MetricsForwardingError: snapshot.MetricsForwardingError,
		Membership:             snapshot.Membership,
		ConnectionRefusal:      snapshot.ConnectionRefusal,
		RecoveryFallback:       snapshot.RecoveryFallback,
	})
}

func (s *Server) handleVersion(writer http.ResponseWriter, _ *http.Request) {
	snapshot := s.snapshot()
	writeJSON(writer, http.StatusOK, versionBody{
		InferenceNodeID:          snapshot.InferenceNodeID,
		InferenceNodeDisplayName: snapshot.DisplayName,
		Version:                  s.version,
		ManagementConnected:      snapshot.ManagementConnected,
		DesiredStateRevision:     snapshot.DesiredStateRevision,
		ControlPlaneAPIURL:       snapshot.ControlPlaneAPIURL,
	})
}

func (s *Server) handleMetrics(writer http.ResponseWriter, _ *http.Request) {
	body, ok := s.metricsValue()
	if !ok {
		// An empty 503 body: the exposition text is either there or it is
		// not.
		writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
		writer.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	writer.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	if _, err := writer.Write(body); err != nil {
		// Nothing actionable remains once the response is already being written.
		_ = err
	}
}

// metricsForwardingFailed is the readiness rule: a vmagent in failed or
// retrying makes the node not ready.
func metricsForwardingFailed(metricsForwarding *string) bool {
	return metricsForwarding != nil &&
		(*metricsForwarding == "failed" || *metricsForwarding == "retrying")
}

// The response bodies keep a stable field order and shape — a fixed contract
// for scrapers and curl.
type healthBody struct {
	Status string `json:"status"`
}

type readinessBody struct {
	Status                 string      `json:"status"`
	Initialized            bool        `json:"initialized"`
	ManagementConnected    bool        `json:"management_connected"`
	ControlPlaneAddress    *string     `json:"control_plane_address"`
	MetricsForwarding      *string     `json:"metrics_forwarding"`
	MetricsForwardingError *string     `json:"metrics_forwarding_error"`
	Membership             *Membership `json:"membership"`
	ConnectionRefusal      *string     `json:"connection_refusal"`
	// RecoveryFallback is set while the connection runs through a
	// recovery-list address: the announced addresses it could not reach
	// and since when; null otherwise.
	RecoveryFallback *RecoveryFallback `json:"recovery_fallback"`
}

type versionBody struct {
	InferenceNodeID          string `json:"inference_node_id"`
	InferenceNodeDisplayName string `json:"inference_node_display_name"`
	Version                  string `json:"version"`
	ManagementConnected      bool   `json:"management_connected"`
	DesiredStateRevision     uint64 `json:"desired_state_revision"`
	// The control plane's admin address, null while the desired state names none.
	ControlPlaneAPIURL *string `json:"control_plane_api_url"`
}

func writeJSON(writer http.ResponseWriter, status int, body any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	if err := json.NewEncoder(writer).Encode(body); err != nil {
		// Nothing actionable remains once the response is already being written.
		_ = err
	}
}
