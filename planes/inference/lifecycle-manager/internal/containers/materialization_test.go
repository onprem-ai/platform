package containers

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/iouringseccomp"
)

func testMaterializationInput() MaterializationInput {
	return MaterializationInput{
		InferenceServiceReplicaID: "replica-1",
		InferenceServiceID:        "svc-1",
		InferenceNodeID:           "node-1",
		SpecFingerprint:           "fp-abc",
		Containers: []ContainerPlanInput{{
			ContainerName: "engine",
			ModelImageID:  "img-1",
			Command:       []string{"vllm", "serve"},
			Environment:   map[string]string{"B": "2", "A": "1"},
			ModelWeightMounts: []ModelWeightMountInput{{
				ModelWeightDirectory: "onprem-ai/model-a",
				ContainerPath:        "/models/model-a",
				ReadOnly:             true,
			}},
			Ports: []ContainerPortInput{
				{ContainerPort: 8080, Protocol: "TRANSPORT_PROTOCOL_TCP"},
				{ContainerPort: 9090, Protocol: "TRANSPORT_PROTOCOL_UDP"},
			},
			GPUs: GPUDeviceMapping{requests: map[string]any{"DeviceRequests": []any{map[string]any{"Driver": "nvidia"}}}},
		}},
		PinnedImageReferences:  map[string]string{"img-1": "registry.example.com/img@sha256:abc"},
		CachedFileSetDirectory: "/data/model-weights",
		HostMemoryBytes:        64 * 1024 * 1024 * 1024, // 64 GiB
	}
}

func TestMaterializeReplicaBuildsTheNetworkPayload(t *testing.T) {
	plan, err := materializeReplica(testMaterializationInput())
	if err != nil {
		t.Fatalf("materializeReplica() error = %v", err)
	}
	if plan.networkName != "onprem-ai-replica-replica-1" {
		t.Fatalf("network name = %q", plan.networkName)
	}
	driver, _ := plan.NetworkRequest.body["Driver"].(string)
	if driver != "bridge" {
		t.Fatalf("driver = %q", driver)
	}
	labels, _ := plan.NetworkRequest.body["Labels"].(map[string]string)
	if labels[LabelInferenceNodeID] != "node-1" ||
		labels[LabelInferenceServiceID] != "svc-1" ||
		labels[LabelInferenceServiceReplicaID] != "replica-1" {
		t.Fatalf("labels = %v", labels)
	}
}

func TestMaterializeReplicaBuildsTheContainerPayload(t *testing.T) {
	plan, err := materializeReplica(testMaterializationInput())
	if err != nil {
		t.Fatalf("materializeReplica() error = %v", err)
	}
	if len(plan.Containers) != 1 {
		t.Fatalf("containers = %d", len(plan.Containers))
	}
	// The Docker name is the containerName construction: the replica
	// prefix, the replica id, the container name.
	if plan.Containers[0].DockerName != containerName("replica-1", "engine") {
		t.Fatalf("docker name = %q, want %q",
			plan.Containers[0].DockerName, containerName("replica-1", "engine"))
	}
	if plan.Containers[0].DockerName != "onprem-ai-replica-replica-1-engine" {
		t.Fatalf("docker name = %q", plan.Containers[0].DockerName)
	}
	payload := plan.Containers[0].Request.body

	// The pinned image reference.
	if payload["Image"] != "registry.example.com/img@sha256:abc" {
		t.Fatalf("image = %v", payload["Image"])
	}
	// The environment: sorted.
	env, _ := payload["Env"].([]string)
	if len(env) != 2 || env[0] != "A=1" || env[1] != "B=2" {
		t.Fatalf("env = %v", env)
	}
	// The command replaces the image's CMD and keeps its ENTRYPOINT, as
	// compose runs it.
	if cmd, _ := payload["Cmd"].([]string); len(cmd) != 2 || cmd[0] != "vllm" {
		t.Fatalf("cmd = %v", payload["Cmd"])
	}
	if _, overridden := payload["Entrypoint"]; overridden {
		t.Fatalf("entrypoint = %v, want the image's own", payload["Entrypoint"])
	}
	// The labels: the three replica labels + container name + fingerprint.
	labels, _ := payload["Labels"].(map[string]string)
	if labels[LabelContainerName] != "engine" || labels[LabelSpecFingerprint] != "fp-abc" {
		t.Fatalf("labels = %v", labels)
	}
}

