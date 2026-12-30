package containers

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newEngineTestServer starts an HTTP server on a real unix socket — the
// same transport the Docker daemon uses — and returns a client dialing it.
func newEngineTestServer(t *testing.T, handler http.HandlerFunc) *EngineClient {
	t.Helper()
	// t.TempDir includes the test name; that can exceed sockaddr_un's
	// path limit under macOS's long temporary root. Keep this fixture short.
	directory, err := os.MkdirTemp("", "sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(directory); err != nil {
			t.Error(err)
		}
	})
	listenConfig := net.ListenConfig{}
	listener, err := listenConfig.Listen(context.Background(), "unix", filepath.Join(directory, "docker.sock"))
	if err != nil {
		t.Fatalf("could not listen on a unix socket: %v", err)
	}
	server := &http.Server{Handler: handler}
	serving := make(chan struct{})
	go func() {
		close(serving)
		_ = server.Serve(listener)
	}()
	<-serving
	t.Cleanup(func() { _ = server.Close() })
	client, err := Dial(listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("could not dial the test daemon: %v", err)
	}
	t.Cleanup(client.Close)
	return client
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func TestEnginePingAndVersionAndInfo(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.44/_ping", "/_ping":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("OK"))
		case "/v1.44/version", "/version":
			writeJSON(w, http.StatusOK, map[string]any{"ApiVersion": "1.44", "Version": "27.5.1"})
		case "/v1.44/info", "/info":
			writeJSON(w, http.StatusOK, map[string]any{"OperatingSystem": "Ubuntu 24.04.1 LTS"})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ctx := context.Background()
	if err := client.Ping(ctx); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	version, err := client.DaemonVersion(ctx)
	if err != nil {
		t.Fatalf("DaemonVersion() error = %v", err)
	}
	if version.APIVersion != "1.44" || version.ServerVersion != "27.5.1" {
		t.Fatalf("version = %+v", version)
	}
	facts, err := client.DaemonFacts(ctx)
	if err != nil {
		t.Fatalf("DaemonFacts() error = %v", err)
	}
	if facts.OperatingSystem != "Ubuntu 24.04.1 LTS" {
		t.Fatalf("OperatingSystem = %v", facts.OperatingSystem)
	}
}

func TestEngineDialRequiresASocketPath(t *testing.T) {
	if _, err := Dial("  ", 5*time.Second); err == nil {
		t.Fatal("Dial with an empty path should be refused")
	}
	if _, err := Dial("", 5*time.Second); err == nil {
		t.Fatal("Dial with no path should be refused")
	}
}

func TestEngineDialFailureNamesTheSocket(t *testing.T) {
	client, err := Dial(filepath.Join(t.TempDir(), "absent.sock"), 500*time.Millisecond)
	if err != nil {
		t.Fatalf("Dial() error = %v (dialing is lazy)", err)
	}
	defer client.Close()
	if _, err := client.DaemonFacts(context.Background()); err == nil {
		t.Fatal("DaemonFacts() against an absent socket should fail")
	} else if !strings.Contains(err.Error(), "could not connect to Docker socket") {
		t.Fatalf("error = %q, want the socket path named", err.Error())
	}
}

func TestEngineErrorCarriesStatusAndBody(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("driver is confused"))
	})
	_, err := client.DaemonFacts(context.Background())
	if err == nil {
		t.Fatal("DaemonFacts() should fail")
	}
	var apiErr *dockerAPIError
	ok := errors.As(err, &apiErr)
	if !ok {
		t.Fatalf("error type = %T, want *dockerAPIError", err)
	}
	if apiErr.StatusCode != 500 {
		t.Fatalf("status = %d, want 500", apiErr.StatusCode)
	}
	if !strings.Contains(err.Error(), "HTTP 500") || !strings.Contains(err.Error(), "driver is confused") {
		t.Fatalf("error = %q, want the status and the complete body", err.Error())
	}
}

