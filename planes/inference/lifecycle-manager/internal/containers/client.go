// The container runtime client seam: the interface the container executor,
// the probe, the verification and the GPU metrics exporter consume and the
// tests fake, so no real daemon is needed for tests. Every value crossing it
// is runtime-neutral (observations.go); the Docker adapter (EngineClient)
// decodes Docker's answers into them.

package containers

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"
)

// DockerClient is the container runtime surface the executor uses.
type DockerClient interface {
	// Ping checks the daemon answers at all.
	Ping(ctx context.Context) error
	// DaemonVersion returns the API version the daemon serves and its release.
	DaemonVersion(ctx context.Context) (DaemonVersion, error)
	// DaemonFacts returns the daemon facts the node acts on (the GPU
	// routes, the host, the security options, the image store).
	DaemonFacts(ctx context.Context) (DaemonFacts, error)
	// PullImage pulls an image and returns the progress events; reading the
	// complete stream is what completes the pull.
	PullImage(ctx context.Context, reference string) ([]ImagePullEvent, error)
	// PullImageEventsStream pulls an image and invokes onEvent for every
	// progress event as it arrives; the streaming shape the IMAGE_PULLING
	// fallback reports progress through.
	PullImageEventsStream(ctx context.Context, reference string, onEvent func(ImagePullEvent) error) error
	// CreateNetwork creates a network; returns its id.
	CreateNetwork(ctx context.Context, request NetworkCreateRequest) (string, error)
	// RemoveNetwork removes a network by id; a 404 counts as removed.
	RemoveNetwork(ctx context.Context, networkID string) error
	// ListNetworks returns networks carrying the given label value.
	ListNetworks(ctx context.Context, label string) ([]ListedNetwork, error)
	// CreateContainer creates a container; returns its id.
	CreateContainer(ctx context.Context, request ContainerCreateRequest) (string, error)
	// StartContainer starts a container by id.
	StartContainer(ctx context.Context, containerID string) error
	// StopContainer stops a container by id with the given timeout.
	StopContainer(ctx context.Context, containerID string, timeoutSeconds float64) error
	// WaitContainer waits for a container to exit.
	WaitContainer(ctx context.Context, containerID string) error
	// RemoveContainer removes a container by id; force removes a running one.
	RemoveContainer(ctx context.Context, containerID string, force bool) error
	// InspectContainer returns what the runtime says about the container.
	InspectContainer(ctx context.Context, containerID string) (ContainerInspection, error)
	// InspectImage returns the image's record; a missing image is a
	// *DockerNotFoundError.
	InspectImage(ctx context.Context, reference string) (ImageRecord, error)
	// ContainerLogs returns the container's logs since the given unix second.
	ContainerLogs(ctx context.Context, containerID string, sinceUnixNanoseconds int64) ([]byte, error)
	// ContainerLogLines returns the container's log lines since the given
	// unix nanosecond, each tagged with the stream it arrived on.
	ContainerLogLines(ctx context.Context, containerID string, sinceUnixNanoseconds int64) ([]LogLine, error)
	// ContainerLogLinesTail returns the container's last lineCount log
	// lines, each tagged with the stream it arrived on: the end of the log,
	// however long the log is.
	ContainerLogLinesTail(ctx context.Context, containerID string, lineCount int) ([]LogLine, error)
	// DaemonEvents returns the daemon's events in a closed time window.
	DaemonEvents(ctx context.Context, sinceUnixSeconds, untilUnixSeconds int64) ([]RuntimeEvent, error)
	// ListContainers returns containers carrying the given label value.
	ListContainers(ctx context.Context, label string) ([]ListedContainer, error)
}

// DockerCallTimeout is the per-API-call timeout.
const DockerCallTimeout = 300 * time.Second

// DockerNotFoundError marks a 404 (a missing container/network/image).
type DockerNotFoundError struct {
	What string
}

func (e *DockerNotFoundError) Error() string {
	return e.What + " not found"
}

// dockerAPIError is a failed Docker Engine API call. StatusCode is 0 when
// the failure was a transport error rather than an HTTP status. Detail is
// the complete body Docker sent, or the transport error; never a generic
// class name alone.
type dockerAPIError struct {
	Method     string
	Path       string
	StatusCode int
	Detail     string
}

func (e *dockerAPIError) Error() string {
	if e.StatusCode > 0 {
		return fmt.Sprintf("Docker API %s %s returned HTTP %d: %s", e.Method, e.Path, e.StatusCode, e.Detail)
	}
	return fmt.Sprintf("Docker API %s %s failed: %s", e.Method, e.Path, e.Detail)
}