// A plan's entrypoint replaces the image's own, and its command stays the
// entrypoint's arguments, as compose runs them.
func TestMaterializeReplicaSetsThePlansEntrypointAndCommand(t *testing.T) {
	input := testMaterializationInput()
	input.Containers[0].Entrypoint = []string{"bash", "-c"}
	input.Containers[0].Command = []string{"pip install x && vllm serve /models/model"}
	plan, err := materializeReplica(input)
	if err != nil {
		t.Fatalf("materializeReplica() error = %v", err)
	}
	payload := plan.Containers[0].Request.body
	if entrypoint, _ := payload["Entrypoint"].([]string); !slices.Equal(entrypoint, []string{"bash", "-c"}) {
		t.Fatalf("entrypoint = %#v, want [bash -c]", payload["Entrypoint"])
	}
	if cmd, _ := payload["Cmd"].([]string); !slices.Equal(cmd, []string{"pip install x && vllm serve /models/model"}) {
		t.Fatalf("cmd = %#v, want the script as the one argument", payload["Cmd"])
	}
}

func TestMaterializeReplicaPublishesEveryPortOnLoopback(t *testing.T) {
	plan, _ := materializeReplica(testMaterializationInput())
	payload := plan.Containers[0].Request.body
	exposed, _ := payload["ExposedPorts"].(map[string]any)
	if len(exposed) != 2 {
		t.Fatalf("exposed = %v", exposed)
	}
	if _, ok := exposed["8080/tcp"]; !ok {
		t.Fatalf("exposed = %v, want 8080/tcp", exposed)
	}
	if _, ok := exposed["9090/udp"]; !ok {
		t.Fatalf("exposed = %v, want 9090/udp", exposed)
	}
	hostConfig, _ := payload["HostConfig"].(map[string]any)
	bindings, _ := hostConfig["PortBindings"].(map[string]any)
	tcpBindings, _ := bindings["8080/tcp"].([]any)
	if len(tcpBindings) != 1 {
		t.Fatalf("tcp bindings = %v", tcpBindings)
	}
	binding, _ := tcpBindings[0].(map[string]any)
	if binding["HostIp"] != "127.0.0.1" || binding["HostPort"] != "" {
		t.Fatalf("binding = %v, want loopback with an ephemeral port", binding)
	}
}

func TestMaterializeReplicaMountsModelWeights(t *testing.T) {
	plan, _ := materializeReplica(testMaterializationInput())
	hostConfig, _ := plan.Containers[0].Request.body["HostConfig"].(map[string]any)
	mounts, _ := hostConfig["Mounts"].([]any)
	if len(mounts) != 1 {
		t.Fatalf("mounts = %v", mounts)
	}
	mount, _ := mounts[0].(map[string]any)
	if mount["Source"] != "/data/model-weights/onprem-ai/model-a" {
		t.Fatalf("source = %v", mount["Source"])
	}
	if mount["Target"] != "/models/model-a" {
		t.Fatalf("target = %v", mount["Target"])
	}
	if mount["ReadOnly"] != true {
		t.Fatalf("read_only = %v", mount["ReadOnly"])
	}
}

// The compose file's ./container-files mount binds the held plan's
// container-files directory at the container path, read-only.
func TestMaterializeReplicaMountsTheContainerFilesReadOnly(t *testing.T) {
	input := testMaterializationInput()
	input.ContainerFilesDirectory = "/data/deployment-plans/tree-0000/container-files"
	input.Containers[0].ContainerFilesMounts = []ContainerFilesMountInput{{ContainerPath: "/opt/profile-files"}}
	plan, err := materializeReplica(input)
	if err != nil {
		t.Fatalf("materializeReplica() error = %v", err)
	}
	hostConfig, _ := plan.Containers[0].Request.body["HostConfig"].(map[string]any)
	mounts, _ := hostConfig["Mounts"].([]any)
	if len(mounts) != 2 {
		t.Fatalf("mounts = %v", mounts)
	}
	mount, _ := mounts[1].(map[string]any)
	if mount["Type"] != "bind" || mount["Source"] != input.ContainerFilesDirectory ||
		mount["Target"] != "/opt/profile-files" || mount["ReadOnly"] != true {
		t.Fatalf("container files mount = %v", mount)
	}
}

