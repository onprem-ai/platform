package installer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// earlierAdmissionControl lays down what a 4.x install left of
// the container admission control under its earlier name: the unit, the program,
// the socket and the configuration line, beside an operator's own lines.
func earlierAdmissionControl(t *testing.T, root string, layout Layout) (unitFile, program, socket, envFile string) {
	t.Helper()
	unitFile = filepath.Join(root, filepath.Dir(layout.ServiceFile), "onprem-ai-docker-admission-control.service")
	program = filepath.Join(root, layout.RootProgram("docker-admission-control"))
	socket = filepath.Join(root, layout.RuntimeDirectory, "docker-admission-control.sock")
	envFile = filepath.Join(root, layout.EnvFile)
	for path, content := range map[string]string{
		unitFile: "[Unit]\nDescription=onprem.ai docker admission control\n",
		program:  "#!/bin/sh\n",
		socket:   "",
		envFile: "# the operator's comment\nBOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.1\n" +
			"DOCKER_ADMISSION_CONTROL_SOCKET_PATH=/run/onprem-ai/docker-admission-control.sock\nHTTPS_PROXY=http://proxy.invalid:3128\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return unitFile, program, socket, envFile
}

// TestTheEarlierAdmissionControlServiceIsStoppedAndRemoved: an install over a
// 4.x node stops the earlier service, so only
// one program holds the machine's Docker socket, removes its unit, program and
// socket, and turns its configuration line into the new one in its place,
// leaving every operator line exactly as it was.
func TestTheEarlierAdmissionControlServiceIsStoppedAndRemoved(t *testing.T) {
	runner := newFakeRunner()
	install, layout, root := newTestInstaller(t, "linux", runner)
	unitFile, program, socket, envFile := earlierAdmissionControl(t, root, layout)

	if err := install.RemoveRetiredAdmissionControl(context.Background()); err != nil {
		t.Fatal(err)
	}

	calls := runner.callsMatching("systemctl")
	if len(calls) != 2 || calls[0] != "systemctl disable --now onprem-ai-docker-admission-control.service" || calls[1] != "systemctl daemon-reload" {
		t.Fatalf("the service manager calls = %v, want the earlier service disabled and stopped, then the definitions read again", calls)
	}
	for _, path := range []string{unitFile, program, socket} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("%s is still on the machine after the earlier service was removed (%v)", path, err)
		}
	}
	content, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	want := "# the operator's comment\nBOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.1\n" +
		"CONTAINER_ADMISSION_CONTROL_SOCKET_PATH=/run/onprem-ai/container-admission-control.sock\nHTTPS_PROXY=http://proxy.invalid:3128\n"
	if string(content) != want {
		t.Fatalf("the configuration file =\n%s\nwant the earlier line replaced in place and every other line kept:\n%s", content, want)
	}
}

// TestAnInstallThatAlreadyWroteTheNewSettingOnlyLosesTheEarlierOne: an install
// adds the new line before it removes the earlier service, and the file must
// not end up with the setting twice.
func TestAnInstallThatAlreadyWroteTheNewSettingOnlyLosesTheEarlierOne(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	_, _, _, envFile := earlierAdmissionControl(t, root, layout)
	if _, err := install.WriteConfiguration(nil, "", ForwardProxy{}); err != nil {
		t.Fatal(err)
	}
	if err := install.RemoveRetiredAdmissionControl(context.Background()); err != nil {
		t.Fatal(err)
	}
	content, _ := os.ReadFile(envFile)
	text := string(content)
	if strings.Contains(text, "DOCKER_ADMISSION_CONTROL_SOCKET_PATH") {
		t.Fatalf("the earlier setting is still in the file:\n%s", text)
	}
	if strings.Count(text, "CONTAINER_ADMISSION_CONTROL_SOCKET_PATH=") != 1 {
		t.Fatalf("the file must set the container admission control's socket exactly once:\n%s", text)
	}
}

// TestAMachineWithoutTheEarlierServiceIsLeftAsItIs: a node installed by this
// release, or one already cleaned, gets no service manager call and no write,
// which is what lets an interrupted install run again.
func TestAMachineWithoutTheEarlierServiceIsLeftAsItIs(t *testing.T) {
	runner := newFakeRunner()
	install, layout, root := newTestInstaller(t, "linux", runner)
	if _, err := install.WriteConfiguration([]string{"10.0.0.1"}, "", ForwardProxy{}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(root, layout.EnvFile))
	for range 2 {
		if err := install.RemoveRetiredAdmissionControl(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if calls := runner.callsMatching("systemctl"); len(calls) != 0 {
		t.Fatalf("a machine without the earlier service got service manager calls: %v", calls)
	}
	after, _ := os.ReadFile(filepath.Join(root, layout.EnvFile))
	if string(after) != string(before) {
		t.Fatalf("the configuration file changed on a machine that had nothing to remove:\n%s", after)
	}
}

// TestTheEarlierServiceThatCannotBeStoppedStopsTheStepWithTheReason: a
// service manager that refuses leaves every file in place and answers with
// its own words, so the operator reads why and the command can run again.
func TestTheEarlierServiceThatCannotBeStoppedStopsTheStepWithTheReason(t *testing.T) {
	runner := newFakeRunner()
	runner.systemctlRefuses = true
	install, layout, root := newTestInstaller(t, "linux", runner)
	unitFile, program, _, _ := earlierAdmissionControl(t, root, layout)
	err := install.RemoveRetiredAdmissionControl(context.Background())
	if err == nil || !strings.Contains(err.Error(), "systemctl disable --now onprem-ai-docker-admission-control.service") {
		t.Fatalf("error = %v, want the refused systemctl step named", err)
	}
	for _, path := range []string{unitFile, program} {
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("%s was removed although its service could not be stopped: %v", path, statErr)
		}
	}
}

// TestNoOtherSystemHasAnEarlierService: macOS never ran the docker admission
// control, so the step does nothing there.
func TestNoOtherSystemHasAnEarlierService(t *testing.T) {
	runner := newFakeRunner()
	install, _, _ := newTestInstaller(t, "darwin", runner)
	if err := install.RemoveRetiredAdmissionControl(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("calls on macOS = %v, want none", runner.calls)
	}
}
