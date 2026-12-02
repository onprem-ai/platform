package containerinspect

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
)

type fakeRuntime struct {
	inspect    map[string]any
	inspectErr error
	top        containers.ContainerTop
	topErr     error
	inspected  []string
	topped     []string
}

func (f *fakeRuntime) InspectContainer(_ context.Context, containerID string) (containers.ContainerInspection, error) {
	f.inspected = append(f.inspected, containerID)
	if f.inspectErr != nil {
		return containers.ContainerInspection{}, f.inspectErr
	}
	encoded, err := json.Marshal(f.inspect)
	if err != nil {
		return containers.ContainerInspection{}, err
	}
	// The fixture is the runtime's own inspect document, decoded the way the
	// engine client decodes the daemon's answer.
	return containers.DecodeDockerContainerInspection(encoded)
}

func (f *fakeRuntime) TopContainer(_ context.Context, containerID string) (containers.ContainerTop, error) {
	f.topped = append(f.topped, containerID)
	return f.top, f.topErr
}

func oneContainer(replicaID string) func(string) reconciliation.ReplicaOutputSources {
	return func(requested string) reconciliation.ReplicaOutputSources {
		if requested != replicaID {
			return reconciliation.ReplicaOutputSources{}
		}
		return reconciliation.ReplicaOutputSources{
			Tracked: true,
			Containers: []reconciliation.ReplicaContainerOutput{
				{ContainerName: "engine", ContainerID: "container-id-engine"},
			},
		}
	}
}

func runningInspect() map[string]any {
	return map[string]any{
		"Id":    "container-id-engine",
		"State": map[string]any{"Running": true},
		"Config": map[string]any{
			"Env":   []any{"HF_TOKEN=___probe___secret", "PATH=/usr/bin:/bin", "EMPTY=", "NO_EQUALS_SIGN"},
			"Image": "registry.invalid/engine@sha256:abc",
		},
		"Mounts": []any{
			map[string]any{"Type": "bind", "Source": "/srv/weights/model", "Destination": "/models", "RW": false},
			map[string]any{"Type": "volume", "Source": "/var/lib/docker/volumes/cache/_data", "Destination": "/cache", "RW": true},
			map[string]any{"Type": "tmpfs", "Source": "", "Destination": "/tmp", "RW": true},
		},
	}
}

func request(replicaID, containerName string) *platformv1.ContainerInspectRequest {
	return &platformv1.ContainerInspectRequest{
		RequestId:                 "request-1",
		InferenceServiceReplicaId: replicaID,
		ContainerName:             containerName,
	}
}

func TestInspectRedactsEnvironmentValuesAndKeepsTheRest(t *testing.T) {
	runtime := &fakeRuntime{
		inspect: runningInspect(),
		top: containers.ContainerTop{
			Titles:    []string{"UID", "PID", "CMD"},
			Processes: [][]string{{"root", "4242", "python3 -m vllm"}},
		},
	}
	inspect := New(Dependencies{
		ReplicaOutputSources: oneContainer("replica-1"),
		Containers:           runtime,
		MeasureFilesystem: func(_ context.Context, hostPath string) (hostFilesystem, error) {
			if hostPath == "/srv/weights/model" {
				return hostFilesystem{Device: "/dev/nvme0n1p2", MountPoint: "/srv", TotalBytes: 1000, AvailableBytes: 400}, nil
			}
			return hostFilesystem{Device: "/dev/sda1", MountPoint: "/"}, errors.New("could not measure the filesystem / holding it: permission denied")
		},
	})

	result := inspect(context.Background(), request("replica-1", "engine"))

	if result.GetError() != nil {
		t.Fatalf("error = %v, want an answer", result.GetError())
	}
	if strings.Contains(result.GetInspectJson(), "___probe___secret") || strings.Contains(result.GetInspectJson(), "/usr/bin") {
		t.Fatalf("an environment value survived the redaction: %s", result.GetInspectJson())
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(result.GetInspectJson()), &decoded); err != nil {
		t.Fatalf("inspect_json is not JSON: %v", err)
	}
	environment := decoded["Config"].(map[string]any)["Env"].([]any)
	want := []string{"HF_TOKEN=<redacted>", "PATH=<redacted>", "EMPTY=<redacted>", "NO_EQUALS_SIGN"}
	for index, value := range want {
		if environment[index] != value {
			t.Fatalf("Env[%d] = %v, want %q", index, environment[index], value)
		}
	}
	if decoded["Config"].(map[string]any)["Image"] != "registry.invalid/engine@sha256:abc" {
		t.Fatalf("the redaction removed more than the environment values: %v", decoded["Config"])
	}
	if len(runtime.inspected) != 1 || runtime.inspected[0] != "container-id-engine" {
		t.Fatalf("inspected %v, want the replica's container by its id", runtime.inspected)
	}
	if got := result.GetProcessTitles(); len(got) != 3 || got[2] != "CMD" {
		t.Fatalf("process titles = %v", got)
	}
	if got := result.GetProcesses(); len(got) != 1 || got[0].GetValues()[1] != "4242" {
		t.Fatalf("processes = %v", got)
	}

	mounts := result.GetMounts()
	if len(mounts) != 3 {
		t.Fatalf("mounts = %v, want three", mounts)
	}
	weights := mounts[0]
	if weights.GetSource() != "/srv/weights/model" || weights.GetDestination() != "/models" || !weights.GetReadOnly() ||
		weights.GetType() != "bind" || weights.GetFilesystemDevice() != "/dev/nvme0n1p2" ||
		weights.GetFilesystemMountPoint() != "/srv" || weights.GetFilesystemTotalBytes() != 1000 ||
		weights.GetFilesystemAvailableBytes() != 400 || weights.GetFilesystemError() != "" {
		t.Fatalf("weights mount = %v", weights)
	}
	cache := mounts[1]
	if cache.GetReadOnly() || cache.FilesystemTotalBytes != nil || cache.FilesystemAvailableBytes != nil ||
		!strings.Contains(cache.GetFilesystemError(), "permission denied") || cache.GetFilesystemMountPoint() != "/" {
		t.Fatalf("an unmeasured mount must carry its reason and no sizes: %v", cache)
	}
	if tmpfs := mounts[2]; tmpfs.FilesystemTotalBytes != nil || !strings.Contains(tmpfs.GetFilesystemError(), "memory") {
		t.Fatalf("tmpfs mount = %v", tmpfs)
	}
}

