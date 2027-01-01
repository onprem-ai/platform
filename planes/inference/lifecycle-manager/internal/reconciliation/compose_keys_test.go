package reconciliation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/compose-spec/compose-go/v2/schema"
	"go.yaml.in/yaml/v4"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/iouringseccomp"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

// Every key of the Compose specification, checked against the inference node
// and its Container admission control: not the keys today's profiles happen to
// use, but every key a compose file can contain. The keys are read from the
// specification compose-go embeds, the library the node reads plans with, so
// a compose-go update that adds keys checks them here with no change.
//
// Each key has exactly one of two answers:
//
//   - the node refuses it, and names it, before Docker is called; or
//   - the node accepts it, and the create request it builds from it is one the
//     container-admission-control admits. The node writes those requests to the
//     proxy's test data, and the proxy's tests replay them
//     (planes/inference/container-admission-control/admission_test.go).
//
// A key the node accepts and the proxy refuses fails in CI, not on a
// customer's machine: an accepted `entrypoint` was once refused by the proxy
// for every profile that set one.
//
//	UPDATE_PROXY_SHAPES=1 go test ./internal/reconciliation -run TestEveryComposeKeyTheNodeAcceptsIsAdmitted

const composeKeysProxyFile = "../../../container-admission-control/testdata/node-create-requests-compose-keys.json"

// composeKeyLevel is one place in a compose file where keys live: its path in
// the specification, and the keys the node accepts there, each with the
// fragment that sets it in an otherwise minimal plan.
type composeKeyLevel struct {
	// name says where the level is, as a refusal names it.
	name string
	// schemaPath walks the specification from its root to the level's object.
	schemaPath []string
	// accepted are the node's own list of keys at this level.
	accepted []string
}

// The levels, each with the node's own list of the keys it accepts there.
var composeKeyLevels = []composeKeyLevel{
	{name: "the compose file", schemaPath: nil, accepted: planTopLevelKeys},
	{name: "a service", schemaPath: []string{"$defs", "service"}, accepted: planServiceKeys},
	{name: "a service's deploy", schemaPath: []string{"$defs", "deployment"}, accepted: planDeployKeys},
	{name: "deploy.resources", schemaPath: []string{"$defs", "deployment", "properties", "resources"}, accepted: planResourcesKeys},
	{name: "deploy.resources.reservations", schemaPath: []string{"$defs", "deployment", "properties", "resources", "properties", "reservations"}, accepted: planReservationsKeys},
	{name: "deploy.resources.limits", schemaPath: []string{"$defs", "deployment", "properties", "resources", "properties", "limits"}, accepted: planLimitsKeys},
	{name: "a device request", schemaPath: []string{"$defs", "devices", "items"}, accepted: planDeviceRequestKeys},
	{name: "a healthcheck", schemaPath: []string{"$defs", "healthcheck"}, accepted: planHealthCheckKeys},
	{name: "a top-level volume", schemaPath: []string{"$defs", "volume"}, accepted: planVolumeDeclarationKeys},
	{name: "a service volume", schemaPath: []string{"$defs", "service", "properties", "volumes", "items", "oneOf", "1"}, accepted: append(slices.Clone(planServiceVolumeKeys), "bind")},
	{name: "a bind mount's options", schemaPath: []string{"$defs", "service", "properties", "volumes", "items", "oneOf", "1", "properties", "bind"}, accepted: planBindMountKeys},
	{name: "an env_file entry", schemaPath: []string{"$defs", "env_file", "oneOf", "1", "items", "oneOf", "1"}, accepted: planEnvFileKeys},
}

