package containers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

// negotiatedAPIPrefix is the Docker Engine API version this node was
// built and tested against; every request carries it so the daemon serves
// these semantics whatever its latest version is. The constant is the
// same as the probe's minimum: the node refuses to run against a daemon
// that cannot serve this version, and it asks every daemon that can to
// serve exactly it.
const negotiatedAPIPrefix = "/v1.44"

// EngineClient is a minimal Docker Engine API client over a unix socket.
// No generic public request method: the write surface is the allowlisted
// lifecycle.
type EngineClient struct {
	socketPath string
	http       *http.Client
	timeout    time.Duration
}

// Dial builds a client against socketPath. It does not contact the daemon;
// the first call does. An empty path is refused so the caller can report
// the candidate trace instead of dialling nothing.
func Dial(socketPath string, timeout time.Duration) (*EngineClient, error) {
	if strings.TrimSpace(socketPath) == "" {
		return nil, fmt.Errorf("no Docker Engine API socket was found on this inference node; install or start Docker, or set DOCKER_API_SOCKET_PATH to its socket")
	}
	if timeout <= 0 {
		timeout = DockerCallTimeout
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			conn, err := dialer.DialContext(ctx, "unix", socketPath)
			if err != nil {
				return nil, wrapDialError(socketPath, err)
			}
			return conn, nil
		},
		DisableCompression: true,
	}
	return &EngineClient{
		socketPath: socketPath,
		timeout:    timeout,
		http:       &http.Client{Transport: transport},
	}, nil
}

// SocketPath is the unix socket this client dials.
func (c *EngineClient) SocketPath() string { return c.socketPath }

// Close idle connections. Safe to call more than once.
func (c *EngineClient) Close() {
	if c == nil || c.http == nil {
		return
	}
	c.http.CloseIdleConnections()
}

func wrapDialError(socketPath string, err error) error {
	if permissionDenied(err) {
		return fmt.Errorf("permission denied opening Docker socket %s: %w", socketPath, err)
	}
	return fmt.Errorf("could not connect to Docker socket %s: %w", socketPath, err)
}

func permissionDenied(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrPermission) {
		return true
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno == syscall.EACCES || errno == syscall.EPERM
	}
	return strings.Contains(strings.ToLower(err.Error()), "permission denied")
}

func (c *EngineClient) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, c.timeout)
}

// idleInterval is the streaming calls' idle window: the client's call
// timeout — 300s for the replica executor's and the model image loop's
// clients, 5s for the probe-shaped clients.
func (c *EngineClient) idleInterval() time.Duration {
	if c.timeout <= 0 {
		return DockerCallTimeout
	}
	return c.timeout
}

// do performs one Docker API call, reads the bounded payload, closes the
// body, and returns the response's status code. The response handle itself
// never escapes: the body is already drained and closed here.
func (c *EngineClient) do(ctx context.Context, method, path string, query url.Values, body any, accepted ...int) (int, []byte, error) {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()

	var bodyReader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("could not encode the Docker API %s %s payload: %w", method, path, err)
		}
		bodyReader = bytes.NewReader(encoded)
	}
	// API version negotiation: the path is prefixed with the API version
	// this node was built and tested against, so the daemon serves 1.44
	// semantics whatever its latest version is. An unprefixed path would
	// be served at the daemon's latest, and a future daemon's changed
	// response format would reach the node without asking. This is
	// Docker's own documented mechanism: /vX.YZ/containers/json asks for
	// that version exactly, and the daemon downgrades or refuses.
	rawURL := "http://docker.invalid" + negotiatedAPIPrefix + path
	if encoded := query.Encode(); encoded != "" {
		rawURL += "?" + encoded
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return 0, nil, &dockerAPIError{Method: method, Path: path, Detail: err.Error()}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, &dockerAPIError{Method: method, Path: path, Detail: err.Error()}
	}
	payload, readErr := io.ReadAll(io.LimitReader(resp.Body, ContainerLogLimitBytes+1))
	// Nothing actionable remains: the payload was fully read; a close
	// failure costs only connection reuse.
	_ = resp.Body.Close()
	if readErr != nil {
		return 0, nil, &dockerAPIError{Method: method, Path: path, StatusCode: resp.StatusCode, Detail: readErr.Error()}
	}
	acceptedSet := map[int]bool{}
	for _, code := range accepted {
		acceptedSet[code] = true
	}
	if resp.StatusCode >= 400 && !acceptedSet[resp.StatusCode] {
		return resp.StatusCode, payload, &dockerAPIError{
			Method:     method,
			Path:       path,
			StatusCode: resp.StatusCode,
			Detail:     strings.TrimSpace(string(payload)),
		}
	}
	return resp.StatusCode, payload, nil
}

