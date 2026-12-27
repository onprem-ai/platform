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

func TestTheSettingsAreWrittenIntoTheConfigFileAndTheRestStays(t *testing.T) {
	for name, scenario := range map[string]struct {
		content, want string
		values        map[string]string
	}{
		"a line is replaced where it stands, also under its earlier name": {
			content: "# ours\nCONTROL_PLANE_ADDRESS=10.0.4.9\n\nHTTPS_PROXY=http://proxy.example.com:3128\n",
			values:  map[string]string{"NODE_CONNECT_ADDRESS": "10.0.4.10"},
			want:    "# ours\nNODE_CONNECT_ADDRESS=10.0.4.10\n\nHTTPS_PROXY=http://proxy.example.com:3128\n",
		},
		"two lines of one setting become one": {
			content: "API_GATEWAY_PUBLIC_BASE_URL=https://old.example.com\nAPI_ADDRESS = old.example.com\nLOGIN_METHODS=local\n",
			values:  map[string]string{"API_ADDRESS": "ai.example.com"},
			want:    "API_ADDRESS=ai.example.com\nLOGIN_METHODS=local\n",
		},
		"a new line goes below its commented example": {
			content: "# The address that API clients use.\n#API_ADDRESS=ai.example.com\n\n# The port.\n#API_HTTPS_PORT=443\n",
			values:  map[string]string{"API_ADDRESS": "10.0.4.10", "API_HTTPS_PORT": "8443"},
			want:    "# The address that API clients use.\n#API_ADDRESS=ai.example.com\nAPI_ADDRESS=10.0.4.10\n\n# The port.\n#API_HTTPS_PORT=443\nAPI_HTTPS_PORT=8443\n",
		},
		"without an example it goes to the end": {
			content: "LOGIN_METHODS=local",
			values:  map[string]string{"ADMIN_ADDRESS": "admin.example.com", "API_ADDRESS": "ai.example.com"},
			want:    "LOGIN_METHODS=local\nADMIN_ADDRESS=admin.example.com\nAPI_ADDRESS=ai.example.com\n",
		},
		"an empty value removes the line": {
			content: "CONTROL_PLANE_ADDRESS=10.0.4.9\nLOGIN_METHODS=local\n",
			values:  map[string]string{"NODE_CONNECT_ADDRESS": "", "API_ADDRESS": ""},
			want:    "LOGIN_METHODS=local\n",
		},
		"continued lines and the line ends of the file are kept": {
			content: "NO_PROXY=10.0.0.0/8,\\\r\n.example.com\r\nAPI_ADDRESS=\\\r\nold.example.com\r\n",
			values:  map[string]string{"API_ADDRESS": "ai.example.com"},
			want:    "NO_PROXY=10.0.0.0/8,\\\r\n.example.com\r\nAPI_ADDRESS=ai.example.com\r\n",
		},
		"an empty file": {values: map[string]string{"API_ADDRESS": "ai.example.com"}, want: "API_ADDRESS=ai.example.com\n"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := configFileWithSettings(scenario.content, scenario.values); got != scenario.want {
				t.Errorf("got\n%q\nwant\n%q", got, scenario.want)
			}
		})
	}
}

