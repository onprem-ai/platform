package controlplane

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// installedOperator is a machine with an installed control plane, and the
// commands an operator runs on it.
func installedOperator(t *testing.T) (Operator, *testMachine, *engine.Fake) {
	t.Helper()
	installer, machine, docker, distribution := newTestInstaller(t)
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: distribution.publish(t, "4.5.0")}); err != nil {
		t.Fatal(err)
	}
	machine.withConfigFile(t, installer.Layout, "ADMIN_HTTPS_PORT=9443\n")
	operator := Operator{Layout: installer.Layout, Machine: machine.Machine, Stack: docker}
	if _, err := operator.Apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	docker.Calls = nil
	return operator, machine, docker
}

// failStarts makes the first starts of the stack fail.
func failStarts(docker *engine.Fake, failures int) *int {
	starts := 0
	docker.Fail = func(operation string) error {
		if operation == "start" {
			if starts++; starts <= failures {
				return errors.New("___probe___ the edge did not become healthy")
			}
		}
		return nil
	}
	return &starts
}

// TestAnEditBetweenStopAndStartIsApplied: every start applies the config file.
func TestAnEditBetweenStopAndStartIsApplied(t *testing.T) {
	operator, machine, _ := installedOperator(t)
	if err := operator.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	machine.withConfigFile(t, operator.Layout, "ADMIN_HTTPS_PORT=9444\nLOGIN_METHODS=oidc\n")
	if err := operator.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if compose := machine.read(t, operator.Layout.EnvironmentFile()); !strings.Contains(compose, "\nADMIN_HTTPS_PORT=9444\n") {
		t.Errorf("the start did not apply the port:\n%s", compose)
	}
	if services := machine.read(t, operator.Layout.SettingsFile()); !strings.Contains(services, "\nLOGIN_METHODS=oidc\n") {
		t.Errorf("the start did not apply the sign-in setting:\n%s", services)
	}
	if status, err := operator.ReadStatus(context.Background()); err != nil || len(status.ConfigFile.EditsNotApplied) != 0 || len(status.ConfigFile.Mistakes) != 0 {
		t.Errorf("status %+v %v", status.ConfigFile, err)
	}
}

// TestAStartWithAMistakeInTheConfigFileRunsWithTheSettingsBefore: the control
// plane runs, the command names the line, and status shows it.
func TestAStartWithAMistakeInTheConfigFileRunsWithTheSettingsBefore(t *testing.T) {
	operator, machine, docker := installedOperator(t)
	machine.withConfigFile(t, operator.Layout, "ADMIN_HTTPS_PORT=9444\nAPI_ADDRESS=https://ai.example.test\n")

	err := operator.Start(context.Background())

	var failure *Failure
	if !errors.As(err, &failure) || failure.Code != "config-file-invalid" || !failure.IsExpected {
		t.Fatalf("want the message that names the mistake, got %v", err)
	}
	for _, want := range []string{"The control plane runs with the settings it had before", "line 2: API_ADDRESS=https://ai.example.test holds a protocol", "sudo onprem-ai-ctl config apply"} {
		if !strings.Contains(failure.Message, want) {
			t.Errorf("the message lacks %q:\n%s", want, failure.Message)
		}
	}
	if !slices.Contains(docker.Calls, "start") {
		t.Errorf("the control plane was not started: %v", docker.Calls)
	}
	if compose := machine.read(t, operator.Layout.EnvironmentFile()); !strings.Contains(compose, "\nADMIN_HTTPS_PORT=9443\n") {
		t.Errorf("the start did not keep the settings before:\n%s", compose)
	}
	status, err := operator.ReadStatus(context.Background())
	if err != nil || len(status.ConfigFile.Mistakes) != 1 || !strings.Contains(status.ConfigFile.Mistakes[0], "line 2") {
		t.Errorf("status %+v %v", status.ConfigFile, err)
	}
}

