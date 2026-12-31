package controlplane

import (
	"strings"
	"testing"
)

// TestTheRetiredDefaultDownloadAddressMovesAndAMirrorStays: the download
// address a control plane stored before 5.0 by default moves to the current
// default at its next install or update; any other address is a mirror and
// stays as the operator gave it.
func TestTheRetiredDefaultDownloadAddressMovesAndAMirrorStays(t *testing.T) {
	for stored, want := range map[string]string{
		"https://license.api.onprem.ai":   DefaultSoftwareReleaseURL,
		"https://license.api.onprem.ai/":  DefaultSoftwareReleaseURL,
		" https://license.api.onprem.ai ": DefaultSoftwareReleaseURL,
		"https://get.onprem.ai":           "https://get.onprem.ai",
		"https://mirror.example.internal": "https://mirror.example.internal",
		"":                                "",
	} {
		if got := CurrentSoftwareReleaseURL(stored); got != want {
			t.Fatalf("CurrentSoftwareReleaseURL(%q) = %q, want %q", stored, got, want)
		}
	}
}

// TestTheContainerEngineIsChosenOnceAndRecorded: a first install picks Podman
// when its socket is on the machine, Docker otherwise; .env records the choice
// with the socket the compose file mounts, and every later run reads it back,
// so a second engine installed later changes nothing.
func TestTheContainerEngineIsChosenOnceAndRecorded(t *testing.T) {
	podman := DetectContainerEngine(func(string) bool { return false }, func(name string) bool { return name == "podman" })
	// A machine whose Docker runs keeps Docker though Podman is there too.
	if both := DetectContainerEngine(func(string) bool { return true }, func(string) bool { return true }); both.Name != EngineDocker {
		t.Fatalf("with both sockets = %+v, want Docker, whose daemon runs", both)
	}
	if chosen, err := ParseContainerEngine("podman"); err != nil || chosen.Socket() != PodmanSocketPath {
		t.Fatalf("--container-engine podman = %+v, %v", chosen, err)
	}
	if _, err := ParseContainerEngine("cri-o"); err == nil {
		t.Fatal("--container-engine cri-o was accepted")
	}
	if podman.Name != EnginePodman || podman.Socket() != PodmanSocketPath {
		t.Fatalf("with Podman's socket present = %+v, want Podman", podman)
	}
	docker := DetectContainerEngine(func(string) bool { return false }, func(string) bool { return false })
	if docker.Name != EngineDocker || docker.HostSocket() != DockerSocketPath || docker.Socket() != "" {
		t.Fatalf("without Podman = %+v, want Docker at its default socket", docker)
	}

	rendered := string(ComposeEnvironment{InstallDirectory: "/opt/onprem-ai/control-plane", ContainerEngine: podman}.Render())
	for _, want := range []string{"CONTAINER_ENGINE=podman\n", "CONTAINER_ENGINE_SOCKET=/run/podman/podman.sock\n"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf(".env lacks %q:\n%s", want, rendered)
		}
	}
	// Podman keeps one log file whatever max-file says: it gets Docker's three
	// as one, so every service keeps the same total on both engines.
	if !strings.Contains(rendered, "CONTAINER_LOG_MAX_SIZE=150m\n") {
		t.Fatalf(".env on Podman lacks CONTAINER_LOG_MAX_SIZE=150m:\n%s", rendered)
	}
	if onDocker := string(ComposeEnvironment{ContainerEngine: docker}.Render()); !strings.Contains(onDocker, "CONTAINER_LOG_MAX_SIZE=50m\n") {
		t.Fatalf(".env on Docker lacks CONTAINER_LOG_MAX_SIZE=50m:\n%s", onDocker)
	}
	recorded, wasRecorded, err := RecordedContainerEngine(map[string]string{
		"CONTAINER_ENGINE": "podman", "CONTAINER_ENGINE_SOCKET": "/run/podman/podman.sock"})
	if err != nil || !wasRecorded || recorded.Socket() != PodmanSocketPath {
		t.Fatalf("read back = %+v, %v, %v; want the recorded Podman", recorded, wasRecorded, err)
	}
	// A machine installed before the choice was recorded runs on Docker.
	if legacy, wasRecorded, err := RecordedContainerEngine(map[string]string{}); err != nil || wasRecorded || legacy.Name != EngineDocker {
		t.Fatalf("an older .env = %+v, %v, %v; want Docker, not recorded", legacy, wasRecorded, err)
	}
	if _, _, err := RecordedContainerEngine(map[string]string{"CONTAINER_ENGINE": "containerd"}); err == nil ||
		!strings.Contains(err.Error(), "neither docker nor podman") {
		t.Fatalf("an unknown engine = %v, want a refusal naming the choices", err)
	}
}
