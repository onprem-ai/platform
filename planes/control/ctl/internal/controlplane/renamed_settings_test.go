package controlplane

import (
	"errors"
	"strings"
	"testing"
)

// TestAConfigFileWithTheEarlierNamesGivesTheSameSettings: a machine updates
// with its config.env unchanged, so every earlier name gives its setting's
// value under the name of today, and a note names both.
func TestAConfigFileWithTheEarlierNamesGivesTheSameSettings(t *testing.T) {
	settings, err := ParseAdministratorConfig("/etc/x/config.env", strings.Join([]string{
		"INFERENCE_PORT=8443",
		"CONTROL_PLANE_PORT=9443",
		"API_GATEWAY_PUBLIC_BASE_URL=https://ai.example.com:8443",
		"CONTROL_PLANE_ADDRESS=10.0.0.5",
		"DISTRIBUTION_BASE_URL=https://mirror.example.test",
		"TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT=10.0.0.10",
		"TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT=10.0.0.11",
		"MINIMUM_TLS_VERSION_INFERENCE_PORT=1.3",
		"MINIMUM_TLS_VERSION_CONTROL_PLANE_PORT=1.2",
	}, "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := settings.Check(); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"API_HTTPS_PORT": "8443", "ADMIN_HTTPS_PORT": "9443", "API_ADDRESS": "ai.example.com", "NODE_CONNECT_ADDRESS": "10.0.0.5",
		"SOFTWARE_RELEASE_URL": "https://mirror.example.test", "API_TRUSTED_PROXY_ADDRESSES": "10.0.0.10",
		"ADMIN_TRUSTED_PROXY_ADDRESSES": "10.0.0.11", "API_MINIMUM_TLS_VERSION": "1.3", "ADMIN_MINIMUM_TLS_VERSION": "1.2",
	} {
		if got := settings.Values[name]; got != want {
			t.Errorf("%s is %q, want %q", name, got, want)
		}
	}
	if len(settings.Values) != 9 || len(settings.Warnings) != 0 {
		t.Errorf("values %v, warnings %v", settings.Values, settings.Warnings)
	}
	if len(settings.Renamed) != 9 || !strings.Contains(settings.Renamed[0], "line 1: INFERENCE_PORT is named API_HTTPS_PORT now") {
		t.Errorf("the notes do not name each new name: %v", settings.Renamed)
	}
}

// TestAnEarlierNameAndItsNewNameWithTwoValuesAreRefused: nothing says which
// of the two is meant. The same value twice is no mistake.
func TestAnEarlierNameAndItsNewNameWithTwoValuesAreRefused(t *testing.T) {
	for name, scenario := range map[string]struct {
		content string
		want    string
	}{
		"ports": {"INFERENCE_PORT=443\nAPI_HTTPS_PORT=8443\n",
			"line 1 sets INFERENCE_PORT and line 2 sets API_HTTPS_PORT to another value. INFERENCE_PORT is the earlier name of API_HTTPS_PORT: keep only the line with API_HTTPS_PORT"},
		"the new name first": {"NODE_CONNECT_ADDRESS=10.0.0.5\nCONTROL_PLANE_ADDRESS=10.0.0.6\n",
			"line 1 sets NODE_CONNECT_ADDRESS and line 2 sets CONTROL_PLANE_ADDRESS to another value. CONTROL_PLANE_ADDRESS is the earlier name of NODE_CONNECT_ADDRESS"},
		"a URL and a host": {"API_GATEWAY_PUBLIC_BASE_URL=https://a.example.com\nAPI_ADDRESS=b.example.com\n",
			"line 1 sets API_GATEWAY_PUBLIC_BASE_URL and line 2 sets API_ADDRESS to another value"},
	} {
		_, err := ParseAdministratorConfig("/etc/x/config.env", scenario.content)
		var refusal *ConfigFileError
		if !errors.As(err, &refusal) || !strings.Contains(err.Error(), scenario.want) {
			t.Errorf("%s: want a refusal with %q, got %v", name, scenario.want, err)
		}
	}
	for _, same := range []string{
		"INFERENCE_PORT=8443\nAPI_HTTPS_PORT=8443\n",
		"API_GATEWAY_PUBLIC_BASE_URL=https://ai.example.com/\nAPI_ADDRESS=ai.example.com\n",
		"DISTRIBUTION_BASE_URL=https://mirror.example.test/\nSOFTWARE_RELEASE_URL=https://mirror.example.test\n",
	} {
		if _, err := ParseAdministratorConfig("/etc/x/config.env", same); err != nil {
			t.Errorf("the same value under both names must be accepted:\n%s%v", same, err)
		}
	}
}

// TestTheEarlierPublicBaseURLGivesTheHostAndSaysWhenItsPortIsAnother: the
// setting holds no port any more, so a URL with another port than the
// machine's is said, in the note of its line.
func TestTheEarlierPublicBaseURLGivesTheHostAndSaysWhenItsPortIsAnother(t *testing.T) {
	for _, scenario := range []struct{ content, address, note string }{
		{"API_GATEWAY_PUBLIC_BASE_URL=https://ai.example.com\n", "ai.example.com", ""},
		{"API_GATEWAY_PUBLIC_BASE_URL=https://ai.example.com:8443\nINFERENCE_PORT=8443\n", "ai.example.com", ""},
		{"API_GATEWAY_PUBLIC_BASE_URL=https://ai.example.com:9000/\n", "ai.example.com", "Its port 9000 is not used: the API is on API_HTTPS_PORT, 443"},
		{"API_GATEWAY_PUBLIC_BASE_URL=https://ai.example.com\nINFERENCE_PORT=8443\n", "ai.example.com", "Its port 443 is not used: the API is on API_HTTPS_PORT, 8443"},
		{"API_GATEWAY_PUBLIC_BASE_URL=https://[fd00::10]:443\n", "fd00::10", ""},
		{"API_GATEWAY_PUBLIC_BASE_URL=\n", "", ""},
	} {
		settings, err := ParseAdministratorConfig("/etc/x/config.env", scenario.content)
		if err != nil {
			t.Fatalf("%s%v", scenario.content, err)
		}
		if got := settings.Values["API_ADDRESS"]; got != scenario.address {
			t.Errorf("%sAPI_ADDRESS is %q, want %q", scenario.content, got, scenario.address)
		}
		notes := strings.Join(settings.Renamed, "\n")
		if said := strings.Contains(notes, "is not used"); said != (scenario.note != "") || !strings.Contains(notes, scenario.note) {
			t.Errorf("%sthe notes are %q, want %q", scenario.content, notes, scenario.note)
		}
	}
	_, err := ParseAdministratorConfig("/etc/x/config.env", "\nAPI_GATEWAY_PUBLIC_BASE_URL=https://\n")
	if err == nil || !strings.Contains(err.Error(), "line 2: API_GATEWAY_PUBLIC_BASE_URL=https:// names no host") {
		t.Errorf("a URL without a host must be refused with its line, got %v", err)
	}
}

// TestAnAddressWithAProtocolOrAPortIsRefusedAndNamesTheRightSettings: the
// address settings hold only a host; the refusal writes the lines to use.
func TestAnAddressWithAProtocolOrAPortIsRefusedAndNamesTheRightSettings(t *testing.T) {
	for _, scenario := range []struct{ line, want string }{
		{"API_ADDRESS=https://ai.example.com:8443", "line 1: API_ADDRESS=https://ai.example.com:8443 holds a protocol and a port: write API_ADDRESS=ai.example.com and API_HTTPS_PORT=8443"},
		{"API_ADDRESS=https://ai.example.com", "line 1: API_ADDRESS=https://ai.example.com holds a protocol: write API_ADDRESS=ai.example.com"},
		{"API_ADDRESS=ai.example.com:8443", "holds a port: write API_ADDRESS=ai.example.com and API_HTTPS_PORT=8443"},
		{"ADMIN_ADDRESS=10.0.0.5:9443", "holds a port: write ADMIN_ADDRESS=10.0.0.5 and ADMIN_HTTPS_PORT=9443"},
		{"ADMIN_ADDRESS=[fd00::10]:9443", "holds a port: write ADMIN_ADDRESS=fd00::10 and ADMIN_HTTPS_PORT=9443"},
		{"NODE_CONNECT_ADDRESS=https://10.0.0.5/", "holds a protocol: write NODE_CONNECT_ADDRESS=10.0.0.5"},
		{"API_ADDRESS=ai.example.com/v1", "holds a path: write API_ADDRESS=ai.example.com"},
		{"API_ADDRESS=ai example", "line 1: API_ADDRESS=ai example is not a host name or an IP address"},
		{"API_ADDRESS=https://user:___probe___password@ai.example.com", "write API_ADDRESS=ai.example.com"},
	} {
		settings, err := ParseAdministratorConfig("/etc/x/config.env", scenario.line+"\n")
		if err != nil {
			t.Fatal(err)
		}
		err = settings.Check()
		if err == nil || !strings.Contains(err.Error(), scenario.want) {
			t.Errorf("%s: want %q, got %v", scenario.line, scenario.want, err)
		}
		if err != nil && strings.Contains(err.Error(), "___probe___password") {
			t.Errorf("the refusal shows a password: %v", err)
		}
	}
	for line, want := range map[string]string{
		"API_ADDRESS=ai.example.com": "ai.example.com", "API_ADDRESS=10.0.0.5": "10.0.0.5",
		"API_ADDRESS=fd00::10": "fd00::10", "API_ADDRESS=[fd00::10]": "fd00::10", "API_ADDRESS=": "",
	} {
		settings, err := ParseAdministratorConfig("/etc/x/config.env", line+"\n")
		if err == nil {
			err = settings.Check()
		}
		if err != nil || settings.Values["API_ADDRESS"] != want {
			t.Errorf("%s: %q %v", line, settings.Values["API_ADDRESS"], err)
		}
	}
}

// TestTheGeneratedFileOfTheReleaseBeforeIsReadUnderTheNewNames: an update
// starts from the generated files the release before wrote. What this release
// writes holds the earlier names too, because an update that is taken back
// runs the release before with the files as they are.
func TestTheGeneratedFileOfTheReleaseBeforeIsReadUnderTheNewNames(t *testing.T) {
	machine := newTestMachine(t)
	layout := Layout{Directory: testDirectory}
	if err := machine.Directory(layout.DataDirectory(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := machine.WriteFile(layout.EnvironmentFile(), []byte("CONTAINER_ENGINE=docker\nINFERENCE_PORT=8443\nCONTROL_PLANE_PORT=9443\nDISTRIBUTION_BASE_URL=https://mirror.example.test\nTRUSTED_PROXY_ADDRESSES_INFERENCE_PORT=10.0.0.10\nTRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT=\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := machine.WriteComposeEnvironment(layout, true); err != nil {
		t.Fatal(err)
	}
	content := machine.read(t, layout.EnvironmentFile())
	for _, want := range []string{
		"API_HTTPS_PORT=8443\n", "ADMIN_HTTPS_PORT=9443\n", "SOFTWARE_RELEASE_URL=https://mirror.example.test\n", "API_TRUSTED_PROXY_ADDRESSES=10.0.0.10\n",
		"\nINFERENCE_PORT=8443\n", "\nCONTROL_PLANE_PORT=9443\n", "DISTRIBUTION_BASE_URL=https://mirror.example.test\n",
		"TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT=10.0.0.10\n", "TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT=\n",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("%s lacks %q:\n%s", layout.EnvironmentFile(), want, content)
		}
	}
	values, err := machine.ReadEnvironment(layout.EnvironmentFile())
	if err != nil {
		t.Fatal(err)
	}
	for earlier, name := range renamedSettings {
		if _, still := values[earlier]; still {
			t.Errorf("the values as read still name %s, which is %s", earlier, name)
		}
	}
}

// TestTheVariablesOfAnInstallAreTakenUnderTheEarlierNamesToo: a provisioning
// script that sets an earlier name before sh keeps working.
func TestTheVariablesOfAnInstallAreTakenUnderTheEarlierNamesToo(t *testing.T) {
	environment := map[string]string{"INFERENCE_PORT": "8443", "CONTROL_PLANE_PORT": "9443", "ADMIN_HTTPS_PORT": "9444",
		"API_GATEWAY_PUBLIC_BASE_URL": "https://ai.example.com:8443"}
	settings := SettingsFromEnvironment(func(name string) (string, bool) { value, set := environment[name]; return value, set })
	for name, want := range map[string]string{"API_HTTPS_PORT": "8443", "ADMIN_HTTPS_PORT": "9444", "API_ADDRESS": "ai.example.com"} {
		if settings[name] != want {
			t.Errorf("%s is %q, want %q", name, settings[name], want)
		}
	}
	if len(settings) != 3 {
		t.Errorf("the settings are %v", settings)
	}
}
