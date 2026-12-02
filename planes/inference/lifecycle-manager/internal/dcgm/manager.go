// The node-managed DCGM exporter container: pulled by digest, started with
// the GPUs attached, scraped on an interval, its health events recorded in
// the audit ledger and as error reports, and stopped at shutdown. The
// manager is started conditionally — only when the detection chain reports
// the NVIDIA driver usable and Docker available — and on every other node
// it is never constructed, which is the "not an error" rule for
// the capability (docs/architecture/hardware-detection.md).

package dcgm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
)

// ManagerDependencies carries what the manager needs from the composition
// root: the same Docker client the node's own container work uses, the
// devices the detection chain found (the GPUs the exporter is attached to),
// the pinned exporter image, the scrape cadence, the audit recorder the
// health events write through, and this node's data directory, where the
// exporter's counters file is written before the container starts.
type ManagerDependencies struct {
	// Client is the Docker Engine API client; the manager never closes it
	// (the composition root owns it).
	Client containers.DockerClient
	// Devices are the identity-resolved compute devices (the GPUs).
	Devices []domain.ComputeDevice
	// ImageReference is the pinned DCGM exporter image, tag and digest.
	ImageReference string
	// ScrapeInterval is the interval between scrapes.
	ScrapeInterval time.Duration
	// ScrapeTimeout bounds one scrape's HTTP request.
	ScrapeTimeout time.Duration
	// Recorder is the node's audit ledger recorder; nil means the ledger is
	// unavailable and every health event is logged instead of recorded.
	Recorder *audit.Recorder
	// DataDirectory is this inference node's data directory, where the
	// manager writes the exporter's counters file (the node-owned counter
	// set the exporter container is pointed at).
	DataDirectory string
}

// The exporter container's fixed identity on this host: one name, the
// node's ownership label (a key and a value, so Docker's label filter,
// which splits "key=value" at its first '=', can select it), and the
// loopback port the exporter publishes its metrics on.
//
// We do not put the '=' inside the label key: Docker accepts such a key on
// create, but no label filter can ever match it, so the leftover sweep and
// the shutdown found nothing and a container outlived its node. The sweep
// also matches the fixed name, so a container created under that old key
// is still removed.
const (
	containerName                = "onprem-ai-dcgm-exporter"
	containerOwnershipLabelKey   = "onprem-ai.inference-node/owned-by"
	containerOwnershipLabelValue = "dcgm-health-monitoring"
	// containerOwnershipLabel is the Docker label filter selecting the
	// exporter container: "key=value".
	containerOwnershipLabel = ContainerOwnershipLabel
	exporterMetricsPort     = 9400
	exporterMetricsAddress  = "http://127.0.0.1:9400/metrics"
	startupWaitTotal        = 30 * time.Second
	startupWaitPollInterval = 500 * time.Millisecond
	// exporterLogExcerptLines bounds the excerpt of a failed exporter's log
	// that rides in the start-failure reason: the last lines state the
	// exporter's own error (an unknown counter field, a driver refusal);
	// the whole log stays in Docker's own log until the container is removed.
	exporterLogExcerptLines = 10
)

// ContainerOwnershipLabel selects the exporter container by its "key=value"
// Docker label filter. Exported for the node's uninstall, which removes the
// container by the same label the node's own leftover sweep finds it by.
const ContainerOwnershipLabel = "onprem-ai.inference-node/owned-by=dcgm-health-monitoring"

