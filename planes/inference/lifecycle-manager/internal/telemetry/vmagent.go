package telemetry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	transport "github.com/onprem-ai/platform/contracts/transport/go"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/processes"
)

// VmagentVersion is the vmagent version the packaged-binary installation
// pins.
const VmagentVersion = "1.150.0"

// ScrapeInterval is how often vmagent scrapes the node's metrics, and how
// long it waits for one answer: vmagent never waits longer for a scrape than
// its interval. An answer that takes longer is a scrape that failed, and
// vmagent then writes none of the node's metric families for that scrape.
const ScrapeInterval = 2 * time.Second

// remoteWriteEnabled reads the desired state's metrics switch. The metrics
// writes go to the control-plane machine the management stream is connected
// to, like every other connection (docs/architecture/network-requirements.md,
// R6), so the control plane names no separate metrics address.
func remoteWriteEnabled(desiredState *platformv1.DesiredState) bool {
	return desiredState.GetConnections().GetMetricsForwardingEnabled()
}

// remoteWriteDestination is what the connection status names for the
// metrics writes to the control-plane machine at controlPlaneAddress
// (host:port, its inference port): the inference node transport's metrics
// connection there.
func remoteWriteDestination(controlPlaneAddress string) string {
	return "https://" + controlPlaneAddress + transport.ConnectionMetrics.Path()
}

// VmagentReconciler owns the lifecycle-manager-owned vmagent process: it
// renders the scrape configuration, writes it atomically, and starts or stops
// the supervised binary from two inputs -- the desired state's metrics switch
// and the control-plane machine the management stream is connected to.
// vmagent writes to the metrics relay on loopback (MetricsRelay), which
// forwards every write over the inference node transport's metrics
// connection with the node's certificate; vmagent itself holds no
// certificate and no proxy setting.
type VmagentReconciler struct {
	dataDirectory     string
	diagnosticsSocket string
	relay             *MetricsRelay
	supervisor        *processes.Supervisor
	vmagentExecutable func() string
	redact            func(string) string

	// mu serializes the inputs and every apply: the desired-state observer
	// and the machine follower both apply.
	mu                  sync.Mutex
	enabled             bool
	controlPlaneAddress string
	configurationHash   string
	// remoteWriteURL is the URL the applied configuration writes to -- the
	// destination the connection report names; empty while vmagent does
	// not run.
	remoteWriteURL string
}

// NewVmagentReconciler creates the reconciler. vmagent scrapes the node's
// metrics endpoint on the diagnostics socket at diagnosticsSocket. The
// vmagentExecutable function resolves the binary path at reconcile time; an
// empty path is a configuration error reported when remote write is first
// requested.
func NewVmagentReconciler(
	dataDirectory string,
	diagnosticsSocket string,
	relay *MetricsRelay,
	vmagentExecutable func() string,
	redact func(string) string,
	supervisor *processes.Supervisor,
) (*VmagentReconciler, error) {
	if diagnosticsSocket == "" {
		return nil, fmt.Errorf("configuring vmagent: no health and status socket to scrape this inference node's metrics from")
	}
	if redact == nil {
		redact = func(text string) string { return text }
	}
	if supervisor == nil {
		var err error
		supervisor, err = processes.New(processes.Dependencies{Start: processes.StartChild, Jitter: rand.Float64, Redact: redact})
		if err != nil {
			return nil, fmt.Errorf("configuring vmagent supervision: %w", err)
		}
	}
	return &VmagentReconciler{
		dataDirectory:     dataDirectory,
		diagnosticsSocket: diagnosticsSocket,
		relay:             relay,
		supervisor:        supervisor,
		vmagentExecutable: vmagentExecutable,
		redact:            redact,
	}, nil
}

// SetOutboundProxy routes the metrics writes through the node's forward
// proxy (the relay's connection; vmagent writes to loopback).
func (r *VmagentReconciler) SetOutboundProxy(proxy *outboundproxy.Proxy) {
	r.relay.SetOutboundProxy(proxy)
}

// AwaitingControlPlaneMachine reports whether the metrics writes are
// switched on but wait for the management stream to connect through a
// control-plane machine: nothing runs yet, and nothing has failed either.
func (r *VmagentReconciler) AwaitingControlPlaneMachine() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.enabled && r.controlPlaneAddress == ""
}

// State reports the supervised vmagent process's state.
func (r *VmagentReconciler) State() processes.State { return r.supervisor.State() }

// Close stops vmagent.
func (r *VmagentReconciler) Close(ctx context.Context) error { return r.supervisor.Close(ctx) }

// Reconcile applies the desired state's metrics switch.
func (r *VmagentReconciler) Reconcile(
	ctx context.Context,
	desiredState *platformv1.DesiredState,
) (processes.State, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.enabled = remoteWriteEnabled(desiredState)
	return r.apply(ctx)
}