// specificationKeys answers the keys the Compose specification defines at one
// level, sorted.
func specificationKeys(t *testing.T, path []string) []string {
	t.Helper()
	var root map[string]any
	if err := json.Unmarshal([]byte(schema.Schema), &root); err != nil {
		t.Fatalf("parse compose-go's Compose specification: %v", err)
	}
	var node any = root
	for _, step := range path {
		var next any
		switch current := node.(type) {
		case map[string]any:
			next = current[step]
		case []any:
			index, err := strconv.Atoi(step)
			if err == nil && index < len(current) {
				next = current[index]
			}
		}
		if next == nil {
			t.Fatalf("the Compose specification has no %q under %v", step, path)
		}
		node = next
	}
	object, _ := node.(map[string]any)
	properties, ok := object["properties"].(map[string]any)
	if !ok {
		t.Fatalf("the Compose specification's %v has no properties", path)
	}
	var keys []string
	for key := range properties {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// composeKeyPlan is a plan that sets the keys the node accepts: a GPU service
// with every service key, the volume it mounts, and a helper service whose
// liveness follows it. Its values are
// ones the node accepts, so a refusal of this plan is a defect of the test,
// not of the key.
func composeKeyPlan() string {
	return `
name: probe___
services:
  engine:
    image: "` + planTestImage + `"
    entrypoint: [bash, -c]
    command: ["vllm serve /models/model --port 8080"]
    environment:
      ___PROBE___: "1"
    env_file: [{path: shared.env, required: true}]
    volumes:
      - {type: volume, source: model, target: /models/model, read_only: true, volume: {}}
      - {type: bind, source: ./container-files, target: /opt/profile-files, read_only: true, bind: {create_host_path: false}}
    expose: ["8080"]
    healthcheck:
      test: ["CMD", "curl", "--fail", "http://127.0.0.1:8080/health"]
      interval: 30s
      timeout: 5s
      retries: 3
      start_period: 60s
    shm_size: 16g
    security_opt:
      - seccomp=./container-files/seccomp-io-uring.json
    ulimits:
      memlock: -1
    deploy:
      resources:
        reservations:
          cpus: '1.5'
          memory: 8G
          devices:
            - driver: nvidia
              capabilities: [gpu]
              device_ids: ["` + planTestGPUA + `", "` + planTestGPUB + `"]
        limits:
          cpus: 4
          memory: 16G
  helper:
    image: "` + planTestSidecarImage + `"
    command: ["helper", "--port", "8090"]
    expose: [8090]
    healthcheck:
      test: ["CMD", "curl", "--fail", "http://127.0.0.1:8090/health"]
    x-ai-deploy:
      liveness:
        service: engine
        httpGet: {path: /health, port: 8080}
volumes:
  model:
    x-ai-deploy:
      weights: model
      model_weight_directory: ` + planTestWeightDirectory + `
`
}

// composeKeyPlanSpec is the replica the plan is for, with the env file it names.
func composeKeyPlanSpec() *ReplicaSpec {
	spec := planTestSpec()
	spec.DeploymentPlan = &deploymentplans.Reference{
		FormatVersion:  deploymentplans.FormatVersion,
		PinnedEnvFiles: []deploymentplans.PinnedEnvFile{testPinnedEnvFile("shared.env", "___PROBE___SHARED=1\n")},
	}
	return spec
}

// setsKey reports whether the plan sets this key at this level.
func setsKey(t *testing.T, plan string, level composeKeyLevel, key string) bool {
	t.Helper()
	var document map[string]any
	if err := yaml.Unmarshal([]byte(plan), &document); err != nil {
		t.Fatal(err)
	}
	for _, object := range objectsAtLevel(document, level.name) {
		if _, present := object[key]; present {
			return true
		}
	}
	return false
}

// objectsAtLevel answers the plan's objects at one level.
func objectsAtLevel(document map[string]any, level string) []map[string]any {
	asMap := func(value any) map[string]any { mapping, _ := value.(map[string]any); return mapping }
	var services []map[string]any
	for _, service := range asMap(document["services"]) {
		services = append(services, asMap(service))
	}
	var objects []map[string]any
	for _, service := range services {
		resources := asMap(asMap(asMap(service["deploy"]))["resources"])
		switch level {
		case "a service":
			objects = append(objects, service)
		case "a service's deploy":
			objects = append(objects, asMap(service["deploy"]))
		case "deploy.resources":
			objects = append(objects, resources)
		case "deploy.resources.reservations":
			objects = append(objects, asMap(resources["reservations"]))
		case "deploy.resources.limits":
			objects = append(objects, asMap(resources["limits"]))
		case "a device request":
			devices, _ := asMap(resources["reservations"])["devices"].([]any)
			for _, device := range devices {
				objects = append(objects, asMap(device))
			}
		case "a healthcheck":
			objects = append(objects, asMap(service["healthcheck"]))
		case "a service volume", "a bind mount's options":
			volumes, _ := service["volumes"].([]any)
			for _, volume := range volumes {
				mount := asMap(volume)
				if level == "a service volume" {
					objects = append(objects, mount)
				} else if mount["type"] == "bind" {
					objects = append(objects, asMap(mount["bind"]))
				}
			}
		case "an env_file entry":
			entries, _ := service["env_file"].([]any)
			for _, entry := range entries {
				objects = append(objects, asMap(entry))
			}
		}
	}
	switch level {
	case "the compose file":
		objects = append(objects, document)
	case "a top-level volume":
		for _, volume := range asMap(document["volumes"]) {
			objects = append(objects, asMap(volume))
		}
	}
	// A service without the level (the helper has no deploy) has no object
	// there to read or extend.
	return slices.DeleteFunc(objects, func(object map[string]any) bool { return object == nil })
}

// keysComposeGoDrops are keys compose-go reads and drops before the node sees
// the file, with the warning it logs: they never reach Docker, whatever their
// value.
var keysComposeGoDrops = map[string]string{
	"version": "obsolete since Compose v2; compose-go ignores it",
}

// acceptedKeysRefusedByValue are keys the node reads and then always refuses,
// with a reason that names them: no value of theirs reaches Docker.
var acceptedKeysRefusedByValue = map[string]string{
	"count": "a deployment plan names the replica's GPUs by device_ids",
}

// Every key the node accepts is set by the plan, so the create request built
// from it carries what each one turns into: a key the node starts accepting
// fails here until it is.
func TestTheComposeKeyPlanSetsEveryKeyTheNodeAccepts(t *testing.T) {
	plan := composeKeyPlan()
	for _, level := range composeKeyLevels {
		for _, key := range level.accepted {
			if _, refusedByValue := acceptedKeysRefusedByValue[key]; refusedByValue {
				continue
			}
			if !setsKey(t, plan, level, key) {
				t.Errorf("%s accepts %q, but composeKeyPlan does not set it: set it, so the Docker request "+
					"built from it reaches the admission control's tests", level.name, key)
			}
		}
	}
}

// The node's lists name only keys of the Compose specification (and its own
// x-ai-deploy extension), so no accepted key is a typo that never matches.
func TestTheNodeAcceptsOnlyComposeSpecificationKeys(t *testing.T) {
	for _, level := range composeKeyLevels {
		keys := specificationKeys(t, level.schemaPath)
		for _, key := range level.accepted {
			if !slices.Contains(keys, key) && !strings.HasPrefix(key, "x-") {
				t.Errorf("%s accepts %q, which the Compose specification does not define there", level.name, key)
			}
		}
	}
}

// Every key the Compose specification defines and the node does not accept is
// refused by name, before Docker is called: added to the accepted plan with a
// value, the plan is refused, and the refusal names the key.
func TestEveryComposeKeyTheNodeDoesNotAcceptIsRefusedByName(t *testing.T) {
	refused := 0
	for _, level := range composeKeyLevels {
		for _, key := range specificationKeys(t, level.schemaPath) {
			_, refusedByValue := acceptedKeysRefusedByValue[key]
			if slices.Contains(level.accepted, key) && !refusedByValue {
				continue
			}
			if _, dropped := keysComposeGoDrops[key]; dropped && level.name == "the compose file" {
				continue
			}
			refused++
			plan, ok := withKey(t, composeKeyPlan(), level.name, key)
			if !ok {
				t.Errorf("%s: the test cannot place %q", level.name, key)
				continue
			}
			_, err := containersFromDeploymentPlan(t.Context(), composeKeyPlanSpec(), []byte(plan), planTestMarker)
			var invalid *specInvalidError
			switch {
			case err == nil:
				t.Errorf("%s %q is not in the node's list, but a plan setting it was accepted", level.name, key)
			case !errors.As(err, &invalid):
				t.Errorf("%s %q: the refusal is not a plan refusal: %v", level.name, key, err)
			case !strings.Contains(err.Error(), key) && !strings.Contains(err.Error(), "not a valid compose file"):
				t.Errorf("%s %q is refused, but the refusal does not name it: %v", level.name, key, err)
			}
		}
	}
	if refused < 90 {
		t.Fatalf("checked %d keys the node refuses; the Compose specification defines more than 90", refused)
	}
}

// withKey answers the plan with one more key at one level, set to a value the
// Compose specification accepts for it, so the node's own refusal is what the
// test sees.
func withKey(t *testing.T, plan, level, key string) (string, bool) {
	t.Helper()
	var document map[string]any
	if err := yaml.Unmarshal([]byte(plan), &document); err != nil {
		t.Fatal(err)
	}
	objects := objectsAtLevel(document, level)
	if len(objects) == 0 {
		return "", false
	}
	objects[0][key] = sampleComposeValue(key)
	encoded, err := yaml.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded), true
}

// sampleComposeValue is a value the Compose specification accepts for a key:
// the type its schema asks for, which most keys share.
func sampleComposeValue(key string) any {
	switch key {
	case "ports", "cap_add", "cap_drop", "dns", "dns_search", "dns_opt", "group_add", "security_opt",
		"tmpfs", "volumes_from", "external_links", "links", "profiles", "extra_hosts", "devices",
		"device_cgroup_rules", "label_file", "configs", "secrets", "networks", "include",
		"post_start", "pre_start", "pre_stop", "capabilities", "device_ids", "generic_resources",
		"annotations", "labels", "sysctls", "driver_opts", "storage_opt", "ulimits", "models",
		"depends_on", "placement", "update_config", "rollback_config", "restart_policy", "logging",
		"build", "develop", "extends", "credential_spec", "blkio_config", "provider", "options":
		return map[string]any{}
	case "privileged", "read_only", "init", "tty", "stdin_open", "oom_kill_disable", "attach",
		"use_api_socket", "external", "disable":
		return true
	case "cpu_count", "cpu_percent", "cpu_shares", "cpu_period", "cpu_quota", "cpu_rt_period",
		"cpu_rt_runtime", "mem_swappiness", "oom_score_adj", "pids_limit", "scale", "replicas",
		"pids", "pull_refresh_after", "start_interval", "count":
		return 1
	default:
		return "probe___"
	}
}

// Every key the node accepts turns into a create request the docker-admission-
// control admits: the node writes the requests it builds from the plan that
// sets every accepted key, and the proxy's tests replay them.
func TestEveryComposeKeyTheNodeAcceptsIsAdmitted(t *testing.T) {
	spec := composeKeyPlanSpec()
	execution, err := containersFromDeploymentPlan(t.Context(), spec, []byte(composeKeyPlan()), planTestMarker)
	if err != nil {
		t.Fatalf("the node refuses the plan that sets every key it accepts: %v", err)
	}
	// The held plan carries the seccomp filter file the compose file names.
	held := *spec.DeploymentPlan
	held.Files = append(held.Files, deploymentplans.File{RelativePath: testSeccompFilterPath})
	err = readSeccompFilters(spec, held, execution, func(deploymentplans.Reference, string) ([]byte, error) {
		return iouringseccomp.AdmittedFilters()[0], nil
	})
	if err != nil {
		t.Fatalf("the node refuses the seccomp filter of the plan that sets every key it accepts: %v", err)
	}
	spec.Containers = execution
	gpuHostConfigs := map[string]containers.GPUDeviceMapping{}
	pinned := map[string]string{}
	for _, container := range execution.Containers {
		pinned[container.ModelImageID] = planTestImage
		if container.Resources != nil && len(container.Resources.GPUUUIDs) > 0 {
			mapping, err := containers.GPUDeviceMappingFor(nvidiaGPUsNamed(container.Resources.GPUUUIDs),
				containers.DaemonFacts{RegisteredRuntimes: []string{"nvidia"}})
			if err != nil {
				t.Fatal(err)
			}
			gpuHostConfigs[container.Name] = mapping
		}
	}
	input := materializationInputFromSpec(spec, "node-1",
		"/var/lib/onprem-ai/inference-node/cached-file-sets",
		"/var/lib/onprem-ai/inference-node/deployment-plans/sha256-0000/container-files",
		256<<30, gpuHostConfigs, pinned)
	docker := &createRequestRecorder{}
	if _, err := containers.NewExecutor(docker).Start(t.Context(), input, 1); err != nil {
		t.Fatalf("the replica did not start against the recording Docker: %v", err)
	}
	requests := map[string]any{}
	for index, request := range docker.containers {
		requests[fmt.Sprintf("compose-keys-container-%d", index)] = request
	}
	requests["compose-keys-network"] = docker.network
	encoded, err := json.MarshalIndent(requests, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	encoded = append(encoded, '\n')
	path := filepath.Clean(composeKeysProxyFile)
	if os.Getenv("UPDATE_PROXY_SHAPES") == "1" {
		if err := os.WriteFile(path, encoded, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	current, err := os.ReadFile(path) //nolint:gosec // the proxy's checked-in test data
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(current) != string(encoded) {
		t.Fatalf("the create requests built from the Compose keys the node accepts changed, so the " +
			"container-admission-control's admission check may refuse them. Review " +
			"planes/inference/container-admission-control/admission.go, then regenerate the proxy's test data:\n" +
			"  UPDATE_PROXY_SHAPES=1 go test ./internal/reconciliation -run TestEveryComposeKeyTheNodeAcceptsIsAdmitted")
	}
}

// createRequestRecorder is a Docker daemon that records the create requests
// a replica's start sends, and answers each step with success.
type createRequestRecorder struct {
	containers.DockerClient
	network    containers.NetworkCreateRequest
	containers []containers.ContainerCreateRequest
}

func (r *createRequestRecorder) ListNetworks(_ context.Context, _ string) ([]containers.ListedNetwork, error) {
	return nil, nil
}

func (r *createRequestRecorder) CreateNetwork(_ context.Context, request containers.NetworkCreateRequest) (string, error) {
	r.network = request
	return "probe___-network", nil
}

func (r *createRequestRecorder) CreateContainer(_ context.Context, request containers.ContainerCreateRequest) (string, error) {
	r.containers = append(r.containers, request)
	return fmt.Sprintf("probe___-container-%d", len(r.containers)), nil
}

func (r *createRequestRecorder) StartContainer(context.Context, string) error { return nil }

func (r *createRequestRecorder) InspectContainer(context.Context, string) (containers.ContainerInspection, error) {
	return containers.DecodeDockerContainerInspection([]byte(`{"State":{"Status":"running","Running":true}}`))
}

// nvidiaGPUsNamed is one NVIDIA GPU per UUID, each requested by the UUID
// itself.
func nvidiaGPUsNamed(gpuUUIDs []string) []domain.ComputeDevice {
	kind := domain.ComputeDeviceKindGPU
	vendor := "nvidia"
	devices := make([]domain.ComputeDevice, 0, len(gpuUUIDs))
	for _, uuid := range gpuUUIDs {
		providerDeviceID := uuid
		devices = append(devices, domain.ComputeDevice{
			ComputeDeviceID: uuid, Kind: &kind, Vendor: &vendor, ProviderDeviceID: &providerDeviceID,
		})
	}
	return devices
}