// TestEveryContainerGetsTheReaderGroupByItsID: a replica's containers and a
// replica job read the files the node mounts with the reader group, as their
// one supplementary group, by its numeric id; a machine without the group
// gives them none.
func TestEveryContainerGetsTheReaderGroupByItsID(t *testing.T) {
	input := testMaterializationInput()
	input.ReaderGroupID = "989"
	plan, err := materializeReplica(input)
	if err != nil {
		t.Fatalf("materializeReplica() error = %v", err)
	}
	for _, container := range plan.Containers {
		hostConfig, _ := container.Request.body["HostConfig"].(map[string]any)
		if groups, _ := hostConfig["GroupAdd"].([]string); len(groups) != 1 || groups[0] != "989" {
			t.Fatalf("%s: GroupAdd = %v, want [989]", container.DockerName, hostConfig["GroupAdd"])
		}
	}
	job := ReplicaJobContainer{InferenceServiceReplicaID: "replica-a", Image: "load-generator@sha256:0000", ReaderGroupID: "989",
		Mounts: []ReplicaJobMount{{HostPath: "/var/lib/onprem-ai/inference-node/cached-file-sets/onprem-ai/set", ContainerPath: "/benchmark-files"}}}
	jobHostConfig, _ := job.CreateRequest().body["HostConfig"].(map[string]any)
	if groups, _ := jobHostConfig["GroupAdd"].([]string); len(groups) != 1 || groups[0] != "989" {
		t.Fatalf("the job's GroupAdd = %v, want [989]", jobHostConfig["GroupAdd"])
	}

	input.ReaderGroupID = ""
	plan, err = materializeReplica(input)
	if err != nil {
		t.Fatalf("materializeReplica() error = %v", err)
	}
	hostConfig, _ := plan.Containers[0].Request.body["HostConfig"].(map[string]any)
	if _, present := hostConfig["GroupAdd"]; present {
		t.Fatalf("a machine without the reader group gave a container GroupAdd %v", hostConfig["GroupAdd"])
	}
	job.ReaderGroupID = ""
	jobHostConfig, _ = job.CreateRequest().body["HostConfig"].(map[string]any)
	if _, present := jobHostConfig["GroupAdd"]; present {
		t.Fatalf("a machine without the reader group gave the job GroupAdd %v", jobHostConfig["GroupAdd"])
	}
}

func TestMaterializeReplicaNeverLetsDockerRestartAContainer(t *testing.T) {
	plan, err := materializeReplica(testMaterializationInput())
	if err != nil {
		t.Fatalf("materializeReplica() error = %v", err)
	}
	hostConfig, _ := plan.Containers[0].Request.body["HostConfig"].(map[string]any)
	policy, _ := hostConfig["RestartPolicy"].(map[string]any)
	if policy["Name"] != "no" {
		t.Fatalf("restart policy = %v, want no: an exited container is the replica's failure", policy["Name"])
	}
}

// Every container of a replica, a sidecar included, gets the highest OOM score
// adjustment, so the kernel stops a replica before the machine's own processes
// when memory runs out.
func TestEveryReplicaContainerIsTheFirstTheKernelStopsForLackOfMemory(t *testing.T) {
	input := testMaterializationInput()
	sidecar := input.Containers[0]
	sidecar.ContainerName = "sidecar"
	input.Containers = append(input.Containers, sidecar)
	plan, err := materializeReplica(input)
	if err != nil {
		t.Fatalf("materializeReplica() error = %v", err)
	}
	if len(plan.Containers) != 2 {
		t.Fatalf("containers = %d, want 2", len(plan.Containers))
	}
	for _, container := range plan.Containers {
		hostConfig, _ := container.Request.body["HostConfig"].(map[string]any)
		if hostConfig["OomScoreAdj"] != 1000 {
			t.Errorf("%s: OomScoreAdj = %v, want 1000", container.containerName, hostConfig["OomScoreAdj"])
		}
	}
}