func TestEnginePullImageStreamsEventsAndFailsOnErrorEvents(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1.44/images/create" && r.URL.Path != "/images/create" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("fromImage") != "busybox:1.36.1@sha256:abc" {
			t.Errorf("fromImage = %q", r.URL.Query().Get("fromImage"))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"Pulling fs layer","id":"layer-1"}` + "\n" +
			`{"status":"Downloading","id":"layer-1","progressDetail":{"current":10,"total":100}}` + "\n" +
			"\n" +
			`{"errorDetail":{"message":"unauthorized: authentication required"},"error":"unauthorized: authentication required"}` + "\n"))
	})
	events, err := client.PullImage(context.Background(), "busybox:1.36.1@sha256:abc")
	if err == nil {
		t.Fatal("PullImage() should fail on the embedded error event")
	}
	if !strings.Contains(err.Error(), "unauthorized: authentication required") {
		t.Fatalf("error = %q, want the registry's complete reason", err.Error())
	}
	if len(events) != 2 {
		t.Fatalf("events before the failure = %d, want 2", len(events))
	}
	if events[0].Status != "Pulling fs layer" || events[0].LayerID != "layer-1" {
		t.Fatalf("first event = %+v", events[0])
	}
	if events[1].Current != 10 || events[1].Total != 100 {
		t.Fatalf("progress event = %+v, want current 10 total 100", events[1])
	}
}

func TestEnginePullImageFailsOnMalformedProgress(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("this is not json\n"))
	})
	_, err := client.PullImage(context.Background(), "busybox:1.36.1")
	if err == nil {
		t.Fatal("PullImage() should fail on a malformed line")
	}
	if !strings.Contains(err.Error(), "malformed pull progress") || !strings.Contains(err.Error(), "this is not json") {
		t.Fatalf("error = %q, want the malformed line quoted", err.Error())
	}
}

func TestEngineInspectImage(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1.44/images/registry.example.com/app:1.0@sha256:abc/json" || r.URL.Path == "/images/registry.example.com/app:1.0@sha256:abc/json" {
			writeJSON(w, http.StatusOK, map[string]any{"Id": "sha256:abc", "RepoDigests": []string{"registry.example.com/app@sha256:abc"}, "Size": 42})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"No such image"}`))
	})
	inspect, err := client.InspectImage(context.Background(), "registry.example.com/app:1.0@sha256:abc")
	if err != nil || len(inspect.RepoDigests) != 1 || inspect.RepoDigests[0] != "registry.example.com/app@sha256:abc" || inspect.SizeBytes != 42 {
		t.Fatalf("InspectImage() = %v, %v", inspect, err)
	}
	_, err = client.InspectImage(context.Background(), "missing:latest")
	if !errors.As(err, new(*DockerNotFoundError)) {
		t.Fatalf("error = %v, want DockerNotFoundError", err)
	}
}

func TestEngineRemoveImageAcceptsAlreadyGone(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	if err := client.RemoveImage(context.Background(), "gone:latest"); err != nil {
		t.Fatalf("RemoveImage() of a missing image = %v, want nil (already removed)", err)
	}
}

func TestEngineCreateContainerSendsTheNameAsAQueryParameter(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.44/containers/create" && r.URL.Path != "/containers/create" {
			t.Errorf("path = %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if name := r.URL.Query().Get("name"); name != "onprem-ai-replica-r1-engine" {
			t.Errorf("name query = %q", name)
		}
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Errorf("body is not JSON: %v", err)
		}
		if _, hasName := payload["Name"]; hasName {
			t.Errorf("body still carries Name: %s", body)
		}
		if payload["Image"] != "busybox:1.36.1" {
			t.Errorf("Image = %v", payload["Image"])
		}
		writeJSON(w, http.StatusCreated, map[string]any{"Id": "container-abc"})
	})
	id, err := client.CreateContainer(context.Background(), ContainerCreateRequest{
		containerName: "onprem-ai-replica-r1-engine",
		body:          map[string]any{"Image": "busybox:1.36.1"},
	})
	if err != nil || id != "container-abc" {
		t.Fatalf("CreateContainer() = %q, %v", id, err)
	}
}