// updateFromTheReleaseBefore is an update of a machine whose addresses are in
// the database, as answer says, and whose generated files hold the earlier
// names only.
func updateFromTheReleaseBefore(t *testing.T, answer string) (*Updater, *testMachine, *engine.Fake, UpdateRequest) {
	t.Helper()
	updater, machine, docker, sha := installedForUpdate(t)
	docker.Answer = func(operation string) string {
		if strings.Contains(operation, storedAddressesModule) {
			return "a line of the container's own log\n" + answer + "\n"
		}
		return ""
	}
	if err := machine.WriteFile(updater.Layout.EnvironmentFile(), []byte("INFERENCE_PORT=443\nCONTROL_PLANE_PORT=3443\nDISTRIBUTION_BASE_URL="+updater.Distribution.BaseURL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := machine.WriteFile(updater.Layout.SettingsFile(), []byte("DATABASE_URL=___probe___\nCONTROL_PLANE_ADDRESS=10.0.4.9\nMINIMUM_TLS_VERSION_INFERENCE_PORT=1.3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	machine.withConfigFile(t, updater.Layout, "# ours\nCONTROL_PLANE_ADDRESS=10.0.4.9\nMINIMUM_TLS_VERSION_INFERENCE_PORT=1.3\nDISTRIBUTION_BASE_URL="+updater.Distribution.BaseURL+"\n")
	return updater, machine, docker, UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}
}

const addressesInDatabase = `{"addresses_come_from_config_file": false, "control_plane_address": "10.0.4.10",
"api_gateway_public_base_url": "https://ai.example.com", "api_gateway_lan_base_url": null}`

// TestAnUpdateMovesTheAddressesIntoTheConfigFile: the address in effect was
// the database's, so it wins over the file's older line.
func TestAnUpdateMovesTheAddressesIntoTheConfigFile(t *testing.T) {
	updater, machine, docker, request := updateFromTheReleaseBefore(t, strings.ReplaceAll(addressesInDatabase, "\n", " "))
	if err := updater.Update(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	callOrder(t, docker, "run init", "run edge-certificate-writer python -m "+storedAddressesModule, "start")
	layout := updater.Layout
	if config := machine.read(t, layout.AdministratorConfigFile()); !strings.HasPrefix(config, "# ours\nNODE_CONNECT_ADDRESS=10.0.4.10\nMINIMUM_TLS_VERSION_INFERENCE_PORT=1.3\n") ||
		!strings.HasSuffix(config, "\nAPI_ADDRESS=ai.example.com\n") {
		t.Errorf("the config file:\n%s", config)
	}
	services := machine.read(t, layout.SettingsFile())
	for _, want := range []string{"DATABASE_URL=___probe___", "CONTROL_PLANE_ADDRESS=10.0.4.9", "API_ADDRESS=ai.example.com", "NODE_CONNECT_ADDRESS=10.0.4.10", "API_MINIMUM_TLS_VERSION=1.3", "MINIMUM_TLS_VERSION_INFERENCE_PORT=1.3"} {
		if !strings.Contains("\n"+services, "\n"+want+"\n") {
			t.Errorf("the services' settings lack %s:\n%s", want, services)
		}
	}
	if machine.Exists(layout.AddressesFromUpdateFile()) {
		t.Error("the addresses still wait")
	}
	message := readStatus(t, machine, layout).Message
	if !strings.HasPrefix(message, "The control plane runs 4.5.1 (was 4.5.0). This machine's addresses are now settings of its config file ") ||
		!strings.Contains(message, ": API_ADDRESS=ai.example.com, NODE_CONNECT_ADDRESS=10.0.4.10.") || strings.Contains(message, "not applied") ||
		!strings.Contains(message, "NODE_CONNECT_ADDRESS=10.0.4.9") {
		t.Errorf("message %q", message)
	}
	operator := Operator{Layout: layout, Machine: machine.Machine, Stack: docker}
	if result, err := operator.Apply(context.Background()); err != nil {
		t.Fatal(err)
	} else if after := machine.read(t, layout.SettingsFile()); !strings.Contains(after, "\nAPI_ADDRESS=ai.example.com\n") {
		t.Errorf("config apply after the update (%+v) lost the address:\n%s", result, after)
	}
}

// TestTheUpdateJobLeavesTheConfigFileToTheKeeper: the job's container cannot
// write it. Until the keeper has, every command counts the moved addresses.
func TestTheUpdateJobLeavesTheConfigFileToTheKeeper(t *testing.T) {
	updater, machine, docker, request := updateFromTheReleaseBefore(t, strings.ReplaceAll(addressesInDatabase, "\n", " "))
	updater.InJob = true
	layout := updater.Layout
	before := machine.read(t, layout.AdministratorConfigFile())
	if err := updater.Update(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if machine.read(t, layout.AdministratorConfigFile()) != before {
		t.Error("the update job wrote the config file")
	}
	settings, _, err := machine.ReadAdministratorConfig(layout)
	if err != nil || settings.Values["API_ADDRESS"] != "ai.example.com" || settings.Values["NODE_CONNECT_ADDRESS"] != "10.0.4.10" {
		t.Errorf("settings %v %v", settings.Values, err)
	}
	if message := readStatus(t, machine, layout).Message; strings.Contains(message, "not applied") {
		t.Errorf("message %q", message)
	}
	if err := machine.WriteFile(layout.AdministratorConfigHelpFile(), []byte("# the release before's\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	docker.Services = []engine.ServiceState{{Service: "backend", State: "running", Health: "healthy"}}
	keeper := &Keeper{Layout: layout, Machine: machine.Machine, Stack: docker}
	if err := keeper.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if config := machine.read(t, layout.AdministratorConfigFile()); !strings.Contains(config, "\nNODE_CONNECT_ADDRESS=10.0.4.10\n") || !strings.Contains(config, "\nAPI_ADDRESS=ai.example.com\n") {
		t.Errorf("the keeper did not write the addresses:\n%s", config)
	}
	if machine.Exists(layout.AddressesFromUpdateFile()) {
		t.Error("the addresses still wait")
	}
	if machine.read(t, layout.AdministratorConfigHelpFile()) != string(AdministratorConfigHelpContent()) {
		t.Error("config-help.env is still the release before's")
	}
}

// TestAnUpdateSaysWhichAddressLinesItRemoves: the release before reads the
// address lines of the file at its first start only. A line written later had
// no effect, so the update does not bring it into effect; it says so.
func TestAnUpdateSaysWhichAddressLinesItRemoves(t *testing.T) {
	updater, machine, _, request := updateFromTheReleaseBefore(t,
		`{"addresses_come_from_config_file": false, "control_plane_address": null, "api_gateway_public_base_url": null, "api_gateway_lan_base_url": null}`)
	layout := updater.Layout
	machine.withConfigFile(t, layout, "API_GATEWAY_PUBLIC_BASE_URL=https://ai.example.com:8443\nCONTROL_PLANE_ADDRESS=10.0.4.9\nMINIMUM_TLS_VERSION_INFERENCE_PORT=1.3\nDISTRIBUTION_BASE_URL="+updater.Distribution.BaseURL+"\n")
	if err := machine.WriteFile(layout.AdministratorConfigHelpFile(), []byte("# the release before's\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := updater.Update(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if config := machine.read(t, layout.AdministratorConfigFile()); strings.Contains(config, "ADDRESS") || !strings.HasPrefix(config, "MINIMUM_TLS_VERSION_INFERENCE_PORT=1.3\n") {
		t.Errorf("the config file:\n%s", config)
	}
	message := readStatus(t, machine, layout).Message
	for _, want := range []string{"API_ADDRESS=ai.example.com", "NODE_CONNECT_ADDRESS=10.0.4.9", "had no effect", "removed", "sudo onprem-ai-ctl config apply"} {
		if !strings.Contains(message, want) {
			t.Errorf("the message lacks %q: %q", want, message)
		}
	}
	if len(message) > 1000 {
		t.Errorf("the message has %d characters", len(message))
	}
	if machine.read(t, layout.AdministratorConfigHelpFile()) != string(AdministratorConfigHelpContent()) {
		t.Error("config-help.env is still the release before's")
	}
}

// TestAnUpdateThatGoesBackMovesNoAddress: the release before reads its own
// files as they were.
func TestAnUpdateThatGoesBackMovesNoAddress(t *testing.T) {
	updater, machine, docker, request := updateFromTheReleaseBefore(t, strings.ReplaceAll(addressesInDatabase, "\n", " "))
	layout := updater.Layout
	config, services := machine.read(t, layout.AdministratorConfigFile()), machine.read(t, layout.SettingsFile())
	failStarts(docker, 1)
	var failure *UpdateFailure
	if err := updater.Update(context.Background(), request); !errors.As(err, &failure) || failure.Phase != PhaseRolledBack {
		t.Fatalf("want an update that went back, got %v", err)
	}
	if machine.read(t, layout.AdministratorConfigFile()) != config || machine.read(t, layout.SettingsFile()) != services || machine.Exists(layout.AddressesFromUpdateFile()) {
		t.Errorf("something of the new release stayed:\n%s\n%s", machine.read(t, layout.AdministratorConfigFile()), machine.read(t, layout.SettingsFile()))
	}
}

// TestAnUpdateThatCannotReadTheAddressesStopsBeforeTheSwitch: it must not
// lose them.
func TestAnUpdateThatCannotReadTheAddressesStopsBeforeTheSwitch(t *testing.T) {
	for name, answer := range map[string]string{"no answer": "", "not JSON": `{"addresses_come_from`, "no host": `{"api_gateway_public_base_url": "https://"}`} {
		t.Run(name, func(t *testing.T) {
			updater, machine, docker, request := updateFromTheReleaseBefore(t, answer)
			var failure *UpdateFailure
			if err := updater.Update(context.Background(), request); !errors.As(err, &failure) || failure.Phase != PhaseFailed || failure.Cause != CauseUnexpected {
				t.Fatalf("want an update that stopped, got %v", err)
			}
			if !strings.Contains(failure.Message, "this machine's addresses could not be moved") ||
				!strings.Contains(machine.read(t, updater.Layout.ComposeFile()), "4.5.0") {
				t.Errorf("message %q, calls %v", failure.Message, docker.Calls)
			}
			// The release before refuses the database of the new one at its next
			// start, so the database is put back before the update ends.
			callOrder(t, docker, "run init", "stop", "start postgres", restoreCall, "start")
			if status := readStatus(t, machine, updater.Layout); status.Phase != PhaseFailed || machine.Exists(updater.Layout.AddressesFromUpdateFile()) {
				t.Errorf("status %+v", status)
			}
		})
	}
}

// TestAnUpdateThatCannotSwitchPutsTheDatabaseBack: the switch keeps the release
// before first, and here that already fails.
func TestAnUpdateThatCannotSwitchPutsTheDatabaseBack(t *testing.T) {
	updater, machine, docker, request := updateFromTheReleaseBefore(t, strings.ReplaceAll(addressesInDatabase, "\n", " "))
	layout := updater.Layout
	services := machine.read(t, layout.SettingsFile())
	if err := os.MkdirAll(filepath.Join(machine.Path(layout.PreviousComposeFile()), "in the way"), 0o755); err != nil {
		t.Fatal(err)
	}
	var failure *UpdateFailure
	if err := updater.Update(context.Background(), request); !errors.As(err, &failure) || failure.Phase != PhaseFailed {
		t.Fatalf("want an update that stopped, got %v", err)
	}
	callOrder(t, docker, "run init", "run edge-certificate-writer", "stop", "start postgres", restoreCall, "start")
	if !strings.Contains(failure.Message, "4.5.0 keeps serving") || !strings.Contains(machine.read(t, layout.ComposeFile()), "4.5.0") ||
		machine.read(t, layout.SettingsFile()) != services || machine.Exists(layout.AddressesFromUpdateFile()) {
		t.Errorf("message %q", failure.Message)
	}
}

// TestAnUpdateThatCannotPutItsFilesBackLeavesTheReleaseRunning: with a full
// disk, stopping first would leave nothing that serves.
func TestAnUpdateThatCannotPutItsFilesBackLeavesTheReleaseRunning(t *testing.T) {
	updater, machine, docker, request := updateFromTheReleaseBefore(t, "")
	settings := machine.Path(updater.Layout.SettingsFile())
	docker.Answer = func(operation string) string {
		if strings.Contains(operation, storedAddressesModule) {
			if err := errors.Join(os.Remove(settings), os.MkdirAll(filepath.Join(settings, "in the way"), 0o755)); err != nil {
				t.Error(err)
			}
		}
		return ""
	}
	var failure *UpdateFailure
	if err := updater.Update(context.Background(), request); !errors.As(err, &failure) || failure.Phase != PhaseFailed {
		t.Fatalf("want an update that stopped, got %v", err)
	}
	if slices.Contains(docker.Calls, "stop") || slices.Contains(docker.Calls, "start") {
		t.Errorf("the release before was stopped: %q", docker.Calls)
	}
	for _, want := range []string{"It keeps serving", "restore the save ", testRequestID} {
		if !strings.Contains(failure.Message, want) {
			t.Errorf("the message lacks %q: %s", want, failure.Message)
		}
	}
}

func TestTheStoredAddressesAsSettings(t *testing.T) {
	for name, scenario := range map[string]struct {
		stored           storedAddresses
		port             int
		api, node, notes string
	}{
		"nothing was set": {port: 443},
		"the port has its own setting": {
			stored: storedAddresses{APIGatewayPublicURL: "https://ai.example.com:8443"}, port: 8443, api: "ai.example.com"},
		"another port than this machine's": {
			stored: storedAddresses{APIGatewayPublicURL: "https://ai.example.com"}, port: 8443, api: "ai.example.com",
			notes: "the API gateway's public base URL was https://ai.example.com; the API's address is shown as https://ai.example.com:8443 now"},
		"plain http and a path": {
			stored: storedAddresses{APIGatewayPublicURL: "http://ai.example.com/llm"}, port: 443, api: "ai.example.com",
			notes: "the API gateway's public base URL was http://ai.example.com/llm; the API's address is shown as https://ai.example.com now"},
		"only a LAN URL set by hand": {
			stored: storedAddresses{APIGatewayManualLANURL: "https://10.0.4.10", ControlPlaneAddress: "10.0.4.10"}, port: 443, api: "10.0.4.10", node: "10.0.4.10"},
		"both URLs": {
			stored: storedAddresses{APIGatewayPublicURL: "https://ai.example.com", APIGatewayManualLANURL: "https://10.0.4.10"}, port: 443, api: "ai.example.com",
			notes: "the LAN base URL https://10.0.4.10 is not shown any more: this machine's own addresses are detected and always shown. The certificate the control plane makes keeps its host name; with a certificate of your own, nothing changes"},
	} {
		t.Run(name, func(t *testing.T) {
			values, notes, err := scenario.stored.settings(scenario.port)
			if err != nil || values["API_ADDRESS"] != scenario.api || values["NODE_CONNECT_ADDRESS"] != scenario.node || strings.Join(notes, "|") != scenario.notes {
				t.Errorf("got %v %q %v", values, notes, err)
			}
		})
	}
}

// TestAnUpdateNamesTheEditsItDoesNotApply: an update changes the release and
// no setting.
func TestAnUpdateNamesTheEditsItDoesNotApply(t *testing.T) {
	updater, machine, _, sha := installedForUpdate(t)
	machine.withConfigFile(t, updater.Layout, "ADMIN_HTTPS_PORT=9443\nSOFTWARE_RELEASE_URL="+updater.Distribution.BaseURL+"\n")
	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: sha, UpdateRequestID: testRequestID}); err != nil {
		t.Fatal(err)
	}
	if message := readStatus(t, machine, updater.Layout).Message; !strings.Contains(message, "are not applied yet: ADMIN_HTTPS_PORT. To apply them, run sudo onprem-ai-ctl config apply") {
		t.Errorf("message %q", message)
	}
	if compose := machine.read(t, updater.Layout.EnvironmentFile()); !strings.Contains(compose, "\nADMIN_HTTPS_PORT=3443\n") {
		t.Errorf("the update applied the edit:\n%s", compose)
	}
}

// The header of a file that an earlier release wrote says that no page writes
// the file, and names a command that is gone. Whoever writes a line replaces it.
func TestAWrittenLineReplacesTheHeaderOfAnEarlierRelease(t *testing.T) {
	for _, release := range []string{"5.7.0", "5.8.1"} {
		header, err := os.ReadFile(filepath.Join("testdata", "config-file-headers", release+".env"))
		if err != nil {
			t.Fatal(err)
		}
		const lines = "# ___probe___ my own comment\nAPI_HTTPS_PORT=8443\nLOGIN_METHODS=oidc\n"
		values := map[string]string{"API_HTTPS_PORT": "9443"}
		want := configFileHeader + strings.Replace(lines, "8443", "9443", 1)
		if got := configFileWithSettings(string(header)+lines, values); got != want {
			t.Errorf("%s: got:\n%s", release, got)
		}
		windows := strings.ReplaceAll(string(header)+lines, "\n", "\r\n")
		if got := configFileWithSettings(windows, values); got != strings.ReplaceAll(want, "\n", "\r\n") {
			t.Errorf("%s with Windows line ends: got:\n%q", release, got)
		}
		// A header somebody edited is the administrator's text.
		edited := strings.Replace(string(header), "# To change a setting", "# ___probe___ ask the network team first\n# To change a setting", 1)
		if got := configFileWithSettings(edited+lines, values); got != edited+strings.Replace(lines, "8443", "9443", 1) {
			t.Errorf("%s, edited: got:\n%s", release, got)
		}
	}
}
