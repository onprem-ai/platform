package controlplane

import (
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// TestTheInstallNamesTheTwoClientsForPodman: the hint names the packages and
// says they run no Docker daemon.
func TestTheInstallNamesTheTwoClientsForPodman(t *testing.T) {
	for _, want := range []string{
		"dnf config-manager --add-repo https://download.docker.com/linux/rhel/docker-ce.repo",
		"dnf install -y docker-ce-cli docker-compose-plugin", "run no Docker daemon",
	} {
		if !strings.Contains(engine.PodmanComposeInstallHint, want) {
			t.Fatalf("the hint lacks %q: %s", want, engine.PodmanComposeInstallHint)
		}
	}
}

// TestTheUpdateJobDrivesTheRecordedEngineThroughItsMountedSocket: the update
// job's container has the docker command line and Docker's compose program,
// the engine's socket mounted at Docker's path, and no podman command. On a
// Podman machine its adapter must use that socket and still say Podman, the
// engine the machine records; on the host it uses Podman's own socket. Before
// the seam, the job ran podman and failed with "executable file not found"
// (5.0.1-rc.4).
func TestTheUpdateJobDrivesTheRecordedEngineThroughItsMountedSocket(t *testing.T) {
	podman := ContainerEngine{Name: EnginePodman, SocketPath: PodmanSocketPath}
	inJob := podman.Stack(Layout{Directory: testDirectory}, true)
	if inJob.SocketPath() != DockerSocketPath || inJob.Name != engine.Podman || inJob.Words() != "Podman" || !inJob.InUpdateJob {
		t.Fatalf("the update job's adapter = %+v", inJob)
	}
	onHost := podman.Stack(Layout{Directory: testDirectory}, false)
	// On the host the engine check starts podman.socket: a machine records
	// Podman's socket path, so the path alone cannot tell the host from the job.
	if onHost.SocketPath() != PodmanSocketPath || onHost.Directory != (Layout{Directory: testDirectory}).DataDirectory() || onHost.InUpdateJob {
		t.Fatalf("the host's adapter = %+v", onHost)
	}
	docker := ContainerEngine{}.Stack(Layout{Directory: testDirectory}, false)
	if docker.SocketPath() != DockerSocketPath || docker.Name != engine.Docker {
		t.Fatalf("Docker's adapter = %+v", docker)
	}
}
