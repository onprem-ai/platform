package controlplane

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// ContainerEngine is the container engine the control plane runs on, as the
// machine records it: Docker, or Podman through its Docker-compatible socket.
// It is chosen once, at the first install, and recorded in .env
// (CONTAINER_ENGINE, CONTAINER_ENGINE_SOCKET); every later command reads it
// there, so installing the other engine later changes nothing. How the engine
// is driven is the adapter's (internal/engine), never this type's.
type ContainerEngine struct {
	// Name is "docker" or "podman"; empty is docker.
	Name string
	// SocketPath is the engine's API socket on this machine; empty is Docker's
	// default, /var/run/docker.sock.
	SocketPath string
}

const (
	// EngineDocker runs the control plane on Docker's own daemon.
	EngineDocker = "docker"
	// EnginePodman runs the control plane on Podman's Docker-compatible socket.
	EnginePodman = "podman"
	// DockerSocketPath is Docker's default socket.
	DockerSocketPath = engine.DockerSocketPath
	// PodmanSocketPath is the socket podman.socket serves for root.
	PodmanSocketPath = engine.PodmanSocketPath
)

// LogMaxSize is the size of one service log file (the compose file's
// x-logging, CONTAINER_LOG_MAX_SIZE): Docker keeps three files (max-file),
// Podman keeps one whatever max-file says, so it gets the three as one file
// and every service keeps 150 MB of log on both engines.
func (e ContainerEngine) LogMaxSize() string {
	if e.Name == EnginePodman {
		return "150m"
	}
	return "50m"
}

// Socket is the engine's socket on this machine.
func (e ContainerEngine) Socket() string {
	if e.Name == EnginePodman {
		if e.SocketPath != "" {
			return e.SocketPath
		}
		return PodmanSocketPath
	}
	return e.SocketPath
}

// Stack is this engine's adapter for the control plane of layout, on the host.
// The compose project's directory is the data folder, where the compose
// file's relative paths and the generated variables file are. inJob is true
// in the update job's container, where the engine's socket is mounted at
// Docker's path and the host's systemd is out of reach.
func (e ContainerEngine) Stack(layout Layout, inJob bool) engine.Command {
	command := engine.Command{Name: e.Recorded(), Directory: layout.DataDirectory(), InstallDirectory: layout.Directory, DataFolder: layout.Home(), InUpdateJob: inJob}
	switch {
	case inJob:
		command.Socket = DockerSocketPath
	case e.Name == EnginePodman:
		command.Socket = e.Socket()
	}
	if !inJob {
		// The docker command line keeps its settings in the data folder:
		// the keeper's unit may write nowhere else, and root's own
		// ~/.docker stays the person's.
		command.ConfigDirectory = layout.EngineConfigDirectory()
	}
	return command
}

// Recorded is the engine this machine records: docker or podman.
func (e ContainerEngine) Recorded() string {
	if e.Name == "" {
		return EngineDocker
	}
	return e.Name
}

// HostSocket is the engine's socket on the host, which the compose file mounts
// into the container admission control.
func (e ContainerEngine) HostSocket() string {
	if socket := e.Socket(); socket != "" {
		return socket
	}
	return DockerSocketPath
}

// Words is the engine's name as an operator reads it.
func (e ContainerEngine) Words() string {
	if e.Name == EnginePodman {
		return "Podman"
	}
	return "Docker"
}

// RecordedContainerEngine is the engine .env records; ok is false for a
// machine installed before the choice was recorded, which runs on Docker.
func RecordedContainerEngine(environment map[string]string) (ContainerEngine, bool, error) {
	name := strings.TrimSpace(environment["CONTAINER_ENGINE"])
	if name == "" {
		return ContainerEngine{Name: EngineDocker}, false, nil
	}
	if name != EngineDocker && name != EnginePodman {
		return ContainerEngine{}, false, Expected("container-engine-unknown", fmt.Sprintf(
			"CONTAINER_ENGINE in .env is %q, which is neither docker nor podman. Set it to the engine this control plane runs on, "+
				"or remove the line on a Docker machine, and run the command again.", name))
	}
	return ContainerEngine{Name: name, SocketPath: strings.TrimSpace(environment["CONTAINER_ENGINE_SOCKET"])}, true, nil
}

// DetectContainerEngine chooses the engine for a first install: Docker when
// its daemon answers on its socket, else Podman when the podman command is on
// this machine, else Docker (whose check then says what is missing). A machine
// whose Docker runs keeps Docker even when Podman is installed beside it
// (Ubuntu's runners have both); --container-engine podman picks Podman there.
// Podman's API socket need not run yet: the install starts it.
func DetectContainerEngine(socketAnswers func(string) bool, commandExists func(string) bool) ContainerEngine {
	if !socketAnswers(DockerSocketPath) && commandExists(EnginePodman) {
		return ContainerEngine{Name: EnginePodman, SocketPath: PodmanSocketPath}
	}
	return ContainerEngine{Name: EngineDocker}
}

// CommandExists says whether a command is on this machine's PATH.
func CommandExists(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// ParseContainerEngine is the engine --container-engine names.
func ParseContainerEngine(name string) (ContainerEngine, error) {
	switch strings.TrimSpace(name) {
	case EngineDocker:
		return ContainerEngine{Name: EngineDocker}, nil
	case EnginePodman:
		return ContainerEngine{Name: EnginePodman, SocketPath: PodmanSocketPath}, nil
	}
	return ContainerEngine{}, Expected("container-engine-unknown", fmt.Sprintf(
		"--container-engine is %q, which is neither docker nor podman. Name the engine this control plane runs on, "+
			"or leave the option out to keep the one this machine was installed with.", name))
}

// SocketExists is the real check DetectContainerEngine uses: a socket that
// accepts a connection. A stopped Docker leaves its socket file behind, and a
// file nothing listens on is no engine.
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