// Manager owns the DCGM exporter container's lifecycle on this node.
type Manager struct {
	deps   ManagerDependencies
	log    *slog.Logger
	client *http.Client
	// metricsAddress is where the exporter's exposition is scraped from;
	// the composition root never overrides the loopback default, tests do.
	metricsAddress string
	// stopOnce makes Stop idempotent: the stop channel is closed exactly
	// once however many times Stop is called (a deferred Stop and an
	// explicit one can race at shutdown; the second close once panicked).
	stopOnce sync.Once
	mu       sync.Mutex
	lastSeen map[string]float64
	// healthSamples are the per-GPU samples of the most recent successful
	// scrape, and lastScrapeSucceeded says whether the scrape after them
	// answered. Together they are the snapshot the metrics exposition reads
	// (HealthSnapshot below), so the exporter's values exist as series
	// beside the events they already derive. A failed scrape flips
	// lastScrapeSucceeded and leaves the samples untouched: the last good
	// scrape's values stay the last known ones.
	healthSamples []deviceSample
	// unconsumedFamiliesKey is the sorted, comma-joined set of families the
	// last scrape stated that this node does not read; the log line naming
	// them is written only when it changes.
	unconsumedFamiliesKey string
	lastScrapeSucceeded   bool
	stop                  chan struct{}
	stopped               sync.WaitGroup
}

// NewManager creates the manager. The caller decides it should exist: the
// composition root constructs it only when the detection chain reports the
// NVIDIA driver usable and Docker available, so the manager never has to
// re-derive its own gate.
func NewManager(deps ManagerDependencies, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if deps.ScrapeInterval <= 0 {
		deps.ScrapeInterval = 30 * time.Second
	}
	if deps.ScrapeTimeout <= 0 {
		deps.ScrapeTimeout = 5 * time.Second
	}
	return &Manager{
		deps:           deps,
		log:            logger,
		client:         &http.Client{Timeout: deps.ScrapeTimeout},
		metricsAddress: exporterMetricsAddress,
		lastSeen:       map[string]float64{},
		stop:           make(chan struct{}),
	}
}

// Start makes the exporter container run on this host: pull the pinned
// image when it is not present, remove a leftover container from a previous
// boot, install the exporter's counters file in the node's data directory,
// create and start the container with the GPUs attached and the counters
// file bind-mounted read-only, wait until it answers on the metrics port,
// and start the scrape loop. A failure returns with the complete reason —
// the caller logs it and the node continues; health monitoring is a
// non-blocking capability, never a reason a node refuses to
// serve.
func (m *Manager) Start(ctx context.Context) error {
	// Pull the pinned image when it is not already present. The pull is the
	// bounded background work of the exporter's startup; a
	// digest-pinned reference means what lands is what was verified.
	pullCtx, cancel := context.WithTimeout(ctx, containers.DockerCallTimeout)
	defer cancel()
	_, inspectErr := m.deps.Client.InspectImage(pullCtx, m.deps.ImageReference)
	if inspectErr != nil {
		if !isNotFound(inspectErr) {
			m.log.WarnContext(ctx, "the DCGM exporter image could not be checked",
				"image", m.deps.ImageReference, "error", inspectErr.Error())
		}
		if err := m.pull(pullCtx); err != nil {
			return fmt.Errorf(
				"could not obtain the pinned DCGM exporter image %s: %w; hardware health "+
					"monitoring stays off on this node and inference is unaffected: make sure "+
					"this host can reach its image registry and restart this node to retry",
				m.deps.ImageReference, err)
		}
	}

	// A leftover container from a previous boot (an unclean shutdown) is
	// removed and started fresh; the exporter is stateless, so nothing is
	// lost.
	if err := m.removeLeftover(ctx); err != nil {
		return fmt.Errorf(
			"could not clean up the DCGM exporter container a previous boot left: %w; "+
				"remove the container %s with Docker on this host and restart this node",
			err, containerName)
	}

	// The exporter's counters file is installed before the container exists,
	// because the container is created with it bind-mounted: the embedded
	// counter set — the image's defaults plus the four NVLink error
	// counters — written into the node's data directory the way every other
	// node-owned file is.
	countersPath, err := writeExporterCounters(m.deps.DataDirectory)
	if err != nil {
		return fmt.Errorf(
			"could not install the DCGM exporter's counters file in this node's data "+
				"directory: %w; hardware health monitoring stays off on this node and "+
				"inference is unaffected: check that this node's data directory exists, is "+
				"writable, and has space, then restart this node to retry",
			err)
	}

	if err := m.createAndStart(ctx, countersPath); err != nil {
		return fmt.Errorf(
			"could not start the DCGM exporter container: %w; hardware health monitoring stays "+
				"off on this node and inference is unaffected; the reason above is Docker's own; "+
				"the container detection debug guide lists the fixes",
			err)
	}
	if err := m.waitForMetrics(ctx); err != nil {
		// The exporter's own error rides along before the container goes: an
		// exporter that exits at startup (an unknown counter field, a driver
		// that will not talk to it) says why in its log, and removing the
		// container removes the log. The excerpt is bounded; a log that cannot
		// be read costs the excerpt, never the reason.
		excerpt := m.exporterLogExcerpt(ctx)
		_ = m.stopContainer(context.Background())
		reason := fmt.Sprintf(
			"the DCGM exporter container started but never answered on its metrics port: %s; "+
				"hardware health monitoring stays off on this node and inference is unaffected",
			err)
		if strings.Contains(excerpt, containerCountersPath+": permission denied") {
			// The exporter may not read the counters file this node wrote:
			// on a machine that enforces SELinux on containers, the file's
			// directory lacks the label containers may read.
			reason += fmt.Sprintf("; the exporter may not read its counters file %s, which happens when "+
				"the machine enforces SELinux and the file lacks the label containers may read. "+
				"Run sudo restorecon -R %s on the inference node, then restart it with sudo onprem-ai-node stop and sudo onprem-ai-node start",
				exporterCountersHostPath(m.deps.DataDirectory), CountersDirectory(m.deps.DataDirectory))
		}
		if excerpt != "" {
			reason += "; the exporter's own log ended with: " + excerpt
		}
		return errors.New(reason)
	}
	m.log.InfoContext(ctx, "the DCGM health monitoring container is running",
		"container", containerName, "image", m.deps.ImageReference,
		"metrics", exporterMetricsAddress, "scrape_interval", m.deps.ScrapeInterval.String())

	m.stopped.Add(1)
	// The scrape loop is daemon-scoped, not request-scoped: it must outlive
	// Start's context and stop only at Stop, so it builds its own
	// per-scrape contexts.
	go m.scrapeLoop() //nolint:gosec // G118: the loop deliberately outlives the request-scoped Start context; each scrape carries its own context
	return nil
}

