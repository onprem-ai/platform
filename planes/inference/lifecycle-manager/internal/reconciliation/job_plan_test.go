package reconciliation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
)

const jobPlanReplicaID = "3b4eaaee-9469-44e5-b644-a604fcb7be4f"

const jobPlanCompose = `name: replica-job
services:
  load-generator:
    image: platform.registry.onprem.ai/platform/control-plane/load-generator:v5.3.0@sha256:0000000000000000000000000000000000000000000000000000000000000000
    command: ["--base-url", "http://inference:8080/v1", "--workload", "mixed-load/1.0.0"]
    environment:
      GOMAXPROCS: "4"
    networks:
      replica: {}
networks:
  replica:
    external: true
    name: onprem-ai-replica-3b4eaaee-9469-44e5-b644-a604fcb7be4f
`

func translateJob(t *testing.T, compose string) (*JobPlanContainer, error) {
	t.Helper()
	return jobContainerFromPlan(context.Background(), jobPlanReplicaID, &deploymentplans.Reference{FormatVersion: deploymentplans.JobFormatVersion}, []byte(compose), nil)
}

func TestAJobPlanIsItsOneServiceOnTheReplicaNetwork(t *testing.T) {
	container, err := translateJob(t, jobPlanCompose)
	if err != nil {
		t.Fatal(err)
	}
	if container.ServiceName != "load-generator" ||
		container.Image != "platform.registry.onprem.ai/platform/control-plane/load-generator:v5.3.0@sha256:0000000000000000000000000000000000000000000000000000000000000000" ||
		strings.Join(container.Command, " ") != "--base-url http://inference:8080/v1 --workload mixed-load/1.0.0" ||
		container.Environment["GOMAXPROCS"] != "4" {
		t.Fatalf("translated %+v", container)
	}
}

func TestAJobPlanOutsideTheJobSubsetIsRefusedByName(t *testing.T) {
	cases := map[string]struct{ from, to, reason string }{
		"another network": {
			from: "name: onprem-ai-replica-3b4eaaee-9469-44e5-b644-a604fcb7be4f", to: "name: onprem-ai-replica-other",
			reason: `not the replica's network "onprem-ai-replica-3b4eaaee-9469-44e5-b644-a604fcb7be4f"`,
		},
		"a network the job would create": {
			from: "external: true", to: "external: false", reason: "is not external",
		},
		"a published port": {
			from: "    networks:\n      replica: {}", to: "    ports: [\"8080:8080\"]\n    networks:\n      replica: {}",
			reason: `"ports"`,
		},
		"a GPU or a mount": {
			from: "    networks:\n      replica: {}", to: "    volumes: [\"/srv:/srv\"]\n    networks:\n      replica: {}",
			reason: `"volumes"`,
		},
		"a network option": {
			from: "      replica: {}", to: "      replica:\n        aliases: [benchmark]",
			reason: `sets "aliases"`,
		},
		"an image not pinned": {
			from:   "image: platform.registry.onprem.ai/platform/control-plane/load-generator:v5.3.0@sha256:0000000000000000000000000000000000000000000000000000000000000000",
			to:     "image: platform.registry.onprem.ai/platform/control-plane/load-generator:v5.3.0",
			reason: "not pinned by digest",
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			compose := strings.Replace(jobPlanCompose, testCase.from, testCase.to, 1)
			if compose == jobPlanCompose {
				t.Fatal("the case changed nothing")
			}
			_, err := translateJob(t, compose)
			if err == nil || !strings.Contains(err.Error(), testCase.reason) {
				t.Fatalf("got %v, want a refusal naming %s", err, testCase.reason)
			}
		})
	}
}

func TestAJobPlanWithTwoServicesIsRefused(t *testing.T) {
	compose := strings.Replace(jobPlanCompose, "networks:\n  replica:", "  second:\n    image: busybox:1@sha256:1111111111111111111111111111111111111111111111111111111111111111\n    networks:\n      replica: {}\nnetworks:\n  replica:", 1)
	if _, err := translateJob(t, compose); err == nil || !strings.Contains(err.Error(), "exactly one service, not 2") {
		t.Fatalf("got %v", err)
	}
}

// renderedByTheControlPlane is control_plane.replica_jobs.plans'
// render_replica_job_plan output for the same service, byte for byte: the
// node reads what the control plane writes.
const renderedByTheControlPlane = `services:
  load-generator:
    image: platform.registry.onprem.ai/platform/control-plane/load-generator:v5.3.0@sha256:0000000000000000000000000000000000000000000000000000000000000000
    command:
    - --base-url
    - http://inference:8080/v1
    - --workload
    - mixed-load/1.0.0
    environment:
      GOMAXPROCS: '4'
    networks:
      replica: {}
networks:
  replica:
    external: true
    name: onprem-ai-replica-3b4eaaee-9469-44e5-b644-a604fcb7be4f
`

func TestTheControlPlanesJobPlanIsRead(t *testing.T) {
	expected, err := translateJob(t, jobPlanCompose)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := translateJob(t, renderedByTheControlPlane)
	if err != nil {
		t.Fatal(err)
	}
	if rendered.Image != expected.Image || strings.Join(rendered.Command, " ") != strings.Join(expected.Command, " ") ||
		rendered.Environment["GOMAXPROCS"] != "4" {
		t.Fatalf("read %+v", rendered)
	}
}