// FollowControlPlaneMachine moves the metrics writes to the control-plane
// machine at controlPlaneAddress (host:port), the one the management
// stream connected through.
func (r *VmagentReconciler) FollowControlPlaneMachine(ctx context.Context, controlPlaneAddress string) (processes.State, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.controlPlaneAddress = controlPlaneAddress
	r.relay.FollowControlPlaneMachine(controlPlaneAddress)
	return r.apply(ctx)
}

// RefreshCredentials makes the metrics writes' next connection present the
// node's current certificate and trust bundle (a renewal, a root rotation).
// vmagent itself holds no certificate and keeps running.
func (r *VmagentReconciler) RefreshCredentials(ctx context.Context) (processes.State, error) {
	r.relay.RefreshCredentials()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.apply(ctx)
}

// apply brings the process in line with the inputs: switched off, or no
// machine yet, stops vmagent; a changed configuration (the machine, the
// certificate, the scrape file) rewrites what changed and restarts the
// process; an unchanged one is a no-op. The caller holds mu.
func (r *VmagentReconciler) apply(ctx context.Context) (processes.State, error) {
	if !r.enabled || r.controlPlaneAddress == "" {
		r.configurationHash = ""
		r.remoteWriteURL = ""
		return r.supervisor.Replace(ctx, nil)
	}
	// The relay presents the node's certificate on every connection: a node
	// without one says so here, before vmagent starts writing into nothing.
	if _, err := r.relay.identity.Load(); err != nil {
		return r.supervisor.State(), fmt.Errorf("could not prepare this inference node's certificate for its metrics writes: %w", err)
	}
	destination := remoteWriteDestination(r.controlPlaneAddress)

	configuration := r.renderScrapeConfiguration()
	hash := sha256.New()
	for _, part := range [][]byte{configuration, []byte(relayURL())} {
		hash.Write(part)
		hash.Write([]byte{0})
	}
	configurationHash := hex.EncodeToString(hash.Sum(nil))
	// The destination follows the machine whether or not vmagent restarts:
	// the relay carries the writes, vmagent's own configuration names only
	// the relay.
	r.remoteWriteURL = destination
	if configurationHash == r.configurationHash {
		return r.supervisor.State(), nil
	}

	configurationPath := filepath.Join(r.dataDirectory, "vmagent", "prometheus.yaml")
	queuePath := filepath.Join(r.dataDirectory, "vmagent", "queue")
	if err := writeVmagentConfiguration(configurationPath, configuration); err != nil {
		return r.supervisor.State(), err
	}
	if err := os.MkdirAll(queuePath, 0o700); err != nil {
		return r.supervisor.State(), fmt.Errorf("could not create the vmagent queue directory at %s: %w", queuePath, err)
	}
	if err := os.Chmod(queuePath, 0o700); err != nil { //nolint:gosec // 0o700 is the queue directory's deliberate mode; a directory without the execute bit is unusable, and 0o700 is the restrictive equivalent for a directory
		return r.supervisor.State(), fmt.Errorf("could not restrict the vmagent queue directory at %s: %w", queuePath, err)
	}

	spec := processes.NewSpec("vmagent", r.vmagentExecutable(),
		vmagentArguments(configurationPath, queuePath)...)
	spec.WorkingDirectory = r.dataDirectory
	state, err := r.supervisor.Replace(ctx, &spec)
	if err != nil {
		return state, err
	}
	r.configurationHash = configurationHash
	r.remoteWriteURL = destination
	return state, nil
}

// vmagentArguments are vmagent's flags: the scrape configuration, the
// on-disk queue, no listener of its own, and the one remote write to the
// metrics relay on loopback, which carries it to the control-plane machine.
//
// -httpListenAddr is empty: vmagent then listens on no port (its own
// /metrics, /targets and health pages are not served). Nothing on the node
// or the control plane reads them; vmagent's state reaches the operator
// through the supervised process's state and output. A unix: listen address
// would keep those pages on a socket, but the pinned vmagent (1.150.0) does
// not have it (lib/httpserver gained it after that release).
func vmagentArguments(configurationPath, queuePath string) []string {
	return []string{
		"-promscrape.config=" + configurationPath,
		"-remoteWrite.tmpDataPath=" + queuePath,
		"-remoteWrite.maxDiskUsagePerURL=1073741824",
		"-httpListenAddr=",
		"-remoteWrite.url=" + relayURL(),
	}
}

