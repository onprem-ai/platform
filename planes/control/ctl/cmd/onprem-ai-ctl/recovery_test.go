package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// recordingCompose is a Stack whose ExecAttached records the command and
// answers as told; the other operations are the fake's.
type recordingCompose struct {
	engine.Fake
	service  string
	command  []string
	answer   string
	exitCode int
	startErr error
}

func (compose *recordingCompose) ExecAttached(_ context.Context, service string, command []string, _ io.Reader, stdout, _ io.Writer) (int, error) {
	compose.service, compose.command = service, command
	if compose.startErr != nil {
		return 1, compose.startErr
	}
	_, _ = fmt.Fprint(stdout, compose.answer)
	return compose.exitCode, nil
}

func recoveryEnvironment(t *testing.T, installed bool) (controlPlaneEnvironmentValues, *recordingCompose, string) {
	t.Helper()
	environment := testControlPlaneEnvironment(t, httptest.NewServer(http.NotFoundHandler()))
	directory := filepath.Join(t.TempDir(), "control-plane")
	if installed {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "compose.yaml"), []byte("services: {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	compose := &recordingCompose{}
	environment.machine.layout.Directory = directory
	environment.machine.stack = compose
	return environment, compose, directory
}

func TestRecoveryRunsTheControlPlanesOwnCommandInTheInstalledStack(t *testing.T) {
	environment, compose, _ := recoveryEnvironment(t, true)
	compose.answer = "Open this link in a browser. It works one time, for 15 minutes:\n\nhttps://10.0.4.10:3443/recovery#token=___probe___\n"
	var stdout, stderr bytes.Buffer

	code := run([]string{"recovery", "sign-in-link", "--username", "___probe___-admin", "--admin-address", "10.0.4.10"},
		environment, strings.NewReader(""), &stdout, &stderr)

	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	want := []string{"python", "-m", "control_plane.recovery",
		"sign-in-link", "--username", "___probe___-admin", "--admin-address", "10.0.4.10"}
	if compose.service != "backend" || strings.Join(compose.command, " ") != strings.Join(want, " ") {
		t.Fatalf("the backend ran %s %v, want backend %v", compose.service, compose.command, want)
	}
	if stdout.String() != compose.answer {
		t.Fatalf("the control plane's answer is passed through unchanged, got %q", stdout.String())
	}
}

func TestRecoveryPassesTheControlPlanesRefusalAndExitCodeThrough(t *testing.T) {
	environment, compose, _ := recoveryEnvironment(t, true)
	compose.exitCode = 1
	var stdout, stderr bytes.Buffer

	if code := run([]string{"api-key", "create", "--bypass-sign-in", "--username", "nobody", "--name", "x"}, environment, strings.NewReader(""), &stdout, &stderr); code != 1 {
		t.Fatalf("the control plane's exit code is this command's, got %d", code)
	}
}

func TestRecoveryOnAMachineWithoutTheControlPlaneSaysSoAndRunsNothing(t *testing.T) {
	environment, compose, directory := recoveryEnvironment(t, false)
	var stdout, stderr bytes.Buffer

	code := run([]string{"recovery", "show-sign-in"}, environment, strings.NewReader(""), &stdout, &stderr)

	if code != 1 || compose.command != nil {
		t.Fatalf("exit %d, docker ran %v; want 1 and nothing run", code, compose.command)
	}
	if !strings.Contains(stderr.String(), "no control plane is installed on this machine") || !strings.Contains(stderr.String(), directory) {
		t.Fatalf("the refusal names the machine and where it looked:\n%s", stderr.String())
	}
}

func TestRecoveryWithoutDockerSaysWhereToRunIt(t *testing.T) {
	environment, compose, _ := recoveryEnvironment(t, true)
	compose.startErr = errors.New(`exec: "docker": executable file not found in $PATH`)
	var stdout, stderr bytes.Buffer

	if code := run([]string{"recovery", "show-sign-in"}, environment, strings.NewReader(""), &stdout, &stderr); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "executable file not found") || !strings.Contains(stderr.String(), "as root on the control plane's machine") {
		t.Fatalf("the error keeps docker's reason and names the next step:\n%s", stderr.String())
	}
}

func TestRecoveryRefusesAnUnknownCommandWithoutRunningDocker(t *testing.T) {
	environment, compose, _ := recoveryEnvironment(t, true)
	var stdout, stderr bytes.Buffer

	if code := run([]string{"recovery", "drop-database"}, environment, strings.NewReader(""), &stdout, &stderr); code != 2 {
		t.Fatalf("exit %d, want the usage error 2", code)
	}
	if compose.command != nil {
		t.Fatalf("docker ran for an unknown command: %v", compose.command)
	}
}

