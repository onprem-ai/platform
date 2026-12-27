package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
)

// runningWith makes the fixture's service a running process that started with
// these variables, and gives the node this config file.
func (f *membershipFixture) runningWith(t *testing.T, variables, configFile string) {
	t.Helper()
	environ := filepath.Join(f.root, "proc", "4711", "environ")
	if err := os.MkdirAll(filepath.Dir(environ), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(environ, []byte(strings.ReplaceAll(variables, "\n", "\x00")), 0o600); err != nil {
		t.Fatal(err)
	}
	f.runner.mainPID = "4711"
	if err := os.WriteFile(filepath.Join(f.root, f.layout.EnvFile), []byte(configFile), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *membershipFixture) config(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	f.stdout.Reset()
	f.stderr.Reset()
	code = runConfigCommandWith(args, f.seams())
	return code, f.stdout.String(), f.stderr.String()
}

func TestConfigApplyRestartsTheServiceWithTheEdit(t *testing.T) {
	fixture := newMembershipFixture(t)
	fixture.runningWith(t, "BOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.5\n", "BOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.6\n")
	code, stdout, stderr := fixture.config(t, "apply")
	if code != 0 || !fixture.runner.has("systemctl restart "+fixture.layout.ServiceLabel) {
		t.Fatalf("exit %d, calls %v\n%s%s", code, fixture.runner.calls, stdout, stderr)
	}
	for _, want := range []string{"10.0.0.5:443", "10.0.0.6:443", "BOOTSTRAP_CONTROL_PLANE_ADDRESSES is named CONTROL_PLANE_ADDRESSES now",
		"The settings are applied"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the output lacks %q:\n%s", want, stdout)
		}
	}
}

func TestConfigApplyWithoutAnEditRestartsNothing(t *testing.T) {
	fixture := newMembershipFixture(t)
	fixture.runningWith(t, "CONTROL_PLANE_ADDRESSES=10.0.0.5\n", "CONTROL_PLANE_ADDRESSES=10.0.0.5:443\n")
	code, stdout, stderr := fixture.config(t, "apply")
	if code != 0 || fixture.runner.has("systemctl restart") || !strings.Contains(stdout, "Nothing was restarted") {
		t.Fatalf("exit %d, calls %v\n%s%s", code, fixture.runner.calls, stdout, stderr)
	}
}

func TestConfigApplyRefusesAMistakeAndChangesNothing(t *testing.T) {
	fixture := newMembershipFixture(t)
	fixture.runningWith(t, "CONTROL_PLANE_ADDRESSES=10.0.0.5\n", "# edited\nCONTROL_PLANE_ADDRESSES=https://10.0.0.6\n")
	code, _, stderr := fixture.config(t, "apply")
	if code != 1 || fixture.runner.has("systemctl restart") {
		t.Fatalf("exit %d, calls %v", code, fixture.runner.calls)
	}
	for _, want := range []string{"Nothing was changed", fixture.layout.EnvFile, "line 2: CONTROL_PLANE_ADDRESSES", "Fix:", "sudo onprem-ai-node config apply"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("the refusal lacks %q:\n%s", want, stderr)
		}
	}
}

// TestConfigApplyRestartsAServiceThatKeepsFailing: the service that could not
// start with the mistake has no process; the corrected file is applied.
func TestConfigApplyRestartsAServiceThatKeepsFailing(t *testing.T) {
	fixture := newMembershipFixture(t)
	fixture.runningWith(t, "", "CONTROL_PLANE_ADDRESSES=10.0.0.6\n")
	fixture.runner.mainPID = "0"
	if code, stdout, stderr := fixture.config(t, "apply"); code != 0 || !fixture.runner.has("systemctl restart "+fixture.layout.ServiceLabel) {
		t.Fatalf("exit %d, calls %v\n%s%s", code, fixture.runner.calls, stdout, stderr)
	}
}

func TestConfigApplyLeavesAStoppedNodeStopped(t *testing.T) {
	fixture := newMembershipFixture(t)
	fixture.runningWith(t, "", "CONTROL_PLANE_ADDRESSES=10.0.0.6\n")
	fixture.runner.mainPID, fixture.runner.serviceDisabled = "0", true
	code, _, stderr := fixture.config(t, "apply")
	if code != 1 || fixture.runner.has("systemctl restart") || !strings.Contains(stderr, "sudo onprem-ai-node start") {
		t.Fatalf("exit %d, calls %v\n%s", code, fixture.runner.calls, stderr)
	}
}