// TestAStartThatFailsWithChangedSettingsRunsWithTheOnesBefore covers settings
// that are written well and do not work.
func TestAStartThatFailsWithChangedSettingsRunsWithTheOnesBefore(t *testing.T) {
	operator, machine, docker := installedOperator(t)
	before := machine.read(t, operator.Layout.EnvironmentFile())
	machine.withConfigFile(t, operator.Layout, "ADMIN_HTTPS_PORT=9444\n")
	starts := failStarts(docker, 1)

	err := operator.Start(context.Background())

	if err == nil || !strings.Contains(err.Error(), "It runs with the settings it had before") || !strings.Contains(err.Error(), "___probe___ the edge did not become healthy") {
		t.Fatalf("want the failure with its reason, got %v", err)
	}
	if *starts != 2 || machine.read(t, operator.Layout.EnvironmentFile()) != before {
		t.Errorf("%d starts; the settings before must be in effect again:\n%s", *starts, machine.read(t, operator.Layout.EnvironmentFile()))
	}
	if status, err := operator.ReadStatus(context.Background()); err != nil || !slices.Equal(status.ConfigFile.EditsNotApplied, []string{"ADMIN_HTTPS_PORT"}) {
		t.Errorf("status %+v %v", status.ConfigFile, err)
	}
}

// TestAStartThatFailsWithoutAChangeIsNotRepeated: nothing was changed, so
// there is nothing to put back.
func TestAStartThatFailsWithoutAChangeIsNotRepeated(t *testing.T) {
	operator, _, docker := installedOperator(t)
	starts := failStarts(docker, 9)
	if err := operator.Start(context.Background()); err == nil || strings.Contains(err.Error(), "settings it had before") {
		t.Fatalf("want the failed start, got %v", err)
	}
	if *starts != 1 {
		t.Errorf("%d starts, want one", *starts)
	}
}

func TestApplyOnAStoppedControlPlaneNamesStart(t *testing.T) {
	operator, machine, docker := installedOperator(t)
	if err := operator.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	machine.withConfigFile(t, operator.Layout, "ADMIN_HTTPS_PORT=9444\n")
	docker.Calls = nil
	before := machine.read(t, operator.Layout.EnvironmentFile())
	var failure *Failure
	if _, err := operator.Apply(context.Background()); !errors.As(err, &failure) || failure.Code != "control-plane-stopped" || !strings.Contains(failure.Message, "sudo onprem-ai-ctl start") {
		t.Fatalf("want the refusal that names start, got %v", err)
	}
	if len(docker.Calls) != 0 || machine.read(t, operator.Layout.EnvironmentFile()) != before {
		t.Errorf("the refusal changed the machine: %v", docker.Calls)
	}
}

// TestTheKeepersStartAppliesTheConfigFileWhenNothingRuns: one that brings a
// missing service back is a repair. The first start after a reboot is in
// keeper_test.go.
func TestTheKeepersStartAppliesTheConfigFileWhenNothingRuns(t *testing.T) {
	for name, scenario := range map[string]struct {
		services []engine.ServiceState
		applied  bool
	}{
		"nothing runs":        {[]engine.ServiceState{{Service: "postgres", State: "exited"}, {Service: "backend", State: "exited", ExitCode: 137}}, true},
		"one service is down": {[]engine.ServiceState{{Service: "postgres", State: "running", Health: "healthy"}, {Service: "backend", State: "exited", ExitCode: 137}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newKeeperFixture(t)
			fixture.withSettings(t)
			fixture.machine.withConfigFile(t, fixture.keeper.Layout, "ADMIN_HTTPS_PORT=9444\n")
			fixture.fake.Services = scenario.services

			if err := fixture.keeper.Start(context.Background()); err != nil {
				t.Fatal(err)
			}

			compose := fixture.machine.read(t, fixture.keeper.Layout.EnvironmentFile())
			if applied := strings.Contains(compose, "\nADMIN_HTTPS_PORT=9444\n"); applied != scenario.applied {
				t.Errorf("applied %v, want %v:\n%s", applied, scenario.applied, compose)
			}
			if !slices.Contains(fixture.fake.Calls, "start") || len(fixture.reports) != 0 {
				t.Errorf("calls %v, reports %+v", fixture.fake.Calls, fixture.reports)
			}
		})
	}
}

