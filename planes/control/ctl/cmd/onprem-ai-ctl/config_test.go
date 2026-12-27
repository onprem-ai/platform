package main

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// configuredMachine is an installed control plane whose config file was edited
// since: the admin port waits.
func configuredMachine(t *testing.T) (controlPlaneEnvironmentValues, *engine.Fake, string) {
	t.Helper()
	environment, docker, root := machineCommandEnvironment(t, distributionServing(t, "4.5.0"))
	environment.getenv = settingsInEnvironment(map[string]string{"HTTPS_PROXY": "http://___probe___user:___probe___password@10.0.0.9:3128"})
	var stdout, stderr bytes.Buffer
	if code := run([]string{"install", "--api-address", "ai.example.test"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("install: %s", stderr.String())
	}
	file, err := os.ReadFile(configFileOf(root))
	if err != nil {
		t.Fatal(err)
	}
	writeConfigFile(t, root, string(file)+"CONTROL_PLANE_PORT=9443\n")
	docker.Reset()
	return environment, docker, root
}

func writeConfigFile(t *testing.T, root, content string) {
	t.Helper()
	if err := os.WriteFile(configFileOf(root), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestConfigCheckAndShowPrintTheEditThatWaitsAndChangeNothing(t *testing.T) {
	environment, docker, root := configuredMachine(t)
	generated := root + "/var/lib/onprem-ai/control-plane/config.generated.env"
	before, _ := os.ReadFile(generated)
	for command, wants := range map[string][]string{
		"check": {"has no mistake", "sudo onprem-ai-ctl config apply would change:", "ADMIN_HTTPS_PORT  3443  9443", "CONTROL_PLANE_PORT is named ADMIN_HTTPS_PORT now", "Nothing was changed."},
		"show":  {"API_ADDRESS", "ai.example.test", "config file", "API_HTTPS_PORT", "443", "default", "not applied yet", "ADMIN_HTTPS_PORT  3443  9443"},
	} {
		var stdout, stderr bytes.Buffer
		if code := run([]string{"config", command}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
			t.Fatalf("config %s: exit %d: %s", command, code, stderr.String())
		}
		for _, want := range wants {
			if !strings.Contains(stdout.String(), want) {
				t.Errorf("config %s lacks %q:\n%s", command, want, stdout.String())
			}
		}
		if strings.Contains(stdout.String(), "___probe___password") {
			t.Errorf("config %s shows the proxy password:\n%s", command, stdout.String())
		}
	}
	if after, _ := os.ReadFile(generated); string(after) != string(before) || len(docker.Calls) != 0 {
		t.Errorf("the commands changed the machine: %v", docker.Calls)
	}

	var stdout, stderr bytes.Buffer
	if code := run([]string{"config", "show", "--json"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	var report controlplane.SettingsReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("%v:\n%s", err, stdout.String())
	}
	if !slices.Equal(report.NotAppliedNames(), []string{"ADMIN_HTTPS_PORT"}) || strings.Contains(stdout.String(), "___probe___password") {
		t.Errorf("the JSON report:\n%s", stdout.String())
	}
}

func TestConfigApplyAppliesTheEditAndStatusSaysSo(t *testing.T) {
	environment, _, _ := configuredMachine(t)
	var stdout, stderr bytes.Buffer
	_ = run([]string{"status"}, environment, strings.NewReader(""), &stdout, &stderr)
	if !strings.Contains(stdout.String(), "Config file:  edits not applied yet: ADMIN_HTTPS_PORT; run sudo onprem-ai-ctl config apply") {
		t.Errorf("status does not show the edit that waits:\n%s", stdout.String())
	}
	stdout.Reset()
	if code := run([]string{"config", "apply"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	for _, want := range []string{"CONTROL_PLANE_PORT is named ADMIN_HTTPS_PORT now", "The settings are applied"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("config apply lacks %q:\n%s", want, stdout.String())
		}
	}
	stdout.Reset()
	_ = run([]string{"status"}, environment, strings.NewReader(""), &stdout, &stderr)
	if !strings.Contains(stdout.String(), "Config file:  applied, /etc/onprem-ai/control-plane/config.env") {
		t.Errorf("status does not show that the file is applied:\n%s", stdout.String())
	}
}

func TestConfigCheckOfAFileWithAMistakeNamesTheLine(t *testing.T) {
	environment, docker, root := configuredMachine(t)
	writeConfigFile(t, root, "ADMIN_HTTPS_PORT=9443\nCONTROL_PLANE_PORT=9444\n")
	for _, arguments := range [][]string{{"config", "check"}, {"config", "check", "--json"}, {"config", "apply"}, {"restart"}} {
		var stdout, stderr bytes.Buffer
		if code := run(arguments, environment, strings.NewReader(""), &stdout, &stderr); code != 1 {
			t.Fatalf("%v: exit %d, want 1", arguments, code)
		}
		if !strings.Contains(stderr.String(), "line 1 sets ADMIN_HTTPS_PORT and line 2 sets CONTROL_PLANE_PORT to another value") || !strings.Contains(stderr.String(), "Nothing was changed") {
			t.Errorf("%v does not name the two lines:\n%s", arguments, stderr.String())
		}
	}
	if docker.Ran("stop") || slices.Contains(docker.Calls, "start") {
		t.Errorf("a refused file stopped or started the control plane: %v", docker.Calls)
	}
}

func TestApplyAndItsDryRunNameTheirReplacement(t *testing.T) {
	environment, docker, _ := machineCommandEnvironment(t, distributionServing(t, "4.5.0"))
	for want, arguments := range map[string][]string{
		"onprem-ai-ctl apply is now onprem-ai-ctl config apply": {"apply", "--dry-run"},
		"use onprem-ai-ctl config check":                        {"config", "apply", "--dry-run"},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(arguments, environment, strings.NewReader(""), &stdout, &stderr); code != 2 || len(docker.Calls) != 0 {
			t.Fatalf("%v: exit %d, docker ran %v", arguments, code, docker.Calls)
		}
		if !strings.Contains(stderr.String(), want) || !strings.Contains(stderr.String(), "Nothing was changed") {
			t.Errorf("%v lacks %q:\n%s", arguments, want, stderr.String())
		}
	}
}
