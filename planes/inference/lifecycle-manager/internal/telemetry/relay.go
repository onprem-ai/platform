package telemetry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	transport "github.com/onprem-ai/platform/contracts/transport/go"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/grpctransport"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
)

// The metrics relay's fixed loopback listener: vmagent writes its samples
// here in plain HTTP, and the lifecycle manager forwards every write over the
// inference node transport's metrics connection to the control-plane machine
// (contracts/inference-node-transport.md). vmagent then holds no certificate
// and no forward proxy setting of its own: the node's one transport carries
// its writes like every other connection, through a TLS inspection proxy
// too. One machine runs one inference node, so the address is fixed and
// probed at start.
//
// It is the node's one TCP listener: the node's other local endpoints are
// Unix sockets, but vmagent's -remoteWrite.url dials TCP only (the pinned
// vmagent 1.150.0's remote write client takes its network from
// -enableTCP6, tcp4 or tcp, and has no unix: form), so the relay stays on
// loopback TCP. We do not put a TCP-to-socket shim in front of it: it would
// be a second listener on the same port.
const (
	// MetricsRelayListenHost is the loopback address the relay binds.
	MetricsRelayListenHost = "127.0.0.1"
	// MetricsRelayListenPort is the port the relay binds.
	MetricsRelayListenPort = 8430
)

// metricsWritePath is the path vmagent writes to on the relay, and the path
// the relay writes to inside the metrics connection: VictoriaMetrics' write
// path, the only one the transport endpoint lets through.
const metricsWritePath = "/api/v1/write"

// relayRequestTimeout bounds one forwarded write end to end; vmagent keeps
// the samples in its on-disk queue and retries a write that failed.
const relayRequestTimeout = 60 * time.Second

// relayBodyLimit bounds one write's body: vmagent's blocks are a few
// megabytes at most, compressed.
const relayBodyLimit = 64 << 20

// MetricsRelay forwards vmagent's writes to the control-plane machine the
// management stream is connected to.
type MetricsRelay struct {
	identity nodeidentity.Directory
	logger   *slog.Logger

	mu        sync.Mutex
	address   string
	proxy     *outboundproxy.Proxy
	transport *http.Transport
	// networkDial replaces the TCP dial under the transport in tests.
	networkDial func(ctx context.Context, address string) (net.Conn, error)
}

// NewMetricsRelay creates the relay; it forwards nothing until it knows the
// control-plane machine.
func NewMetricsRelay(identity nodeidentity.Directory, logger *slog.Logger) *MetricsRelay {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &MetricsRelay{identity: identity, logger: logger}
}

// SetOutboundProxy routes the relay's connection through the node's forward
// proxy from the next connection on.
func (r *MetricsRelay) SetOutboundProxy(proxy *outboundproxy.Proxy) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.proxy = proxy
	r.resetLocked()
}

// FollowControlPlaneMachine moves the writes to the control-plane machine at
// address (host:port, its inference port).
func (r *MetricsRelay) FollowControlPlaneMachine(address string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.address == address {
		return
	}
	r.address = address
	r.resetLocked()
}

// RefreshCredentials makes the next connection read the node's certificate
// again (a renewal, a root rotation).
func (r *MetricsRelay) RefreshCredentials() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resetLocked()
}

// resetLocked drops the connection, so the next write opens one with the
// current machine, proxy and certificate. The caller holds mu.
func (r *MetricsRelay) resetLocked() {
	if r.transport != nil {
		r.transport.CloseIdleConnections()
	}
	r.transport = nil
}

// client is the HTTP/2 client over the metrics connection, and the machine
// it writes to; an empty address while the management stream has connected
// nowhere yet.
func (r *MetricsRelay) client() (*http.Transport, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.address == "" {
		return nil, ""
	}
	if r.transport == nil {
		dialer := grpctransport.ConnectionDialer(transport.ConnectionMetrics, r.identity, r.proxy)
		dialer.NetworkDial = r.networkDial
		address := r.address
		protocols := &http.Protocols{}
		// The inner TLS already negotiated h2: HTTP/2 runs over its
		// plaintext.
		protocols.SetUnencryptedHTTP2(true)
		r.transport = &http.Transport{
			Protocols: protocols,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, address)
			},
			// One connection, kept for as long as it lives.
			MaxConnsPerHost: 1,
		}
	}
	return r.transport, r.address
}

// ServeHTTP forwards one write from vmagent.
func (r *MetricsRelay) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.URL.Path != metricsWritePath || request.Method != http.MethodPost {
		http.Error(writer, "the metrics relay takes POST "+metricsWritePath+" only", http.StatusNotFound)
		return
	}
	client, address := r.client()
	if client == nil {
		// vmagent keeps the samples and retries: the node has not reached
		// a control-plane machine yet.
		http.Error(writer, "this inference node is not connected to a control plane yet", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), relayRequestTimeout)
	defer cancel()
	forwarded, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://inference-node-transport"+metricsWritePath, http.MaxBytesReader(writer, request.Body, relayBodyLimit))
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	for _, name := range []string{"Content-Type", "Content-Encoding", "X-Prometheus-Remote-Write-Version"} {
		if value := request.Header.Get(name); value != "" {
			forwarded.Header.Set(name, value)
		}
	}
	forwarded.ContentLength = request.ContentLength
	response, err := client.RoundTrip(forwarded)
	if err != nil {
		// The reason reaches vmagent's log, and through it the node's
		// metrics connection status.
		r.logger.Warn("a metrics write could not reach the control plane", "control_plane_address", address,
			"error", err.Error())
		http.Error(writer, fmt.Sprintf("the metrics write could not reach the control plane at %s: %v", address, err),
			http.StatusBadGateway)
		return
	}
	defer func() { _ = response.Body.Close() }()
	writer.WriteHeader(response.StatusCode)
	if _, err := io.Copy(writer, io.LimitReader(response.Body, 64<<10)); err != nil {
		r.logger.Warn("a metrics write's answer could not be relayed to vmagent", "error", err.Error())
	}
}

// RunMetricsRelay serves the relay on its loopback address until ctx ends.
func RunMetricsRelay(ctx context.Context, relay *MetricsRelay) error {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp",
		net.JoinHostPort(MetricsRelayListenHost, strconv.Itoa(MetricsRelayListenPort)))
	if err != nil {
		return fmt.Errorf("the metrics relay could not listen on %s:%d: %w",
			MetricsRelayListenHost, MetricsRelayListenPort, err)
	}
	return serveMetricsRelay(ctx, relay, listener)
}

func serveMetricsRelay(ctx context.Context, relay *MetricsRelay, listener net.Listener) error {
	server := &http.Server{Handler: relay, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		// The serving context has ended; the shutdown gets its own bound so
		// a write in flight can finish.
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("the metrics relay stopped: %w", err)
	}
	return nil
}

// relayURL is the URL vmagent writes to.
func relayURL() string {
	return "http://" + net.JoinHostPort(MetricsRelayListenHost, strconv.Itoa(MetricsRelayListenPort)) + metricsWritePath
}
