package errorreports

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// envFileSecretValue is an env file value no error report file may contain.
const envFileSecretValue = "___probe___-secret-value-c09e"

func TestAnErrorReportNeverCarriesAnEnvFilesValues(t *testing.T) {
	fixture := newCollectorFixture(t)
	envFileBytes := []byte("REGION='" + envFileSecretValue + "\n")
	sum := sha256.Sum256(envFileBytes)
	envFileSHA256 := hex.EncodeToString(sum[:])
	parseableBytes := []byte("REGION=" + envFileSecretValue + "\n")
	parseableSum := sha256.Sum256(parseableBytes)
	fixture.store.desiredState = &platformv1.DesiredState{
		InferenceNodeId:      inferenceNodeID,
		DesiredStateRevision: 7,
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{{
			InferenceServiceReplicaId: "r-1",
			InferenceServiceId:        "s-1",
			Execution: &platformv1.InferenceServiceReplicaSpec_DeploymentPlan{DeploymentPlan: &platformv1.DeploymentPlanReference{
				DeploymentPlanDigest: "tree-" + strings.Repeat("a", 64),
				PinnedEnvFiles: []*platformv1.PinnedEnvFile{{
					EnvFileId:             "___probe___-env-file",
					EnvFileVersionNumber:  4,
					EnvFileNameAsRendered: "shared.env",
					EnvFileBytes:          parseableBytes,
					EnvFileSha256:         hex.EncodeToString(parseableSum[:]),
				}},
			}},
		}},
	}
	// REGION is not a secret-like name: only the env file says it is one.
	fixture.docker.containers["c1"] = map[string]any{
		"Id":   "c1",
		"Name": "/onprem-ai-r-1-engine",
		"Config": map[string]any{
			"Env":    []any{"REGION=" + envFileSecretValue, "VLLM_PORT=8000"},
			"Image":  "vllm:1",
			"Labels": map[string]any{containers.LabelInferenceNodeID: inferenceNodeID},
		},
		"State": map[string]any{"Status": "exited", "ExitCode": float64(1)},
	}
	fixture.collect(t)

	spec := fixture.packageFile(t, "replica_spec.json")
	if !strings.Contains(spec, hex.EncodeToString(parseableSum[:])) || !strings.Contains(spec, "shared.env") {
		t.Fatalf("replica_spec.json does not identify the pinned env file: %s", spec)
	}
	inspect := map[string]any{}
	if err := json.Unmarshal([]byte(fixture.packageFile(t, "containers/onprem-ai-r-1-engine.inspect.json")), &inspect); err != nil {
		t.Fatalf("decoding the inspect output: %v", err)
	}
	env := []string{}
	for _, entry := range inspect["Config"].(map[string]any)["Env"].([]any) {
		env = append(env, entry.(string))
	}
	if strings.Join(env, "|") != "REGION="+redaction.Redacted+"|VLLM_PORT=8000" {
		t.Fatalf("the inspect Env = %v, want the env file's variable redacted and the rest kept", env)
	}
	assertNoPackageFileContains(t, fixture.packageDirectory, envFileSecretValue)

	// An env file that cannot be parsed for its names redacts every value.
	unparseable := envFilesVariableNamesFixture(envFileBytes, envFileSHA256)
	if !envFileVariableNamesOf(unparseable).allValues {
		t.Fatal("an unparseable env file left some container environment values unredacted")
	}
}

func envFilesVariableNamesFixture(envFileBytes []byte, envFileSHA256 string) *platformv1.DesiredState {
	return &platformv1.DesiredState{
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{{
			Execution: &platformv1.InferenceServiceReplicaSpec_DeploymentPlan{DeploymentPlan: &platformv1.DeploymentPlanReference{
				PinnedEnvFiles: []*platformv1.PinnedEnvFile{{
					EnvFileNameAsRendered: "broken.env",
					EnvFileBytes:          envFileBytes,
					EnvFileSha256:         envFileSHA256,
				}},
			}},
		}},
	}
}

func assertNoPackageFileContains(t *testing.T, packageDirectory, secret string) {
	t.Helper()
	err := filepath.WalkDir(packageDirectory, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(content), secret) {
			t.Errorf("%s carries an env file's value", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
