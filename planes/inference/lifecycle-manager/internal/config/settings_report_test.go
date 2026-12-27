package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestFileSettingsAreEverySettingTheNodeReads: a setting the node reads and the
// list lacks would be called unknown by the config commands.
func TestFileSettingsAreEverySettingTheNodeReads(t *testing.T) {
	asked := map[string]bool{
		// Read by internal/containers, which finds the container engine's socket.
		"CONTAINER_ADMISSION_CONTROL_SOCKET_PATH": true, "DOCKER_API_SOCKET_PATH": true, "DOCKER_HOST": true,
	}
	record := func(name string) string {
		if _, earlier := renamedSettings[name]; !earlier && (!isProxyVariable(name) || name == strings.ToUpper(name)) {
			asked[name] = true
		}
		return ""
	}
	if _, err := Load(record); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveContainerEngine(record); err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, setting := range fileSettings {
		listed[setting.name] = true
	}
	for name := range asked {
		if !listed[name] {
			t.Errorf("the inference node reads %s, and fileSettings does not list it", name)
		}
	}
	for name := range listed {
		if !asked[name] {
			t.Errorf("fileSettings lists %s, and nothing reads it", name)
		}
	}
}

// TestTheEarlierNamesKeepWorking: an installed node's file with only the
// earlier names gives the same settings, for the service, which gets the names
// as they are written, and for a command, which reads the file.
func TestTheEarlierNamesKeepWorking(t *testing.T) {
	variables := map[string]string{
		"BOOTSTRAP_CONTROL_PLANE_ADDRESSES": "10.0.0.5,10.0.0.6:8443", "DISTRIBUTION_BASE_URL": "https://mirror.example.com",
	}
	service, err := Load(func(name string) string { return variables[name] })
	if err != nil {
		t.Fatal(err)
	}
	path := writeConfig(t, "BOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.5,10.0.0.6:8443\nDISTRIBUTION_BASE_URL=https://mirror.example.com\n")
	getenv, _, err := withConfigurationFile(path, emptyEnv)
	if err != nil {
		t.Fatal(err)
	}
	command, err := Load(getenv)
	if err != nil {
		t.Fatal(err)
	}
	for who, settings := range map[string]Settings{"the service": service, "a command": command} {
		if got := strings.Join(settings.ControlPlaneAddresses, ","); got != "10.0.0.5:443,10.0.0.6:8443" {
			t.Errorf("%s: control plane addresses = %s", who, got)
		}
		if settings.SoftwareReleaseURL != "https://mirror.example.com" {
			t.Errorf("%s: software release URL = %s", who, settings.SoftwareReleaseURL)
		}
	}
	if url, err := ResolveSoftwareReleaseURL(func(name string) string { return variables[name] }); err != nil || url != "https://mirror.example.com" {
		t.Errorf("the root updater resolves %q (%v)", url, err)
	}
}

// TestTwoNamesWithTwoValuesAreRefused: nothing says which one is meant. The
// refusal names both, their lines and the name to keep. Two spellings of the
// same addresses are no conflict.
func TestTwoNamesWithTwoValuesAreRefused(t *testing.T) {
	path := writeConfig(t, "BOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.5\nCONTROL_PLANE_ADDRESSES=10.0.0.6\n")
	_, _, err := withConfigurationFile(path, emptyEnv)
	if err == nil {
		t.Fatal("two values were accepted")
	}
	for _, want := range []string{"line 1 sets BOOTSTRAP_CONTROL_PLANE_ADDRESSES", "line 2 sets CONTROL_PLANE_ADDRESSES",
		"keep only the line with CONTROL_PLANE_ADDRESSES", "sudo onprem-ai-node config apply", path} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal lacks %q:\n%v", want, err)
		}
	}
	path = writeConfig(t, "CONTROL_PLANE_ADDRESSES=10.0.0.5:443\nBOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.5\n")
	getenv, _, err := withConfigurationFile(path, emptyEnv)
	if err != nil {
		t.Fatalf("the same addresses in two spellings were refused: %v", err)
	}
	if got := getenv("CONTROL_PLANE_ADDRESSES"); got != "10.0.0.5:443" {
		t.Fatalf("addresses = %q, want the current name's", got)
	}
}

