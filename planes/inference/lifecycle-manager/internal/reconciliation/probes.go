// Host-side health probes for an inference service replica's containers.
// Health is probed by the
// lifecycle manager from the host, not by Docker HEALTHCHECK, so an image
// needs no curl and the same probe code serves the direct-process executor
// too. An interval or timeout the spec leaves at zero is floored to a
// minimum; zero retries defaults to the node's own defaultHealthCheckRetries. A
// container becomes healthy on the first success; a container that declares
// no probe counts as healthy once it runs. After the start period, retries
// consecutive failures fail the replica with
// inference-service-replica-health-check-timeout and the last probe error.
// A health check port Docker never published is a distinct, immediate
// failure (inference-service-replica-port-not-published): that is an
// executor bug, not a slow-starting engine, so it is never folded into
// "unhealthy" retries.

package reconciliation

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
)

// Reason codes, verbatim.
const (
	healthCheckTimeoutCode = "inference-service-replica-health-check-timeout"
	portNotPublishedCode   = "inference-service-replica-port-not-published"
)

// Node-owned defaults applied when the control plane leaves a health check
// field at its zero value, so a spec that forgets to set one does not probe
// or wait forever instead of failing fast.
const (
	defaultHealthCheckRetries         = 3
	minimumHealthCheckIntervalSeconds = 1.0
	minimumHealthCheckTimeoutSeconds  = 1.0
)

// The container health names the probe loop reports. The domain carries the
// contract names as strings; these are the probe module's own spellings of
// the same names the observation shapes carry.
const (
	containerHealthHealthy   = "CONTAINER_HEALTH_HEALTHY"
	containerHealthUnhealthy = "CONTAINER_HEALTH_UNHEALTHY"
	containerHealthStarting  = "CONTAINER_HEALTH_STARTING"
)

// effectiveIntervalSeconds is the spec's interval, floored to the minimum.
// The liveness coupling probe's own cadence: the compose file's timing fields
// are for a different prober and stay unread, exactly like the health check's.
var (
	livenessProbeTimeout = 5 * time.Second
	// One blip is ridden out; a sustained outage restarts the replica.
	livenessCouplingRetries = 3
)

func effectiveIntervalSeconds(healthCheck *healthCheck) float64 {
	if healthCheck.IntervalSeconds > 0 {
		return healthCheck.IntervalSeconds
	}
	return minimumHealthCheckIntervalSeconds
}

// effectiveTimeoutSeconds is the spec's timeout, floored to the minimum.
func effectiveTimeoutSeconds(healthCheck *healthCheck) float64 {
	if healthCheck.TimeoutSeconds > 0 {
		return healthCheck.TimeoutSeconds
	}
	return minimumHealthCheckTimeoutSeconds
}

// effectiveRetries is the spec's retries, defaulted when zero.
func effectiveRetries(healthCheck *healthCheck) int {
	if healthCheck.Retries > 0 {
		return int(healthCheck.Retries)
	}
	return defaultHealthCheckRetries
}

// effectiveHealthCheckRetries is how many consecutive failed checks a
// container tolerates before it counts as failed. A container that declares
// no health check has no retries of its own, so the node's default applies:
// Docker restarting it is evidence about that container too, and the
// reconciler counts those observations the same way.
func effectiveHealthCheckRetries(healthCheck *healthCheck) int {
	if healthCheck == nil {
		return defaultHealthCheckRetries
	}
	return effectiveRetries(healthCheck)
}

// readyHealthCheckRetries is how many consecutive failed checks a READY
// container tolerates before it counts as failed: StartPeriodRetries while the
// container is running inside its start period, counted from the moment it
// started, and Retries after it. A container Docker keeps restarting gets
// Retries at any time: each restart renews its start time, so the start period
// would never end for it.
func readyHealthCheckRetries(healthCheck *healthCheck, status ContainerStatusObservation, now time.Time) int {
	if healthCheck != nil && healthCheck.StartPeriodRetries > 0 &&
		status.State == ContainerStateRunning && status.StartedAt != nil &&
		now.Sub(*status.StartedAt) < secondsDuration(healthCheck.StartPeriodSeconds) {
		return int(healthCheck.StartPeriodRetries)
	}
	return effectiveHealthCheckRetries(healthCheck)
}