func TestSharedMemorySize(t *testing.T) {
	// 64 GiB host → 16 GiB shm (64/4).
	if got := sharedMemorySize(64 * 1024 * 1024 * 1024); got != 16*1024*1024*1024 {
		t.Fatalf("shm = %d, want 16 GiB", got)
	}
	// A huge host is capped at 32 GiB.
	if got := sharedMemorySize(512 * 1024 * 1024 * 1024); got != sharedMemoryCapBytes {
		t.Fatalf("shm = %d, want the 32 GiB cap", got)
	}
}

// The plan's shm_size is the container's /dev/shm as written; the node's
// host-derived size applies only when the plan sets none. A 61.6 GiB host's
// default is 15.4 GiB, which a plan that needs a 26.8 GiB shared table must be
// able to raise.
func TestSharedMemoryIsThePlansWhenItSetsOne(t *testing.T) {
	const host = 64 << 30
	for name, test := range map[string]struct {
		planBytes uint64
		want      int64
	}{
		"the plan sets none: the node's default":        {0, 16 << 30},
		"the plan raises it above the default":          {32 << 30, 32 << 30},
		"the plan lowers it below the default":          {2 << 30, 2 << 30},
		"the plan asks for more than the default's cap": {48 << 30, 48 << 30},
		"the plan asks for more than the host's memory": {128 << 30, 128 << 30},
	} {
		got := containerSharedMemory(ContainerPlanInput{SharedMemoryBytes: test.planBytes}, host)
		if got != test.want {
			t.Errorf("%s: ShmSize = %d, want %d", name, got, test.want)
		}
	}
}

func TestContainerStartOrderIsByName(t *testing.T) {
	containers := []ContainerPlanInput{
		{ContainerName: "zeta"},
		{ContainerName: "alpha"},
		{ContainerName: "mid"},
	}
	order := containerStartOrder(containers)
	if order[0] != "alpha" || order[1] != "mid" || order[2] != "zeta" {
		t.Fatalf("order = %v, want alphabetical", order)
	}
}

func TestMaterializeReplicaRefusesUnknownImage(t *testing.T) {
	input := testMaterializationInput()
	input.PinnedImageReferences = map[string]string{} // no pinned reference
	_, err := materializeReplica(input)
	if err == nil {
		t.Fatal("an unknown image was accepted")
	}
	if !strings.Contains(err.Error(), "no verified copy of model image") {
		t.Fatalf("error = %v", err)
	}
}

func TestMaterializeReplicaResources(t *testing.T) {
	input := testMaterializationInput()
	millicores := uint32(500)
	memory := uint64(2 * 1024 * 1024 * 1024)
	input.Containers[0].Resources = &ContainerResourcesInput{
		CPULimitMillicores: millicores,
		MemoryLimitBytes:   memory,
	}
	plan, _ := materializeReplica(input)
	hostConfig, _ := plan.Containers[0].Request.body["HostConfig"].(map[string]any)
	if got := hostConfig["NanoCpus"]; got != int64(500)*1_000_000 {
		t.Fatalf("nano_cpus = %v", got)
	}
	if got := hostConfig["Memory"]; got != memory {
		t.Fatalf("memory = %v", got)
	}
	// Zero means unset: no NanoCpus key when millicores is 0.
	input.Containers[0].Resources = &ContainerResourcesInput{}
	plan, _ = materializeReplica(input)
	hostConfig, _ = plan.Containers[0].Request.body["HostConfig"].(map[string]any)
	if _, ok := hostConfig["NanoCpus"]; ok {
		t.Fatal("NanoCpus set with zero millicores; want unset")
	}
}

