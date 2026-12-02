package containers

import (
	"strings"
	"testing"
)

// socketEnv builds a getenv for socket discovery tests.
func socketEnv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func withPathObservation(t *testing.T, observe func(path string) (string, string)) {
	t.Helper()
	original := observePath
	observePath = observe
	t.Cleanup(func() { observePath = original })
}

func withIdentitySeams(t *testing.T, uid int, home string) {
	t.Helper()
	originalUID, originalHome := processUID, userHomeDir
	processUID = func() int { return uid }
	userHomeDir = func() string { return home }
	t.Cleanup(func() { processUID, userHomeDir = originalUID, originalHome })
}

func TestDiscoverSocketsOrdersEveryCandidate(t *testing.T) {
	withPathObservation(t, func(string) (string, string) { return pathPresent, "" })
	withIdentitySeams(t, 1000, "/home/ops")
	candidates := DiscoverSockets(socketEnv(map[string]string{
		"DOCKER_API_SOCKET_PATH": "/custom/docker.sock",
		"XDG_RUNTIME_DIR":        "/run/user/1000",
	}))
	type expectation struct{ path, source string }
	// The rootless-xdg and rootless-uid candidates collapse onto one path.
	want := []expectation{
		{"/custom/docker.sock", "docker-api-socket-path"},
		{"/var/run/docker.sock", "standard"},
		{"/run/docker.sock", "systemd"},
		{"/run/user/1000/docker.sock", "rootless-xdg"},
		{"/home/ops/.docker/desktop/docker.sock", "docker-desktop"},
	}
	if len(candidates) != len(want) {
		for _, candidate := range candidates {
			t.Logf("candidate: %s (%s)", candidate.Path, candidate.Source)
		}
		t.Fatalf("candidates = %d, want %d", len(candidates), len(want))
	}
	for index, expected := range want {
		if candidates[index].Path != expected.path || candidates[index].Source != expected.source {
			t.Fatalf("candidate %d = %s (%s), want %s (%s)",
				index, candidates[index].Path, candidates[index].Source, expected.path, expected.source)
		}
		if !candidates[index].Exists() {
			t.Fatalf("candidate %s should exist", candidates[index].Path)
		}
	}
}

func TestDiscoverSocketsParsesAUnixDockerHost(t *testing.T) {
	withPathObservation(t, func(string) (string, string) { return pathAbsent, "" })
	candidates := DiscoverSockets(socketEnv(map[string]string{
		"DOCKER_HOST": "unix:///run/alt/docker.sock",
	}))
	var found bool
	for _, candidate := range candidates {
		if candidate.Source == "docker-host" {
			found = true
			if candidate.Path != "/run/alt/docker.sock" {
				t.Fatalf("docker-host path = %q, want /run/alt/docker.sock", candidate.Path)
			}
		}
	}
	if !found {
		t.Fatal("the docker-host candidate is missing")
	}
}

func TestDiscoverSocketsRecordsANonUnixDockerHostInsteadOfPassingItOver(t *testing.T) {
	// A DOCKER_HOST this client cannot honour must reach the trace, or the
	// verdict would describe a different daemon than the operator configured.
	withPathObservation(t, func(string) (string, string) { return pathAbsent, "" })
	candidates := DiscoverSockets(socketEnv(map[string]string{
		"DOCKER_HOST": "tcp://10.0.0.1:2375",
	}))
	var recorded *SocketCandidate
	for index, candidate := range candidates {
		if candidate.Source == "docker-host" {
			recorded = &candidates[index]
		}
	}
	if recorded == nil {
		t.Fatal("the non-unix docker-host candidate is missing")
	}
	if recorded.State != pathUnusableScheme {
		t.Fatalf("state = %q, want %q", recorded.State, pathUnusableScheme)
	}
	if recorded.Exists() {
		t.Fatal("an unusable candidate must not count as existing")
	}
	if !strings.Contains(recorded.stateDescription(), "unix sockets only") {
		t.Fatalf("state description = %q", recorded.stateDescription())
	}
}