// pull pulls the pinned image through the daemon's progress stream.
func (m *Manager) pull(ctx context.Context) error {
	events, err := m.deps.Client.PullImage(ctx, m.deps.ImageReference)
	if err != nil {
		return err
	}
	// Reading the events is what completes the pull; a count is logged so
	// an operator sees it finished.
	m.log.InfoContext(ctx, "pulled the pinned DCGM exporter image",
		"image", m.deps.ImageReference, "progress_events", len(events))
	return nil
}

// removeLeftover removes the exporter container a previous boot left: the
// one carrying the ownership label, and the one holding the fixed name (a
// container from a release whose label no filter could select, which would
// otherwise block the create with a name conflict on every boot). An absent
// container is the common case and no error.
func (m *Manager) removeLeftover(ctx context.Context) error {
	ids, err := m.exporterContainerIDs(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		removeCtx, removeCancel := context.WithTimeout(ctx, operationTimeout)
		err := m.deps.Client.RemoveContainer(removeCtx, id, true)
		removeCancel()
		if err != nil {
			return err
		}
	}
	return nil
}

// exporterContainerIDs lists the exporter containers on this host, running
// or not: those with the ownership label and the one with the fixed name,
// each once.
func (m *Manager) exporterContainerIDs(ctx context.Context) ([]string, error) {
	listCtx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	labelled, err := m.deps.Client.ListContainers(listCtx, containerOwnershipLabel)
	if err != nil {
		return nil, err
	}
	// The unfiltered list is the only way to find a container by name
	// through the client's one filter, the label.
	everything, err := m.deps.Client.ListContainers(listCtx, "")
	if err != nil {
		return nil, err
	}
	var ids []string
	seen := map[string]bool{}
	add := func(listed containers.ListedContainer) {
		if id := listed.ContainerID; id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, listed := range labelled {
		add(listed)
	}
	for _, listed := range everything {
		for _, name := range listed.ContainerNames {
			if strings.TrimPrefix(name, "/") == containerName {
				add(listed)
			}
		}
	}
	return ids, nil
}

// createAndStart creates the exporter container with the GPUs attached and
// starts it. The device mapping is the same shared implementation the
// verification and the replica executor use — one way to put a GPU into a
// container on this node. The counters file is bind-mounted read-only and
// the exporter is pointed at it with -f, so the counter set the manager
// owns is the one the exporter serves; read-only keeps a GPU-privileged
// container from rewriting the node's own input.
func (m *Manager) createAndStart(ctx context.Context, countersPath string) error {
	infoCtx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	daemonFacts, err := m.deps.Client.DaemonFacts(infoCtx)
	if err != nil {
		return err
	}
	gpus, err := containers.GPUDeviceMappingFor(m.deps.Devices, daemonFacts)
	if err != nil {
		return err
	}
	createCtx, createCancel := context.WithTimeout(ctx, operationTimeout)
	defer createCancel()
	containerID, err := m.deps.Client.CreateContainer(createCtx, exporterContainer(m.deps.ImageReference, countersPath, gpus).CreateRequest())
	if err != nil {
		return err
	}
	startCtx, startCancel := context.WithTimeout(ctx, operationTimeout)
	defer startCancel()
	return m.deps.Client.StartContainer(startCtx, containerID)
}

// exporterContainer is the exporter container this manager starts. The
// exporter's restart policy is none: this manager, not the daemon, owns the
// container's lifecycle, so a crash is observed and reported by the scrape
// loop instead of silently restarted.
func exporterContainer(imageReference, countersPath string, gpus containers.GPUDeviceMapping) containers.NonReplicaContainer {
	return containers.NonReplicaContainer{
		ContainerName:  containerName,
		Image:          imageReference,
		OwnershipLabel: containers.ContainerLabel{Name: containerOwnershipLabelKey, Value: containerOwnershipLabelValue},
		// The exporter's counters: the node-owned file mounted below, named
		// with the exporter's own flag (-f, long form --collectors) verified
		// against the pinned image's help output.
		Command:      []string{exporterCountersFlag, containerCountersPath},
		ReadOnlyBind: &containers.ReadOnlyBind{HostPath: countersPath, ContainerPath: containerCountersPath},
		// The exporter publishes its metrics on the container's own 9400; the
		// manager binds it to the loopback only -- diagnostics stay on this
		// host, exactly like the node's own diagnostics endpoints.
		LoopbackPort: &containers.LoopbackPort{ContainerPort: exporterMetricsPort, HostPort: exporterMetricsPort},
		GPUs:         gpus,
	}
}

// exporterLogExcerpt reads the failed exporter container's last log lines,
// bounded, so the reason the operator reads carries the exporter's own error
// instead of the port timeout alone. Best effort by design: this runs on an
// already-failing path and must never mask the failure it explains.
func (m *Manager) exporterLogExcerpt(ctx context.Context) string {
	ids, err := m.exporterContainerIDs(ctx)
	if err != nil || len(ids) == 0 {
		return ""
	}
	logCtx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	// The exporter lived seconds at most when this runs: the whole log is the
	// excerpt, bounded by the log's own short life rather than a byte cap
	// here.
	logs, logsErr := m.deps.Client.ContainerLogs(logCtx, ids[0], 0)
	if logsErr != nil || len(logs) == 0 {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(logs)), "\n")
	if len(lines) > exporterLogExcerptLines {
		lines = lines[len(lines)-exporterLogExcerptLines:]
	}
	return strings.Join(lines, " | ")
}