func TestAJobPlanNeverTouchesTheReplicasEnvFiles(t *testing.T) {
	store := deploymentplans.NewStore(t.TempDir())
	replicaFiles := []deploymentplans.PinnedEnvFile{{
		EnvFileNameAsRendered: "replica.env", EnvFileBytes: []byte("A=1\n"),
		EnvFileSHA256: sha256Text([]byte("A=1\n")), ContainerPath: "/run/replica.env",
	}}
	if err := store.WriteEnvFiles(jobPlanReplicaID, replicaFiles); err != nil {
		t.Fatal(err)
	}
	reference := deploymentplans.Reference{Digest: "tree-" + strings.Repeat("0", 64), FormatVersion: deploymentplans.JobFormatVersion,
		Files: []deploymentplans.File{{RelativePath: "compose.yaml", SizeBytes: 1, SHA256: strings.Repeat("0", 64)}}}
	if _, _, err := JobPlanFromHeld(context.Background(), store, jobPlanReplicaID, reference, nil); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(store.EnvFilesDirectory(jobPlanReplicaID), "replica.env"))
	if err != nil || string(content) != "A=1\n" {
		t.Fatalf("the replica's env file is %q (%v) after a job read its plan", content, err)
	}
	reference.PinnedEnvFiles = replicaFiles
	if _, _, err := JobPlanFromHeld(context.Background(), store, jobPlanReplicaID, reference, nil); err == nil ||
		!strings.Contains(err.Error(), "a job takes env files only through its service's env_file list") {
		t.Fatalf("a mounted env file in a job plan: %v", err)
	}
}

func sha256Text(content []byte) string {
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:])
}

const jobPlanMountSet = "onprem-ai/probe---pages"

const jobPlanComposeWithMount = jobPlanCompose + `volumes:
  benchmark-files:
    x-ai-deploy:
      cached_file_set_path: ` + jobPlanMountSet + `
`

func withServiceVolume(volume string) string {
	return strings.Replace(jobPlanComposeWithMount, "    networks:\n      replica: {}",
		"    networks:\n      replica: {}\n    volumes:\n      - "+volume, 1)
}

func translateMountingJob(compose string, formatVersion uint32, listed []string) (*JobPlanContainer, error) {
	return jobContainerFromPlan(context.Background(), jobPlanReplicaID,
		&deploymentplans.Reference{FormatVersion: formatVersion}, []byte(compose), listed)
}

func TestAFormat7JobPlanMountsItsCachedFileSetsReadOnly(t *testing.T) {
	container, err := translateMountingJob(
		withServiceVolume("{type: volume, source: benchmark-files, target: /benchmark-files, read_only: true}"),
		deploymentplans.JobMountsFormatVersion, []string{jobPlanMountSet})
	if err != nil {
		t.Fatal(err)
	}
	if len(container.Mounts) != 1 || container.Mounts[0] != (JobCachedFileSetMount{CachedFileSetPath: jobPlanMountSet, ContainerPath: "/benchmark-files"}) {
		t.Fatalf("mounts %+v", container.Mounts)
	}
}

func TestAJobMountOutsideTheSubsetIsRefusedByName(t *testing.T) {
	listed := []string{jobPlanMountSet}
	cases := map[string]struct {
		compose       string
		formatVersion uint32
		listed        []string
		reason        string
	}{
		"a writable mount": {
			compose:       withServiceVolume("{type: volume, source: benchmark-files, target: /benchmark-files}"),
			formatVersion: deploymentplans.JobMountsFormatVersion, listed: listed, reason: "without read_only: true",
		},
		"a host path": {
			compose:       withServiceVolume("/etc:/host-etc:ro"),
			formatVersion: deploymentplans.JobMountsFormatVersion, listed: listed, reason: "a job mounts only its declared volumes",
		},
		"volumes in a format 6 plan": {
			compose:       withServiceVolume("{type: volume, source: benchmark-files, target: /benchmark-files, read_only: true}"),
			formatVersion: deploymentplans.JobFormatVersion, listed: nil, reason: "volumes",
		},
		"a set the start lists and the plan does not mount": {
			compose:       jobPlanCompose,
			formatVersion: deploymentplans.JobMountsFormatVersion, listed: listed, reason: "its plan mounts it nowhere",
		},
		"a path out of the cache": {
			compose: strings.Replace(withServiceVolume("{type: volume, source: benchmark-files, target: /b, read_only: true}"),
				jobPlanMountSet, "../etc", 1),
			formatVersion: deploymentplans.JobMountsFormatVersion, listed: []string{"../etc"}, reason: "two safe path components",
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := translateMountingJob(testCase.compose, testCase.formatVersion, testCase.listed)
			if err == nil || !strings.Contains(err.Error(), testCase.reason) {
				t.Fatalf("error = %v, want it to name %q", err, testCase.reason)
			}
		})
	}
}

// The control plane renders this plan for an OCR benchmark; its test renders
// the same bytes (contracts/deployment-plans/job-plan-with-cached-file-set.yaml).
func TestTheControlPlanesJobPlanWithACachedFileSetRuns(t *testing.T) {
	compose, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "contracts", "deployment-plans", "job-plan-with-cached-file-set.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	container, err := translateMountingJob(string(compose), deploymentplans.JobMountsFormatVersion,
		[]string{"onprem-ai/onprem-ai--olmOCR-bench--pages-200dpi"})
	if err != nil {
		t.Fatal(err)
	}
	if len(container.Mounts) != 1 || container.Mounts[0].ContainerPath != "/benchmark-files" {
		t.Fatalf("mounts %+v", container.Mounts)
	}
}