func (c *EngineClient) getJSON(ctx context.Context, path string) (map[string]any, error) {
	_, payload, err := c.do(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return nil, err
	}
	return decodeObject(path, payload)
}

func decodeObject(path string, payload []byte) (map[string]any, error) {
	var result map[string]any
	if err := json.Unmarshal(payload, &result); err != nil {
		return nil, &dockerAPIError{
			Method: http.MethodGet,
			Path:   path,
			Detail: fmt.Sprintf("malformed JSON: %s; response=%s", err.Error(), strings.TrimSpace(string(payload))),
		}
	}
	return result, nil
}

func decodeObjectList(path string, payload []byte) ([]map[string]any, error) {
	if len(bytes.TrimSpace(payload)) == 0 || bytes.Equal(bytes.TrimSpace(payload), []byte("null")) {
		return nil, nil
	}
	var result []map[string]any
	if err := json.Unmarshal(payload, &result); err != nil {
		return nil, &dockerAPIError{
			Method: http.MethodGet,
			Path:   path,
			Detail: fmt.Sprintf("malformed JSON: %s; response=%s", err.Error(), strings.TrimSpace(string(payload))),
		}
	}
	return result, nil
}

// Ping is GET /_ping.
func (c *EngineClient) Ping(ctx context.Context) error {
	_, _, err := c.do(ctx, http.MethodGet, "/_ping", nil, nil)
	return err
}

// DaemonVersion is GET /version: the API version the daemon serves and its
// own release.
func (c *EngineClient) DaemonVersion(ctx context.Context) (DaemonVersion, error) {
	payload, err := c.getJSON(ctx, "/version")
	if err != nil {
		return DaemonVersion{}, err
	}
	return decodeDaemonVersion(payload), nil
}

// DaemonFacts is GET /info: the daemon facts the node acts on. The daemon's
// /info payload does not carry the API version; the probe reads that from
// DaemonVersion instead.
func (c *EngineClient) DaemonFacts(ctx context.Context) (DaemonFacts, error) {
	payload, err := c.getJSON(ctx, "/info")
	if err != nil {
		return DaemonFacts{}, err
	}
	return decodeDaemonFacts(payload), nil
}

// PullRegistrySignIn is how every pull this client starts signs in to the
// registry, for an error report: the pull request carries no X-Registry-Auth
// header, and the Docker daemon holds no registry credentials of its own
// (they are a client-side setting), so the registry sees an anonymous pull.
// A change that sends credentials changes this text in the same change.
const PullRegistrySignIn = "anonymously: the pull sent no registry credentials (no X-Registry-Auth header)"

// PullImage is POST /images/create. It reads the complete event stream —
// that is what completes the pull and exposes a registry error embedded in
// an HTTP 200. Registry access is anonymous.
//
// The pull's event stream is a STREAMING call: the idle watchdog bounds
// SILENCE between progress events, never the total — a 20 GB pull that
// keeps streaming for an hour never times out, and one that goes silent
// for the call timeout is cancelled with the complete reason.
func (c *EngineClient) PullImage(ctx context.Context, reference string) ([]ImagePullEvent, error) {
	interval := c.idleInterval()
	ctx, watchdog := withIdleTimeout(ctx, interval)
	defer watchdog.stop()

	query := url.Values{"fromImage": {reference}}
	rawURL := "http://docker.invalid" + negotiatedAPIPrefix + "/images/create?" + query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, nil)
	if err != nil {
		return nil, &dockerAPIError{Method: http.MethodPost, Path: "/images/create", Detail: err.Error()}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, &dockerAPIError{Method: http.MethodPost, Path: "/images/create",
			Detail: streamFailureDetail("pull progress events", interval, err, watchdog.idleDeadlineExpired())}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, &dockerAPIError{
			Method:     http.MethodPost,
			Path:       "/images/create",
			StatusCode: resp.StatusCode,
			Detail:     strings.TrimSpace(string(payload)),
		}
	}
	var events []ImagePullEvent
	scanner := bufio.NewScanner(&notifyingReader{body: resp.Body, watchdog: watchdog})
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		event, parseErr := parsePullEvent(line)
		if parseErr != nil {
			return events, parseErr
		}
		events = append(events, event)
	}
	if err := scanner.Err(); err != nil {
		return events, &dockerAPIError{Method: http.MethodPost, Path: "/images/create",
			Detail: streamFailureDetail("pull progress events", interval, err, watchdog.idleDeadlineExpired())}
	}
	return events, nil
}