// waitForMetrics polls the exporter's metrics port until it answers, so
// Start's verdict reflects a working exporter rather than a container that
// merely started.
func (m *Manager) waitForMetrics(ctx context.Context) error {
	deadline := time.Now().Add(startupWaitTotal)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-m.stop:
			return fmt.Errorf("the manager was stopped while waiting for the exporter")
		default:
		}
		if _, err := m.fetchMetrics(ctx); err == nil {
			return nil
		}
		// The poll gap honours both exits the check above knows: a
		// cancelled context and the manager's own stop.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-m.stop:
			return fmt.Errorf("the manager was stopped while waiting for the exporter")
		case <-time.After(startupWaitPollInterval):
		}
	}
	return fmt.Errorf("no answer on %s within %v", m.metricsAddress, startupWaitTotal)
}

// fetchMetrics fetches one exposition body from the exporter.
func (m *Manager) fetchMetrics(ctx context.Context) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, m.metricsAddress, nil)
	if err != nil {
		return "", err
	}
	response, err := m.client.Do(request)
	if err != nil {
		return "", err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the DCGM exporter answered HTTP %d on its metrics port", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, expositionLimitBytes))
	if err != nil {
		return "", err
	}
	return string(body), nil
}

// expositionLimitBytes bounds one exposition body: the default counter set
// is a few KiB; the bound keeps a pathological exporter from becoming a
// memory problem.
const expositionLimitBytes = 4 << 20

