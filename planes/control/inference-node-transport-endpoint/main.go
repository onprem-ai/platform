// Command inference-node-transport-endpoint ends the inference node
// transport on the control plane (contracts/inference-node-transport.md):
// it accepts the WebSocket upgrades the edge proxy passes on from the
// inference port, ends the inner TLS with the node's certificate, and
// forwards every HTTP/2 stream of a node connection in plaintext to the
// service behind it, with the verified certificate and the node's address in
// the metadata the services read.
//
// The services behind (the backend's gRPC servers, the API gateway,
// VictoriaMetrics) keep their own checks: revocation and removed nodes for
// every gRPC call. Only the metrics writes, which VictoriaMetrics does not
// check, are refused here for a revoked certificate.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	transport "github.com/onprem-ai/platform/contracts/transport/go"
)

// connectionsPerSecond is how many new inference node connections the
// endpoint admits per second; the rest are refused cheaply, before the inner
// TLS handshake, with a random Retry-After (the plan, decision 11). To be
// confirmed by a load test of the handshake rate.
const connectionsPerSecond = 200

func main() {
	listen := flag.String("listen", ":8460", "the address the edge proxy forwards inference node upgrades to")
	certificates := flag.String("certificate-directory", "/var/lib/onprem-ai/edge-certificates",
		"the certificate writer's directory: this endpoint's certificate, the trust bundle and the revoked serials")
	enrollment := flag.String("enrollment-upstream", "backend:8453", "the joining service (gRPC, plaintext HTTP/2)")
	management := flag.String("management-upstream", "backend:8451",
		"the management stream, file transfer and leaving service (gRPC, plaintext HTTP/2)")
	tunnel := flag.String("inference-api-tunnel-upstream", "api-gateway:8452", "the inference API tunnel (gRPC, plaintext HTTP/2)")
	metrics := flag.String("metrics-upstream", "victoria-metrics:8428", "VictoriaMetrics, for the metrics writes")
	requests := flag.String("tunnel-request-listen", ":8461",
		"the address the API gateway sends requests to inference nodes to (the compose network only)")
	requestAddress := flag.String("tunnel-request-address", "inference-node-transport-endpoint:8461",
		"this endpoint's request listener as the API gateway reaches it, named on every inference API tunnel")
	health := flag.Bool("health", false, "check that the endpoint answers on -listen and exit (the container health check)")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if *health {
		os.Exit(checkHealth(*listen))
	}
	endpoint := &endpoint{
		identity: newFileIdentity(*certificates),
		upstreams: Upstreams{
			Enrollment: *enrollment, Management: *management,
			InferenceAPITunnel: *tunnel, Metrics: *metrics,
		},
		logger:          logger,
		hub:             transport.NewTunnelHub(),
		requestListener: *requestAddress,
	}
	endpoint.acceptor = &transport.Acceptor{
		Identity:  endpoint.identity,
		Admission: transport.NewRateAdmission(connectionsPerSecond),
	}

	server := &http.Server{
		Addr:              *listen,
		Handler:           endpoint.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	requestServer := requestListenerServer(*requests, endpoint.hub, logger)
	go func() {
		<-ctx.Done()
		_ = requestServer.Close()
	}()
	go func() {
		if err := requestServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("the inference node transport endpoint could not listen for the API gateway's requests",
				"address", *requests, "error", err.Error())
			stop()
		}
	}()
	logger.Info("the inference node transport endpoint listens", "address", *listen, "tunnel_requests", *requests,
		"certificate_directory", *certificates)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("the inference node transport endpoint could not listen", "address", *listen, "error", err.Error())
		stop()
		os.Exit(1) //nolint:gocritic // stop() ran above; nothing else is deferred that must run
	}
}

type endpoint struct {
	acceptor  *transport.Acceptor
	identity  *fileIdentity
	upstreams Upstreams
	logger    *slog.Logger
	// hub reaches each connected node's inference API tunnel, for the API
	// gateway's requests; requestListener is its address as the gateway
	// reaches it.
	hub             *transport.TunnelHub
	requestListener string
}

// healthPath answers the container health check: the endpoint listens and
// holds a readable certificate set.
const healthPath = "/healthz"

func (e *endpoint) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(transport.PathPrefix, e.accept)
	mux.HandleFunc("GET "+transport.TunnelFactsPath, e.hub.ServeFacts)
	mux.HandleFunc(healthPath, func(writer http.ResponseWriter, _ *http.Request) {
		if _, err := e.identity.Certificate(); err != nil {
			http.Error(writer, err.Error(), http.StatusServiceUnavailable)
			return
		}
		_, _ = writer.Write([]byte("ok\n"))
	})
	return mux
}

func (e *endpoint) accept(writer http.ResponseWriter, request *http.Request) {
	forwardedFor := forwardedForOf(request)
	accepted, err := e.acceptor.Accept(writer, request)
	if err != nil {
		e.logger.Warn("an inference node connection was refused", "address", forwardedFor,
			"path", request.URL.Path, "error", err.Error())
		return
	}
	upstream, err := e.upstreams.of(accepted.Connection())
	if err != nil {
		e.logger.Error("an accepted connection has no upstream", "connection", string(accepted.Connection()),
			"error", err.Error())
		_ = accepted.Close()
		return
	}
	e.logger.Info("an inference node connected", "inference_node_id", accepted.InferenceNodeID,
		"connection", string(accepted.Connection()), "address", forwardedFor)
	go func() {
		if accepted.Connection() == transport.ConnectionInferenceAPITunnel {
			(&tunnelBridge{
				accepted: accepted, hub: e.hub, gatewayAddress: upstream,
				requestListener: e.requestListener, forwardedFor: forwardedFor, logger: e.logger,
			}).serve()
		} else {
			newForwarder(accepted, upstream, forwardedFor, e.identity, e.logger).serve()
		}
		reason := "closed"
		if ended := accepted.Ended(); ended != nil {
			reason = ended.Error()
		}
		e.logger.Info("an inference node connection ended", "inference_node_id", accepted.InferenceNodeID,
			"connection", string(accepted.Connection()), "address", forwardedFor, "reason", reason)
	}()
}

// checkHealth asks the running endpoint's health path; 0 when it answers 200.
func checkHealth(listen string) int {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if host == "" {
		host = "127.0.0.1"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		"http://"+net.JoinHostPort(host, port)+healthPath, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	response, err := client.Do(request)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "the endpoint answered", response.Status)
		return 1
	}
	return 0
}
