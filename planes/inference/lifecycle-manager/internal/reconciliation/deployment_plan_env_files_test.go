package reconciliation

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// envFileTestSecret is an env file value no refusal, message or error
// report may ever contain.
const envFileTestSecret = "___probe___-secret-value-51c2"

func envFileTestSHA256(content []byte) string {
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:])
}

func testPinnedEnvFile(name, content string) deploymentplans.PinnedEnvFile {
	return deploymentplans.PinnedEnvFile{
		EnvFileID:             "___probe___-env-file-" + name,
		EnvFileVersionNumber:  2,
		EnvFileNameAsRendered: name,
		EnvFileBytes:          []byte(content),
		EnvFileSHA256:         envFileTestSHA256([]byte(content)),
	}
}

// translateWithEnvFiles translates the plan for a replica that pins these
// env files.
func translateWithEnvFiles(
	t *testing.T, compose string, pinnedEnvFiles ...deploymentplans.PinnedEnvFile,
) ([]ContainerSpec, error) {
	t.Helper()
	spec := planTestSpec()
	spec.DeploymentPlan = &deploymentplans.Reference{PinnedEnvFiles: pinnedEnvFiles}
	execution, err := containersFromDeploymentPlan(t.Context(), spec, []byte(compose), planTestMarker)
	if err != nil {
		return nil, err
	}
	return execution.Containers, nil
}

func withEngineEnvFiles(names string) string {
	return strings.Replace(planTestCompose,
		"    environment:\n      HELPER_ENDPOINT",
		"    env_file: ["+names+"]\n    environment:\n      HELPER_ENDPOINT", 1)
}

func TestEnvFilesResolveTheWayComposeResolvesThem(t *testing.T) {
	compose := strings.Replace(withEngineEnvFiles("shared.env, engine-secrets.env"),
		"      HELPER_ENDPOINT: http://helper:8090",
		"      HELPER_ENDPOINT: http://helper:8090\n      OVERRIDDEN: from-the-service", 1)
	containers, err := translateWithEnvFiles(t, compose,
		testPinnedEnvFile("shared.env", "LOG_LEVEL=info\nREGION=eu\nOVERRIDDEN=from-shared\n"),
		testPinnedEnvFile("engine-secrets.env",
			"# a comment\nREGION=us\nAPI_KEY="+envFileTestSecret+"\nCALLBACK=${HELPER_ENDPOINT}/done\nLEVEL_TOO=${LOG_LEVEL}\n"))
	if err != nil {
		t.Fatal(err)
	}
	engine := containerNamed(t, containers, "engine")
	want := map[string]string{
		"HELPER_ENDPOINT": "http://helper:8090",
		"LOG_LEVEL":       "info",
		"REGION":          "us",               // a later file overrides an earlier one
		"OVERRIDDEN":      "from-the-service", // the service's own environment overrides every file
		"API_KEY":         envFileTestSecret,
		"CALLBACK":        "http://helper:8090/done", // ${NAME} resolves against the service's environment
		"LEVEL_TOO":       "info",                    // and against the variables read so far
	}
	if len(engine.Environment) != len(want) {
		t.Fatalf("Environment has %d variables, want %d", len(engine.Environment), len(want))
	}
	for variableName, wantValue := range want {
		if engine.Environment[variableName] != wantValue {
			t.Fatalf("Environment[%s] is not the Compose-resolved value", variableName)
		}
	}
	if helper := containerNamed(t, containers, "helper"); len(helper.Environment) != 0 {
		t.Fatalf("the helper names no env file, yet has %d variables", len(helper.Environment))
	}
}

func TestAnEnvFileOutsideThePinsIsRefusedByName(t *testing.T) {
	pinned := []deploymentplans.PinnedEnvFile{
		testPinnedEnvFile("shared.env", "A=1\n"), testPinnedEnvFile("engine-secrets.env", "B=2\n"),
	}
	cases := map[string]struct {
		names string
		want  string
	}{
		"a path":     {"../shared.env", `names "../shared.env", which is not an env file's filename`},
		"a subdir":   {"sub/shared.env", `names "sub/shared.env", which is not an env file's filename`},
		"not pinned": {"other.env", `names "other.env", which is not among the replica's pinned env files`},
		"twice":      {"shared.env, shared.env", `env_file names "shared.env" twice`},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := translateWithEnvFiles(t, withEngineEnvFiles(testCase.names), pinned...)
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("error = %v, want it to contain %q", err, testCase.want)
			}
		})
	}
}

