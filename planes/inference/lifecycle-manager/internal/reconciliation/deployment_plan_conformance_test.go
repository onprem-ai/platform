package reconciliation

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"go.yaml.in/yaml/v4"
)

// conformanceCorpusPath is the shared compose subset conformance corpus. The
// control plane runs the same cases through its own validator before it
// stores a plan; a case the two sides judge differently is a plan the
// control plane stores and this node refuses to run.
var conformanceCorpusPath = filepath.Join("..", "..", "..", "..", "..",
	"contracts", "deployment-plans", "compose-subset-conformance.yaml")

type conformanceCase struct {
	Name    string `yaml:"name"`
	Compose string `yaml:"compose"`
	Replace []struct {
		Old string `yaml:"old"`
		New string `yaml:"new"`
	} `yaml:"replace"`
	Names []string `yaml:"names"`
}

type conformanceCorpus struct {
	DeploymentPlanFormatVersion uint32 `yaml:"deployment_plan_format_version"`
	Replica                     struct {
		GPUUUIDs               []string `yaml:"gpu_uuids"`
		ModelWeightDirectories []string `yaml:"model_weight_directories"`
		EnvFileNamesAsRendered []string `yaml:"env_file_names_as_rendered"`
		GatewayUpstreams       []struct {
			Container string `yaml:"container"`
			Port      uint32 `yaml:"port"`
		} `yaml:"gateway_upstreams"`
	} `yaml:"replica"`
	BaseCompose string            `yaml:"base_compose"`
	Accepted    []conformanceCase `yaml:"accepted"`
	Refused     []conformanceCase `yaml:"refused"`
}

func readConformanceCorpus(t *testing.T) conformanceCorpus {
	t.Helper()
	content, err := os.ReadFile(conformanceCorpusPath)
	if err != nil {
		t.Fatal(err)
	}
	var corpus conformanceCorpus
	if err := yaml.Unmarshal(content, &corpus); err != nil {
		t.Fatal(err)
	}
	if len(corpus.Accepted) == 0 || len(corpus.Refused) == 0 {
		t.Fatalf("the corpus has %d accepted and %d refused cases", len(corpus.Accepted), len(corpus.Refused))
	}
	return corpus
}

// translateConformanceCase runs one case's compose file through this node's
// translation, for the replica the corpus describes.
func translateConformanceCase(t *testing.T, corpus conformanceCorpus, testCase conformanceCase) error {
	t.Helper()
	compose := testCase.Compose
	if compose == "" {
		compose = corpus.BaseCompose
		for _, edit := range testCase.Replace {
			if !strings.Contains(compose, edit.Old) {
				t.Fatalf("the base has no %q", edit.Old)
			}
			compose = strings.Replace(compose, edit.Old, edit.New, 1)
		}
	}
	spec := &ReplicaSpec{
		InferenceServiceReplicaID: planTestReplicaID,
		ModelWeightDirectories:    corpus.Replica.ModelWeightDirectories,
		GPU:                       gpuRequest{GPUUUIDs: corpus.Replica.GPUUUIDs},
		DeploymentPlan:            &deploymentplans.Reference{FormatVersion: corpus.DeploymentPlanFormatVersion},
	}
	for _, upstream := range corpus.Replica.GatewayUpstreams {
		spec.APIFamilyUpstreams = append(spec.APIFamilyUpstreams, APIFamilyUpstream{
			APIProtocol:     "API_PROTOCOL_OPENAI",
			GatewayUpstream: GatewayUpstream{Container: upstream.Container, Port: upstream.Port},
		})
	}
	// The corpus names the pinned env files; their bytes are empty.
	for index, name := range corpus.Replica.EnvFileNamesAsRendered {
		spec.DeploymentPlan.PinnedEnvFiles = append(spec.DeploymentPlan.PinnedEnvFiles, deploymentplans.PinnedEnvFile{
			EnvFileID:             fmt.Sprintf("___probe___-env-file-%d", index),
			EnvFileVersionNumber:  1,
			EnvFileNameAsRendered: name,
		})
	}
	_, err := containersFromDeploymentPlan(t.Context(), spec, []byte(compose), planTestMarker)
	return err
}

func TestTheConformanceCorpusIsForThePlanFormatThisNodeRuns(t *testing.T) {
	if corpus := readConformanceCorpus(t); corpus.DeploymentPlanFormatVersion != deploymentplans.FormatVersion {
		t.Fatalf("corpus format %d, node format %d", corpus.DeploymentPlanFormatVersion, deploymentplans.FormatVersion)
	}
}

func TestEveryAcceptedConformanceCaseRuns(t *testing.T) {
	corpus := readConformanceCorpus(t)
	for _, testCase := range corpus.Accepted {
		t.Run(testCase.Name, func(t *testing.T) {
			if err := translateConformanceCase(t, corpus, testCase); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestEveryRefusedConformanceCaseIsRefusedNamingItsCause(t *testing.T) {
	corpus := readConformanceCorpus(t)
	for _, testCase := range corpus.Refused {
		t.Run(testCase.Name, func(t *testing.T) {
			err := translateConformanceCase(t, corpus, testCase)
			if err == nil {
				t.Fatal("the case was accepted")
			}
			var refusal *specInvalidError
			if !errors.As(err, &refusal) {
				t.Fatalf("the refusal is not a spec-invalid refusal: %v", err)
			}
			for _, name := range testCase.Names {
				if !strings.Contains(err.Error(), name) {
					t.Errorf("%q not in: %v", name, err)
				}
			}
		})
	}
}
