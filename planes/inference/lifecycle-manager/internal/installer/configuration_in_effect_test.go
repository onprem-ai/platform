package installer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
)

func writeUnder(t *testing.T, root, path, content string) {
	t.Helper()
	full := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestTheSettingsInEffectAreTheOnesTheProcessStartedWith: an edit of the file
// changes nothing until the service starts again, and the report says so.
func TestTheSettingsInEffectAreTheOnesTheProcessStartedWith(t *testing.T) {
	runner := newFakeRunner()
	install, layout, root := newTestInstaller(t, "linux", runner)
	writeUnder(t, root, layout.EnvFile, "CONTROL_PLANE_ADDRESSES=10.0.0.6\n")
	runner.mainPID = "4711"
	writeUnder(t, root, "/proc/4711/environ", "PATH=/usr/bin\x00BOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.5\x00")
	report, err := install.SettingsReport(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	waiting := report.NotApplied()
	if !report.InferenceNodeRunning || report.ConfigFile != layout.EnvFile || len(waiting) != 1 ||
		*waiting[0].Value != "10.0.0.5:443" || *waiting[0].ValueAfterApply != "10.0.0.6:443" {
		t.Fatalf("report = %+v", report)
	}
	runner.mainPID = "0"
	if report, err = install.SettingsReport(t.Context()); err != nil || report.InferenceNodeRunning || len(report.NotApplied()) != 0 {
		t.Fatalf("without a process: %+v (%v)", report, err)
	}
}

// TestOnMacOSTheSettingsInEffectAreTheServiceDefinitions: launchd starts the
// service with the definition's variables. An edit counts once the definition
// is written again.
func TestOnMacOSTheSettingsInEffectAreTheServiceDefinitions(t *testing.T) {
	install, layout, root := newTestInstaller(t, "darwin", newFakeRunner())
	writeUnder(t, root, layout.EnvFile, "CONTROL_PLANE_ADDRESSES=10.0.0.5\nHTTPS_PROXY=http://user:a&b@10.0.0.9:3128\n")
	if err := install.WriteServiceDefinitions(); err != nil {
		t.Fatal(err)
	}
	variables, err := install.launchdVariables()
	if err != nil || variables["CONTROL_PLANE_ADDRESSES"] != "10.0.0.5" || variables["HTTPS_PROXY"] != "http://user:a&b@10.0.0.9:3128" {
		t.Fatalf("variables = %v (%v)", variables, err)
	}
	writeUnder(t, root, layout.EnvFile, "CONTROL_PLANE_ADDRESSES=10.0.0.6\n")
	if err := install.RefreshServiceDefinition(); err != nil {
		t.Fatal(err)
	}
	if variables, err = install.launchdVariables(); err != nil || variables["CONTROL_PLANE_ADDRESSES"] != "10.0.0.6" || variables["HTTPS_PROXY"] != "" {
		t.Fatalf("after an edit, variables = %v (%v)", variables, err)
	}
}

// TestAnEarlierNameKeepsItsLine: an install over a node of an earlier release
// changes the addresses and leaves the name: the version it may go back to
// knows only that one. Nothing is added beside it.
func TestAnEarlierNameKeepsItsLine(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	writeUnder(t, root, layout.EnvFile, "BOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.5\nDISTRIBUTION_BASE_URL=https://mirror.example.com\n")
	if _, err := install.WriteConfiguration([]string{"10.0.0.6:443"}, "https://other.example.com", nil); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(root, layout.EnvFile))
	if err != nil {
		t.Fatal(err)
	}
	if text := string(content); !strings.HasPrefix(text, "BOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.6:443\nDISTRIBUTION_BASE_URL=https://mirror.example.com\n") ||
		strings.Contains(text, "\nCONTROL_PLANE_ADDRESSES=") || strings.Contains(text, "SOFTWARE_RELEASE_URL=") {
		t.Fatalf("configuration =\n%s", text)
	}
}

// TestANewFileHasTheCurrentNamesAndSaysHowToApplyAnEdit: the file is the
// first place an operator looks.
func TestANewFileHasTheCurrentNamesAndSaysHowToApplyAnEdit(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	if _, err := install.WriteConfiguration([]string{"10.0.0.6:443"}, "https://mirror.example.com", nil); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(root, layout.EnvFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"\nCONTROL_PLANE_ADDRESSES=10.0.0.6:443\n", "\nSOFTWARE_RELEASE_URL=https://mirror.example.com\n",
		"sudo onprem-ai-node config apply", "sudo onprem-ai-node config show"} {
		if !strings.Contains(string(content), want) {
			t.Errorf("a new file lacks %q:\n%s", want, content)
		}
	}
	for _, unwanted := range []string{"BOOTSTRAP", "DISTRIBUTION_BASE_URL", "systemctl"} {
		if strings.Contains(string(content), unwanted) {
			t.Errorf("a new file has %q:\n%s", unwanted, content)
		}
	}
}

// TestTheEngineAStoppedNodeWasInstalledFor is read from the unit of the container
// admission control, also from one that names only the engine's socket.
func TestTheEngineAStoppedNodeWasInstalledFor(t *testing.T) {
	const program = "ExecStart=/opt/onprem-ai/root/container-admission-control -listen /run/x.sock -policy inference-node -docker-socket "
	for name, scenario := range map[string]struct {
		unit string
		want config.ContainerEngine
	}{
		"docker":                      {program + "/var/run/docker.sock -container-engine docker\n", config.EngineDocker},
		"podman":                      {program + config.EnginePodman.Socket() + " -container-engine podman\n", config.EnginePodman},
		"an older unit with docker":   {program + "/var/run/docker.sock\n", config.EngineDocker},
		"an older unit with podman":   {program + config.EnginePodman.Socket() + "\n", config.EnginePodman},
		"no unit":                     {"", ""},
		"a unit of something unknown": {"[Service]\nExecStart=/bin/true\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			runner := newFakeRunner()
			install, layout, root := newTestInstaller(t, "linux", runner)
			runner.mainPID = "0"
			writeUnder(t, root, layout.EnvFile, "CONTAINER_ENGINE=podman\n")
			if scenario.unit != "" {
				writeUnder(t, root, layout.AdmissionControlUnitFile, scenario.unit)
			}
			if got := install.installedFor(nil); got != scenario.want {
				t.Fatalf("installed for %q, want %q", got, scenario.want)
			}
			report, err := install.SettingsReport(t.Context())
			if refused := len(report.Mistakes) == 1; err != nil || refused != (scenario.want == config.EngineDocker) {
				t.Fatalf("mistakes = %v (%v)", report.Mistakes, err)
			}
		})
	}
}