func TestAnEnvFileThatCannotBeParsedIsRefusedWithoutItsText(t *testing.T) {
	broken := testPinnedEnvFile("shared.env", "GOOD=1\nBAD"+envFileTestSecret+"-NAME='"+envFileTestSecret+"\n")
	_, err := translateWithEnvFiles(t, withEngineEnvFiles("shared.env"), broken)
	if err == nil {
		t.Fatal("the broken env file was accepted")
	}
	if strings.Contains(err.Error(), envFileTestSecret) {
		t.Fatalf("the refusal quotes the env file: %v", err)
	}
	for _, want := range []string{`"shared.env"`, broken.EnvFileSHA256, "save a corrected version"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not contain %q", err, want)
		}
	}
}

// recordedErrorReport is one call of the reconciler's error report recorder.
type recordedErrorReport struct {
	code, message string
	context       map[string]string
}

type fakeErrorReportRecorder struct {
	mu      sync.Mutex
	reports []recordedErrorReport
	// occurrences are the report ids a repeat counted on, in order.
	occurrences []string
}

func (f *fakeErrorReportRecorder) recordOccurrence(errorReportID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.occurrences = append(f.occurrences, errorReportID)
}

func (f *fakeErrorReportRecorder) recordedOccurrences() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.occurrences...)
}

func (f *fakeErrorReportRecorder) record(code, message string, _ bool, context map[string]string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reports = append(f.reports, recordedErrorReport{code: code, message: message, context: context})
	return fmt.Sprintf("___probe___-error-report-%d", len(f.reports))
}

func (f *fakeErrorReportRecorder) recorded() []recordedErrorReport {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedErrorReport(nil), f.reports...)
}

// envFilesReconciler is planReconciler with an error report recorder.
func envFilesReconciler(t *testing.T) (*ReplicaReconciler, *fakeContainerExecutor, *deploymentplans.Store, *fakeErrorReportRecorder) {
	t.Helper()
	executor := &fakeContainerExecutor{}
	store := deploymentplans.NewStore(t.TempDir())
	recorder := &fakeErrorReportRecorder{}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             executor,
		DeploymentPlans:               store,
		TransitionPollIntervalSeconds: 0.01,
		ErrorReportRecorder:           recorder.record,
	})
	return reconciler, executor, store, recorder
}

var envFilesReplicaFiles = map[string][]byte{
	"compose.yaml": []byte(strings.Replace(planReplicaCompose,
		`    expose: ["8080"]`, "    env_file: [shared.env]\n    expose: [\"8080\"]", 1)),
	"ai-deploy.yaml":                      planTestMarker,
	"container-files/chat_template.jinja": []byte("{{ messages }}"),
}

func pinnedEnvFileMessage(pinned deploymentplans.PinnedEnvFile) *platformv1.PinnedEnvFile {
	return &platformv1.PinnedEnvFile{
		EnvFileId:             pinned.EnvFileID,
		EnvFileVersionNumber:  pinned.EnvFileVersionNumber,
		EnvFileNameAsRendered: pinned.EnvFileNameAsRendered,
		EnvFileBytes:          pinned.EnvFileBytes,
		EnvFileVersionDeleted: pinned.EnvFileVersionDeleted,
		EnvFileSha256:         pinned.EnvFileSHA256,
		ContainerPath:         pinned.ContainerPath,
	}
}

func testMountedEnvFile(name, content, containerPath string) deploymentplans.PinnedEnvFile {
	pinned := testPinnedEnvFile(name, content)
	pinned.ContainerPath = containerPath
	return pinned
}

