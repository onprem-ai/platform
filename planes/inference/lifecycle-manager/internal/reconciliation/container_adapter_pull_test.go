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
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// The IMAGE_PULLING fallback's failed pull carries the same pull evidence
// the model image loop reports, read from Docker's own answers: how far the
// pull got, the daemon's proxy without its credentials, Docker's free space
// and the anonymous sign in, with a two-line operator message.
func TestPullMissingImageCarriesThePullEvidence(t *testing.T) {
	dataRoot := t.TempDir()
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
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/create"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"Pulling fs layer","progressDetail":{},"id":"a1b2c3d4e5f6"}` + "\n" +
				`{"status":"Downloading","progressDetail":{"current":1048576,"total":8388608},"id":"a1b2c3d4e5f6"}` + "\n" +
				`{"errorDetail":{"message":"failed to register layer: write /var/lib/docker/overlay2/x: no space left on device"},` +
				`"error":"failed to register layer: write /var/lib/docker/overlay2/x: no space left on device"}` + "\n"))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"DockerRootDir":"` + dataRoot + `","HttpProxy":"","HttpsProxy":"http://ops:hunter2@10.0.0.5:3128","NoProxy":""}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	client, err := containers.Dial(listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	adapter := NewContainerExecutorAdapter(containers.NewExecutor(client), nil, "node-1", nil, 0, "", nil, nil)

	pinned := "registry.example.com/team/model:v1@sha256:" + strings.Repeat("b", 64)
	pullErr := adapter.PullMissingImage(context.Background(), pinned, func(string) {})
	var failure *containers.ExecutorError
	if !errors.As(pullErr, &failure) {
		t.Fatalf("PullMissingImage() = %v, want an executor error", pullErr)
	}
	wantMessage := "Image pull failed: " + pinned + ".\nCause: the disk that holds this inference node's container images is full: " +
		"failed to register layer: write /var/lib/docker/overlay2/x: no space left on device\n" +
		"Fix: Free space under Downloads by removing model images or model weights that no deployed model uses"
	if failure.Code != containers.ImagePullFailedCode || failure.Message != wantMessage {
		t.Fatalf("failure = %q %q, want %q", failure.Code, failure.Message, wantMessage)
	}
	want := map[string]string{
		knownerrors.ImageReference:    pinned,
		knownerrors.ImagePullProgress: "0 of 1 layers done; 1.0 MiB (1048576 bytes) of 8.0 MiB (8388608 bytes) downloaded",
		knownerrors.ProxyInUse:        "http://10.0.0.5:3128 (credentials removed)",
		knownerrors.DockerDiskSpace:   dataRoot,
		knownerrors.RegistrySignIn:    "anonymously: the pull sent no registry credentials (no X-Registry-Auth header) to registry.example.com",
	}
	for key, fragment := range want {
		if !strings.Contains(failure.Context[key], fragment) {
			t.Errorf("%s = %q, want it to contain %q", key, failure.Context[key], fragment)
		}
	}
	for key, value := range failure.Context {
		if strings.Contains(value, "hunter2") || strings.Contains(value, "ops:") {
			t.Errorf("%s carries the proxy credentials: %q", key, value)
		}
	}
}