func TestPortsFromInspect(t *testing.T) {
	inspect := containerInspectionOf(map[string]any{
		"NetworkSettings": map[string]any{
			"Ports": map[string]any{
				"8080/tcp": []any{map[string]any{"HostIp": "127.0.0.1", "HostPort": "33123"}},
				"9090/udp": []any{map[string]any{"HostIp": "", "HostPort": "33124"}},
			},
		},
	})
	ports := portsFromInspect(inspect)
	if len(ports) != 2 {
		t.Fatalf("ports = %v", ports)
	}
	if ports[0].ContainerPort != 8080 || ports[0].HostPort != 33123 || ports[0].Protocol != "TRANSPORT_PROTOCOL_TCP" {
		t.Fatalf("first = %+v", ports[0])
	}
	// An empty HostIp passes through verbatim: the daemon echoes the
	// binding this node asked for.
	if ports[1].HostAddress != "" {
		t.Fatalf("second host = %q, want the daemon's value verbatim", ports[1].HostAddress)
	}
	if ports[1].Protocol != "TRANSPORT_PROTOCOL_UDP" {
		t.Fatalf("second protocol = %q", ports[1].Protocol)
	}
	// Sorted by key: 8080 before 9090.
	if ports[0].ContainerPort > ports[1].ContainerPort {
		t.Fatalf("ports not sorted: %v", ports)
	}
}

var _ = fmt.Sprintf
var _ = strings.Contains // strings.Contains is used directly in the tests

// Each container gets the GPU host config its own plan entry carries and
// nothing else: two containers of one replica can hold different GPUs, and a
// container whose plan names none gets no device request at all.
func TestMaterializeReplicaGivesEachContainerOnlyItsOwnGPUs(t *testing.T) {
	input := testMaterializationInput()
	engine := input.Containers[0]
	engine.GPUs = GPUDeviceMapping{requests: map[string]any{"DeviceRequests": []any{map[string]any{
		"Driver": "nvidia", "DeviceIDs": []string{"GPU-a"},
	}}}}
	sidecar := ContainerPlanInput{ContainerName: "sidecar", ModelImageID: "img-1", Command: []string{"sleep", "1"}}
	input.Containers = []ContainerPlanInput{engine, sidecar}

	plan, err := materializeReplica(input)
	if err != nil {
		t.Fatalf("materializeReplica() error = %v", err)
	}
	hostConfigs := map[string]map[string]any{}
	for _, container := range plan.Containers {
		hostConfigs[container.containerName], _ = container.Request.body["HostConfig"].(map[string]any)
	}
	requests, _ := hostConfigs["engine"]["DeviceRequests"].([]any)
	if len(requests) != 1 || fmt.Sprint(requests[0].(map[string]any)["DeviceIDs"]) != "[GPU-a]" {
		t.Fatalf("engine device requests = %v, want exactly GPU-a", hostConfigs["engine"]["DeviceRequests"])
	}
	if _, present := hostConfigs["sidecar"]["DeviceRequests"]; present {
		t.Fatalf("sidecar device requests = %v, want none", hostConfigs["sidecar"]["DeviceRequests"])
	}
}

// TestAReplicaKeepsItsLogsWithTheDaemonsOwnLogDriver: Docker keeps a
// replica's output with its "local" driver; Podman knows no "local" and
// refuses the create, so on Podman the same rotation goes to "k8s-file".
func TestAReplicaKeepsItsLogsWithTheDaemonsOwnLogDriver(t *testing.T) {
	for driver, want := range map[string]string{"": "local", "local": "local", "k8s-file": "k8s-file"} {
		input := testMaterializationInput()
		input.LogDriver = driver
		plan, err := materializeReplica(input)
		if err != nil {
			t.Fatal(err)
		}
		hostConfig, _ := plan.Containers[0].Request.body["HostConfig"].(map[string]any)
		logConfig, _ := hostConfig["LogConfig"].(map[string]any)
		if logConfig["Type"] != want {
			t.Fatalf("log driver %q: LogConfig = %v, want %q", driver, logConfig, want)
		}
	}
	if facts := decodeDaemonFacts(map[string]any{"DockerRootDir": "/var/lib/containers/storage"}); facts.LogDriver != "k8s-file" || !facts.ReadsCDISpecs {
		t.Fatalf("Podman's answer = %+v, want k8s-file and CDI", facts)
	}
	if facts := decodeDaemonFacts(map[string]any{"DockerRootDir": "/var/lib/docker"}); facts.LogDriver != "local" || facts.ReadsCDISpecs {
		t.Fatalf("Docker's answer without CDI dirs = %+v, want local and no CDI", facts)
	}
}