func TestConfigCheckShowsWhatWouldChangeAndChangesNothing(t *testing.T) {
	fixture := newMembershipFixture(t)
	fixture.runningWith(t, "CONTROL_PLANE_ADDRESSES=10.0.0.5\n",
		"CONTROL_PLANE_ADDRESSES=10.0.0.5\nHTTPS_PROXY=http://proxyuser:___probe___secret@10.0.0.9:3128\n")
	code, stdout, stderr := fixture.config(t, "check")
	if code != 0 || fixture.runner.has("systemctl restart") {
		t.Fatalf("exit %d, calls %v\n%s", code, fixture.runner.calls, stderr)
	}
	for _, want := range []string{"has no mistake", "HTTPS_PROXY", "(not set)", "10.0.0.9:3128", "Nothing was changed"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the output lacks %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "secret") {
		t.Errorf("the output shows the proxy's password:\n%s", stdout)
	}
	fixture.runningWith(t, "CONTROL_PLANE_ADDRESSES=10.0.0.5\n", "CONTROL_PLANE_ADDRESSES=\"\nTELEMETRY_INTERVAL_SECONDS=often\n")
	if code, _, stderr = fixture.config(t, "check", "--json"); code != 1 || !strings.Contains(stderr, "cannot be applied") {
		t.Fatalf("a mistake: exit %d\n%s", code, stderr)
	}
}

func TestConfigShowSaysWhereEachSettingComesFrom(t *testing.T) {
	fixture := newMembershipFixture(t)
	fixture.runningWith(t, "CONTROL_PLANE_ADDRESSES=10.0.0.5\n", "CONTROL_PLANE_ADDRESSES=10.0.0.5\nINFERENCE_NODE_DISPLAY_NAME=node-b\n")
	code, stdout, stderr := fixture.config(t, "show")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	for _, want := range []string{"SOFTWARE_RELEASE_URL", "https://get.onprem.ai", "default", "config file",
		"Edits of the config file that are not applied yet", "node-b"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the output lacks %q:\n%s", want, stdout)
		}
	}
	code, stdout, stderr = fixture.config(t, "show", "--json")
	var report config.SettingsReport
	if err := json.Unmarshal([]byte(stdout), &report); code != 0 || err != nil {
		t.Fatalf("exit %d, %v\n%s%s", code, err, stdout, stderr)
	}
	if !report.InferenceNodeRunning || len(report.NotApplied()) != 1 || report.NotApplied()[0].Name != "INFERENCE_NODE_DISPLAY_NAME" {
		t.Fatalf("report = %+v", report)
	}
}

func TestConfigUsage(t *testing.T) {
	fixture := newMembershipFixture(t)
	for _, test := range []struct {
		args []string
		code int
		want string
	}{
		{nil, 2, "config apply | check | show"},
		{[]string{"--help"}, 0, "config apply | check | show"},
		{[]string{"apply", "--help"}, 0, "Exit status"},
		{[]string{"apply", "--dry-run"}, 2, "use onprem-ai-node config check"},
		{[]string{"edit"}, 2, `Unknown command "config edit"`},
		{[]string{"show", "extra"}, 2, "Usage: onprem-ai-node config show"},
	} {
		code, stdout, stderr := fixture.config(t, test.args...)
		if code != test.code || !strings.Contains(stdout+stderr, test.want) {
			t.Errorf("config %v: exit %d, want %d with %q\n%s%s", test.args, code, test.code, test.want, stdout, stderr)
		}
	}
	if len(fixture.runner.calls) != 0 {
		t.Errorf("a usage answer ran commands: %v", fixture.runner.calls)
	}
}

func TestConfigNeedsRoot(t *testing.T) {
	fixture := newMembershipFixture(t)
	for _, command := range []string{"apply", "check", "show"} {
		seams := fixture.seams()
		seams.isRoot = func() bool { return false }
		fixture.stderr.Reset()
		if code := runConfigCommandWith([]string{command}, seams); code != 1 || !strings.Contains(fixture.stderr.String(), "sudo onprem-ai-node config "+command) {
			t.Errorf("config %s: exit %d\n%s", command, code, fixture.stderr.String())
		}
	}
}

// TestStartRefusesAMistakeInTheConfigFile: the service could not run with it,
// so nothing is started and the line is named.
func TestStartRefusesAMistakeInTheConfigFile(t *testing.T) {
	fixture := newMembershipFixture(t)
	fixture.runningWith(t, "", "CONTROL_PLANE_ADDRESSES=10.0.0.5\nTELEMETRY_INTERVAL_SECONDS=often\n")
	fixture.runner.mainPID = "0"
	if code := fixture.runCommand(t, startCommand); code != 1 || fixture.runner.has("systemctl enable") {
		t.Fatalf("exit %d, calls %v", code, fixture.runner.calls)
	}
	for _, want := range []string{"Nothing was started", "line 2: TELEMETRY_INTERVAL_SECONDS", "sudo onprem-ai-node start"} {
		if !strings.Contains(fixture.stderr.String(), want) {
			t.Errorf("the refusal lacks %q:\n%s", want, fixture.stderr.String())
		}
	}
}