// PullImageEventsStream pulls one image and invokes onEvent for every
// progress event as it arrives; reading the complete stream is what
// completes the pull and exposes an error embedded in an HTTP 200. This is
// the streaming shape the IMAGE_PULLING fallback reports progress through.
//
// Like PullImage, a STREAMING call: the idle watchdog bounds silence
// between progress events, never the total.
func (c *EngineClient) PullImageEventsStream(ctx context.Context, reference string, onEvent func(ImagePullEvent) error) error {
	interval := c.idleInterval()
	ctx, watchdog := withIdleTimeout(ctx, interval)
	defer watchdog.stop()

	query := url.Values{"fromImage": {reference}}
	rawURL := "http://docker.invalid" + negotiatedAPIPrefix + "/images/create?" + query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, nil)
	if err != nil {
		return &dockerAPIError{Method: http.MethodPost, Path: "/images/create", Detail: err.Error()}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return &dockerAPIError{Method: http.MethodPost, Path: "/images/create",
			Detail: streamFailureDetail("pull progress events", interval, err, watchdog.idleDeadlineExpired())}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return &dockerAPIError{
			Method:     http.MethodPost,
			Path:       "/images/create",
			StatusCode: resp.StatusCode,
			Detail:     strings.TrimSpace(string(payload)),
		}
	}
	scanner := bufio.NewScanner(&notifyingReader{body: resp.Body, watchdog: watchdog})
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		event, parseErr := parsePullEvent(line)
		if parseErr != nil {
			return parseErr
		}
		if err := onEvent(event); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return &dockerAPIError{Method: http.MethodPost, Path: "/images/create",
			Detail: streamFailureDetail("pull progress events", interval, err, watchdog.idleDeadlineExpired())}
	}
	return nil
}

func parsePullEvent(line string) (ImagePullEvent, error) {
	var raw map[string]any
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		return ImagePullEvent{}, &dockerAPIError{
			Method: http.MethodPost,
			Path:   "/images/create",
			Detail: fmt.Sprintf("malformed pull progress: %s; response=%s", err.Error(), line),
		}
	}
	errorDetail, _ := raw["errorDetail"].(map[string]any)
	errorMessage, _ := raw["error"].(string)
	if errorMessage == "" && errorDetail != nil {
		errorMessage, _ = errorDetail["message"].(string)
	}
	if errorMessage != "" {
		return ImagePullEvent{}, &dockerAPIError{
			Method: http.MethodPost,
			Path:   "/images/create",
			// Docker's own words: the call's method and path already say a
			// pull failed (dockerAPIError.Error), and the operator message's
			// Cause line quotes these words alone (DockerErrorText).
			Detail: errorMessage,
		}
	}
	event := ImagePullEvent{
		Status:  stringField(raw["status"]),
		LayerID: stringField(raw["id"]),
	}
	if progress, _ := raw["progressDetail"].(map[string]any); progress != nil {
		event.Current = int64(toInt(progress["current"]))
		event.Total = int64(toInt(progress["total"]))
	}
	return event, nil
}

