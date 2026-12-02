package main

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	transport "github.com/onprem-ai/platform/contracts/transport/go"
)

// The metadata the services behind read the inference node from: the
// certificate the inner TLS verified, URL-escaped PEM, and the node's
// address. The endpoint always replaces both, so a value an inference node
// sent itself never arrives (the same contract the services keep with the
// edge proxy, control_plane.inference_node_membership).
const (
	certificateHeader  = "X-Inference-Node-Certificate"
	forwardedForHeader = "X-Forwarded-For"
)

// Upstreams is where each logical connection's HTTP/2 streams go, on the
// compose network.
type Upstreams struct {
	Enrollment         string
	Management         string
	InferenceAPITunnel string
	Metrics            string
}

func (u Upstreams) of(connection transport.Connection) (string, error) {
	switch connection {
	case transport.ConnectionEnrollment:
		return u.Enrollment, nil
	case transport.ConnectionManagement, transport.ConnectionFileTransfers:
		return u.Management, nil
	case transport.ConnectionInferenceAPITunnel:
		return u.InferenceAPITunnel, nil
	case transport.ConnectionMetrics:
		return u.Metrics, nil
	}
	return "", fmt.Errorf("no upstream for the %s connection", connection)
}

// metricsWritePath is the one path the metrics connection reaches:
// VictoriaMetrics' write path, never its query, export or administration API.
const metricsWritePath = "/api/v1/write"

// upstreamDialTimeout bounds the connection to a service on the compose
// network.
const upstreamDialTimeout = 10 * time.Second

// forwarder serves one accepted inference node connection: its HTTP/2
// streams, each forwarded to the connection's upstream over one HTTP/2
// connection that lives as long as the node's. One upstream connection per
// node connection keeps the affinity a management stream needs: every
// stream of one node connection reaches the same control-plane backend
// instance, as it did through the edge proxy.
type forwarder struct {
	accepted    *transport.AcceptedConn
	upstream    string
	certificate string
	forwarded   string
	identity    *fileIdentity
	logger      *slog.Logger
}

func newForwarder(accepted *transport.AcceptedConn, upstream, forwardedFor string, identity *fileIdentity, logger *slog.Logger) *forwarder {
	escaped := ""
	if accepted.InferenceNodeCertificate != nil {
		escaped = escapeCertificate(pem.EncodeToMemory(&pem.Block{
			Type: "CERTIFICATE", Bytes: accepted.InferenceNodeCertificate.Raw,
		}))
	}
	return &forwarder{
		accepted:    accepted,
		upstream:    upstream,
		certificate: escaped,
		forwarded:   forwardedFor,
		identity:    identity,
		logger:      logger,
	}
}

// serve runs until the node connection ends.
func (f *forwarder) serve() {
	// The gRPC services speak plain HTTP/2; VictoriaMetrics' write path speaks
	// HTTP/1.1 only, and a write is one request, so it needs no affinity.
	upstreamProtocols := &http.Protocols{}
	if f.accepted.Connection() == transport.ConnectionMetrics {
		upstreamProtocols.SetHTTP1(true)
	} else {
		upstreamProtocols.SetUnencryptedHTTP2(true)
	}
	upstreamTransport := &http.Transport{
		Protocols: upstreamProtocols,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			dialer := net.Dialer{Timeout: upstreamDialTimeout}
			return dialer.DialContext(ctx, network, address)
		},
		// One connection for the node connection's whole life.
		MaxConnsPerHost: 1,
		// A stream waits on the window of its own HTTP/2 connection; the
		// service decides how long a call may run.
		ResponseHeaderTimeout: 0,
	}
	defer upstreamTransport.CloseIdleConnections()

	target := &url.URL{Scheme: "http", Host: f.upstream}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			request.SetURL(target)
			request.Out.Host = f.upstream
			request.Out.Header.Del(certificateHeader)
			request.Out.Header.Del(forwardedForHeader)
			request.Out.Header.Del("Forwarded")
			if f.certificate != "" {
				request.Out.Header.Set(certificateHeader, f.certificate)
			}
			if f.forwarded != "" {
				request.Out.Header.Set(forwardedForHeader, f.forwarded)
			}
		},
		Transport: upstreamTransport,
		// gRPC streams: every frame is passed on as it arrives.
		FlushInterval: -1,
		ErrorHandler: func(writer http.ResponseWriter, request *http.Request, err error) {
			f.logger.Warn("a call from an inference node could not reach its service",
				"inference_node_id", f.accepted.InferenceNodeID, "connection", string(f.accepted.Connection()),
				"path", request.URL.Path, "upstream", f.upstream, "error", err.Error())
			writeGRPCUnavailable(writer, fmt.Sprintf(
				"The control plane's %s service did not answer (%v); the inference node retries on its own.",
				f.accepted.Connection(), err))
		},
	}
	var handler http.Handler = proxy
	if f.accepted.Connection() == transport.ConnectionMetrics {
		handler = f.metricsOnly(proxy)
	}
	// The node speaks HTTP/2 inside its connection, whatever the service
	// behind speaks.
	protocols := &http.Protocols{}
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{
		Protocols:         protocols,
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
		ErrorLog:          slog.NewLogLogger(f.logger.Handler(), slog.LevelWarn),
	}
	listener := newOneConnListener(f.accepted)
	go func() {
		<-f.accepted.Done()
		_ = server.Close()
	}()
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		f.logger.Warn("an inference node connection ended", "inference_node_id", f.accepted.InferenceNodeID,
			"connection", string(f.accepted.Connection()), "error", err.Error())
	}
	_ = f.accepted.Close()
}