// healthCheckBudgetSeconds is the longest a declared health check may
// legitimately take before it gives up: waitUntilHealthy fails a container
// after its start period plus retries consecutive failures, each costing at
// most one interval and one timeout. That is the probe's own budget,
// computed from the same effective (floored, defaulted) values the probe
// loop uses, and it is what the MODEL_STARTING phase time limit is floored
// at: a shorter limit would fail the replica on a clock while the probe was
// still inside its declared retries, replacing the probe's actionable reason
// with a far vaguer one. Containers without a health check contribute
// nothing; no container at all is 0.
func healthCheckBudgetSeconds(containers []ContainerSpec) float64 {
	budget := 0.0
	for _, container := range containers {
		if container.healthCheck == nil {
			continue
		}
		candidate := container.healthCheck.StartPeriodSeconds +
			float64(effectiveRetries(container.healthCheck))*
				(effectiveIntervalSeconds(container.healthCheck)+effectiveTimeoutSeconds(container.healthCheck))
		if candidate > budget {
			budget = candidate
		}
	}
	return budget
}

// HealthProbe is the seam the probe loop reads; tests fake it. One
// probe's answer is the verdict and the complete sanitized detail, carried
// as the pair below — the seam inlines
// the two fields at the signature, so no parallel result type exists.
type HealthProbe interface {
	// Check runs one probe. kind is "http" or "tcp"; path is the HTTP path
	// ("" means "/"); timeout bounds the attempt. A failure to connect is
	// the answer, carried in the detail -- Check never reports a transport
	// failure as an error.
	check(ctx context.Context, kind string, hostAddress string, hostPort int, path string, timeout time.Duration) (healthy bool, detail string)
}

// HostHealthProbe is the production probe: one reusable HTTP client and TCP
// connects. The client does not follow redirects, so a 3xx answer is the
// answer itself, and any 2xx or 3xx is
// healthy; the body is never read.
type HostHealthProbe struct {
	httpClient *http.Client
}