func TestAPIKeyCreateRunsTheControlPlanesOwnCommandWithTheSameWords(t *testing.T) {
	environment, compose, _ := recoveryEnvironment(t, true)
	compose.answer = "onprem-cp-___probe___\n"
	var stdout, stderr bytes.Buffer

	code := run([]string{"api-key", "create", "--bypass-sign-in", "--create-administrator", "___probe___-ci", "--name", "ci", "--never-expires"},
		environment, strings.NewReader(""), &stdout, &stderr)

	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	want := []string{"python", "-m", "control_plane.recovery",
		"api-key", "create", "--bypass-sign-in", "--create-administrator", "___probe___-ci", "--name", "ci", "--never-expires"}
	if compose.service != "backend" || strings.Join(compose.command, " ") != strings.Join(want, " ") {
		t.Fatalf("the backend ran %s %v, want backend %v", compose.service, compose.command, want)
	}
	if stdout.String() != compose.answer {
		t.Fatalf("the key is passed through alone, got %q", stdout.String())
	}
}

func TestAPIKeyRevokeRunsTheControlPlanesOwnCommandWithTheSameWords(t *testing.T) {
	environment, compose, _ := recoveryEnvironment(t, true)
	var stdout, stderr bytes.Buffer

	code := run([]string{"api-key", "revoke", "--username", "___probe___-ci", "--name", "ci"},
		environment, strings.NewReader(""), &stdout, &stderr)

	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	want := []string{"python", "-m", "control_plane.recovery",
		"api-key", "revoke", "--username", "___probe___-ci", "--name", "ci"}
	if compose.service != "backend" || strings.Join(compose.command, " ") != strings.Join(want, " ") {
		t.Fatalf("the backend ran %s %v, want backend %v", compose.service, compose.command, want)
	}
}

func TestAPIKeyCreateWithoutBypassSignInIsRefusedWithoutRunningDocker(t *testing.T) {
	environment, compose, _ := recoveryEnvironment(t, true)
	var stdout, stderr bytes.Buffer

	code := run([]string{"api-key", "create", "--username", "___probe___-admin", "--name", "x"}, environment, strings.NewReader(""), &stdout, &stderr)

	if code != 2 || compose.command != nil {
		t.Fatalf("exit %d, docker ran %v; want the usage error 2 and nothing run", code, compose.command)
	}
	if !strings.Contains(stderr.String(), "needs --bypass-sign-in") || !strings.Contains(stderr.String(), "Settings → MCP access") {
		t.Fatalf("the refusal says why and where a key is made while signed in:\n%s", stderr.String())
	}
}

// TestRemovedRecoveryNamesAreRefusedWithTheirReplacement is rule 3 of
// docs/architecture/installation.md: no aliases, a script breaks once with the fix in
// its output, and nothing runs.
func TestRemovedRecoveryNamesAreRefusedWithTheirReplacement(t *testing.T) {
	for _, scenario := range []struct {
		args []string
		want string
	}{
		{[]string{"recovery", "status"}, "onprem-ai-ctl recovery show-sign-in"},
		{[]string{"recovery", "api-key", "--username", "x", "--name", "y"}, "onprem-ai-ctl api-key create --bypass-sign-in"},
		{[]string{"recovery", "sign-in-link", "--username", "x", "--base-url", "https://10.0.4.10:3443"}, "--admin-address HOST"},
		{[]string{"recovery", "sign-in-link", "--username", "x", "--control-plane-admin-address", "10.0.4.10:3443"}, "--admin-address HOST"},
	} {
		t.Run(strings.Join(scenario.args, " "), func(t *testing.T) {
			environment, compose, _ := recoveryEnvironment(t, true)
			var stdout, stderr bytes.Buffer

			code := run(scenario.args, environment, strings.NewReader(""), &stdout, &stderr)

			if code != 2 || compose.command != nil {
				t.Fatalf("exit %d, docker ran %v; want the usage error 2 and nothing run", code, compose.command)
			}
			if !strings.Contains(stderr.String(), scenario.want) || !strings.Contains(stderr.String(), "Nothing was changed") {
				t.Fatalf("the refusal names %q:\n%s", scenario.want, stderr.String())
			}
		})
	}
}
