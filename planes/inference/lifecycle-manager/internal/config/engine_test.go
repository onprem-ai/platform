package config

import (
	"strings"
	"testing"
)

// TestTheContainerEngineIsReadFromTheConfiguration: a configuration names its
// engine, a configuration written before the choice existed runs on Docker,
// and anything else is refused with the choices.
func TestTheContainerEngineIsReadFromTheConfiguration(t *testing.T) {
	for value, want := range map[string]ContainerEngine{"": EngineDocker, "docker": EngineDocker, "podman": EnginePodman, "podman\n": EnginePodman} {
		got, err := ResolveContainerEngine(func(string) string { return value })
		if err != nil || got != want {
			t.Fatalf("ResolveContainerEngine(%q) = %q, %v; want %q", value, got, err, want)
		}
	}
	if _, err := ResolveContainerEngine(func(string) string { return "containerd" }); err == nil ||
		!strings.Contains(err.Error(), "neither docker nor podman") {
		t.Fatalf("an unknown engine = %v, want a refusal naming the choices", err)
	}
	if EnginePodman.Socket() != "/run/podman/podman.sock" || EngineDocker.Socket() != "/var/run/docker.sock" {
		t.Fatal("the engines' sockets are not their own")
	}
	noSocket, noCommand := func(string) bool { return false }, func(string) bool { return false }
	podmanCommand := func(name string) bool { return name == "podman" }
	if DetectContainerEngine(noSocket, podmanCommand) != EnginePodman ||
		DetectContainerEngine(noSocket, noCommand) != EngineDocker ||
		DetectContainerEngine(func(string) bool { return true }, podmanCommand) != EngineDocker {
		t.Fatal("a first install chooses Podman when its socket is here, Docker otherwise")
	}
}