// TestTheKeepersStartReportsAConfigFileItCouldNotApply: nobody reads a start
// after a reboot, so its reason is an error report.
func TestTheKeepersStartReportsAConfigFileItCouldNotApply(t *testing.T) {
	for name, scenario := range map[string]struct {
		file     string
		failures int
		code     string
	}{
		"a mistake":                 {"ADMIN_HTTPS_PORT=https\n", 0, "config-file-invalid"},
		"settings that do not work": {"ADMIN_HTTPS_PORT=9444\n", 1, "control-plane-not-healthy"},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newKeeperFixture(t)
			fixture.withSettings(t)
			fixture.machine.withConfigFile(t, fixture.keeper.Layout, scenario.file)
			fixture.fake.Services = nil
			failStarts(fixture.fake, scenario.failures)

			if err := fixture.keeper.Start(context.Background()); err != nil {
				t.Fatal(err)
			}

			if len(fixture.reports) != 1 || fixture.reports[0].Code != scenario.code || !strings.Contains(fixture.reports[0].Message, "settings it had before") {
				t.Fatalf("reports %+v", fixture.reports)
			}
			if compose := fixture.machine.read(t, fixture.keeper.Layout.EnvironmentFile()); !strings.Contains(compose, "\nADMIN_HTTPS_PORT=9443\n") {
				t.Errorf("the settings before are not in effect:\n%s", compose)
			}
		})
	}
}