// DockerErrorText is Docker's own words for a failed call, for the Cause line
// of an operator message: the text Docker sent (prefixed with its HTTP status
// when there was one) or the transport failure, without the call's method and
// path. Any other error is its complete text.
func DockerErrorText(err error) string {
	if err == nil {
		return ""
	}
	var apiError *dockerAPIError
	if errors.As(err, &apiError) {
		if apiError.StatusCode > 0 {
			return fmt.Sprintf("HTTP %d: %s", apiError.StatusCode, apiError.Detail)
		}
		return apiError.Detail
	}
	return err.Error()
}

// ImagePullEvent is one JSON object from the /images/create stream.
type ImagePullEvent struct {
	Status  string
	LayerID string
	Current int64
	Total   int64
}

// PortAllocation is one published port read back from an inspect.
type PortAllocation struct {
	ContainerPort int
	HostPort      int
	HostAddress   string
	Protocol      string
}

// ContainerStatus is one container's inspected state.
type ContainerStatus struct {
	Name         string
	State        string // the contract state name
	ExitCode     int
	RestartCount int
	// Pid is the container's own process as the daemon sees it — the root
	// of HostProcessTree; 0 when it is not running.
	Pid int
	// HostProcessTree is the container's full host process tree — Pid plus
	// every descendant process it spawned on the host (the engine core,
	// workers, grandchildren), walked from the kernel's children files at
	// inspect time. It is the per-replica GPU attribution's join-key list:
	// a container replica's multi-GiB VRAM holder is usually a CHILD of
	// the init process, not the init itself. Best-effort — the root alone
	// when nothing beyond it could be read; nil when not running.
	HostProcessTree []int
	StartedAt       *time.Time
	// PortAllocations are the ports this container publishes right now,
	// read from the same inspect as the state: a container Docker restarts
	// rebinds its ephemeral host ports (each declared port is published
	// ephemeral), so the ports that arrive with the state are the only
	// ones that can be trusted to match it. Empty when the container is
	// not running.
	PortAllocations []PortAllocation
	StatusMessage   string
	// What the runtime itself calls the container, for an operator on the
	// node: its name without Docker's leading "/", and its full id. The id is
	// always the record's; the name is empty when the runtime no longer knows
	// the container.
	RuntimeContainerName string
	RuntimeContainerID   string
	// The image the runtime created the container from, by the id it holds.
	RuntimeImageID string
	// When the container last stopped; nil while it has not stopped since it
	// started (Docker reports the zero time then).
	FinishedAt *time.Time
	// Whether the kernel killed the container's process for running out of memory.
	OOMKilled bool
	// StateError is Docker's own error text for the container (State.Error),
	// empty when Docker reported none.
	StateError string
}

// The Docker state → contract state mapping.
var dockerStates = map[string]string{
	"created":    "CONTAINER_STATE_CREATED",
	"running":    "CONTAINER_STATE_RUNNING",
	"restarting": "CONTAINER_STATE_RESTARTING",
	"exited":     "CONTAINER_STATE_EXITED",
	"dead":       "CONTAINER_STATE_DEAD",
	"paused":     "CONTAINER_STATE_RUNNING",
	"removing":   "CONTAINER_STATE_EXITED",
}

// portsFromInspect parses the port allocations from a container inspect.
// Unknown protocols map to TCP.
func portsFromInspect(inspection ContainerInspection) []PortAllocation {
	var result []PortAllocation
	networkSettings, _ := inspection.document["NetworkSettings"].(map[string]any)
	if networkSettings == nil {
		return result
	}
	ports, _ := networkSettings["Ports"].(map[string]any)
	if ports == nil {
		return result
	}
	// Sort the keys for a deterministic order.
	keys := make([]string, 0, len(ports))
	for key := range ports {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		// key = "<container_port>/<protocol>"
		var containerPort int
		protocol := "tcp"
		if slash := indexByte(key, '/'); slash >= 0 {
			containerPort = parseInt(key[:slash])
			proto := key[slash+1:]
			if proto == "udp" {
				protocol = "udp"
			}
		} else {
			containerPort = parseInt(key)
		}
		bindings, _ := ports[key].([]any)
		for _, binding := range bindings {
			bindingMap, _ := binding.(map[string]any)
			if bindingMap == nil {
				continue
			}
			hostPort := toInt(bindingMap["HostPort"])
			hostIP, _ := bindingMap["HostIp"].(string)
			contractProtocol := "TRANSPORT_PROTOCOL_TCP"
			if protocol == "udp" {
				contractProtocol = "TRANSPORT_PROTOCOL_UDP"
			}
			result = append(result, PortAllocation{
				ContainerPort: containerPort,
				HostPort:      hostPort,
				HostAddress:   hostIP,
				Protocol:      contractProtocol,
			})
		}
	}
	return result
}

func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}

func parseInt(s string) int {
	result := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return result
		}
		result = result*10 + int(c-'0')
	}
	return result
}

func toInt(value any) int {
	switch v := value.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case string:
		return parseInt(v)
	default:
		return 0
	}
}
