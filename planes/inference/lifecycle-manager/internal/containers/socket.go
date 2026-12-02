package containers

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Path observation states, pinned by tests.
const (
	pathPresent          = "present"
	pathAbsent           = "absent"
	pathPermissionDenied = "permission-denied"
	pathUnreadable       = "unreadable"
	pathUnusableScheme   = "unusable-scheme"
)

// SocketCandidate is one place the node looked for a Docker Engine API socket.
type SocketCandidate struct {
	Path   string
	Source string
	State  string
	Detail string
}

// Exists reports whether this candidate is a usable socket.
func (c SocketCandidate) Exists() bool { return c.State == pathPresent }

// stateDescription is the operator-facing trace fragment for one candidate.
func (c SocketCandidate) stateDescription() string {
	return describePathState(c.State, c.Detail)
}

// describePathState is the operator-facing description of one observed path:
// an absent socket, a denied one, and an unreadable one are different
// problems with different fixes.
func describePathState(state, detail string) string {
	switch state {
	case pathPresent:
		return "present"
	case pathAbsent:
		return "absent"
	case pathPermissionDenied:
		if detail != "" {
			return "denied(" + detail + ")"
		}
		return "denied"
	case pathUnusableScheme:
		if detail != "" {
			return "unusable(" + detail + ")"
		}
		return "unusable-scheme"
	case pathUnreadable:
		if detail != "" {
			return "unreadable(" + detail + ")"
		}
		return "unreadable"
	default:
		return state
	}
}

// observePath is the filesystem-check seam for socket discovery.
var observePath = func(path string) (state, detail string) {
	info, err := os.Stat(path)
	if err == nil {
		if info.IsDir() {
			return pathUnreadable, "path is a directory"
		}
		return pathPresent, ""
	}
	if os.IsNotExist(err) {
		return pathAbsent, ""
	}
	if os.IsPermission(err) || strings.Contains(strings.ToLower(err.Error()), "permission denied") {
		return pathPermissionDenied, "EACCES"
	}
	return pathUnreadable, err.Error()
}

var processUID = os.Getuid

var userHomeDir = func() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home
}

// DiscoverSockets returns every socket candidate in one fixed order —
// override, DOCKER_HOST, then the standard locations, since the first
// present candidate wins the resolution — including ones that are absent or
// unusable, so the operator-visible probe trace names every place the node
// looked.
//
// A node installed with the container-admission-control has CONTAINER_ADMISSION_CONTROL_SOCKET_PATH
// set, and then the proxy's socket is its one and only Docker access: the
// only candidate, never followed by Docker's own socket, so a missing or
// broken proxy is reported rather than bypassed and the service account
// never reaches the daemon past the container admission control's allowlist. The path alone says a
// proxy is installed; no second setting has to agree with it.
func DiscoverSockets(getenv func(string) string) []SocketCandidate {
	if getenv == nil {
		getenv = os.Getenv
	}
	type entry struct {
		path, source, knownState, knownDetail string
	}
	var entries []entry
	if proxy := strings.TrimSpace(getenv("CONTAINER_ADMISSION_CONTROL_SOCKET_PATH")); proxy != "" {
		state, detail := observePath(proxy)
		return []SocketCandidate{{Path: proxy, Source: "container-admission-control", State: state, Detail: detail}}
	}
	if override := strings.TrimSpace(getenv("DOCKER_API_SOCKET_PATH")); override != "" {
		entries = append(entries, entry{path: override, source: "docker-api-socket-path"})
	}
	dockerHost := strings.TrimSpace(getenv("DOCKER_HOST"))
	if strings.HasPrefix(dockerHost, "unix://") {
		parsed, err := url.Parse(dockerHost)
		path := dockerHost[len("unix://"):]
		if err == nil && parsed.Path != "" {
			path = parsed.Path
		}
		entries = append(entries, entry{path: path, source: "docker-host"})
	} else if dockerHost != "" {
		entries = append(entries, entry{
			path:        dockerHost,
			source:      "docker-host",
			knownState:  pathUnusableScheme,
			knownDetail: "this node connects to unix sockets only",
		})
	}
	entries = append(entries,
		entry{path: "/var/run/docker.sock", source: "standard"},
		entry{path: "/run/docker.sock", source: "systemd"},
	)
	if runtimeDir := strings.TrimSpace(getenv("XDG_RUNTIME_DIR")); runtimeDir != "" {
		entries = append(entries, entry{path: filepath.Join(runtimeDir, "docker.sock"), source: "rootless-xdg"})
	}
	entries = append(entries, entry{
		path:   fmt.Sprintf("/run/user/%d/docker.sock", processUID()),
		source: "rootless-uid",
	})
	if home := userHomeDir(); home != "" {
		entries = append(entries, entry{
			path:   filepath.Join(home, ".docker", "desktop", "docker.sock"),
			source: "docker-desktop",
		})
	}

	seen := map[string]bool{}
	var candidates []SocketCandidate
	for _, item := range entries {
		if item.path == "" || seen[item.path] {
			continue
		}
		seen[item.path] = true
		candidate := SocketCandidate{Path: item.path, Source: item.source}
		if item.knownState != "" {
			candidate.State = item.knownState
			candidate.Detail = item.knownDetail
		} else {
			candidate.State, candidate.Detail = observePath(item.path)
		}
		candidates = append(candidates, candidate)
	}
	return candidates
}

// ResolveSocket returns the first present candidate, or empty when none exist.
func ResolveSocket(getenv func(string) string) string {
	for _, candidate := range DiscoverSockets(getenv) {
		if candidate.Exists() {
			return candidate.Path
		}
	}
	return ""
}

// SocketTrace is the operator-facing list of every candidate the node tried.
func SocketTrace(candidates []SocketCandidate) string {
	parts := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		parts = append(parts, fmt.Sprintf("%s(%s,%s)", candidate.Path, candidate.Source, candidate.stateDescription()))
	}
	return strings.Join(parts, ", ")
}