// scrapeLoop scrapes the exporter on the interval until Stop. One scrape's
// failure is logged with its complete reason and retried on the next
// interval; the loop never kills the container it watches.
func (m *Manager) scrapeLoop() {
	defer m.stopped.Done()
	ticker := time.NewTicker(m.deps.ScrapeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-ticker.C:
			m.scrapeOnce(context.Background())
		}
	}
}

// scrapeOnce runs one scrape and records the health events it derived. The
// scrape's outcome and samples also feed the health snapshot the metrics
// exposition reads, so one scrape serves both consumers — the events and the
// series — from the same values.
func (m *Manager) scrapeOnce(ctx context.Context) {
	body, err := m.fetchMetrics(ctx)
	if err != nil {
		m.log.WarnContext(ctx, "the DCGM health scrape failed",
			"container", containerName, "error", err.Error())
		// The failed scrape flips the snapshot's reachability to 0 and
		// keeps the last good scrape's values: the exposition says "the
		// scrape failed", never "the values vanished".
		m.mu.Lock()
		m.lastScrapeSucceeded = false
		m.mu.Unlock()
		return
	}
	samples, dropped := parseExposition(body)
	if dropped.count > 0 {
		// The scrape's shape degraded: lines the parser could not use are
		// named here, never swallowed — a silently empty health snapshot
		// once showed healthy GPUs where the scrape had read nothing.
		m.log.Warn("the GPU exporter's exposition carried lines this node could not use; they were skipped",
			"dropped_lines", dropped.count, "first_dropped_line", dropped.first)
	}
	m.noteUnconsumedFamilies(dropped.unconsumedFamilies)
	m.mu.Lock()
	lastSeen := m.lastSeen
	m.mu.Unlock()
	events, nextSeen := deriveHealthEvents(samples, lastSeen)
	m.mu.Lock()
	m.lastSeen = nextSeen
	m.healthSamples = samples
	m.lastScrapeSucceeded = true
	m.mu.Unlock()
	for _, event := range events {
		m.recordEvent(ctx, event)
	}
}

// noteUnconsumedFamilies logs the families the exporter states that this
// node does not read, once when the set first appears and again only when
// it changes: an exporter or counters-file change stays visible, while a
// healthy node's steady state writes nothing per scrape (#127).
func (m *Manager) noteUnconsumedFamilies(families map[string]bool) {
	names := make([]string, 0, len(families))
	for name := range families {
		names = append(names, name)
	}
	sort.Strings(names)
	key := strings.Join(names, ",")
	m.mu.Lock()
	changed := key != m.unconsumedFamiliesKey
	m.unconsumedFamiliesKey = key
	m.mu.Unlock()
	if !changed || len(names) == 0 {
		return
	}
	m.log.Info("the GPU exporter states families this node does not read; they are skipped",
		"family_count", len(names), "families", key)
}