func TestAMountedEnvFileIsBoundIntoEveryContainerAndReadAsNoVariables(t *testing.T) {
	containers, err := translateWithEnvFiles(t, withEngineEnvFiles("Engine.Settings.conf"),
		testPinnedEnvFile("Engine.Settings.conf", "LOG_LEVEL=info\n"),
		testMountedEnvFile("hf-token.txt", "-----BEGIN-----\n"+envFileTestSecret+"\n", "/run/secrets/hf-token.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, container := range containers {
		if len(container.EnvFileMounts) != 1 || container.EnvFileMounts[0] != (EnvFileMount{
			EnvFileNameAsRendered: "hf-token.txt", ContainerPath: "/run/secrets/hf-token.txt",
		}) {
			t.Fatalf("container %q EnvFileMounts = %v", container.Name, container.EnvFileMounts)
		}
		for variableName, variableValue := range container.Environment {
			if strings.Contains(variableValue, envFileTestSecret) {
				t.Fatalf("container %q reads the mounted env file into %s", container.Name, variableName)
			}
		}
	}
	if engine := containerNamed(t, containers, "engine"); engine.Environment["LOG_LEVEL"] != "info" {
		t.Fatal("the engine's environment lacks the variables env file with another extension")
	}
}

func TestAMountedEnvFileIsNeverNamedInAnEnvFileList(t *testing.T) {
	_, err := translateWithEnvFiles(t, withEngineEnvFiles("hf-token.txt"),
		testMountedEnvFile("hf-token.txt", "token\n", "/run/secrets/hf-token.txt"))
	if err == nil || !strings.Contains(err.Error(), `"hf-token.txt", which is not among the replica's pinned env files []`) {
		t.Fatalf("error = %v, want the env_file entry refused", err)
	}
}

func TestAMountedEnvFileOverAServiceMountIsRefusedNamingBoth(t *testing.T) {
	compose := planTestCompose
	target := planTestMountTarget(t, compose)
	_, err := translateWithEnvFiles(t, compose,
		testMountedEnvFile("token.txt", "token\n", target+"/token.txt"))
	if err == nil || !strings.Contains(err.Error(), target) || !strings.Contains(err.Error(), "token.txt") ||
		!strings.Contains(err.Error(), "choose another container path") {
		t.Fatalf("error = %v, want a refusal naming %q and the env file", err, target)
	}
}

// planTestMountTarget is the container path of the first volume of the
// test plan's compose file.
func planTestMountTarget(t *testing.T, compose string) string {
	t.Helper()
	for line := range strings.SplitSeq(compose, "\n") {
		entry := strings.TrimSpace(line)
		if !strings.HasPrefix(entry, "- ") || strings.Count(entry, ":") < 2 {
			continue
		}
		parts := strings.Split(strings.TrimPrefix(entry, "- "), ":")
		if strings.HasPrefix(parts[1], "/") {
			return parts[1]
		}
	}
	t.Fatal("the test plan mounts no volume")
	return ""
}

func TestAReplicaRunsWithItsEnvFilesWrittenBesideThePlan(t *testing.T) {
	reconciler, executor, store, recorder := envFilesReconciler(t)
	reference, message := planReference(envFilesReplicaFiles)
	holdPlan(t, store, reference, envFilesReplicaFiles)
	message.PinnedEnvFiles = []*platformv1.PinnedEnvFile{
		pinnedEnvFileMessage(testPinnedEnvFile("shared.env", "API_KEY="+envFileTestSecret+"\n")),
	}

	if err := reconciler.Reconcile(t.Context(), planDesiredState(message)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool { return executor.startedCount() == 1 }, "the plan's container start")
	engine := startedSpec(executor).Containers.Containers[0]
	if engine.Environment["API_KEY"] != envFileTestSecret {
		t.Fatal("the engine's environment lacks the env file's variable")
	}
	written := filepath.Join(store.EnvFilesDirectory("plan-replica"), "shared.env")
	info, err := os.Stat(written)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("%s = %v, %v; want mode 0600", written, info, err)
	}
	if reports := recorder.recorded(); len(reports) != 0 {
		t.Fatalf("error reports = %v", reports)
	}
}

