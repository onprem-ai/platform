package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
)

// TestOperatorCommandsReadTheInstalledConfigurationFile pins why the CLI has
// its own loader: a command typed at a shell gets no EnvironmentFile from a
// service manager, so without the fallback it would open the default data
// directory's database instead of the installed node's.
func TestOperatorCommandsReadTheInstalledConfigurationFile(t *testing.T) {
	root := t.TempDir()
	envFile := filepath.Join(root, "etc", "onprem-ai", "inference-node", "config.env")
	if err := os.MkdirAll(filepath.Dir(envFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envFile, []byte(
		"INFERENCE_NODE_DATA_DIRECTORY=/srv/node\nSOFTWARE_RELEASE_URL=https://mirror.example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, err := loadCLISettingsFrom("linux", root, func(string) string { return "" }, io.Discard)
	if err != nil {
		t.Fatalf("loadCLISettingsFrom() error = %v", err)
	}
	if settings.InferenceNodeDataDirectory != "/srv/node" {
		t.Fatalf("data directory = %q, want the installed node's /srv/node", settings.InferenceNodeDataDirectory)
	}
	if settings.SoftwareReleaseURL != "https://mirror.example" {
		t.Fatalf("distribution = %q, want the configured mirror", settings.SoftwareReleaseURL)
	}
}

func TestWithoutAnInstallationTheEnvironmentAloneApplies(t *testing.T) {
	settings, err := loadCLISettingsFrom("linux", t.TempDir(), func(name string) string {
		if name == "INFERENCE_NODE_DATA_DIRECTORY" {
			return "/from/environment"
		}
		return ""
	}, io.Discard)
	if err != nil {
		t.Fatalf("loadCLISettingsFrom() error = %v", err)
	}
	if settings.InferenceNodeDataDirectory != "/from/environment" {
		t.Fatalf("data directory = %q", settings.InferenceNodeDataDirectory)
	}
}

// TestOperatorCommandsResolveDockerThroughTheConfiguredProxy pins the doctor
// finding of the 4.4.0-rc.2 test on a Rocky node: `onprem-ai-node doctor` asked Docker's
// own socket, which the service account may not open, because it resolved the
// socket from the shell's environment instead of the installed configuration
// file that names the Docker access proxy. Settings.Getenv carries the merged
// source, so a command resolves the socket the service uses.
func TestOperatorCommandsResolveDockerThroughTheConfiguredProxy(t *testing.T) {
	root := t.TempDir()
	envFile := filepath.Join(root, "etc", "onprem-ai", "inference-node", "config.env")
	if err := os.MkdirAll(filepath.Dir(envFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envFile, []byte(
		"CONTAINER_ADMISSION_CONTROL_SOCKET_PATH=/run/onprem-ai/container-admission-control.sock\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, err := loadCLISettingsFrom("linux", root, func(string) string { return "" }, io.Discard)
	if err != nil {
		t.Fatalf("loadCLISettingsFrom() error = %v", err)
	}
	if got := settings.Getenv("CONTAINER_ADMISSION_CONTROL_SOCKET_PATH"); got != "/run/onprem-ai/container-admission-control.sock" {
		t.Fatalf("CONTAINER_ADMISSION_CONTROL_SOCKET_PATH through the settings = %q, want the configured proxy socket", got)
	}
	candidates := containers.DiscoverSockets(settings.Getenv)
	if len(candidates) != 1 || candidates[0].Path != "/run/onprem-ai/container-admission-control.sock" {
		t.Fatalf("socket candidates = %+v, want only the configured proxy", candidates)
	}
}

// TestCommandsReadTheOlderFileWhenOnlyItExistsAndWarnNamingTheNewOne: a node
// installed before the settings moved has only inference-node.env; every
// command reads it, and says where the settings belong now.
func TestCommandsReadTheOlderFileWhenOnlyItExistsAndWarnNamingTheNewOne(t *testing.T) {
	root := t.TempDir()
	older := filepath.Join(root, "etc", "onprem-ai", "inference-node.env")
	if err := os.MkdirAll(filepath.Dir(older), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(older, []byte("INFERENCE_NODE_DATA_DIRECTORY=/srv/older\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var warnings bytes.Buffer
	settings, err := loadCLISettingsFrom("linux", root, func(string) string { return "" }, &warnings)
	if err != nil {
		t.Fatalf("loadCLISettingsFrom() error = %v", err)
	}
	if settings.InferenceNodeDataDirectory != "/srv/older" {
		t.Fatalf("data directory = %q, want the older file's /srv/older", settings.InferenceNodeDataDirectory)
	}
	if !strings.Contains(warnings.String(), "/etc/onprem-ai/inference-node/config.env") ||
		!strings.Contains(warnings.String(), "/etc/onprem-ai/inference-node.env") {
		t.Fatalf("warning = %q, want it to name the new path and the older file", warnings.String())
	}
}

// TestCommandsReadTheNewFileWithoutAWarningWhenBothExist: the new file is the
// one commands read; the doctor, not every command, reports the older one.
func TestCommandsReadTheNewFileWithoutAWarningWhenBothExist(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"inference-node.env":        "INFERENCE_NODE_DATA_DIRECTORY=/srv/older\n",
		"inference-node/config.env": "INFERENCE_NODE_DATA_DIRECTORY=/srv/new\n",
	} {
		path := filepath.Join(root, "etc", "onprem-ai", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var warnings bytes.Buffer
	settings, err := loadCLISettingsFrom("linux", root, func(string) string { return "" }, &warnings)
	if err != nil {
		t.Fatalf("loadCLISettingsFrom() error = %v", err)
	}
	if settings.InferenceNodeDataDirectory != "/srv/new" || warnings.Len() != 0 {
		t.Fatalf("data directory = %q, warning = %q; want the new file's value and no warning",
			settings.InferenceNodeDataDirectory, warnings.String())
	}
}

// TestACommandNamesHowToFindAMistakeInTheConfigurationFile: every command reads
// the settings first, so a mistake in the file is also the answer of a command
// that has nothing to do with it.
func TestACommandNamesHowToFindAMistakeInTheConfigurationFile(t *testing.T) {
	_, err := loadCLISettingsFrom("linux", t.TempDir(), func(name string) string {
		if name == "CONTROL_PLANE_ADDRESSES" {
			return "https://___probe___"
		}
		return ""
	}, io.Discard)
	if err == nil {
		t.Fatal("an address with a protocol was taken")
	}
	for _, want := range []string{"Nothing was changed", "Cause:", `"https://___probe___" is not usable`, "Fix:", "sudo onprem-ai-node config check"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the message lacks %q:\n%v", want, err)
		}
	}
}