// TestDiscoverSocketsUsesOnlyTheConfiguredProxy: a node with the
// container-admission-control configured reaches Docker through it alone, never
// through Docker's own socket, whatever else is present: the configured
// path alone decides, and no second setting has to agree with it.
func TestDiscoverSocketsUsesOnlyTheConfiguredProxy(t *testing.T) {
	withPathObservation(t, func(string) (string, string) { return pathPresent, "" })
	candidates := DiscoverSockets(socketEnv(map[string]string{
		"CONTAINER_ADMISSION_CONTROL_SOCKET_PATH": "/run/onprem-ai/container-admission-control.sock",
		"DOCKER_HOST": "unix:///var/run/docker.sock",
	}))
	if len(candidates) != 1 || candidates[0].Source != "container-admission-control" ||
		candidates[0].Path != "/run/onprem-ai/container-admission-control.sock" {
		t.Fatalf("candidates = %+v, want only the configured proxy", candidates)
	}
}

// TestAnAbsentProxyIsReportedNotBypassed: a configured proxy that is not
// there resolves to no socket at all, so the probe reports it; Docker's
// own socket, present and usable, is never used instead.
func TestAnAbsentProxyIsReportedNotBypassed(t *testing.T) {
	withPathObservation(t, func(path string) (string, string) {
		if path == "/run/onprem-ai/container-admission-control.sock" {
			return pathAbsent, ""
		}
		return pathPresent, ""
	})
	getenv := socketEnv(map[string]string{"CONTAINER_ADMISSION_CONTROL_SOCKET_PATH": "/run/onprem-ai/container-admission-control.sock"})
	if socket := ResolveSocket(getenv); socket != "" {
		t.Fatalf("ResolveSocket = %q, want none: an absent proxy must not fall back to Docker's own socket", socket)
	}
}

func TestDiscoverSocketsDistinguishesADeniedPathFromAnAbsentOne(t *testing.T) {
	withPathObservation(t, func(path string) (string, string) {
		if path == "/protected/docker.sock" {
			return pathPermissionDenied, "EACCES"
		}
		return pathAbsent, ""
	})
	candidates := DiscoverSockets(socketEnv(map[string]string{
		"DOCKER_API_SOCKET_PATH": "/protected/docker.sock",
	}))
	if candidates[0].State != pathPermissionDenied {
		t.Fatalf("state = %q, want %q", candidates[0].State, pathPermissionDenied)
	}
	if candidates[0].stateDescription() != "denied(EACCES)" {
		t.Fatalf("state description = %q, want denied(EACCES)", candidates[0].stateDescription())
	}
	if candidates[0].Exists() {
		t.Fatal("a denied path must not count as an existing socket")
	}
}

func TestDiscoverSocketsRecordsAnUnreadablePath(t *testing.T) {
	withPathObservation(t, func(path string) (string, string) {
		if path == "/var/run/docker.sock" {
			return pathUnreadable, "stat error: weird mount"
		}
		return pathAbsent, ""
	})
	candidates := DiscoverSockets(nil)
	if candidates[0].stateDescription() != "unreadable(stat error: weird mount)" {
		t.Fatalf("state description = %q", candidates[0].stateDescription())
	}
}

func TestResolveSocketReturnsTheFirstPresentCandidate(t *testing.T) {
	withPathObservation(t, func(path string) (string, string) {
		if path == "/run/docker.sock" {
			return pathPresent, ""
		}
		return pathAbsent, ""
	})
	if resolved := ResolveSocket(nil); resolved != "/run/docker.sock" {
		t.Fatalf("ResolveSocket() = %q, want /run/docker.sock", resolved)
	}
	withPathObservation(t, func(string) (string, string) { return pathAbsent, "" })
	if resolved := ResolveSocket(nil); resolved != "" {
		t.Fatalf("ResolveSocket() with no socket = %q, want empty", resolved)
	}
}

func TestSocketTraceNamesEveryCandidateWithItsState(t *testing.T) {
	trace := SocketTrace([]SocketCandidate{
		{Path: "/var/run/docker.sock", Source: "standard", State: pathPresent},
		{Path: "tcp://10.0.0.1:2375", Source: "docker-host", State: pathUnusableScheme, Detail: "this node connects to unix sockets only"},
	})
	if !strings.Contains(trace, "/var/run/docker.sock(standard,present)") {
		t.Fatalf("trace = %q", trace)
	}
	if !strings.Contains(trace, "tcp://10.0.0.1:2375(docker-host,unusable(this node connects to unix sockets only))") {
		t.Fatalf("trace = %q", trace)
	}
}