// withSettings gives the fixture's machine its generated files.
func (f *keeperFixture) withSettings(t *testing.T) {
	t.Helper()
	for path, content := range map[string]string{
		f.keeper.Layout.EnvironmentFile(): "CONTROL_PLANE_DATA_DIRECTORY=/x\nADMIN_HTTPS_PORT=9443\n",
		f.keeper.Layout.SettingsFile():    "DATABASE_URL=___probe___\n",
	} {
		if err := f.machine.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestTheSettingsReportNamesEachValueAndWhereItComesFrom reads one of each
// kind: from the file, a default, an edit that waits, a removed line, an
// earlier name, and an address with a sign-in.
func TestTheSettingsReportNamesEachValueAndWhereItComesFrom(t *testing.T) {
	operator, machine, _ := installedOperator(t)
	machine.withConfigFile(t, operator.Layout, "ADMIN_HTTPS_PORT=9443\nALL_PROXY=http://___probe___user:___probe___password@10.0.0.9:3128\nNO_PROXY=10.0.0.0/8\n")
	if _, err := operator.Apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	machine.withConfigFile(t, operator.Layout,
		"CONTROL_PLANE_PORT=9443\nAPI_HTTPS_PORT=8443\nALL_PROXY=http://___probe___user:___probe___password@10.0.0.9:3128\nNOT_A_SETTING=1\n")

	report, err := operator.ReadSettings()
	if err != nil {
		t.Fatal(err)
	}
	if !report.ConfigFileExists || len(report.Mistakes) != 0 || len(report.SkippedLines) != 1 || len(report.RenamedLines) != 1 {
		t.Errorf("report %+v", report)
	}
	if len(report.Settings) != len(AdministratorConfigNames) {
		t.Errorf("the report holds %d settings, want all %d", len(report.Settings), len(AdministratorConfigNames))
	}
	text := func(value *string) string {
		if value == nil {
			return "nil"
		}
		return *value
	}
	got := map[string]string{}
	for _, setting := range report.Settings {
		got[setting.Name] = text(setting.Value) + " " + setting.Source
		if setting.NotApplied {
			got[setting.Name] += " -> " + text(setting.ValueAfterApply)
		}
	}
	for name, want := range map[string]string{
		"ADMIN_HTTPS_PORT":        "9443 config-file",
		"API_HTTPS_PORT":          "443 default -> 8443",
		"NO_PROXY":                "10.0.0.0/8 set-before -> nil",
		"API_ADDRESS":             "nil default",
		"SOFTWARE_RELEASE_URL":    "https://get.onprem.ai default",
		"API_MINIMUM_TLS_VERSION": "1.2 default",
	} {
		if got[name] != want {
			t.Errorf("%s: %q, want %q", name, got[name], want)
		}
	}
	for _, name := range []string{"ALL_PROXY", "HTTPS_PROXY"} {
		if !strings.Contains(got[name], "10.0.0.9:3128 config-file") || strings.Contains(got[name], "password") || strings.Contains(got[name], "->") {
			t.Errorf("%s: %q", name, got[name])
		}
	}
}

func TestTheSettingsReportOfAFileWithAMistakeNamesNoEdit(t *testing.T) {
	operator, machine, _ := installedOperator(t)
	machine.withConfigFile(t, operator.Layout, "ADMIN_HTTPS_PORT=9444\nAPI_HTTPS_PORT=0\n")
	report, err := operator.ReadSettings()
	if err != nil || len(report.Mistakes) != 1 || len(report.NotApplied()) != 0 {
		t.Fatalf("report %+v %v", report, err)
	}
}

// TestApplyCopiesAnotherCertificateAndLeavesARenewedOne: the lines name files
// to copy. A certificate renewed in tls/ since is not replaced by the older
// one it was copied from.
func TestApplyCopiesAnotherCertificateAndLeavesARenewedOne(t *testing.T) {
	operator, machine, docker := installedOperator(t)
	folder := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(folder, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	lines := "ADMIN_HTTPS_PORT=9443\nTLS_CERTIFICATE_FILE=" + write("a.pem", "-----BEGIN CERTIFICATE-----\nA\n") +
		"\nTLS_PRIVATE_KEY_FILE=" + write("a.key", "-----BEGIN PRIVATE KEY-----\nA\n") + "\n"
	machine.withConfigFile(t, operator.Layout, lines)
	copied := filepath.Join(operator.Layout.TLSDirectory(), TLSCertificateFileName)

	if result, err := operator.Apply(context.Background()); err != nil || !result.Changed {
		t.Fatalf("%+v %v", result, err)
	}
	if machine.read(t, copied) != "-----BEGIN CERTIFICATE-----\nA\n" || machine.mode(t, copied) != 0o400 || machine.owners[copied] != ControlPlaneUID {
		t.Errorf("the certificate was not copied for the control plane")
	}
	if !docker.Ran("run edge-certificate-writer") {
		t.Errorf("the control plane did not check the certificate: %v", docker.Calls)
	}

	if err := machine.WriteFile(copied, []byte("-----BEGIN CERTIFICATE-----\nrenewed\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := operator.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(machine.read(t, copied), "renewed") {
		t.Error("a start replaced the renewed certificate with the older one")
	}

	// A certificate the control plane refuses is taken back, with the settings.
	docker.Fail = func(operation string) error {
		if strings.HasPrefix(operation, "run edge-certificate-writer") {
			return errors.New("___probe___ the key does not belong to the certificate")
		}
		return nil
	}
	machine.withConfigFile(t, operator.Layout, strings.ReplaceAll(strings.ReplaceAll(lines, "a.pem", "b.pem"), "9443", "9444"))
	write("b.pem", "-----BEGIN CERTIFICATE-----\nB\n")
	if _, err := operator.Apply(context.Background()); err == nil || !strings.Contains(err.Error(), "the key does not belong to the certificate") {
		t.Fatalf("want the reason of the control plane, got %v", err)
	}
	if !strings.Contains(machine.read(t, copied), "renewed") || !strings.Contains(machine.read(t, operator.Layout.EnvironmentFile()), "\nADMIN_HTTPS_PORT=9443\n") {
		t.Error("the refused certificate or its settings stayed")
	}

	// A file that is missing is a mistake of the config file.
	machine.withConfigFile(t, operator.Layout, "TLS_CERTIFICATE_FILE=/___probe___/missing.pem\nTLS_PRIVATE_KEY_FILE=/___probe___/missing.key\n")
	if err := operator.CheckConfigFile(); err == nil || !strings.Contains(err.Error(), "Cannot read /___probe___/missing.pem") {
		t.Fatalf("want the mistake, got %v", err)
	}
}

// TestSettingsThatDoNotWorkAreRefusedWithTheServicesOwnReason: the service
// that did not start says why in its log, and going back replaces its
// container, so the message carries the reason.
func TestSettingsThatDoNotWorkAreRefusedWithTheServicesOwnReason(t *testing.T) {
	operator, machine, docker := installedOperator(t)
	starts := 0
	docker.Fail = func(operation string) error {
		if operation != "start" {
			return nil
		}
		if starts++; starts > 1 {
			return nil
		}
		return &engine.NotHealthyError{
			Services: []engine.ServiceState{{Service: "backend", Status: "Restarting (3) Less than a second ago"}},
			Err:      errors.New("docker compose exited with 1:\n Container onprem-ai-control-plane-backend-1  Error"),
			Diagnostics: []engine.DiagnosticFile{{Name: "services.txt", Text: "backend"}, {Name: "service-backend.log", Text: strings.Join([]string{
				"2026-12-27T04:51:33.014133484Z   File \"/workspace/control_plane/single_sign_on_settings.py\", line 309, in verify",
				"2026-12-27T04:51:33.014135307Z control_plane.single_sign_on_settings.SingleSignOnConfigurationError: ___probe___ secret file is empty, password=hunter2",
				"2026-12-27T04:51:33.014137692Z ",
				"2026-12-27T04:51:33.014687945Z ERROR:    Application startup failed. Exiting.",
			}, "\n")}},
		}
	}
	machine.withConfigFile(t, operator.Layout, "ADMIN_HTTPS_PORT=9443\nLOGIN_METHODS=oidc\n")
	_, err := operator.Apply(context.Background())
	var failure *Failure
	if !errors.As(err, &failure) || failure.Code != "control-plane-not-healthy" || !failure.AlsoReported || len(failure.Diagnostics) != 2 || failure.Layout() == nil {
		t.Fatalf("got %#v", err)
	}
	want := `The settings in /etc/onprem-ai/control-plane/config.env were not applied: the control plane did not become healthy with them. It runs with the settings it had before.
Cause:   the service backend failed: ___probe___ secret file is empty, password=[REDACTED]
Fix:     1. Correct what the cause names
         2. Run sudo onprem-ai-ctl config apply`
	if failure.Message != want {
		t.Errorf("got:\n%s\nwant:\n%s", failure.Message, want)
	}
}

// A container the engine cannot start writes no log: only the engine says why.
func TestAStartTheEngineRefusesNamesTheEnginesReason(t *testing.T) {
	const bind = "docker compose exited with 1:\n Container onprem-ai-control-plane-edge-1  Starting\nError response from daemon: failed to set up container networking: driver failed programming external connectivity on endpoint onprem-ai-control-plane-edge-1 (fcfbdd2cd687ab9ee632c3c5961492110a1aaba56808b3e29ee9463a71b0191f): "
	for name, scenario := range map[string]struct{ err, want string }{
		"Docker, a used port":       {bind + "failed to bind host port 0.0.0.0:7443/tcp: address already in use", "port 7443 is in use: another program on this machine listens on it"},
		"an older Docker":           {bind + "Bind for 0.0.0.0:7443 failed: port is already allocated\n", "port 7443 is in use: another program on this machine listens on it"},
		"Podman, a used port":       {"exit status 125: Error response from daemon: rootlessport listen tcp 0.0.0.0:7443: bind: address already in use", "port 7443 is in use: another program on this machine listens on it"},
		"another reason":            {"exited with 1:\nError response from daemon: ___probe___ no space left on device", "___probe___ no space left on device"},
		"compose names the service": {"exited with 1:\ndependency failed to start: container onprem-ai-control-plane-edge-1 is unhealthy", ""},
	} {
		err := &engine.NotHealthyError{Services: []engine.ServiceState{{Service: "edge", Status: "Created"}}, Err: errors.New(scenario.err)}
		if got := engineReason(err); got != scenario.want {
			t.Errorf("%s: got %q, want %q", name, got, scenario.want)
		}
		if message := notHealthyMessage("4.5.0", err, &engine.Fake{}); scenario.want != "" && !strings.Contains(message, "these services did not: edge ("+scenario.want+")") {
			t.Errorf("%s: the message of a start does not say why: %s", name, message)
		}
		failure := settingsStart{installer: Installer{}, requested: true}.settingsDoNotWork(err)
		if scenario.want != "" && !strings.Contains(failure.Message, "Cause:   the service edge did not start: "+scenario.want+"\n") {
			t.Errorf("%s: the message of a change does not say why:\n%s", name, failure.Message)
		}
	}
}

func TestTheReasonAServiceGivesInItsLog(t *testing.T) {
	for name, scenario := range map[string]struct{ log, want string }{
		"a Python service names its exception": {"2026-12-27T04:51:33.01Z ValueError: ___probe___ first\n2026-12-27T04:51:33.01Z a.b.OtherError: ___probe___ last\nERROR:    Application startup failed. Exiting.\n", "___probe___ last"},
		"another one says it in its last line": {"starting\n2026-12-27T04:51:33.01Z edge: ___probe___ is not an address\n\n", "edge: ___probe___ is not an address"},
		"it said nothing":                      {"\n", ""},
	} {
		if got := serviceReason(scenario.log); got != scenario.want {
			t.Errorf("%s: got %q, want %q", name, got, scenario.want)
		}
	}
}