// TestTheServiceUsesTheCurrentNameAndSaysSo: the service cannot tell the older
// file's line from the current one's, so it runs with the current name.
func TestTheServiceUsesTheCurrentNameAndSaysSo(t *testing.T) {
	getenv := func(name string) string {
		return map[string]string{"BOOTSTRAP_CONTROL_PLANE_ADDRESSES": "10.0.0.5", "CONTROL_PLANE_ADDRESSES": "10.0.0.6"}[name]
	}
	settings, err := Load(getenv)
	if err != nil || settings.ControlPlaneAddresses[0] != "10.0.0.6:443" {
		t.Fatalf("addresses = %v (%v), want the current name's", settings.ControlPlaneAddresses, err)
	}
	conflicts := EarlierNameConflicts(getenv)
	if len(conflicts) != 1 || !strings.Contains(conflicts[0], "BOOTSTRAP_CONTROL_PLANE_ADDRESSES") {
		t.Fatalf("conflicts = %v", conflicts)
	}
}

// TestTheFileIsReadAsTheServiceManagerReadsIt: quotes, continued lines, both
// comment signs; what the service would not get is named.
func TestTheFileIsReadAsTheServiceManagerReadsIt(t *testing.T) {
	file := parseConfigurationFile("config.env", strings.Join([]string{
		"# a comment", "; another", "", `CONTROL_PLANE_ADDRESSES="10.0.0.5"`, "NO_PROXY=10.0.0.0/8,\\", ".example.com",
		"export HTTPS_PROXY=http://10.0.0.9:3128", "just text", "CONTROL_PLANE_ADRESSES=10.0.0.6", "BOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.5",
	}, "\n"))
	if got := file.Values["CONTROL_PLANE_ADDRESSES"]; got != "10.0.0.5" || file.Lines["CONTROL_PLANE_ADDRESSES"] != 4 {
		t.Errorf("addresses = %q on line %d", got, file.Lines["CONTROL_PLANE_ADDRESSES"])
	}
	if got := file.Values["NO_PROXY"]; got != "10.0.0.0/8,.example.com" {
		t.Errorf("a continued line = %q", got)
	}
	skipped := strings.Join(file.Skipped, "\n")
	for _, want := range []string{"line 7 starts with \"export\"", "Write HTTPS_PROXY=", "line 8 is not NAME=value",
		"line 9: CONTROL_PLANE_ADRESSES is not a setting", "Did you mean CONTROL_PLANE_ADDRESSES?"} {
		if !strings.Contains(skipped, want) {
			t.Errorf("the skipped lines lack %q:\n%s", want, skipped)
		}
	}
	if len(file.Renamed) != 1 || !strings.Contains(file.Renamed[0], "line 10: BOOTSTRAP_CONTROL_PLANE_ADDRESSES is named CONTROL_PLANE_ADDRESSES now") {
		t.Errorf("renamed = %v", file.Renamed)
	}
	if len(file.Mistakes) != 0 {
		t.Errorf("mistakes = %v", file.Mistakes)
	}
}

