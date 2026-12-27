package controlplane

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestTheSettingsFileReadsTheSystemdSyntax(t *testing.T) {
	settings, err := ParseAdministratorConfig("/etc/x/settings.env", strings.Join([]string{
		"# a comment",
		"; another comment",
		"",
		"API_HTTPS_PORT = 8443",
		`OIDC_DISPLAY_NAME="Company sign-in"`,
		"OIDC_CLIENT_ID='onprem-ai'",
		"https_proxy=http://10.0.0.9:3128",
		"NO_PROXY=10.0.0.0/8,\\",
		".example.test",
	}, "\n"))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"API_HTTPS_PORT": "8443", "OIDC_DISPLAY_NAME": "Company sign-in", "OIDC_CLIENT_ID": "onprem-ai",
		"HTTPS_PROXY": "http://10.0.0.9:3128", "NO_PROXY": "10.0.0.0/8,.example.test",
	} {
		if got := settings.Values[name]; got != want {
			t.Errorf("%s is %q, want %q", name, got, want)
		}
	}
	if len(settings.Warnings) != 0 {
		t.Errorf("warnings for a correct file: %v", settings.Warnings)
	}
}

func TestAnUnknownNameWarnsWithTheClosestNameAndDoesNotStopTheFile(t *testing.T) {
	settings, err := ParseAdministratorConfig("/etc/x/settings.env", "HTTPS_PROXI=http://10.0.0.9:3128\nnot a setting\nexport NO_PROXY=x\nAPI_HTTPS_PORT=8443\n")
	if err != nil {
		t.Fatalf("an unknown name must warn, not refuse: %v", err)
	}
	if settings.Values["API_HTTPS_PORT"] != "8443" {
		t.Error("the rest of the file was not read")
	}
	joined := strings.Join(settings.Warnings, "\n")
	for _, want := range []string{"line 1: HTTPS_PROXI is not a setting", "Did you mean HTTPS_PROXY?", "line 2 is not NAME=value", "line 3 starts with \"export\""} {
		if !strings.Contains(joined, want) {
			t.Errorf("the warnings lack %q:\n%s", want, joined)
		}
	}
}

func TestANameSetTwiceAndConflictingProxySpellingsAreRefused(t *testing.T) {
	for _, scenario := range []struct{ name, content, want string }{
		{"twice", "API_HTTPS_PORT=1\nAPI_HTTPS_PORT=2\n", "line 2 sets API_HTTPS_PORT again (first on line 1)"},
		{"spellings", "HTTPS_PROXY=http://a:1\nhttps_proxy=http://b:1\n", "line 1 sets HTTPS_PROXY and line 2 sets https_proxy to another value"},
		{"socks", "ALL_PROXY=socks5://___probe___user:___probe___password@a:1080\n", "is a SOCKS proxy"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			_, err := ParseAdministratorConfig("/etc/x/settings.env", scenario.content)
			var refusal *ConfigFileError
			if !errors.As(err, &refusal) || !strings.Contains(err.Error(), scenario.want) {
				t.Fatalf("want a refusal with %q, got %v", scenario.want, err)
			}
			if strings.Contains(err.Error(), "___probe___password") {
				t.Errorf("the refusal shows a password: %v", err)
			}
		})
	}
	if _, err := ParseAdministratorConfig("/etc/x/settings.env", "HTTPS_PROXY=http://a:1\nhttps_proxy=http://a:1\n"); err != nil {
		t.Errorf("two spellings with one value must be accepted: %v", err)
	}
}

func TestComposeSettingsAreCheckedAndAllProxyFillsHTTPSProxy(t *testing.T) {
	settings, err := ParseAdministratorConfig("/etc/x/settings.env", "ALL_PROXY=http://10.0.0.9:3128\nAPI_HTTPS_PORT=70000\n")
	if err != nil {
		t.Fatal(err)
	}
	environment := ComposeEnvironment{}
	err = settings.ApplyToCompose(&environment)
	if err == nil || !strings.Contains(err.Error(), "line 2: API_HTTPS_PORT=70000 is not a port") {
		t.Fatalf("want the port refusal, got %v", err)
	}
	if environment != (ComposeEnvironment{}) {
		t.Errorf("a file with a mistake set %+v", environment)
	}
	settings.Values["API_HTTPS_PORT"] = "8443"
	if err := settings.ApplyToCompose(&environment); err != nil {
		t.Fatal(err)
	}
	if environment.HTTPSProxy != "http://10.0.0.9:3128" || environment.APIHTTPSPort != 8443 {
		t.Errorf("ALL_PROXY must carry HTTPS_PROXY when that is not set, got %+v", environment)
	}
}