// stringField carries one pull-progress field as text: a JSON string is
// itself, and any other JSON value is carried as its JSON spelling — the
// line's own bytes are the evidence, never an invented empty (a real empty
// string is one Docker itself sent; a coerced one would be
// indistinguishable from it). A field the line omits is absent: the zero
// string, exactly as before.
func stringField(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	if value == nil {
		return ""
	}
	rendered, err := json.Marshal(value)
	if err != nil {
		// Unreachable for JSON-decoded values (json.Unmarshal only
		// produces marshalable ones), but the honest fallback is the zero
		// string rather than a panic in a progress fold.
		return ""
	}
	return string(rendered)
}

// InspectImage is GET /images/{name}/json. A 404 is DockerNotFoundError.
func (c *EngineClient) InspectImage(ctx context.Context, reference string) (ImageRecord, error) {
	path := "/images/" + reference + "/json"
	status, payload, err := c.do(ctx, http.MethodGet, path, nil, nil, http.StatusNotFound)
	if err != nil {
		return ImageRecord{}, err
	}
	if status == http.StatusNotFound {
		return ImageRecord{}, &DockerNotFoundError{What: "image " + reference}
	}
	decoded, err := decodeObject(path, payload)
	if err != nil {
		return ImageRecord{}, err
	}
	return decodeImageRecord(decoded), nil
}

// RemoveImage is DELETE /images/{name}. An image that is already gone
// counts as removed; an image a container still uses (HTTP 409) raises
// with Docker's complete detail.
func (c *EngineClient) RemoveImage(ctx context.Context, reference string) error {
	path := "/images/" + reference
	_, _, err := c.do(ctx, http.MethodDelete, path, nil, nil, http.StatusNotFound)
	return err
}

// CreateNetwork is POST /networks/create.
func (c *EngineClient) CreateNetwork(ctx context.Context, request NetworkCreateRequest) (string, error) {
	_, body, err := c.do(ctx, http.MethodPost, "/networks/create", nil, request.body)
	if err != nil {
		return "", err
	}
	decoded, err := decodeObject("/networks/create", body)
	if err != nil {
		return "", err
	}
	id, _ := decoded["Id"].(string)
	if id == "" {
		return "", &dockerAPIError{Method: http.MethodPost, Path: "/networks/create", Detail: "response did not contain a network Id"}
	}
	return id, nil
}

// RemoveNetwork is DELETE /networks/{id}. A 404 counts as removed.
func (c *EngineClient) RemoveNetwork(ctx context.Context, networkID string) error {
	path := "/networks/" + networkID
	_, _, err := c.do(ctx, http.MethodDelete, path, nil, nil, http.StatusNotFound)
	return err
}

// ListNetworks is GET /networks?filters={"label":["..."]}.
func (c *EngineClient) ListNetworks(ctx context.Context, label string) ([]ListedNetwork, error) {
	query := url.Values{}
	if label != "" {
		encoded, _ := json.Marshal(map[string][]string{"label": {label}})
		query.Set("filters", string(encoded))
	}
	_, payload, err := c.do(ctx, http.MethodGet, "/networks", query, nil)
	if err != nil {
		return nil, err
	}
	entries, err := decodeObjectList("/networks", payload)
	if err != nil {
		return nil, err
	}
	return decodeListedNetworks(entries), nil
}

// CreateContainer is POST /containers/create. The request's container name
// is sent as the name query parameter (Docker does not accept it in the JSON
// body).
func (c *EngineClient) CreateContainer(ctx context.Context, request ContainerCreateRequest) (string, error) {
	query := url.Values{}
	if request.containerName != "" {
		query.Set("name", request.containerName)
	}
	_, encoded, err := c.do(ctx, http.MethodPost, "/containers/create", query, request.body)
	if err != nil {
		return "", err
	}
	decoded, err := decodeObject("/containers/create", encoded)
	if err != nil {
		return "", err
	}
	id, _ := decoded["Id"].(string)
	if id == "" {
		return "", &dockerAPIError{Method: http.MethodPost, Path: "/containers/create", Detail: "response did not contain a container Id"}
	}
	return id, nil
}

// StartContainer is POST /containers/{id}/start.
func (c *EngineClient) StartContainer(ctx context.Context, containerID string) error {
	_, _, err := c.do(ctx, http.MethodPost, "/containers/"+containerID+"/start", nil, nil)
	return err
}