func TestWhyAFileCannotBeUsedNamesTheLine(t *testing.T) {
	for content, want := range map[string]string{
		"# x\nCONTROL_PLANE_ADDRESSES=https://10.0.0.5\n":                                   "line 2: CONTROL_PLANE_ADDRESSES: the control-plane address",
		"CONTROL_PLANE_ADDRESSES=10.0.0.5\nCONTROL_PLANE_ADDRESSES=10.0.0.6\n":              "line 2 sets CONTROL_PLANE_ADDRESSES again, to another value (first on line 1)",
		"MODEL_WEIGHTS_MAX_CONCURRENT_DOWNLOADS=0\n":                                        "line 1: MODEL_WEIGHTS_MAX_CONCURRENT_DOWNLOADS",
		"CONTAINER_ENGINE=containerd\n":                                                     "line 1: CONTAINER_ENGINE is \"containerd\"",
		"HTTPS_PROXY=http://10.0.0.9:3128\nhttps_proxy=http://10.0.0.8:3128\n":              "line 1: HTTPS_PROXY and https_proxy are both set",
		"DISTRIBUTION_BASE_URL=https://a.example\nSOFTWARE_RELEASE_URL=https://b.example\n": "keep only the line with SOFTWARE_RELEASE_URL",
	} {
		reasons := parseConfigurationFile("config.env", content).notUsable()
		if len(reasons) != 1 || !strings.Contains(reasons[0], want) {
			t.Errorf("%q: reasons = %q, want %q", content, reasons, want)
		}
	}
	if reasons := parseConfigurationFile("config.env", "CONTROL_PLANE_ADDRESSES=10.0.0.5\nCONTROL_PLANE_ADDRESSES=10.0.0.5\n").notUsable(); reasons != nil {
		t.Errorf("the same line twice is refused: %v", reasons)
	}
}

func TestTheReportComparesTheRunningServiceWithTheFile(t *testing.T) {
	running := map[string]string{
		"BOOTSTRAP_CONTROL_PLANE_ADDRESSES": "10.0.0.5", "HTTPS_PROXY": "http://proxyuser:___probe___secret@10.0.0.9:3128",
		"INFERENCE_NODE_DISPLAY_NAME": "node-a", "PATH": "/usr/bin",
	}
	file := parseConfigurationFile("config.env", "CONTROL_PLANE_ADDRESSES=10.0.0.5:443\nINFERENCE_NODE_DISPLAY_NAME=node-b\nMODEL_WEIGHTS_MAX_CONCURRENT_DOWNLOADS=4\n")
	report := NewSettingsReport(file, ConfigurationFile{}, running, EngineDocker)
	if !report.InferenceNodeRunning || len(report.Mistakes) != 0 {
		t.Fatalf("report = %+v", report)
	}
	for name, want := range map[string]struct {
		value, source, after string
		notApplied           bool
	}{
		// Two spellings of one address are the same setting.
		"CONTROL_PLANE_ADDRESSES":                {value: "10.0.0.5:443", source: SettingFromConfigFile},
		"INFERENCE_NODE_DISPLAY_NAME":            {value: "node-a", source: SettingFromBefore, after: "node-b", notApplied: true},
		"MODEL_WEIGHTS_MAX_CONCURRENT_DOWNLOADS": {value: "2", source: SettingFromDefault, after: "4", notApplied: true},
		"HTTPS_PROXY":                            {source: SettingFromBefore, notApplied: true},
		"SOFTWARE_RELEASE_URL":                   {value: DefaultSoftwareReleaseURL, source: SettingFromDefault},
	} {
		index := slices.IndexFunc(report.Settings, func(s SettingInEffect) bool { return s.Name == name })
		if index < 0 {
			t.Errorf("the report lacks %s", name)
			continue
		}
		got := report.Settings[index]
		if got.Source != want.source || got.NotApplied != want.notApplied {
			t.Errorf("%s = %+v, want source %s, not applied %v", name, got, want.source, want.notApplied)
		}
		if want.value != "" && (got.Value == nil || *got.Value != want.value) {
			t.Errorf("%s: value = %v, want %s", name, got.Value, want.value)
		}
		if want.after != "" && (got.ValueAfterApply == nil || *got.ValueAfterApply != want.after) {
			t.Errorf("%s: value after = %v, want %s", name, got.ValueAfterApply, want.after)
		}
		if got.Value != nil && strings.Contains(*got.Value, "secret") {
			t.Errorf("%s shows the proxy's password: %s", name, *got.Value)
		}
	}
	if names := len(report.NotApplied()); names != 3 {
		t.Errorf("%d edits wait, want 3: %+v", names, report.NotApplied())
	}
}