func TestEngineCreateContainerRequiresAnId(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusCreated, map[string]any{})
	})
	_, err := client.CreateContainer(context.Background(), ContainerCreateRequest{body: map[string]any{"Image": "busybox:1.36.1"}})
	if err == nil || !strings.Contains(err.Error(), "did not contain a container Id") {
		t.Fatalf("error = %v, want the missing-Id reason", err)
	}
}

func TestEngineStopContainerAcceptsAlreadyStopped(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("t") != "10" {
			t.Errorf("t query = %q, want 10", r.URL.Query().Get("t"))
		}
		w.WriteHeader(http.StatusNotModified)
	})
	if err := client.StopContainer(context.Background(), "container-abc", 10.0); err != nil {
		t.Fatalf("StopContainer() on an already-stopped container = %v, want nil", err)
	}
}

// TestEngineStopAndWaitReportAVanishedContainer pins the defect this
// change fixes: StopContainer accepted only 304, so the daemon's 404 for a
// container removed between observe and stop came back as a hard
// dockerAPIError — the executor's 404-tolerant skip was dead against the
// real client while the test fake happily returned DockerNotFoundError,
// certifying semantics the real daemon never produced. Both stop and wait
// now name the vanished container the way Remove and Inspect always did.
func TestEngineStopAndWaitReportAVanishedContainer(t *testing.T) {
	stopClient := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/containers/gone/stop") {
			t.Errorf("path = %q, want it to stop the vanished container", r.URL.Path)
		}
		w.WriteHeader(http.StatusNotFound)
	})
	err := stopClient.StopContainer(context.Background(), "gone", 10.0)
	if !errors.As(err, new(*DockerNotFoundError)) {
		t.Fatalf("StopContainer() of a vanished container = %v, want DockerNotFoundError", err)
	}

	waitClient := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/containers/gone/wait") {
			t.Errorf("path = %q, want it to wait on the vanished container", r.URL.Path)
		}
		w.WriteHeader(http.StatusNotFound)
	})
	err = waitClient.WaitContainer(context.Background(), "gone")
	if !errors.As(err, new(*DockerNotFoundError)) {
		t.Fatalf("WaitContainer() of a vanished container = %v, want DockerNotFoundError", err)
	}
}

func TestEngineRemoveContainerReportsNotFound(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("force") != "1" {
			t.Errorf("force query = %q, want 1", r.URL.Query().Get("force"))
		}
		if r.URL.Query().Get("v") != "1" {
			t.Errorf("v query = %q, want 1: the container's anonymous volumes go with it", r.URL.Query().Get("v"))
		}
		w.WriteHeader(http.StatusNotFound)
	})
	err := client.RemoveContainer(context.Background(), "gone", true)
	if !errors.As(err, new(*DockerNotFoundError)) {
		t.Fatalf("error = %v, want DockerNotFoundError", err)
	}
}

func dockerLogFrame(streamType byte, payload string) []byte {
	frame := make([]byte, 8+len(payload))
	frame[0] = streamType
	binary.BigEndian.PutUint32(frame[4:8], uint32(len(payload)))
	copy(frame[8:], payload)
	return frame
}

func TestEngineContainerLogsDecodesTheMultiplexedFraming(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.44/containers/container-abc/logs" && r.URL.Path != "/containers/container-abc/logs" {
			t.Errorf("path = %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("stdout") != "1" || r.URL.Query().Get("stderr") != "1" {
			t.Errorf("stdout/stderr query = %q/%q", r.URL.Query().Get("stdout"), r.URL.Query().Get("stderr"))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(append(
			dockerLogFrame(1, "engine ready\n"),
			dockerLogFrame(2, "engine warning\n")...,
		))
	})
	logs, err := client.ContainerLogs(context.Background(), "container-abc", 0)
	if err != nil {
		t.Fatalf("ContainerLogs() error = %v", err)
	}
	if string(logs) != "engine ready\nengine warning\n" {
		t.Fatalf("logs = %q, want the decoded frames", string(logs))
	}
}

