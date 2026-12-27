package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSystemServiceDataDirectoryIsTheInstalledLayout(t *testing.T) {
	cases := map[string]string{
		"linux":   "/var/lib/onprem-ai/inference-node",
		"darwin":  "/Library/Application Support/onprem.ai/state/inference-node",
		"windows": "",
	}
	for goos, want := range cases {
		if got := SystemServiceDataDirectory(goos); got != want {
			t.Fatalf("SystemServiceDataDirectory(%q) = %q, want %q", goos, got, want)
		}
	}
}

func TestReadConfigurationFileTakesTheLastValueAndSkipsComments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inference-node.env")
	content := "# INFERENCE_NODE_DATA_DIRECTORY=/commented\n" +
		"INFERENCE_NODE_DATA_DIRECTORY=/data/node\n" +
		"INFERENCE_NODE_DATA_DIRECTORY=/second\n" +
		"CONTROL_PLANE_ADDRESSES=cp.example:8451=x\n" +
		"not a setting\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	values, err := ReadConfigurationFile(path)
	if err != nil {
		t.Fatalf("ReadConfigurationFile() error = %v", err)
	}
	if got := values["INFERENCE_NODE_DATA_DIRECTORY"]; got != "/second" {
		t.Fatalf("data directory = %q, want the last value /second, which the service manager takes", got)
	}
	if got := values["CONTROL_PLANE_ADDRESSES"]; got != "cp.example:8451=x" {
		t.Fatalf("address = %q, want everything after the first '='", got)
	}
}

func TestAMissingConfigurationFileIsNoFallback(t *testing.T) {
	getenv, _, err := withConfigurationFile(filepath.Join(t.TempDir(), "absent.env"), emptyEnv)
	if err != nil {
		t.Fatalf("withConfigurationFile() error = %v, want nil for a missing file", err)
	}
	if got := getenv("INFERENCE_NODE_DATA_DIRECTORY"); got != "" {
		t.Fatalf("value = %q, want empty", got)
	}
}

func TestTheEnvironmentWinsOverTheConfigurationFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inference-node.env")
	if err := os.WriteFile(path, []byte("INFERENCE_NODE_DATA_DIRECTORY=/from/file\nINFERENCE_NODE_DISPLAY_NAME=___probe___-from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	getenv, _, err := withConfigurationFile(path, func(name string) string {
		switch name {
		case "INFERENCE_NODE_DATA_DIRECTORY":
			return "/from/environment"
		case "INFERENCE_NODE_DISPLAY_NAME":
			return "   " // blank means unset, so the file's value applies
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	settings, err := Load(getenv)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if settings.InferenceNodeDataDirectory != "/from/environment" {
		t.Fatalf("data directory = %q, want the environment's", settings.InferenceNodeDataDirectory)
	}
	if settings.InferenceNodeDisplayName != "___probe___-from-file" {
		t.Fatalf("display name = %q, want the file's", settings.InferenceNodeDisplayName)
	}
}

func TestTheConfigurationFileSuppliesTheInstalledDataDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inference-node.env")
	if err := os.WriteFile(path, []byte("INFERENCE_NODE_DATA_DIRECTORY=/var/lib/onprem-ai/inference-node\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	getenv, _, err := withConfigurationFile(path, emptyEnv)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := Load(getenv)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := settings.InferenceNodeDatabasePath, "/var/lib/onprem-ai/inference-node/inference-node.sqlite"; got != want {
		t.Fatalf("database = %q, want %q", got, want)
	}
}

func TestAnUnreadableConfigurationFileIsRefusedWithThePathAndTheNextStep(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a 0000 file, so the refusal cannot be provoked")
	}
	path := filepath.Join(t.TempDir(), "inference-node.env")
	if err := os.WriteFile(path, []byte("INFERENCE_NODE_DATA_DIRECTORY=/data\n"), 0o000); err != nil {
		t.Fatal(err)
	}
	_, _, err := withConfigurationFile(path, emptyEnv)
	if err == nil {
		t.Fatal("withConfigurationFile() error = nil, want a refusal: a silent skip would act on another node's state")
	}
	if !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "sudo") {
		t.Fatalf("error = %q, want the path and the sudo next step", err)
	}
}