// TestAStoppedNodeShowsWhatItsNextStartTakes: no edit waits, because no
// setting is in effect.
func TestAStoppedNodeShowsWhatItsNextStartTakes(t *testing.T) {
	report := NewSettingsReport(parseConfigurationFile("config.env", "INFERENCE_NODE_DISPLAY_NAME=node-b\n"), ConfigurationFile{}, nil, "")
	if report.InferenceNodeRunning || len(report.NotApplied()) != 0 {
		t.Fatalf("report = %+v", report)
	}
	index := slices.IndexFunc(report.Settings, func(s SettingInEffect) bool { return s.Name == "INFERENCE_NODE_DISPLAY_NAME" })
	if got := report.Settings[index]; *got.Value != "node-b" || got.Source != SettingFromConfigFile {
		t.Fatalf("display name = %+v", got)
	}
}

// TestASettingOnlyTheOlderFileHasCounts: the service manager reads both files.
func TestASettingOnlyTheOlderFileHasCounts(t *testing.T) {
	older := parseConfigurationFile("older.env", "INFERENCE_NODE_DISPLAY_NAME=node-a\nBOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.5\n")
	file := parseConfigurationFile("config.env", "CONTROL_PLANE_ADDRESSES=10.0.0.6\n")
	running := map[string]string{"INFERENCE_NODE_DISPLAY_NAME": "node-a", "BOOTSTRAP_CONTROL_PLANE_ADDRESSES": "10.0.0.5", "CONTROL_PLANE_ADDRESSES": "10.0.0.6"}
	if waiting := NewSettingsReport(file, older, running, EngineDocker).NotApplied(); len(waiting) != 0 {
		t.Fatalf("edits wait although both files are in effect: %+v", waiting)
	}
}

func TestAnotherContainerEngineIsRefused(t *testing.T) {
	for name, running := range map[string]map[string]string{"running": {"CONTAINER_ENGINE": "docker"}, "stopped": nil} {
		report := NewSettingsReport(parseConfigurationFile("config.env", "CONTAINER_ENGINE=podman\n"), ConfigurationFile{}, running, EngineDocker)
		if len(report.Mistakes) != 1 || !strings.Contains(report.Mistakes[0], "line 1: CONTAINER_ENGINE is podman now") ||
			!strings.Contains(report.Mistakes[0], "Write CONTAINER_ENGINE=docker again") {
			t.Fatalf("%s: mistakes = %v", name, report.Mistakes)
		}
	}
}

// TestAStoppedPodmanNodeHasNoMistake: the engine it was installed for, or no
// known one, is no reason to refuse its start.
func TestAStoppedPodmanNodeHasNoMistake(t *testing.T) {
	for _, installedFor := range []ContainerEngine{EnginePodman, ""} {
		report := NewSettingsReport(parseConfigurationFile("config.env", "CONTAINER_ENGINE=podman\n"), ConfigurationFile{}, nil, installedFor)
		if len(report.Mistakes) != 0 {
			t.Fatalf("installed for %q: mistakes = %v", installedFor, report.Mistakes)
		}
	}
}

// TestASkippedLineIsNotRepeated: it can hold the password of a proxy.
func TestASkippedLineIsNotRepeated(t *testing.T) {
	for _, line := range []string{"HTTPS_PROXY: http://user:___probe___pw@10.0.0.9:3128", "HTTPS_PROXY http://user:___probe___pw@10.0.0.9:3128",
		"http://user:___probe___pw@10.0.0.9:3128", "HTTPS_PROXY: http://user:___probe___pw=x@10.0.0.9:3128", "export HTTPS_PROXY http://user:___probe___pw=x@10.0.0.9:3128"} {
		skipped := strings.Join(parseConfigurationFile("config.env", "\n"+line+"\n").Skipped, "\n")
		if strings.Contains(skipped, "___probe___pw") || !strings.Contains(skipped, "line 2 is not NAME=value") {
			t.Errorf("%q: skipped = %q", line, skipped)
		}
	}
	if skipped := parseConfigurationFile("config.env", "HTTPS_PROXY: http://10.0.0.9:3128").Skipped; len(skipped) != 1 || !strings.Contains(skipped[0], "HTTPS_PROXY") {
		t.Errorf("the line's name is not said: %v", skipped)
	}
}

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.env")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