// TestAContainerKeepsTheSameLogTotalOnEveryEngine: Podman's "k8s-file" keeps
// one file whatever max-file says, so it gets Docker's whole total (five files
// of 20 MB) as one file, and a replica keeps as much output on both.
func TestAContainerKeepsTheSameLogTotalOnEveryEngine(t *testing.T) {
	for driver, want := range map[string]map[string]any{
		"local":    {"max-size": "20m", "max-file": "5"},
		"k8s-file": {"max-size": "100m"},
	} {
		input := testMaterializationInput()
		input.LogDriver = driver
		plan, err := materializeReplica(input)
		if err != nil {
			t.Fatal(err)
		}
		hostConfig, _ := plan.Containers[0].Request.body["HostConfig"].(map[string]any)
		logConfig, _ := hostConfig["LogConfig"].(map[string]any)
		if got := logConfig["Config"]; !reflect.DeepEqual(got, want) {
			t.Fatalf("log driver %q: rotation = %v, want %v", driver, got, want)
		}
		job := ReplicaJobContainer{LogDriver: driver}
		if got := job.CreateRequest().body["HostConfig"].(map[string]any)["LogConfig"]; !reflect.DeepEqual(got, logConfigOf(driver)) {
			t.Fatalf("log driver %q: a replica job's LogConfig = %v, want the replica's %v", driver, got, logConfigOf(driver))
		}
	}
}

// A replica container keeps the container engine's own seccomp profile and
// resource limits unless its plan asks for more: the create request then
// carries no security option and no limit at all.
func TestAContainerGetsNoSecurityOptionOrLimitItsPlanDoesNotAskFor(t *testing.T) {
	plan, err := materializeReplica(testMaterializationInput())
	if err != nil {
		t.Fatal(err)
	}
	hostConfig, _ := plan.Containers[0].Request.body["HostConfig"].(map[string]any)
	for _, field := range []string{"SecurityOpt", "Ulimits"} {
		if value, present := hostConfig[field]; present {
			t.Errorf("HostConfig.%s = %v for a plan that names neither a seccomp filter nor a locked-memory limit", field, value)
		}
	}
}

// A plan's seccomp filter and locked-memory limit reach Docker as one
// security option, the filter file as it is, and as one limit, soft and hard
// alike.
func TestAPlansSeccompFilterAndLockedMemoryLimitReachTheCreateRequest(t *testing.T) {
	input := testMaterializationInput()
	filter := iouringseccomp.AdmittedFilters()[0]
	input.Containers[0].SeccompFilter = string(filter)
	input.Containers[0].LockedMemoryLimitBytes = UnlimitedLockedMemory
	plan, err := materializeReplica(input)
	if err != nil {
		t.Fatal(err)
	}
	hostConfig, _ := plan.Containers[0].Request.body["HostConfig"].(map[string]any)
	if options, _ := hostConfig["SecurityOpt"].([]string); len(options) != 1 || options[0] != "seccomp="+string(filter) {
		t.Errorf("HostConfig.SecurityOpt is not the plan's seccomp filter alone: %d options", len(options))
	}
	limits, _ := hostConfig["Ulimits"].([]map[string]any)
	if len(limits) != 1 || limits[0]["Name"] != "memlock" || limits[0]["Soft"] != int64(-1) || limits[0]["Hard"] != int64(-1) {
		t.Errorf("HostConfig.Ulimits = %v, want memlock with no limit, soft and hard", hostConfig["Ulimits"])
	}

	input.Containers[0].SeccompFilter = ""
	input.Containers[0].LockedMemoryLimitBytes = 64 << 30
	plan, err = materializeReplica(input)
	if err != nil {
		t.Fatal(err)
	}
	hostConfig, _ = plan.Containers[0].Request.body["HostConfig"].(map[string]any)
	if _, present := hostConfig["SecurityOpt"]; present {
		t.Error("a locked-memory limit alone must not change the seccomp profile")
	}
	limits, _ = hostConfig["Ulimits"].([]map[string]any)
	if len(limits) != 1 || limits[0]["Soft"] != int64(64<<30) || limits[0]["Hard"] != int64(64<<30) {
		t.Errorf("HostConfig.Ulimits = %v, want memlock at 64 GiB", hostConfig["Ulimits"])
	}
}