// metricsOnly lets through the metrics write path, POST only, from a node
// whose certificate is not revoked. VictoriaMetrics checks nothing itself,
// so this check is the only one on the path (as the edge proxy's was).
func (f *forwarder) metricsOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch {
		case request.URL.Path != metricsWritePath:
			http.Error(writer, "the metrics connection carries only "+metricsWritePath, http.StatusNotFound)
		case request.Method != http.MethodPost:
			http.Error(writer, "the metrics write path takes POST only", http.StatusMethodNotAllowed)
		case f.accepted.InferenceNodeCertificate == nil || f.identity.Revoked(f.accepted.InferenceNodeCertificate):
			http.Error(writer, "this inference node's certificate is revoked; join it again with a new join "+
				"token from Servers, Add Inference Node", http.StatusForbidden)
		default:
			next.ServeHTTP(writer, request)
		}
	})
}

// escapeCertificate URL-escapes a PEM certificate the way nginx's
// $ssl_client_escaped_cert does: every byte but the unreserved ones, a space
// as %20. Both readers decode it exactly: Python's urllib unquote (the
// backend and the API gateway) and Go's QueryUnescape (the tests). A "+" in
// the base64 must be escaped, or a query-style decoder reads it as a space.
func escapeCertificate(certificatePEM []byte) string {
	return strings.ReplaceAll(url.QueryEscape(string(certificatePEM)), "+", "%20")
}

// writeGRPCUnavailable answers a call in gRPC, the language the node speaks:
// UNAVAILABLE with the reason.
func writeGRPCUnavailable(writer http.ResponseWriter, message string) {
	writer.Header().Set("Content-Type", "application/grpc")
	writer.Header().Set("Grpc-Status", "14")
	writer.Header().Set("Grpc-Message", url.PathEscape(message))
	writer.WriteHeader(http.StatusOK)
}

// forwardedForOf is the inference node's address as the edge proxy wrote it
// on the upgrade request, or the connection's peer when there is none.
func forwardedForOf(request *http.Request) string {
	if value := strings.TrimSpace(request.Header.Get(forwardedForHeader)); value != "" {
		return strings.TrimSpace(strings.SplitN(value, ",", 2)[0])
	}
	host, _, err := net.SplitHostPort(request.RemoteAddr)
	if err != nil {
		return request.RemoteAddr
	}
	return host
}

// oneConnListener hands one established connection to an http.Server.
type oneConnListener struct {
	conn net.Conn
	next chan net.Conn
	done chan struct{}
}

func newOneConnListener(conn net.Conn) *oneConnListener {
	listener := &oneConnListener{conn: conn, next: make(chan net.Conn, 1), done: make(chan struct{})}
	listener.next <- conn
	return listener
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.next:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *oneConnListener) Close() error {
	select {
	case <-l.done:
	default:
		close(l.done)
	}
	return nil
}

func (l *oneConnListener) Addr() net.Addr { return l.conn.LocalAddr() }