// ConnectionStatus renders the vmagent state as the connection status the
// snapshot reports, mapping the supervised process's phases onto the
// connection phases and carrying the process's error detail.
func (r *VmagentReconciler) ConnectionStatus() *platformv1.ConnectionStatus {
	state := r.supervisor.State()
	phase := platformv1.ConnectionPhase_CONNECTION_PHASE_UNSPECIFIED
	switch state.Phase {
	case processes.PhaseDisabled:
		phase = platformv1.ConnectionPhase_CONNECTION_PHASE_DISCONNECTED
	case processes.PhaseStarting:
		phase = platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTING
	case processes.PhaseRunning:
		phase = platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED
	case processes.PhaseRetrying:
		phase = platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTING
	case processes.PhaseFailed:
		phase = platformv1.ConnectionPhase_CONNECTION_PHASE_FAILED
	case processes.PhaseStopping:
		phase = platformv1.ConnectionPhase_CONNECTION_PHASE_DISCONNECTED
	}
	// The endpoint is the URL the applied configuration writes to, on the
	// control-plane machine; empty while vmagent does not run.
	r.mu.Lock()
	endpoint := r.remoteWriteURL
	r.mu.Unlock()
	status := &platformv1.ConnectionStatus{
		Kind:      platformv1.ConnectionKind_CONNECTION_KIND_VICTORIA_METRICS,
		Phase:     phase,
		Endpoint:  endpoint,
		ChangedAt: timestamppb.New(state.ChangedAt),
	}
	if state.Detail != "" {
		retryable := state.Phase == processes.PhaseRetrying || state.Phase == processes.PhaseFailed
		errorDetail := &platformv1.ErrorDetail{
			Code:      "vmagent-process-failed",
			Message:   r.redact(state.Detail),
			Retryable: retryable,
			Context:   map[string]string{},
		}
		if state.ExitCode != nil {
			errorDetail.Context["exit_code"] = fmt.Sprintf("%d", *state.ExitCode)
		}
		status.Error = errorDetail
	}
	return status
}

// renderScrapeConfiguration is vmagent's one scrape job: the node's
// /metrics on its diagnostics socket. The __unix_socket__ label makes
// vmagent dial the socket (vmagent 1.148.0 and later); the target address
// only names the scrape URL's host and the instance label.
func (r *VmagentReconciler) renderScrapeConfiguration() []byte {
	return []byte(fmt.Sprintf(
		"global:\n"+
			"  scrape_interval: %s\n"+
			"scrape_configs:\n"+
			"  - job_name: onprem_ai_inference_node\n"+
			"    static_configs:\n"+
			"      - targets: ['inference-node']\n"+
			"        labels:\n"+
			"          __unix_socket__: %s\n",
		ScrapeInterval, strconv.Quote(r.diagnosticsSocket),
	))
}

// writeVmagentConfiguration writes the scrape configuration atomically: a
// fresh temporary file, fsync, rename over the old one, 0600 permissions.
func writeVmagentConfiguration(path string, content []byte) (err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("could not create the vmagent configuration directory at %s: %w", filepath.Dir(path), err)
	}
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil { //nolint:gosec // 0o700 is the configuration directory's deliberate mode; a directory without the execute bit is unusable, and 0o700 is the restrictive equivalent for a directory
		return fmt.Errorf("could not restrict the vmagent configuration directory at %s: %w", filepath.Dir(path), err)
	}
	temporaryPath := filepath.Join(filepath.Dir(path), fmt.Sprintf(".%s.%d.tmp", filepath.Base(path), os.Getpid()))
	defer func() { _ = os.Remove(temporaryPath) }()
	file, err := os.OpenFile(temporaryPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // path built in code from the node's own data directory with a fixed temporary-name pattern; never operator input
	if err != nil {
		return fmt.Errorf("could not create the vmagent scrape configuration at %s: %w", temporaryPath, err)
	}
	// The scrape configuration is a file being written, so a close failure
	// can lose the fsync above: every path closes the file, and a close
	// failure that follows a successful write is returned rather than
	// dropped. The explicit close below still runs before the rename, so
	// the rename installs only a file that closed cleanly; a close failure
	// behind an earlier write or fsync failure keeps the primary reason
	// (the temporary file is removed either way).
	fileClosed := false
	defer func() {
		if fileClosed {
			return
		}
		if closeErr := file.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("could not close the vmagent scrape configuration at %s: %w", temporaryPath, closeErr)
		}
	}()
	if _, err := file.Write(content); err != nil {
		return fmt.Errorf("could not write the vmagent scrape configuration at %s: %w", temporaryPath, err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("could not flush the vmagent scrape configuration at %s: %w", temporaryPath, err)
	}
	if closeErr := file.Close(); closeErr != nil {
		return fmt.Errorf("could not close the vmagent scrape configuration at %s: %w", temporaryPath, closeErr)
	}
	fileClosed = true
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("could not install the vmagent scrape configuration at %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("could not restrict the vmagent scrape configuration at %s: %w", path, err)
	}
	return nil
}