func TestEngineListContainersSendsTheLabelFilter(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.44/containers/json" && r.URL.Path != "/containers/json" {
			t.Errorf("path = %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("all") != "1" {
			t.Errorf("all query = %q", r.URL.Query().Get("all"))
		}
		var filters map[string][]string
		if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters); err != nil {
			t.Errorf("filters is not JSON: %v", err)
		} else if len(filters["label"]) != 1 || filters["label"][0] != "ai.onprem.inference-node-id=node-1" {
			t.Errorf("label filter = %v", filters["label"])
		}
		writeJSON(w, http.StatusOK, []map[string]any{{"Id": "container-abc", "Names": []string{"/engine"}, "State": "running", "Labels": map[string]string{"a": "b"}}})
	})
	containers, err := client.ListContainers(context.Background(), "ai.onprem.inference-node-id=node-1")
	if err != nil || len(containers) != 1 || containers[0].ContainerID != "container-abc" ||
		containers[0].ContainerNames[0] != "/engine" || containers[0].StateWord != "running" || containers[0].Labels["a"] != "b" {
		t.Fatalf("ListContainers() = %+v, %v", containers, err)
	}
}

func TestEngineListNetworksSendsTheLabelFilter(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.44/networks" && r.URL.Path != "/networks" {
			t.Errorf("path = %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var filters map[string][]string
		if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters); err != nil {
			t.Errorf("filters is not JSON: %v", err)
		} else if filters["label"][0] != "ai.onprem.inference-node-id=node-1" {
			t.Errorf("label filter = %v", filters["label"])
		}
		writeJSON(w, http.StatusOK, []map[string]any{{"Id": "network-abc"}})
	})
	networks, err := client.ListNetworks(context.Background(), "ai.onprem.inference-node-id=node-1")
	if err != nil || len(networks) != 1 || networks[0].NetworkID != "network-abc" {
		t.Fatalf("ListNetworks() = %v, %v", networks, err)
	}
}

func TestEngineCreateNetworkRequiresAnId(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusCreated, map[string]any{"Warning": ""})
	})
	_, err := client.CreateNetwork(context.Background(), NetworkCreateRequest{body: map[string]any{"Name": "net"}})
	if err == nil || !strings.Contains(err.Error(), "did not contain a network Id") {
		t.Fatalf("error = %v, want the missing-Id reason", err)
	}
}

func TestEngineWaitContainerReturnsTheStatusCode(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"StatusCode": 0})
	})
	if err := client.WaitContainer(context.Background(), "container-abc"); err != nil {
		t.Fatalf("WaitContainer() error = %v", err)
	}
}

func TestEngineMalformedJSONIsReportedWithTheResponse(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("not json at all"))
	})
	_, err := client.DaemonFacts(context.Background())
	if err == nil {
		t.Fatal("DaemonFacts() should fail on malformed JSON")
	}
	if !strings.Contains(err.Error(), "malformed JSON") || !strings.Contains(err.Error(), "not json at all") {
		t.Fatalf("error = %q, want the response quoted", err.Error())
	}
}

func TestEngineInspectContainerReportsNotFound(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprintf(w, `{"message":"No such container: %s"}`, r.URL.Path)
	})
	_, err := client.InspectContainer(context.Background(), "gone")
	if !errors.As(err, new(*DockerNotFoundError)) {
		t.Fatalf("error = %v, want DockerNotFoundError", err)
	}
}

func TestEngineTopContainerReadsTitlesAndRows(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.44/containers/abc/top" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"Titles":    []string{"UID", "PID", "CMD"},
			"Processes": [][]string{{"root", "4242", "python3 -m vllm"}},
		})
	})
	top, err := client.TopContainer(context.Background(), "abc")
	if err != nil {
		t.Fatalf("TopContainer() error = %v", err)
	}
	if len(top.Titles) != 3 || top.Processes[0][2] != "python3 -m vllm" {
		t.Fatalf("top = %+v", top)
	}
}

func TestEngineTopContainerReportsNotFound(t *testing.T) {
	client := newEngineTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"No such container: gone"}`))
	})
	_, err := client.TopContainer(context.Background(), "gone")
	if !errors.As(err, new(*DockerNotFoundError)) {
		t.Fatalf("error = %v, want DockerNotFoundError", err)
	}
}
