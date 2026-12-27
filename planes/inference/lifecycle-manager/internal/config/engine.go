package config

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
)

// ContainerEngine is the container engine an inference node runs its
// containers on: Docker, or Podman through its Docker-compatible socket, which
// the same Docker Engine API client drives. The installer chooses it once, at
// the first install, and writes it into the node's configuration file
// (CONTAINER_ENGINE); every later install, update and start reads it there, so
// installing the other engine later changes nothing.
type ContainerEngine string

const (
	// EngineDocker runs the node's containers on Docker's own daemon.
	EngineDocker ContainerEngine = "docker"
	// EnginePodman runs them on Podman, through the socket podman.socket
	// serves for root.
	EnginePodman ContainerEngine = "podman"

	// dockerSocketPath is Docker's own socket.
	dockerSocketPath = "/var/run/docker.sock"
	// podmanSocketPath is the Docker-compatible socket podman.socket serves
	// for root.
	podmanSocketPath = "/run/podman/podman.sock"
)

// Socket is the engine's API socket on the machine, which only the container
// admission control (and root's own commands) reach.
func (e ContainerEngine) Socket() string {
	if e == EnginePodman {
		return podmanSocketPath
	}
	return dockerSocketPath
}

// RegistryCertificatesDirectory is where the engine reads a registry's own
// certificate authorities (certs.d) at every pull: the container admission
// control writes the trusted certificate authorities folder's certificates
// there before it forwards a pull.
func (e ContainerEngine) RegistryCertificatesDirectory() string {
	if e == EnginePodman {
		return trustedauthorities.PodmanCertificatesDirectory
	}
	return trustedauthorities.DockerCertificatesDirectory
}

// StopOrderUnits are the units the container admission control is ordered
// after, so systemd stops it, and the inference node behind it, before them
// at a machine shutdown: the node then still reaches the engine to stop its
// models. Podman's API is podman.service, which podman.socket starts on
// demand; ordering after the socket alone lets systemd stop the service in
// parallel with the node.
func (e ContainerEngine) StopOrderUnits() string {
	if e == EnginePodman {
		return "podman.socket podman.service"
	}
	return "docker.service"
}

// ResolveContainerEngine is the engine one configuration names:
// CONTAINER_ENGINE, or Docker for a configuration written before the choice
// was recorded. A value that is neither is refused, with the choices.
func ResolveContainerEngine(getenv func(string) string) (ContainerEngine, error) {
	switch value := ContainerEngine(strings.TrimSpace(getenv("CONTAINER_ENGINE"))); value {
	case "", EngineDocker:
		return EngineDocker, nil
	case EnginePodman:
		return EnginePodman, nil
	default:
		return "", fmt.Errorf("CONTAINER_ENGINE is %q, which is neither docker nor podman; set it to the engine this inference node runs its containers on and run %s", string(value), operatormessage.ConfigApplyCommand)
	}
}

// DetectContainerEngine is the engine a first install chooses: Docker when
// its daemon answers on its socket, else Podman when the podman command is on
// the machine, else Docker. A machine whose Docker runs keeps Docker even when
// Podman is installed beside it. Podman's API socket need not run yet: the
// install starts it.
func DetectContainerEngine(socketAnswers func(string) bool, commandExists func(string) bool) ContainerEngine {
	if !socketAnswers(dockerSocketPath) && commandExists(string(EnginePodman)) {
		return EnginePodman
	}
	return EngineDocker
}

// SocketExists says whether path is a socket on this machine that accepts a
// connection. A stopped Docker leaves its socket file behind, and a file
// nothing listens on is no engine.
func SocketExists(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	connection, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return false
	}
	_ = connection.Close()
	return true
}
