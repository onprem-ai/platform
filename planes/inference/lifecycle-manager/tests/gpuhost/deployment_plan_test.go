//go:build gpuhost && linux

package gpuhost

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
)

// busyboxPlanCompose is the replica these tests run: busybox httpd serving
// the mounted model-weight directory on the gateway port, on one GPU, with
// the health check the node probes on the published port.
func busyboxPlanCompose(gpuUUID, weightDirectory string) string {
	return `services:
  httpd:
    image: "` + busyboxReference + "@" + busyboxDigest + `"
    command: ["httpd", "-f", "-p", "8080", "-h", "/models/org--model"]
    expose: ["8080"]
    volumes:
      - model:/models/org--model:ro
    healthcheck:
      test: ["CMD", "curl", "--fail", "http://127.0.0.1:8080/"]
    deploy:
      resources:
        reservations:
          devices:
            - driver: nvidia
              capabilities: [gpu]
              device_ids: ["` + gpuUUID + `"]
volumes:
  model:
    x-ai-deploy:
      weights: model
      model_weight_directory: ` + weightDirectory + `
`
}

// heldBusyboxPlan holds the busybox plan in the store, the way the file
// transfers fetch a plan before its replica starts, and returns the
// execution branch naming it.
func heldBusyboxPlan(t *testing.T, store *deploymentplans.Store, gpuUUID, weightDirectory string) *platformv1.InferenceServiceReplicaSpec_DeploymentPlan {
	t.Helper()
	compose := []byte(busyboxPlanCompose(gpuUUID, weightDirectory))
	sum := sha256.Sum256(compose)
	file := deploymentplans.File{RelativePath: "compose.yaml", SizeBytes: uint64(len(compose)), SHA256: hex.EncodeToString(sum[:])}
	digest := deploymentplans.TreeDigest([]deploymentplans.File{file})
	if held, err := store.HeldFile(digest, file.RelativePath, file.SizeBytes, file.SHA256); err != nil {
		t.Fatalf("could not check the held deployment plan: %v", err)
	} else if !held {
		download, err := store.BeginDownload(digest, file.RelativePath, file.SizeBytes, file.SHA256)
		if err != nil {
			t.Fatalf("could not begin holding the deployment plan: %v", err)
		}
		if _, err := download.Write(compose); err != nil {
			t.Fatalf("could not write the deployment plan: %v", err)
		}
		if _, _, err := download.Commit(); err != nil {
			t.Fatalf("could not commit the deployment plan: %v", err)
		}
	}
	return &platformv1.InferenceServiceReplicaSpec_DeploymentPlan{
		DeploymentPlan: &platformv1.DeploymentPlanReference{
			DeploymentPlanDigest:        digest,
			DeploymentPlanFormatVersion: deploymentplans.FormatVersion,
			Files: []*platformv1.DeploymentPlanFile{{
				RelativePath: file.RelativePath, SizeBytes: file.SizeBytes, Sha256: file.SHA256,
			}},
		},
	}
}