// NewHostHealthProbe creates the probe.
func NewHostHealthProbe() *HostHealthProbe {
	return &HostHealthProbe{
		httpClient: &http.Client{
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// Close releases the client's idle connections.
func (p *HostHealthProbe) Close() {
	p.httpClient.CloseIdleConnections()
}

// Check runs one HTTP GET or TCP connect with the given timeout.
func (p *HostHealthProbe) check(ctx context.Context, kind string, hostAddress string, hostPort int, path string, timeout time.Duration) (bool, string) {
	if kind == "http" {
		if path == "" {
			path = "/"
		}
		target := fmt.Sprintf("http://%s:%d%s", hostAddress, hostPort, path)
		requestCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, target, nil)
		if err != nil {
			// A probe failure is the answer, kept in full.
			return false, redactSensitiveText(fmt.Sprintf("GET %s failed (%T): %s", target, err, err.Error()))
		}
		response, err := p.httpClient.Do(request)
		if err != nil {
			return false, redactSensitiveText(fmt.Sprintf("GET %s failed (%T): %s", target, err, err.Error()))
		}
		// Nothing actionable remains: the probe reads only the status; the
		// body is abandoned.
		defer func() { _ = response.Body.Close() }()
		return response.StatusCode >= 200 && response.StatusCode < 400,
			redactSensitiveText(fmt.Sprintf("GET %s returned HTTP %d", target, response.StatusCode))
	}
	dialer := net.Dialer{Timeout: timeout}
	connection, err := dialer.DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", hostAddress, hostPort))
	if err != nil {
		return false, redactSensitiveText(fmt.Sprintf(
			"TCP connect to %s:%d failed (%T): %s", hostAddress, hostPort, err, err.Error()))
	}
	closeErr := connection.Close()
	if closeErr != nil {
		// A close that reports an error is still a successful connect.
		return true, redactSensitiveText(fmt.Sprintf(
			"TCP connect to %s:%d succeeded; closing the probe connection reported %T: %s",
			hostAddress, hostPort, closeErr, closeErr.Error()))
	}
	return true, redactSensitiveText(fmt.Sprintf("TCP connect to %s:%d succeeded", hostAddress, hostPort))
}

// healthProbeTarget is the published loopback port for this container's
// health check port, if any: the first allocation whose container port
// equals the health check's port (from that container's own port
// allocations, because two containers may publish the same container port).
func healthProbeTarget(container ContainerSpec, allocations []PortAllocationBoundary) *PortAllocationBoundary {
	if container.healthCheck == nil {
		return nil
	}
	for index := range allocations {
		if uint32(allocations[index].ContainerPort) == container.healthCheck.Port { //nolint:gosec // port numbers are bounded to 16 bits by the socket APIs that produced them
			return &allocations[index]
		}
	}
	return nil
}

// probeContainer probes one container. A container without a health check
// is healthy by declaration; the reconciler only calls this for containers
// Docker reports running. It fails with a *replicaReconciliationError
// (portNotPublishedCode) when the container declares a health check but
// Docker published no host port for it: that is an executor bug the node
// cannot probe past, never a slow-starting engine. Pass
// inferenceServiceReplicaID (as waitUntilHealthy does) so the failure names
// the replica, not only the container; "" names the container alone.
func probeContainer(
	ctx context.Context,
	container ContainerSpec,
	allocations []PortAllocationBoundary,
	probe HealthProbe,
	inferenceServiceReplicaID string,
) (health string, detail string, err error) {
	if container.healthCheck == nil {
		return containerHealthHealthy, "Running; the catalog declares no health check", nil
	}
	allocation := healthProbeTarget(container, allocations)
	if allocation == nil {
		errorContext := map[string]string{"container_name": container.Name}
		var subject string
		if inferenceServiceReplicaID == "" {
			subject = fmt.Sprintf("Container %q", container.Name)
		} else {
			errorContext["inference_service_replica_id"] = inferenceServiceReplicaID
			subject = fmt.Sprintf("Inference service replica %q container %q",
				inferenceServiceReplicaID, container.Name)
		}
		return "", "", &replicaReconciliationError{
			Code: portNotPublishedCode,
			Message: fmt.Sprintf(
				"%s declares a health check on container port %d, but the container is not "+
					"reachable on that port from this node: Docker did not expose it, so the node "+
					"cannot probe it. This is a defect "+
					"in the node's own container setup, not a slow start and not a "+
					"configuration problem on your side; no operator action can fix it. An "+
					"error report was generated for this failure; contact support with the "+
					"error report id if it repeats",
				subject, container.healthCheck.Port),
			Context: errorContext,
		}
	}
	healthy, detail := probe.check(
		ctx,
		container.healthCheck.Kind,
		allocation.HostAddress,
		allocation.HostPort,
		container.healthCheck.Path,
		secondsDuration(effectiveTimeoutSeconds(container.healthCheck)),
	)
	if healthy {
		return containerHealthHealthy, detail, nil
	}
	return containerHealthUnhealthy, detail, nil
}

// waitUntilHealthy probes until every container is healthy, or fails the
// replica. Failures inside a container's start period do not count; after
// it, retries consecutive failures fail with healthCheckTimeoutCode and the
// last probe detail. A container the runtime reports exited or dead fails
// the replica at once, before any probe (container_liveness.go): a probe
// cannot pass against a container that no longer exists, and the exit code
// and the engine's own last words (read with readLogs; nil quotes nothing)
// are the reason an operator needs, not a health-check timeout that hides
// it. A missing published port is not a retryable failure: it propagates
// from probeContainer immediately. Only containers with a probe are probed;
// the poll interval is the minimum effective interval over the probed
// containers. The returned map carries every container's
// CONTAINER_HEALTH_* name, keyed by container name.
func waitUntilHealthy(
	ctx context.Context,
	containers []ContainerSpec,
	portAllocations map[string][]PortAllocationBoundary,
	probe HealthProbe,
	inspectContainers func(ctx context.Context) ([]ContainerStatusObservation, error),
	readLogs func(ctx context.Context, containerName string) ([]containers.LogLine, error),
	clock replicaClock,
	reportStatus func(string),
	inferenceServiceReplicaID string,
	checkTimeLimit func() error,
) (map[string]string, error) {
	if clock == nil {
		clock = systemReplicaClock{}
	}
	var probed []ContainerSpec
	health := map[string]string{}
	for _, container := range containers {
		if container.healthCheck == nil {
			health[container.Name] = containerHealthHealthy
		} else {
			probed = append(probed, container)
		}
	}
	if len(probed) == 0 {
		return health, nil
	}
	startedAt := clock.Monotonic()
	consecutiveFailures := map[string]int{}
	lastDetail := map[string]string{}
	intervalSeconds := effectiveIntervalSeconds(probed[0].healthCheck)
	for _, container := range probed {
		if interval := effectiveIntervalSeconds(container.healthCheck); interval < intervalSeconds {
			intervalSeconds = interval
		}
	}
	for {
		if checkTimeLimit != nil {
			if err := checkTimeLimit(); err != nil {
				return nil, err
			}
		}
		if inspectContainers != nil {
			statuses, err := inspectContainers(ctx)
			if err != nil {
				return nil, err
			}
			if exited := exitedContainerOf(statuses); exited != nil {
				return nil, containerExitedWhileStartingError(inferenceServiceReplicaID, *exited,
					exitedContainerLogText(ctx, exited.Name, readLogs))
			}
		}
		elapsed := clock.Monotonic() - startedAt
		for _, container := range probed {
			if health[container.Name] == containerHealthHealthy {
				continue
			}
			containerHealth, detail, err := probeContainer(
				ctx, container, portAllocations[container.Name], probe, inferenceServiceReplicaID)
			if err != nil {
				return nil, err
			}
			lastDetail[container.Name] = detail
			if containerHealth == containerHealthHealthy {
				health[container.Name] = containerHealthHealthy
				consecutiveFailures[container.Name] = 0
				continue
			}
			health[container.Name] = containerHealthStarting
			if elapsed < container.healthCheck.StartPeriodSeconds {
				// Failures inside the start period do not count.
				continue
			}
			consecutiveFailures[container.Name]++
			if consecutiveFailures[container.Name] >= effectiveRetries(container.healthCheck) {
				return nil, &replicaReconciliationError{
					Code: healthCheckTimeoutCode,
					// What the wait was waiting for rides as last_status: the
					// failure's evidence reads the status line this wait
					// reported last.
					Message: redactSensitiveText(fmt.Sprintf(
						"Inference service replica %q container %q failed its health check "+
							"%d times in a row after its %.0fs start period.\nCause: last probe: %s",
						inferenceServiceReplicaID, container.Name,
						consecutiveFailures[container.Name],
						container.healthCheck.StartPeriodSeconds, detail)),
					Context: map[string]string{
						"inference_service_replica_id": inferenceServiceReplicaID,
						"container_name":               container.Name,
					},
				}
			}
		}
		var pending []string
		for name, value := range health {
			if value != containerHealthHealthy {
				pending = append(pending, name)
			}
		}
		if len(pending) == 0 && len(health) == len(containers) {
			return health, nil
		}
		sort.Strings(pending)
		parts := make([]string, 0, len(pending))
		for _, name := range pending {
			detail := lastDetail[name]
			if _, seen := lastDetail[name]; !seen {
				detail = "probing"
			}
			parts = append(parts, name+": "+detail)
		}
		reportStatus("Waiting for health checks: " + strings.Join(parts, ", "))
		if err := clock.Sleep(ctx, secondsDuration(intervalSeconds)); err != nil {
			return nil, err
		}
	}
}

// engineHealthCheckBudgetSeconds is the direct-process counterpart of
// healthCheckBudgetSeconds: the longest the engine's own health check may
// legitimately take before it gives up — its start period plus retries
// consecutive failures, each costing at most one interval and one timeout —
// computed from the same effective (floored, defaulted) values the wait
// below uses. The direct-process MODEL_LOADING phase time limit is floored
// at it, for the same reason the container path floors MODEL_STARTING: a
// shorter limit would fail the replica on a clock while the probe was still
// inside its declared retries, replacing the probe's actionable reason with
// a far vaguer one. No health check at all is 0.
func engineHealthCheckBudgetSeconds(healthCheck *healthCheck) float64 {
	if healthCheck == nil {
		return 0
	}
	return healthCheck.StartPeriodSeconds +
		float64(effectiveRetries(healthCheck))*
			(effectiveIntervalSeconds(healthCheck)+effectiveTimeoutSeconds(healthCheck))
}

// waitUntilEngineHealthy waits until the engine process answers its health
// check on its assigned loopback port — the direct-process replica's
// MODEL_LOADING exit, where the container path waits for its log-phase
// markers and then probes its containers. The engine's liveness is checked
// before every probe: a process that has exited will never answer, and its
// exit code is the reason an operator needs, not a health-check timeout
// that hides it — the same rule the container path's waits apply through
// container_liveness.go.
// Failures inside the start period do not count; after it, retries
// consecutive failures fail with healthCheckTimeoutCode and the last probe
// detail.
func waitUntilEngineHealthy(
	ctx context.Context,
	engineExecutor engineExecutor,
	healthCheck *healthCheck,
	port uint32,
	probe HealthProbe,
	clock replicaClock,
	reportStatus func(string),
	inferenceServiceReplicaID string,
	checkTimeLimit func() error,
) error {
	if clock == nil {
		clock = systemReplicaClock{}
	}
	if healthCheck == nil {
		return &replicaReconciliationError{
			Code: reconcilerErrorCode,
			Message: fmt.Sprintf(
				"Inference service replica %q has no health check to wait for; direct-process validation requires one, so reaching this wait without one is a defect in the node's own software, not a configuration problem",
				inferenceServiceReplicaID),
			Context: map[string]string{"inference_service_replica_id": inferenceServiceReplicaID},
		}
	}
	// The engine always listens on the node's assigned loopback port — the
	// same address the launch injected and the observation probes.
	hostAddress := "127.0.0.1"
	startedAt := clock.Monotonic()
	consecutiveFailures := 0
	lastDetail := "probing"
	intervalSeconds := effectiveIntervalSeconds(healthCheck)
	for {
		if checkTimeLimit != nil {
			if err := checkTimeLimit(); err != nil {
				return err
			}
		}
		if !engineExecutor.Running() {
			exitCode := -1
			if code := engineExecutor.ExitCode(); code != nil {
				exitCode = *code
			}
			// The engine's own stderr is the actionable reason a process
			// died (a failed bind, a missing weight file); it is carried
			// whole, sanitized, after the exit code.
			reason := fmt.Sprintf(
				"Inference service replica %q's engine exited with code %d before its health check passed",
				inferenceServiceReplicaID, exitCode)
			if stderr := engineExecutor.Stderr(); stderr != "" {
				reason += "; engine stderr: " + stderr
			}
			return &replicaReconciliationError{
				Code:    engineExitedCode,
				Message: redactSensitiveText(reason),
				Context: map[string]string{
					"inference_service_replica_id": inferenceServiceReplicaID,
					"exit_code":                    fmt.Sprintf("%d", exitCode),
				},
			}
		}
		elapsed := clock.Monotonic() - startedAt
		healthy, detail := probe.check(
			ctx,
			healthCheck.Kind,
			hostAddress,
			int(port),
			healthCheck.Path,
			secondsDuration(effectiveTimeoutSeconds(healthCheck)),
		)
		if healthy {
			return nil
		}
		lastDetail = detail
		if elapsed >= healthCheck.StartPeriodSeconds {
			consecutiveFailures++
			if consecutiveFailures >= effectiveRetries(healthCheck) {
				return &replicaReconciliationError{
					Code: healthCheckTimeoutCode,
					Message: redactSensitiveText(fmt.Sprintf(
						"Inference service replica %q's engine failed its health check "+
							"%d times in a row after its %.0fs start period.\nCause: last probe: %s",
						inferenceServiceReplicaID, consecutiveFailures,
						healthCheck.StartPeriodSeconds, lastDetail)),
					Context: map[string]string{
						"inference_service_replica_id": inferenceServiceReplicaID,
					},
				}
			}
		}
		reportStatus("Waiting for health checks: engine: " + lastDetail)
		if err := clock.Sleep(ctx, secondsDuration(intervalSeconds)); err != nil {
			return err
		}
	}
}

// The redaction passes below are this package's own copy of the node's
// redaction engine (the internal/redaction package serves the rest of the
// node): probe details, the health-check timeout message,
// matched startup-marker lines, and GPU-memory sampler failures are
// sanitized exactly where each is produced. Non-secret detail
// is retained in full -- nothing here shortens a message except the explicit
// cap, and nothing replaces a reason with a class name. RE2 has no
// lookaround, so secret-name word boundaries are
// spelled as consumed non-alphanumeric edges in secretNamePattern.
const (
	redactedPlaceholder       = "[REDACTED]"
	redactionTextLimit        = 32768
	redactionTruncationMargin = 256
	// How deep name=value nesting is followed; the bound keeps a
	// pathological a=b=c=... input from recursing once per character.
	maxAssignmentNesting = 8
)

var (
	pemBlockPattern = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]+-----.*?-----END [A-Z ]+-----`)
	bearerPattern   = regexp.MustCompile(`(?i)(bearer[ \t]+)[A-Za-z0-9._~+/=-]+`)
	// Authorization: <scheme> <credential> for any scheme, not only Bearer;
	// only the second of the two space-separated words is dropped.
	authorizationHeaderPattern = regexp.MustCompile(`(?i)(authorization)([ \t]*:[ \t]*)(\S+)[ \t]+\S+`)
	httpURLPattern             = regexp.MustCompile(`(?i)https?://[^\s"'<>]+`)
	// Userinfo of any scheme; schemes and userinfo are never realistically
	// longer than these bounds.
	urlUserinfoPattern = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]{0,20}://)(?:[^/\s@]{1,256}@)+`)
	// A name is secret-shaped only as a whole word or `_`/`-`-delimited
	// segment, never as a substring: `token` must not match inside
	// `tokenizer`, `prompt_tokens`, or `TOKENIZERS_PARALLELISM`, but must
	// still match a bare `token`, `HF_TOKEN`, or `ACCESS_TOKEN`.
	secretNamePattern = regexp.MustCompile(
		`(?i)(?:^|[^A-Za-z0-9])((?:access|refresh|id|auth|api|bearer|session|csrf)?[_-]?token|` +
			`password|passwd|secret|api[_-]?key|apikey|licen[cs]e[_-]?key|authorization|` +
			`cookie|set-cookie|signature|credentials?|private[_-]?key)(?:$|[^A-Za-z0-9])`)
	// NAME=value in prose: a bare value ends at whitespace, a query-string
	// separator, a comma, or a quote; a quoted value may be missing its
	// closing quote because a cap cut it, and never runs past the line end.
	// The name is bounded so a long run of non-matching text cannot make the
	// engine scan character-by-character across the whole input.
	assignmentPattern = regexp.MustCompile(
		`([A-Za-z0-9_.-]{1,80})(\s*=\s*)("[^"\n]*"?|'[^'\n]*'?|[^\s&;,'"]+(?:"[^"\n]*"?|'[^'\n]*'?)?)`)
)