func TestTheSystemServiceCacheDirectoryAndMachineIdentityFileAreTheInstalledLayout(t *testing.T) {
	for goos, want := range map[string]string{
		"linux":   "/var/cache/onprem-ai/inference-node",
		"darwin":  "/Library/Caches/onprem.ai/inference-node",
		"windows": "",
	} {
		if got := SystemServiceCacheDirectory(goos); got != want {
			t.Fatalf("SystemServiceCacheDirectory(%q) = %q, want %q", goos, got, want)
		}
	}
	if got := SystemMachineIdentityFilePath("linux"); got != "/run/onprem-ai/machine-identity.json" {
		t.Fatalf("SystemMachineIdentityFilePath(linux) = %q", got)
	}
	if got := SystemMachineIdentityFilePath("darwin"); got != "" {
		t.Fatalf("SystemMachineIdentityFilePath(darwin) = %q, want none", got)
	}
}

func TestTheCacheDirectoryIsConfiguredAndMustBeAbsolute(t *testing.T) {
	settings, err := Load(func(name string) string {
		return map[string]string{"INFERENCE_NODE_CACHE_DIRECTORY": "/srv/cache/", "MACHINE_IDENTITY_FILE": "/run/x/identity.json"}[name]
	})
	if err != nil || settings.InferenceNodeCacheDirectory != "/srv/cache" || settings.MachineIdentityFilePath != "/run/x/identity.json" {
		t.Fatalf("settings = %q, %q (%v)", settings.InferenceNodeCacheDirectory, settings.MachineIdentityFilePath, err)
	}
	_, err = Load(func(name string) string {
		if name == "INFERENCE_NODE_CACHE_DIRECTORY" {
			return "cache"
		}
		return ""
	})
	if err == nil || !strings.Contains(err.Error(), "INFERENCE_NODE_CACHE_DIRECTORY") {
		t.Fatalf("a relative cache directory = %v, want the refusal naming the setting", err)
	}
}

func TestResolveConfigurationFilePrefersTheNewFileAndFallsBackToTheOlderOne(t *testing.T) {
	directory := t.TempDir()
	current := directory + "/inference-node/config.env"
	older := directory + "/inference-node.env"
	if resolved, usedLegacy, err := ResolveConfigurationFile(current, older); err != nil || resolved != current || usedLegacy {
		t.Fatalf("with neither file: %q, %v, %v; want the new path", resolved, usedLegacy, err)
	}
	if err := os.WriteFile(older, []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if resolved, usedLegacy, err := ResolveConfigurationFile(current, older); err != nil || resolved != older || !usedLegacy {
		t.Fatalf("with only the older file: %q, %v, %v; want the older path", resolved, usedLegacy, err)
	}
	if resolved, usedLegacy, err := ResolveConfigurationFile(current, ""); err != nil || resolved != current || usedLegacy {
		t.Fatalf("with no older place: %q, %v, %v; want the new path", resolved, usedLegacy, err)
	}
	if err := os.MkdirAll(directory+"/inference-node", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(current, []byte("A=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if resolved, usedLegacy, err := ResolveConfigurationFile(current, older); err != nil || resolved != current || usedLegacy {
		t.Fatalf("with both: %q, %v, %v; want the new path", resolved, usedLegacy, err)
	}
}

func TestTheFallbackWarningNamesTheNewPath(t *testing.T) {
	warning := legacyFallbackWarning(LinuxConfigFile, LegacyLinuxConfigFile)
	if !strings.Contains(warning, "/etc/onprem-ai/inference-node/config.env") || !strings.Contains(warning, "/etc/onprem-ai/inference-node.env") {
		t.Fatalf("warning = %q", warning)
	}
}