// StopContainer is POST /containers/{id}/stop. A 304 (already stopped) is
// success, and a 404 names a container that is already gone.
func (c *EngineClient) StopContainer(ctx context.Context, containerID string, timeoutSeconds float64) error {
	query := url.Values{"t": {fmt.Sprintf("%d", int(timeoutSeconds))}}
	status, _, err := c.do(ctx, http.MethodPost, "/containers/"+containerID+"/stop", query, nil, http.StatusNotModified, http.StatusNotFound)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		// The daemon answers a stop of a vanished container with 404, and
		// the executor's stop path deliberately skips vanished containers:
		// once only 304 was accepted here, that skip was dead against the
		// real client and a container removed between observe and stop
		// surfaced as a hard operator-visible failure.
		return &DockerNotFoundError{What: "container " + containerID}
	}
	return nil
}

// WaitContainer is POST /containers/{id}/wait. A 404 names a container
// that is already gone, the same vanishing the executor's stop path skips.
func (c *EngineClient) WaitContainer(ctx context.Context, containerID string) error {
	status, _, err := c.do(ctx, http.MethodPost, "/containers/"+containerID+"/wait", nil, nil, http.StatusNotFound)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return &DockerNotFoundError{What: "container " + containerID}
	}
	return nil
}

// RemoveContainer is DELETE /containers/{id}. It also removes the
// container's anonymous volumes (v=1): an engine image that declares a VOLUME
// gets a new one for every container, and nothing else ever removes it. Named
// volumes and bind mounts, the cached filesets among them, are never touched.
func (c *EngineClient) RemoveContainer(ctx context.Context, containerID string, force bool) error {
	forceValue := "0"
	if force {
		forceValue = "1"
	}
	query := url.Values{"force": {forceValue}, "v": {"1"}}
	path := "/containers/" + containerID
	status, _, err := c.do(ctx, http.MethodDelete, path, query, nil, http.StatusNotFound)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return &DockerNotFoundError{What: "container " + containerID}
	}
	return nil
}

// InspectContainer is GET /containers/{id}/json.
func (c *EngineClient) InspectContainer(ctx context.Context, containerID string) (ContainerInspection, error) {
	path := "/containers/" + containerID + "/json"
	status, payload, err := c.do(ctx, http.MethodGet, path, nil, nil, http.StatusNotFound)
	if err != nil {
		return ContainerInspection{}, err
	}
	if status == http.StatusNotFound {
		return ContainerInspection{}, &DockerNotFoundError{What: "container " + containerID}
	}
	inspection, err := DecodeDockerContainerInspection(payload)
	if err != nil {
		return ContainerInspection{}, &dockerAPIError{
			Method: http.MethodGet,
			Path:   path,
			Detail: fmt.Sprintf("malformed JSON: %s; response=%s", err.Error(), strings.TrimSpace(string(payload))),
		}
	}
	return inspection, nil
}

// dockerContainerTop is Docker's GET /containers/{id}/top answer.
type dockerContainerTop struct {
	Titles    []string   `json:"Titles"`
	Processes [][]string `json:"Processes"`
}

// TopContainer is GET /containers/{id}/top.
func (c *EngineClient) TopContainer(ctx context.Context, containerID string) (ContainerTop, error) {
	path := "/containers/" + containerID + "/top"
	status, payload, err := c.do(ctx, http.MethodGet, path, nil, nil, http.StatusNotFound)
	if err != nil {
		return ContainerTop{}, err
	}
	if status == http.StatusNotFound {
		return ContainerTop{}, &DockerNotFoundError{What: "container " + containerID}
	}
	var top dockerContainerTop
	if err := json.Unmarshal(payload, &top); err != nil {
		return ContainerTop{}, &dockerAPIError{
			Method: http.MethodGet,
			Path:   path,
			Detail: fmt.Sprintf("malformed JSON: %s; response=%s", err.Error(), strings.TrimSpace(string(payload))),
		}
	}
	return ContainerTop(top), nil
}