// redactSensitiveText redacts every secret shape this plane knows and bounds
// the result: bearer tokens, Authorization headers, signed-URL query
// parameters, URL userinfo of any scheme, PEM blocks, and the values of
// secret-named NAME=value assignments.
func redactSensitiveText(text string) string {
	bounded := cutToCharacters(text, redactionTextLimit+redactionTruncationMargin)
	redacted := pemBlockPattern.ReplaceAllString(bounded, redactedPlaceholder+" PEM block")
	redacted = bearerPattern.ReplaceAllString(redacted, "${1}"+redactedPlaceholder)
	redacted = authorizationHeaderPattern.ReplaceAllString(redacted, "${1}${2}${3} "+redactedPlaceholder)
	redacted = httpURLPattern.ReplaceAllStringFunc(redacted, redactURLMatch)
	redacted = urlUserinfoPattern.ReplaceAllString(redacted, "${1}"+redactedPlaceholder+"@")
	redacted = redactAssignments(redacted, 0)
	if len([]rune(redacted)) <= redactionTextLimit {
		return redacted
	}
	return cutToCharacters(redacted, redactionTextLimit-3) + "..."
}

// secretShapedName reports whether a key, environment-variable, or
// query-parameter name is secret-shaped. `sig` is an exact-match exception:
// it is how S3-style signed URLs name the signature query parameter, and as
// a bare three-letter word it would otherwise be indistinguishable from
// ordinary prose.
func secretShapedName(name string) bool {
	if strings.EqualFold(name, "sig") {
		return true
	}
	return secretNamePattern.MatchString(name)
}