func TestAStoppedContainerIsInspectedWithoutItsProcesses(t *testing.T) {
	stopped := runningInspect()
	stopped["State"] = map[string]any{"Running": false}
	runtime := &fakeRuntime{inspect: stopped}
	inspect := New(Dependencies{
		ReplicaOutputSources: oneContainer("replica-1"),
		Containers:           runtime,
		MeasureFilesystem: func(context.Context, string) (hostFilesystem, error) {
			return hostFilesystem{}, nil
		},
	})

	result := inspect(context.Background(), request("replica-1", "engine"))

	if result.GetError() != nil || len(runtime.topped) != 0 || len(result.GetProcesses()) != 0 {
		t.Fatalf("result = %v, topped = %v; want an answer with no processes and no top call", result, runtime.topped)
	}
}

func TestAnUnknownReplicaOrContainerIsNotFound(t *testing.T) {
	runtime := &fakeRuntime{inspect: runningInspect()}
	inspect := New(Dependencies{ReplicaOutputSources: oneContainer("replica-1"), Containers: runtime})

	for _, asked := range []*platformv1.ContainerInspectRequest{
		request("replica-elsewhere", "engine"),
		request("replica-1", "sidecar"),
	} {
		result := inspect(context.Background(), asked)
		detail := result.GetError()
		if detail.GetCode() != containerNotFoundCode {
			t.Fatalf("code = %q, want %q", detail.GetCode(), containerNotFoundCode)
		}
		for _, named := range []string{asked.GetInferenceServiceReplicaId(), asked.GetContainerName(), "reload the replica's details"} {
			if !strings.Contains(detail.GetMessage(), named) {
				t.Fatalf("message %q does not name %q", detail.GetMessage(), named)
			}
		}
	}
	if len(runtime.inspected) != 0 {
		t.Fatalf("the runtime was asked about %v for a container this node does not run", runtime.inspected)
	}
}

func TestAContainerTheRuntimeNoLongerHoldsIsNotFound(t *testing.T) {
	runtime := &fakeRuntime{inspectErr: &containers.DockerNotFoundError{What: "container container-id-engine"}}
	inspect := New(Dependencies{ReplicaOutputSources: oneContainer("replica-1"), Containers: runtime})

	detail := inspect(context.Background(), request("replica-1", "engine")).GetError()

	if detail.GetCode() != containerNotFoundCode || !strings.Contains(detail.GetMessage(), "container container-id-engine not found") {
		t.Fatalf("error = %v", detail)
	}
}

func TestAnUnreachableRuntimeCarriesItsCompleteError(t *testing.T) {
	runtime := &fakeRuntime{inspectErr: errors.New("Docker API GET /containers/x/json failed: dial unix /var/run/docker.sock: connect: connection refused")}
	inspect := New(Dependencies{ReplicaOutputSources: oneContainer("replica-1"), Containers: runtime})

	detail := inspect(context.Background(), request("replica-1", "engine")).GetError()

	if detail.GetCode() != runtimeUnreachableCode || !strings.Contains(detail.GetMessage(), "connect: connection refused") {
		t.Fatalf("error = %v", detail)
	}
}

func TestFilesystemOfPicksTheLongestMountPointContainingThePath(t *testing.T) {
	table := parseMountInfo(strings.Join([]string{
		"22 1 259:2 / / rw,relatime shared:1 - ext4 /dev/nvme0n1p2 rw",
		"30 22 259:3 / /srv rw,relatime shared:2 - xfs /dev/nvme1n1 rw",
		"31 22 259:4 / /srv2 rw,relatime shared:3 - xfs /dev/sdb1 rw",
		"32 22 0:50 / /mnt/with\\040space rw - nfs server.invalid:/export rw",
		"not a mountinfo line",
	}, "\n"))

	cases := map[string]string{
		"/srv/weights/model":     "/dev/nvme1n1",
		"/srv2/x":                "/dev/sdb1",
		"/srvx/y":                "/dev/nvme0n1p2",
		"/srv":                   "/dev/nvme1n1",
		"/mnt/with space/models": "server.invalid:/export",
	}
	for path, wantDevice := range cases {
		entry, found := filesystemOf(path, table)
		if !found || entry.Device != wantDevice {
			t.Fatalf("filesystemOf(%q) = %v, %v; want %s", path, entry, found, wantDevice)
		}
	}
	if _, found := filesystemOf("relative/path", table); found {
		t.Fatal("a relative path matched a mount point")
	}
}