func TestEnvFileBytesThatDoNotMatchTheirSHA256AreADefectWithAnErrorReport(t *testing.T) {
	reconciler, executor, store, recorder := envFilesReconciler(t)
	reference, message := planReference(envFilesReplicaFiles)
	holdPlan(t, store, reference, envFilesReplicaFiles)
	tampered := testPinnedEnvFile("shared.env", "API_KEY=original\n")
	tampered.EnvFileBytes = []byte("API_KEY=" + envFileTestSecret + "\n")
	message.PinnedEnvFiles = []*platformv1.PinnedEnvFile{pinnedEnvFileMessage(tampered)}

	if err := reconciler.Reconcile(t.Context(), planDesiredState(message)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	outcomes := reconciler.lastOutcomes()
	if len(outcomes) != 1 || outcomes[0].Error == nil {
		t.Fatalf("outcomes = %+v", outcomes)
	}
	failure := outcomes[0].Error
	receivedSHA256 := envFileTestSHA256(tampered.EnvFileBytes)
	if failure.Code != reconcilerErrorCode || !strings.Contains(failure.Message, "an error report has been generated") ||
		!strings.Contains(failure.Message, tampered.EnvFileSHA256) || !strings.Contains(failure.Message, receivedSHA256) ||
		!strings.Contains(failure.Message, `"shared.env"`) {
		t.Fatalf("error = %+v", failure)
	}
	reports := recorder.recorded()
	if len(reports) != 1 || reports[0].context["received_env_file_sha256"] != receivedSHA256 ||
		failure.Context[errorReportIDContextKey] != "___probe___-error-report-1" {
		t.Fatalf("error reports = %+v, failure context = %v", reports, failure.Context)
	}
	// The report itself never names itself: the map the recorder was handed
	// stays without the id, so the id rides only the failure's own context.
	if _, selfNamed := reports[0].context[errorReportIDContextKey]; selfNamed {
		t.Fatalf("the error report's own context names itself: %v", reports[0].context)
	}
	for _, text := range []string{failure.Message, reports[0].message, fmt.Sprint(reports[0].context)} {
		if strings.Contains(text, envFileTestSecret) {
			t.Fatalf("an env file's bytes reached the failure: %s", text)
		}
	}
	if executor.startedCount() != 0 {
		t.Fatal("a replica with tampered env file bytes started")
	}
	if _, err := os.Stat(store.EnvFilesDirectory("plan-replica")); !os.IsNotExist(err) {
		t.Fatalf("the tampered bytes reached the disk: %v", err)
	}
}

func TestADeletedEnvFileVersionTellsTheOperatorToSaveANewOne(t *testing.T) {
	reconciler, executor, store, recorder := envFilesReconciler(t)
	reference, message := planReference(envFilesReplicaFiles)
	holdPlan(t, store, reference, envFilesReplicaFiles)
	deleted := testPinnedEnvFile("shared.env", "API_KEY="+envFileTestSecret+"\n")
	deleted.EnvFileBytes, deleted.EnvFileVersionDeleted = nil, true
	message.PinnedEnvFiles = []*platformv1.PinnedEnvFile{pinnedEnvFileMessage(deleted)}

	if err := reconciler.Reconcile(t.Context(), planDesiredState(message)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	outcomes := reconciler.lastOutcomes()
	if len(outcomes) != 1 || outcomes[0].Error == nil {
		t.Fatalf("outcomes = %+v", outcomes)
	}
	failure := outcomes[0].Error
	if failure.Code != envFileVersionDeletedCode || failure.Retryable ||
		!strings.Contains(failure.Message, "under Env files") || !strings.Contains(failure.Message, deleted.EnvFileSHA256) {
		t.Fatalf("error = %+v", failure)
	}
	for _, internalName := range []string{"lifecycle manager", "management stream", "desired state", "reconciler"} {
		if strings.Contains(failure.Message, internalName) {
			t.Fatalf("the operator's message names %q: %s", internalName, failure.Message)
		}
	}
	// An operator's deletion is an expected failure, and it still leaves
	// the one report support asks for.
	if reports := recorder.recorded(); len(reports) != 1 || reports[0].code != envFileVersionDeletedCode {
		t.Fatalf("the refusal wrote error reports %v, want one %s", reports, envFileVersionDeletedCode)
	}
	if executor.startedCount() != 0 {
		t.Fatal("a replica pinned to a deleted env file version started")
	}
}