// formatDockerSince renders one unix-nanosecond cursor as the Docker API's
// sub-second since value ("seconds.nanoseconds"), the form the daemon's own
// timestamp parser reads back at full precision, so a log follower's next
// read starts at the exact moment its previous read began. Zero stays "0":
// the epoch means "every log the container holds", which is what the log
// tails and the verification reads ask for.
func formatDockerSince(sinceUnixNanoseconds int64) string {
	if sinceUnixNanoseconds <= 0 {
		return "0"
	}
	seconds := sinceUnixNanoseconds / int64(time.Second)
	nanoseconds := sinceUnixNanoseconds % int64(time.Second)
	return fmt.Sprintf("%d.%09d", seconds, nanoseconds)
}

// ContainerLogs is GET /containers/{id}/logs. The multiplexed framing is
// decoded so callers see the log text, not the 8-byte stream headers.
func (c *EngineClient) ContainerLogs(ctx context.Context, containerID string, sinceUnixNanoseconds int64) ([]byte, error) {
	payload, err := c.containerLogsPayload(ctx, containerID, sinceUnixNanoseconds)
	if err != nil {
		return nil, err
	}
	return []byte(DecodeDockerLogs(payload)), nil
}

// ContainerLogLines is GET /containers/{id}/logs decoded into lines that
// keep the stream each arrived on: the log-phase marker matcher narrows
// patterns by stream, so this decode must not flatten the origin away.
func (c *EngineClient) ContainerLogLines(ctx context.Context, containerID string, sinceUnixNanoseconds int64) ([]LogLine, error) {
	payload, err := c.containerLogsPayload(ctx, containerID, sinceUnixNanoseconds)
	if err != nil {
		return nil, err
	}
	return DecodeDockerLogLines(payload), nil
}

// ContainerLogLinesTail is GET /containers/{id}/logs?tail=<lineCount>
// decoded into lines that keep their stream: the END of the log. A read
// since a cursor is bounded from the front (ContainerLogLimitBytes), so a
// log longer than the bound would answer with its head; a failure's
// evidence needs the newest lines, which Docker's tail selects.
func (c *EngineClient) ContainerLogLinesTail(ctx context.Context, containerID string, lineCount int) ([]LogLine, error) {
	payload, err := c.ContainerLogsTail(ctx, containerID, lineCount)
	if err != nil {
		return nil, err
	}
	return DecodeDockerLogLines(payload), nil
}

// containerLogsPayload fetches one container's framed log payload since a
// wall-clock nanosecond, bounded and cut at a complete frame boundary.
func (c *EngineClient) containerLogsPayload(ctx context.Context, containerID string, sinceUnixNanoseconds int64) ([]byte, error) {
	query := url.Values{"stdout": {"1"}, "stderr": {"1"}}
	if sinceUnixNanoseconds > 0 {
		query.Set("since", formatDockerSince(sinceUnixNanoseconds))
	}
	path := "/containers/" + containerID + "/logs"
	_, payload, err := c.do(ctx, http.MethodGet, path, query, nil)
	if err != nil {
		return nil, err
	}
	// The do() read carries a +1 sentinel byte: a payload longer than the
	// limit was cut by the bound, not by the log's end. The cut lands at
	// an arbitrary byte, so it moves to the last complete frame boundary
	// before decoding — the sentinel once went unchecked and a mid-frame
	// cut reached the decoder, whose torn-frame answer was the raw
	// framing.
	if len(payload) > ContainerLogLimitBytes {
		payload = TrimToCompleteFrames(payload[:ContainerLogLimitBytes])
	}
	return payload, nil
}

// ListContainers is GET /containers/json?all=1&filters={"label":["..."]}.
func (c *EngineClient) ListContainers(ctx context.Context, label string) ([]ListedContainer, error) {
	query := url.Values{"all": {"1"}}
	if label != "" {
		encoded, _ := json.Marshal(map[string][]string{"label": {label}})
		query.Set("filters", string(encoded))
	}
	_, payload, err := c.do(ctx, http.MethodGet, "/containers/json", query, nil)
	if err != nil {
		return nil, err
	}
	entries, err := decodeObjectList("/containers/json", payload)
	if err != nil {
		return nil, err
	}
	return decodeListedContainers(entries), nil
}