func TestANewInstallsConfigFileIsShortAndApplyAppliesAnEdit(t *testing.T) {
	installer, machine, docker, distribution := newTestInstaller(t)
	sha := distribution.publish(t, "4.5.0")
	proxy, err := NewOutboundProxy("http://10.0.0.9:3128", "10.0.0.1", testProxySource, savedOutboundProxyFixSteps())
	if err != nil {
		t.Fatal(err)
	}
	layout := installer.Layout
	// The command writes a new install's config file before it calls the
	// installer, from the variables and the options of the run.
	if err := machine.WriteNewAdministratorConfigFile(layout, map[string]string{"HTTPS_PROXY": "http://10.0.0.9:3128", "NO_PROXY": "10.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha, OutboundProxy: proxy}); err != nil {
		t.Fatal(err)
	}
	file := machine.read(t, layout.AdministratorConfigFile())
	for _, want := range []string{"HTTPS_PROXY=http://10.0.0.9:3128\n", "NO_PROXY=10.0.0.1\n", "/etc/onprem-ai/control-plane/config-help.env"} {
		if !strings.Contains(file, want) {
			t.Errorf("the config file lacks %q:\n%s", want, file)
		}
	}
	// The addresses and the ports are there as commented lines with their
	// explanation; the examples of the other settings are in config-help.env.
	for _, want := range []string{"\n#API_ADDRESS=", "\n#API_HTTPS_PORT=443\n", "\n#NODE_CONNECT_ADDRESS=", "\n#ADMIN_ADDRESS=", "\n#ADMIN_HTTPS_PORT=3443\n"} {
		if !strings.Contains(file, want) {
			t.Errorf("the config file lacks the commented setting %q:\n%s", want, file)
		}
	}
	if strings.Contains(file, "OIDC_ISSUER_URL") {
		t.Errorf("the config file names a setting nobody set:\n%s", file)
	}
	help := machine.read(t, layout.AdministratorConfigHelpFile())
	for _, want := range []string{"#API_HTTPS_PORT=443\n", "#OIDC_ISSUER_URL=", "#HTTPS_PROXY="} {
		if !strings.Contains(help, want) {
			t.Errorf("config-help.env lacks %q", want)
		}
	}
	if mode := machine.mode(t, layout.AdministratorConfigFile()); mode.Perm() != 0o600 {
		t.Errorf("the config file is %v, want 0600", mode)
	}
	if placeholder := machine.read(t, layout.LegacyEnvironmentFile()); !machine.isPlaceholder(layout.LegacyEnvironmentFile()) ||
		!strings.Contains(placeholder, "/etc/onprem-ai/control-plane/config.env") {
		t.Errorf(".env is not the placeholder:\n%s", placeholder)
	}

	operator := Operator{Layout: layout, Machine: machine.Machine, Stack: docker}
	docker.Calls = nil
	if result, err := operator.Apply(context.Background()); err != nil || result.Changed || len(docker.Calls) > 1 {
		t.Fatalf("an unchanged file must restart nothing: %+v %v %v", result, err, docker.Calls)
	}

	edited := strings.Replace(file, "HTTPS_PROXY=http://10.0.0.9:3128\n", "HTTPS_PROXY=http://10.0.0.8:3128\nOIDC_DISPLAY_NAME=Company\n", 1)
	if err := machine.WriteFile(layout.AdministratorConfigFile(), []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if report, err := operator.ReadSettings(); err != nil || !slices.Equal(report.NotAppliedNames(), []string{"HTTPS_PROXY", "OIDC_DISPLAY_NAME"}) {
		t.Fatalf("the edits that wait: %+v %v", report.NotApplied(), err)
	}
	if strings.Contains(machine.read(t, layout.EnvironmentFile()), "10.0.0.8") {
		t.Fatal("reading the settings wrote the generated file")
	}
	if result, err := operator.Apply(context.Background()); err != nil || !result.Changed {
		t.Fatalf("apply: %+v %v", result, err)
	}
	if !strings.Contains(machine.read(t, layout.EnvironmentFile()), "HTTPS_PROXY=http://10.0.0.8:3128\n") {
		t.Error("apply did not write the new proxy")
	}
	if !strings.Contains(machine.read(t, layout.SettingsFile()), "OIDC_DISPLAY_NAME=Company\n") {
		t.Error("apply did not write the services' setting")
	}

	// A file with a mistake changes nothing.
	before := machine.read(t, layout.EnvironmentFile())
	if err := machine.WriteFile(layout.AdministratorConfigFile(), []byte(edited+"API_HTTPS_PORT=1\nAPI_HTTPS_PORT=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var failure *Failure
	if _, err := operator.Apply(context.Background()); !errors.As(err, &failure) || failure.Code != "config-file-invalid" {
		t.Fatalf("want config-file-invalid, got %v", err)
	}
	if machine.read(t, layout.EnvironmentFile()) != before {
		t.Error("a refused file changed the generated file")
	}
}

func TestAnApplyWhoseStartFailsPutsThePreviousSettingsBack(t *testing.T) {
	installer, machine, docker, distribution := newTestInstaller(t)
	sha := distribution.publish(t, "4.5.0")
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}
	layout := installer.Layout
	before := machine.read(t, layout.EnvironmentFile())
	if err := machine.WriteFile(layout.AdministratorConfigFile(), []byte("API_HTTPS_PORT=8443\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	starts := 0
	docker.Fail = func(operation string) error {
		if strings.HasPrefix(operation, "start") {
			starts++
			if starts == 1 {
				return errors.New("___probe___ the edge did not become healthy")
			}
		}
		return nil
	}
	operator := Operator{Layout: layout, Machine: machine.Machine, Stack: docker}
	if _, err := operator.Apply(context.Background()); err == nil || !strings.Contains(err.Error(), "It runs with the settings it had before") {
		t.Fatalf("want the failure that names the previous settings, got %v", err)
	}
	if machine.read(t, layout.EnvironmentFile()) != before {
		t.Error("the previous settings were not put back")
	}
	if starts != 2 {
		t.Errorf("want two starts (new, then previous settings), got %d", starts)
	}
}

func TestAMachineInstalledBeforeGetsItsGeneratedFilesAndKeepsTheLegacyOnesInStep(t *testing.T) {
	machine := newTestMachine(t)
	layout := Layout{Directory: testDirectory}
	if err := machine.Directory(layout.Directory, 0o755); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		layout.LegacyEnvironmentFile():     "HTTPS_PROXY=http://10.0.0.9:3128\n",
		layout.LegacySettingsFile():        "DATABASE_URL=postgresql://x\n",
		layout.LegacyMachineIdentityFile(): "CONTROL_PLANE_NODE_ID=a\n",
	} {
		if err := machine.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	adopted, err := machine.AdoptLegacyFiles(layout)
	if err != nil || len(adopted) != 3 {
		t.Fatalf("adopted %v, %v", adopted, err)
	}
	if machine.read(t, layout.SettingsFile()) != "DATABASE_URL=postgresql://x\n" {
		t.Error("backend.generated.env is not the legacy settings.env")
	}
	if err := machine.WriteFile(layout.EnvironmentFile(), []byte("HTTPS_PROXY=http://10.0.0.8:3128\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := machine.SyncLegacyFiles(layout); err != nil {
		t.Fatal(err)
	}
	if machine.read(t, layout.LegacyEnvironmentFile()) != "HTTPS_PROXY=http://10.0.0.8:3128\n" {
		t.Error("the legacy .env does not follow the generated file, which the previous release reads")
	}
	// Without the config file the machine keeps the settings in effect:
	// config.generated.env is written whole from the file before, with the
	// layout's folders, and backend.generated.env stays. The step says where
	// to write a setting.
	var said []string
	generated, err := machine.GenerateFromAdministratorConfig(layout, true, func(format string, arguments ...any) {
		said = append(said, format)
	})
	if err != nil || generated.Found {
		t.Fatalf("%+v %v", generated, err)
	}
	written := machine.read(t, layout.EnvironmentFile())
	for _, want := range []string{"HTTPS_PROXY=http://10.0.0.8:3128\n", "CONTROL_PLANE_DATA_DIRECTORY=" + layout.Home() + "\n", "API_HTTPS_PORT=443\n"} {
		if !strings.Contains(written, want) {
			t.Errorf("config.generated.env lacks %q:\n%s", want, written)
		}
	}
	if machine.read(t, layout.SettingsFile()) != "DATABASE_URL=postgresql://x\n" {
		t.Error("backend.generated.env changed without a config file")
	}
	if machine.read(t, layout.LegacyEnvironmentFile()) != written {
		t.Error("the legacy .env does not follow the generated file")
	}
	if len(said) != 1 || !strings.Contains(said[0], "does not exist") {
		t.Errorf("the redirect note: %v", said)
	}
}

func TestAnInstallOnAMachineInstalledBeforeWritesNoConfigFileAndKeepsItsSettings(t *testing.T) {
	installer, machine, _, distribution := newTestInstaller(t)
	sha := distribution.publish(t, "4.5.0")
	layout := installer.Layout
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}
	// A machine installed before the config file existed: the router's
	// address is in effect from the generated file alone.
	machine.withoutConfigFile(t, layout)
	generatedBefore := strings.Replace(machine.read(t, layout.EnvironmentFile()),
		"API_TRUSTED_PROXY_ADDRESSES=\n", "API_TRUSTED_PROXY_ADDRESSES=10.0.0.2\n", 1)
	if err := machine.WriteFile(layout.EnvironmentFile(), []byte(generatedBefore), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}
	// A config file written now would be the whole statement of the
	// machine's settings, and would reset the ones it does not name.
	if machine.Exists(layout.AdministratorConfigFile()) {
		t.Errorf("the install wrote a config file on a machine installed before:\n%s", machine.read(t, layout.AdministratorConfigFile()))
	}
	generated, err := machine.ReadEnvironment(layout.EnvironmentFile())
	if err != nil || generated["API_TRUSTED_PROXY_ADDRESSES"] != "10.0.0.2" {
		t.Errorf("the install lost a setting in effect: %v %v", generated, err)
	}
	if !machine.Exists(layout.AdministratorConfigHelpFile()) {
		t.Error("config-help.env was not written")
	}
}

func TestTheSettingsFileContentNamesEverySettingOnce(t *testing.T) {
	content := string(AdministratorConfigHelpContent())
	for name := range AdministratorConfigNames {
		if strings.Count(content, "\n#"+name+"=") != 1 {
			t.Errorf("%s is not in config-help.env exactly once", name)
		}
	}
	settings, err := ParseAdministratorConfig("x", content)
	if err != nil || len(settings.Values) != 0 || len(settings.Warnings) != 0 {
		t.Errorf("the file with no option must set nothing: %v %v %v", settings.Values, settings.Warnings, err)
	}
}

func TestAGeneratedFileNotWrittenYetIsReadFromItsLegacyFile(t *testing.T) {
	machine := newTestMachine(t)
	// A machine installed before 5.7.0: its state and its files are in the
	// install directory.
	if err := machine.Directory(filepath.Join(testDirectory, "state"), 0o755); err != nil {
		t.Fatal(err)
	}
	layout := machine.WhereTheDataIs(Layout{Directory: testDirectory})
	if layout.DataDirectory() != testDirectory {
		t.Fatalf("the data of a machine installed before the data folder is in %s, want the install directory", layout.DataDirectory())
	}
	if err := machine.WriteFile(layout.LegacyEnvironmentFile(), []byte("HTTPS_PROXY=http://10.0.0.9:3128\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	values, err := machine.ReadEnvironment(layout.EnvironmentFile())
	if err != nil || values["HTTPS_PROXY"] != "http://10.0.0.9:3128" {
		t.Fatalf("the proxy of a machine updated by the release before was not read: %v %v", values, err)
	}
	// The placeholder of a new install holds no value.
	if err := machine.WriteFile(layout.LegacyEnvironmentFile(), []byte(environmentPlaceholder), 0o644); err != nil {
		t.Fatal(err)
	}
	if values, err := machine.ReadEnvironment(layout.EnvironmentFile()); err != nil || len(values) != 0 {
		t.Fatalf("the placeholder gave values: %v %v", values, err)
	}
}

// TestAnInstallerOptionThatDiffersFromTheConfigFileIsRefused: the config
// file is the machine's settings, so an option of the install that gives
// another value is refused, with the option and the file named. The same
// value is accepted, and a line the file
// does not hold means the setting's default.
func TestAnInstallerOptionThatDiffersFromTheConfigFileIsRefused(t *testing.T) {
	settings, err := ParseAdministratorConfig("/etc/x/config.env", "SOFTWARE_RELEASE_URL=https://mirror.example.test\n")
	if err != nil {
		t.Fatal(err)
	}
	for name, accepted := range map[string][3]string{
		"the same address, with a trailing slash": {"--software-release-url", "https://mirror.example.test/", "SOFTWARE_RELEASE_URL"},
		"the default port of a missing line":      {"--api-https-port", "443", "API_HTTPS_PORT"},
	} {
		if err := settings.RefuseDifferingOption(accepted[0], accepted[1], accepted[2]); err != nil {
			t.Errorf("%s must be accepted: %v", name, err)
		}
	}
	for name, refused := range map[string]struct {
		option, value, setting string
		want                   []string
	}{
		"another release server": {"--software-release-url", DefaultSoftwareReleaseURL, "SOFTWARE_RELEASE_URL",
			[]string{"The option --software-release-url differs from the config file.",
				"In /etc/x/config.env, SOFTWARE_RELEASE_URL is https://mirror.example.test."}},
		"another port than the default": {"--admin-https-port", "9443", "ADMIN_HTTPS_PORT",
			[]string{"The option gives ADMIN_HTTPS_PORT=9443.", "ADMIN_HTTPS_PORT is not set, so it is the default 3443."}},
		"an address the file does not name": {"--node-connect-address", "platform.example.test", "NODE_CONNECT_ADDRESS",
			[]string{"NODE_CONNECT_ADDRESS is not set."}},
	} {
		err := settings.RefuseDifferingOption(refused.option, refused.value, refused.setting)
		var failure *Failure
		if !errors.As(err, &failure) || !failure.IsExpected || failure.Code != "install-option-differs-from-settings-file" {
			t.Fatalf("%s: want the refusal, got %v", name, err)
		}
		assertOperatorMessageLayout(t, failure.Message)
		for _, want := range append(refused.want, "Nothing was changed.", "run the install again without "+refused.option) {
			if !strings.Contains(failure.Message, want) {
				t.Errorf("%s: the refusal lacks %q:\n%s", name, want, failure.Message)
			}
		}
	}
}

// TestOneProxyInTwoWordingsIsNoMistake: the two spellings of a proxy variable
// may name one proxy, or one list of exceptions, in different words.
func TestOneProxyInTwoWordingsIsNoMistake(t *testing.T) {
	settings, err := ParseAdministratorConfig("/etc/x/config.env",
		"HTTPS_PROXY=http://proxy.example.test:80\nhttps_proxy=PROXY.example.test/\nNO_PROXY=10.0.0.1,.example.test\nno_proxy=.EXAMPLE.test, 10.0.0.1\n")
	if err != nil {
		t.Fatal(err)
	}
	if settings.Values["HTTPS_PROXY"] != "http://proxy.example.test:80" {
		t.Fatalf("HTTPS_PROXY = %q", settings.Values["HTTPS_PROXY"])
	}
	for _, two := range []string{
		"HTTPS_PROXY=http://proxy.example.test:80\nhttps_proxy=http://proxy.example.test:3128\n",
		"NO_PROXY=10.0.0.1\nno_proxy=10.0.0.1,10.0.0.2\n",
	} {
		if _, err := ParseAdministratorConfig("/etc/x/config.env", two); err == nil {
			t.Fatalf("two different values must be refused:\n%s", two)
		}
	}
}

// TestTheCheckNamesAValueNoServiceTakes: the service that reads the value does
// not start with another one, so the check says it before anything restarts.
func TestTheCheckNamesAValueNoServiceTakes(t *testing.T) {
	for line, want := range map[string]string{
		"API_MINIMUM_TLS_VERSION=1.3":                                    "",
		"ADMIN_MINIMUM_TLS_VERSION=":                                     "",
		"API_MINIMUM_TLS_VERSION=1.1":                                    "line 1: API_MINIMUM_TLS_VERSION=1.1 is not a version this port takes: write 1.2 or 1.3",
		"MINIMUM_TLS_VERSION_CONTROL_PLANE_PORT=TLSv1.3":                 "line 1: ADMIN_MINIMUM_TLS_VERSION=TLSv1.3 is not a version this port takes: write 1.2 or 1.3",
		"API_TRUSTED_PROXY_ADDRESSES=10.0.0.10, 10.1.0.0/16 2001:db8::1": "",
		"ADMIN_TRUSTED_PROXY_ADDRESSES=0.0.0.0/0,::/0":                   "",
		"ADMIN_TRUSTED_PROXY_ADDRESSES=10.0.0.10,router.example.com":     "line 1: ADMIN_TRUSTED_PROXY_ADDRESSES: router.example.com is not an IP address or a range: write for example 10.0.0.10 or 10.0.0.0/24",
		"API_TRUSTED_PROXY_ADDRESSES=10.0.0.0/33":                        "line 1: API_TRUSTED_PROXY_ADDRESSES: 10.0.0.0/33 is not an IP address or a range: write for example 10.0.0.10 or 10.0.0.0/24",
	} {
		settings, err := ParseAdministratorConfig("/etc/onprem-ai/control-plane/config.env", line+"\n")
		if err != nil {
			t.Fatal(err)
		}
		err = settings.Check()
		if want == "" {
			if err != nil {
				t.Errorf("%s: %v", line, err)
			}
			continue
		}
		var refusal *ConfigFileError
		if !errors.As(err, &refusal) || !slices.Equal(refusal.Mistakes, []string{want}) {
			t.Errorf("%s: got %v, want %q", line, err, want)
		}
	}
}
