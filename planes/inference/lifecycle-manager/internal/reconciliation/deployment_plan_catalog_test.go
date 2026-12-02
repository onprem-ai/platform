package reconciliation

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.yaml.in/yaml/v4"
)

// shippedCatalogDirectory is the snapshot of the official catalog's deploy
// profiles the control plane's tests carry (tests/fixtures/deploy-profiles);
// every profile in it must run on this node.
var shippedCatalogDirectory = filepath.Join("..", "..", "..", "..", "..",
	"planes", "control", "backend", "tests", "fixtures", "deploy-profiles")

// shippedShells are the shells a container's script runs in; a service that
// runs one sets it as its entrypoint, never as the first item of its command.
var shippedShells = []string{"bash", "sh", "/bin/bash", "/bin/sh"}

// shippedProfileMarker is the part of ai-deploy.yaml that decides the
// replica spec: the GPU count and the container and port of each API.
type shippedProfileMarker struct {
	Hardware struct {
		GPU *struct {
			Count int `yaml:"count"`
		} `yaml:"gpu"`
	} `yaml:"hardware"`
	Runtime struct {
		Compose string `yaml:"compose"`
	} `yaml:"runtime"`
	API struct {
		OpenAI      *GatewayUpstream  `yaml:"openai"`
		Anthropic   *GatewayUpstream  `yaml:"anthropic"`
		Passthrough []GatewayUpstream `yaml:"passthrough"`
	} `yaml:"api"`
}

// renderShippedPlan fills in what the control plane's renderer adds at
// deploy: the replica's GPUs as device_ids in place of the profile's count,
// and each weights volume's model weight directory.
func renderShippedPlan(t *testing.T, compose []byte, gpuUUIDs []string) ([]byte, []string) {
	t.Helper()
	var document map[string]any
	if err := yaml.Unmarshal(compose, &document); err != nil {
		t.Fatal(err)
	}
	services, _ := document["services"].(map[string]any)
	for _, value := range services {
		service, _ := value.(map[string]any)
		deploy, _ := service["deploy"].(map[string]any)
		resources, _ := deploy["resources"].(map[string]any)
		reservations, _ := resources["reservations"].(map[string]any)
		devices, _ := reservations["devices"].([]any)
		for _, entry := range devices {
			request, _ := entry.(map[string]any)
			delete(request, "count")
			request["device_ids"] = gpuUUIDs
		}
	}
	var directories []string
	volumes, _ := document["volumes"].(map[string]any)
	for name, value := range volumes {
		volume, _ := value.(map[string]any)
		extension, _ := volume["x-ai-deploy"].(map[string]any)
		if role, weights := extension["weights"].(string); weights {
			// A probe directory: the node's path rule allows no leading
			// underscore, so the probe marker follows the provider.
			directory := fmt.Sprintf("probe___/%s--%s", name, role)
			extension["model_weight_directory"] = directory
			directories = append(directories, directory)
		}
	}
	rendered, err := yaml.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return rendered, directories
}

// Every shipped deploy profile, rendered onto the GPUs it is qualified on
// the way the control plane renders it, is a plan this node runs, and no
// service hands a shell to its image's own entrypoint as arguments: a shell
// is the service's entrypoint. A service that mounts ./container-files gets
// the plan's container-files directory, and the profile ships that directory
// with files in it: the control plane sends every one of them with the plan.
func TestEveryShippedDeployProfileRunsOnThisNode(t *testing.T) {
	markers, err := filepath.Glob(filepath.Join(shippedCatalogDirectory, "*", "*", planMarkerPath))
	if err != nil {
		t.Fatal(err)
	}
	if len(markers) < 60 {
		t.Fatalf("found %d shipped profiles under %s; the snapshot has more than 60", len(markers), shippedCatalogDirectory)
	}
	for _, markerPath := range markers {
		profileDirectory := filepath.Dir(markerPath)
		name := filepath.Base(filepath.Dir(profileDirectory)) + "/" + filepath.Base(profileDirectory)
		t.Run(name, func(t *testing.T) {
			markerFile, err := os.ReadFile(markerPath)
			if err != nil {
				t.Fatal(err)
			}
			var marker shippedProfileMarker
			if err := yaml.Unmarshal(markerFile, &marker); err != nil {
				t.Fatal(err)
			}
			composeFile, err := os.ReadFile(filepath.Join(profileDirectory, marker.Runtime.Compose))
			if err != nil {
				t.Fatal(err)
			}
			var gpuUUIDs []string
			if marker.Hardware.GPU != nil {
				for index := range marker.Hardware.GPU.Count {
					gpuUUIDs = append(gpuUUIDs, fmt.Sprintf("GPU-00000000-0000-4000-8000-%012d", index))
				}
			}
			rendered, directories := renderShippedPlan(t, composeFile, gpuUUIDs)
			spec := &ReplicaSpec{
				InferenceServiceReplicaID: planTestReplicaID,
				ModelWeightDirectories:    directories,
				GPU:                       gpuRequest{GPUUUIDs: gpuUUIDs},
			}
			for protocol, upstream := range map[string]*GatewayUpstream{
				"API_PROTOCOL_OPENAI": marker.API.OpenAI, "API_PROTOCOL_ANTHROPIC": marker.API.Anthropic,
			} {
				if upstream != nil {
					spec.APIFamilyUpstreams = append(spec.APIFamilyUpstreams, APIFamilyUpstream{
						APIProtocol: protocol, GatewayUpstream: *upstream,
					})
				}
			}
			for _, upstream := range marker.API.Passthrough {
				spec.GatewayPathPrefixes = append(spec.GatewayPathPrefixes, GatewayPathPrefix{
					PathPrefix: "/___probe___", UpstreamPathPrefix: "/", GatewayUpstream: upstream,
				})
			}
			execution, err := containersFromDeploymentPlan(t.Context(), spec, rendered, markerFile)
			if err != nil {
				t.Fatalf("the node refuses the profile: %v", err)
			}
			for _, container := range execution.Containers {
				if len(container.ContainerFilesMounts) > 0 {
					entries, err := os.ReadDir(filepath.Join(profileDirectory, planContainerFilesDirectory))
					if err != nil || len(entries) == 0 {
						t.Errorf("service %q mounts %s, but the profile has no files under %s/: %v",
							container.Name, planContainerFilesMountSource, planContainerFilesDirectory, err)
					}
				}
				if len(container.Entrypoint) == 0 && len(container.Command) > 0 && slices.Contains(shippedShells, container.Command[0]) {
					t.Errorf("service %q starts its command with %q and sets no entrypoint, so the image's own entrypoint receives the shell as arguments; set 'entrypoint: [%s, -c]'",
						container.Name, container.Command[0], container.Command[0])
				}
			}
		})
	}
}