// recordEvent writes one health event: one audit ledger row for every
// event, and an error report for the device-failure classes, so an operator
// has the package to attach to a hardware case. The audit write and the
// report are best-effort in the exact sense the rest of the node uses: a
// failure is logged in full and the event is still reported on the other
// channel — a recording problem never hides a hardware failure.
func (m *Manager) recordEvent(ctx context.Context, event healthEvent) {
	message := event.Message()
	m.log.WarnContext(ctx, "GPU health event",
		"kind", event.Kind, "gpu_uuid", event.GPUUUID,
		"gpu", event.GPU, "model", event.ModelName,
		"family", event.Family, "value", event.Value,
		"message", message)
	if m.deps.Recorder != nil {
		if err := m.deps.Recorder.RecordGpuHealthEventDetected(
			ctx, event.GPUUUID, event.Kind, event.Family, message,
			event.Value, event.GPU, event.ModelName,
		); err != nil {
			m.log.ErrorContext(ctx, "the GPU health event could not be written to the audit log",
				"kind", event.Kind, "gpu_uuid", event.GPUUUID, "error", err.Error())
		}
	}
	if event.Report {
		errorreports.RecordGpuHardwareFailure(ctx, errorreports.GpuHardwareFailure{
			GPUUUID:   event.GPUUUID,
			EventKind: event.Kind,
			Message:   message,
			Context: map[string]string{
				"metric_family": event.Family,
				"value":         fmt.Sprintf("%v", event.Value),
				"gpu":           event.GPU,
				"model_name":    event.ModelName,
			},
		})
	}
}

// Stop stops the scrape loop and stops and removes the exporter container.
// It runs at the node's shutdown and it is bounded: a teardown
// failure is logged with its complete reason and returned, never a reason a
// stopped node cannot exit.
func (m *Manager) Stop(ctx context.Context) error {
	// A second Stop once closed an already-closed channel and panicked
	// the process; the guard makes the call idempotent, the shape every
	// shutdown path needs (a deferred Stop and an explicit one racing).
	m.stopOnce.Do(func() { close(m.stop) })
	m.stopped.Wait()
	return m.stopContainer(ctx)
}

// stopContainer stops and removes the exporter container; an already-gone
// container is the success it is.
func (m *Manager) stopContainer(ctx context.Context) error {
	ids, err := m.exporterContainerIDs(ctx)
	if err != nil {
		return err
	}
	var failures []string
	for _, id := range ids {
		stopCtx, stopCancel := context.WithTimeout(ctx, operationTimeout)
		if err := m.deps.Client.StopContainer(stopCtx, id, 10); err != nil {
			failures = append(failures, err.Error())
		}
		stopCancel()
		removeCtx, removeCancel := context.WithTimeout(ctx, operationTimeout)
		if err := m.deps.Client.RemoveContainer(removeCtx, id, true); err != nil {
			failures = append(failures, err.Error())
		}
		removeCancel()
	}
	if len(failures) > 0 {
		return fmt.Errorf("stopping the DCGM exporter container failed: %s", strings.Join(failures, "; "))
	}
	return nil
}

// ShouldRun answers whether the health monitoring container should run on
// this node, from the NVIDIA detection's own verdicts: the driver gate
// passed (the detection is usable — a GPU the driver can answer) and the
// container gate passed (container inference is available, so the exporter
// container can be created and given the GPUs). This is the exporter's
// conditional rule and the one place it lives; on every other node — macOS,
// AMD, no Docker, a failed driver — the manager is never constructed, which
// is the capability's not_checked or not_applicable state rather than an
// error.
func ShouldRun(nvidiaDetection hardware.ProviderDetection) bool {
	if !nvidiaDetection.Usable() {
		return false
	}
	capability, reported := nvidiaDetection.CapabilityOf(hardware.CapabilityInferenceContainer)
	return reported && capability.Status == hardware.CapabilityStatusAvailable
}
