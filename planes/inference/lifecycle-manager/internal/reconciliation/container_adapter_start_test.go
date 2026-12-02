package reconciliation

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
)

// startAdapterOnFakeDocker is an adapter whose Docker answers GET /info with
// the given status and body.
func startAdapterOnFakeDocker(t *testing.T, infoStatus int, infoBody string) *ContainerExecutorAdapter {
	t.Helper()
	directory, err := os.MkdirTemp("", "sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", filepath.Join(directory, "docker.sock"))
	if err != nil {
		t.Fatalf("could not listen on a unix socket: %v", err)
	}
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(infoStatus)
			_, _ = w.Write([]byte(infoBody))
			return
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	client, err := containers.Dial(listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return NewContainerExecutorAdapter(containers.NewExecutor(client), nil, "node-1", nil, 0, "", nil, nil)
}

// Docker that cannot describe its GPU runtime fails the start as a Docker
// call with Docker's own words, never as an internal error without a cause.
func TestAStartWhoseDockerCannotDescribeItselfIsADockerFailure(t *testing.T) {
	adapter := startAdapterOnFakeDocker(t, http.StatusInternalServerError, `{"message":"___probe___ daemon is shutting down"}`)

	_, err := adapter.Start(context.Background(), containerAdapterSpec(), 1)
	var failure *containers.ExecutorError
	if !errors.As(err, &failure) {
		t.Fatalf("Start() = %v, want an executor error", err)
	}
	if failure.Code != containers.DockerCallFailedCode {
		t.Fatalf("code = %q, want %q", failure.Code, containers.DockerCallFailedCode)
	}
	if !strings.HasPrefix(failure.Message, "Docker could not describe its GPU runtime, so the containers were not created.\nCause: ") ||
		!strings.Contains(failure.Message, "___probe___ daemon is shutting down") {
		t.Fatalf("message = %q, want the headline and Docker's words as the cause", failure.Message)
	}
}

// A plan GPU this inference node does not have fails the start with the
// container-start code and the GPU named in the cause.
func TestAStartWhoseGPUsCannotBeHandedToDockerNamesTheGPU(t *testing.T) {
	adapter := startAdapterOnFakeDocker(t, http.StatusOK, `{"Runtimes":{"nvidia":{}}}`)
	spec := containerAdapterSpec()
	spec.Containers.Containers[0].Resources.GPUUUIDs = []string{"GPU-___probe___"}

	_, err := adapter.Start(context.Background(), spec, 1)
	var failure *containers.ExecutorError
	if !errors.As(err, &failure) {
		t.Fatalf("Start() = %v, want an executor error", err)
	}
	if failure.Code != containers.ContainerStartFailedCode {
		t.Fatalf("code = %q, want %q", failure.Code, containers.ContainerStartFailedCode)
	}
	if !strings.HasPrefix(failure.Message, "The containers could not be given their GPUs.\nCause: ") ||
		!strings.Contains(failure.Message, "GPU-___probe___") {
		t.Fatalf("message = %q, want the headline and the GPU in the cause", failure.Message)
	}
}