// redactAssignments replaces the value of every secret-named NAME=value, at
// any nesting depth. A non-secret assignment is re-scanned rather than
// passed through, because its value can be an object repr holding a secret
// one.
func redactAssignments(text string, depth int) string {
	if depth >= maxAssignmentNesting {
		return text
	}
	matches := assignmentPattern.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text
	}
	var result strings.Builder
	last := 0
	for _, match := range matches {
		name := text[match[2]:match[3]]
		separator := text[match[4]:match[5]]
		value := text[match[6]:match[7]]
		result.WriteString(text[last:match[0]])
		switch {
		case secretShapedName(name):
			result.WriteString(name + "=" + redactedPlaceholder)
		case !strings.Contains(value, "="):
			result.WriteString(text[match[0]:match[1]])
		default:
			result.WriteString(name + separator + redactAssignments(value, depth+1))
		}
		last = match[1]
	}
	result.WriteString(text[last:])
	return result.String()
}

// redactURLMatch redacts one http(s) URL found in prose: userinfo removed,
// secret query values replaced. Trailing sentence punctuation is not part of
// the URL and is put back untouched. A URL this cannot parse is replaced
// whole rather than passed through, because an unparseable URL is exactly
// where a credential would hide.
func redactURLMatch(candidate string) string {
	trailing := ""
	for len(candidate) > 0 && strings.ContainsRune(").,;]}", rune(candidate[len(candidate)-1])) {
		trailing = string(candidate[len(candidate)-1]) + trailing
		candidate = candidate[:len(candidate)-1]
	}
	parsed, err := url.Parse(candidate)
	if err != nil {
		return redactedPlaceholder + " URL" + trailing
	}
	hostname := parsed.Hostname()
	if strings.Contains(hostname, ":") && !strings.HasPrefix(hostname, "[") {
		hostname = "[" + hostname + "]"
	}
	netloc := hostname
	if port := parsed.Port(); port != "" {
		netloc += ":" + port
	}
	if parsed.User != nil {
		netloc = redactedPlaceholder + "@" + netloc
	}
	result := parsed.Scheme + "://" + netloc + parsed.EscapedPath()
	if parsed.RawQuery != "" {
		values := url.Values{}
		for key, valueList := range parsed.Query() {
			if secretShapedName(key) {
				values[key] = []string{redactedPlaceholder}
				continue
			}
			values[key] = valueList
		}
		result += "?" + values.Encode()
	}
	return result + trailing
}

// cutToCharacters cuts s to at most n characters, slicing by code point:
// a byte cut could split a multi-byte character in half.
func cutToCharacters(s string, n int) string {
	if len(s) <= n {
		return s
	}
	count := 0
	for index := range s {
		if count == n {
			return s[:index]
		}
		count++
	}
	return s
}
