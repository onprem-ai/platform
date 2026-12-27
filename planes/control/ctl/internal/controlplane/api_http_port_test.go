package controlplane

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestTheConfigFileOpensPlainHTTPOnlyWithItsSwitch(t *testing.T) {
	for name, scenario := range map[string]struct {
		file     string
		port     int
		note     string
		mistakes []string
	}{
		"nothing set":                     {file: "", port: 0},
		"HTTPS only, written out":         {file: "API_TLS_MODE=https-only\n", port: 0},
		"switched on, the default port":   {file: "API_TLS_MODE=allow-http\n", port: 80},
		"switched on, a port of its own":  {file: "API_TLS_MODE=allow-http\nAPI_HTTP_PORT=8080\n", port: 8080},
		"the port alone opens nothing":    {file: "API_HTTP_PORT=8080\n", port: 0, note: "line 1: API_HTTP_PORT=8080 opens no port, because plain HTTP is off. To switch it on, add the line API_TLS_MODE=allow-http"},
		"the port with HTTPS only":        {file: "API_TLS_MODE=https-only\nAPI_HTTP_PORT=443\n", port: 0, note: "line 2: API_HTTP_PORT=443 opens no port, because plain HTTP is off. To switch it on, write API_TLS_MODE=allow-http in line 1"},
		"an unknown mode":                 {file: "API_TLS_MODE=http\n", mistakes: []string{"line 1: API_TLS_MODE=http is not a mode: write https-only or allow-http"}},
		"no port":                         {file: "API_TLS_MODE=allow-http\nAPI_HTTP_PORT=http\n", mistakes: []string{"line 2: API_HTTP_PORT=http is not a port: write a number from 1 to 65535"}},
		"the port of HTTPS":               {file: "API_TLS_MODE=allow-http\nAPI_HTTPS_PORT=80\n", mistakes: []string{"API_HTTP_PORT and API_HTTPS_PORT are both 80: give them two ports, because one is plain HTTP and the other HTTPS"}},
		"the port of the web UI":          {file: "API_TLS_MODE=allow-http\nAPI_HTTP_PORT=3443\n", mistakes: []string{"API_HTTP_PORT and ADMIN_HTTPS_PORT are both 3443: give them two ports, because one is plain HTTP and the other HTTPS"}},
		"the port of the inference nodes": {file: "API_TLS_MODE=allow-http\nAPI_HTTP_PORT=8444\nNODE_CONNECT_HTTPS_PORT=8444\n", mistakes: []string{"API_HTTP_PORT and NODE_CONNECT_HTTPS_PORT are both 8444: give them two ports, because one is plain HTTP and the other HTTPS"}},
	} {
		t.Run(name, func(t *testing.T) {
			settings, err := ParseAdministratorConfig("/etc/onprem-ai/control-plane/config.env", scenario.file)
			if err != nil {
				t.Fatal(err)
			}
			environment := ComposeEnvironment{APIHTTPSPort: settings.apiPort()}
			err = settings.ApplyToCompose(&environment)
			if scenario.mistakes != nil {
				var refusal *ConfigFileError
				if !errors.As(err, &refusal) || !slices.Equal(refusal.Mistakes, scenario.mistakes) {
					t.Fatalf("got %v, want %q", err, scenario.mistakes)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if environment.APIHTTPPort != scenario.port || slices.Contains(environment.PublishedPorts(), 8080) != (scenario.port == 8080) {
				t.Errorf("port %d, published %v; want %d", environment.APIHTTPPort, environment.PublishedPorts(), scenario.port)
			}
			if notes := strings.Join(settings.WithoutEffect, "\n"); notes != scenario.note {
				t.Errorf("note %q, want %q", notes, scenario.note)
			}
		})
	}
}

// TestApplySaysWhatPlainHTTPMeans: where it is switched on, the administrator
// reads that keys and prompts are not encrypted.
func TestApplySaysWhatPlainHTTPMeans(t *testing.T) {
	operator, machine, _ := installedOperator(t)
	var said []string
	operator.Say = func(format string, arguments ...any) { said = append(said, fmt.Sprintf(format, arguments...)) }
	for _, step := range []struct {
		name, file, generated string
		says                  []string
	}{
		{"the port alone", "ADMIN_HTTPS_PORT=9443\nAPI_HTTP_PORT=8080\n", "", []string{"API_HTTP_PORT=8080 opens no port", "No setting changed"}},
		{"on", "ADMIN_HTTPS_PORT=9443\nAPI_HTTP_PORT=8080\nAPI_TLS_MODE=allow-http\n", "\nAPI_HTTP_PORT=8080\n",
			[]string{"Plain HTTP is on: the API answers on port 8080 too, without encryption. API keys, prompts and answers can be read on the network."}},
		{"another port", "ADMIN_HTTPS_PORT=9443\nAPI_TLS_MODE=allow-http\n", "\nAPI_HTTP_PORT=80\n",
			[]string{"The plain HTTP port of the API is 80 now, and no longer 8080: change the base URL of every API client that uses port 8080."}},
		{"off", "ADMIN_HTTPS_PORT=9443\n", "",
			[]string{"Plain HTTP is off: port 80 is closed. An API client that used it needs an https:// base URL."}},
	} {
		said = nil
		machine.withConfigFile(t, operator.Layout, step.file)
		if _, err := operator.Apply(context.Background()); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		compose := machine.read(t, operator.Layout.EnvironmentFile())
		if step.generated == "" && strings.Contains(compose, "API_HTTP_PORT") || !strings.Contains(compose, step.generated) {
			t.Errorf("%s: the generated file:\n%s", step.name, compose)
		}
		for _, want := range step.says {
			if !strings.Contains(strings.Join(said, "\n"), want) {
				t.Errorf("%s: apply does not say %q:\n%s", step.name, want, strings.Join(said, "\n"))
			}
		}
		// An update and a start write the file from the one before.
		kept, err := machine.ComposeEnvironmentFor(operator.Layout, true)
		if err != nil || strings.Contains(string(kept.Render()), "API_HTTP_PORT") != (step.generated != "") {
			t.Errorf("%s: a later write of the file loses the port: %v\n%s", step.name, err, kept.Render())
		}
		if strings.Contains(machine.read(t, operator.Layout.SettingsFile()), "API_HTTP_PORT") {
			t.Errorf("%s: the control plane would restart, and every inference node lose its connection for a moment", step.name)
		}
	}
}

func TestAPlainHTTPPortThatIsNotFreeIsAMistakeOfTheConfigFile(t *testing.T) {
	for name, scenario := range map[string]struct{ before, file, mistake string }{
		"another program has the default port": {"ADMIN_HTTPS_PORT=9443\n", "ADMIN_HTTPS_PORT=9443\nAPI_TLS_MODE=allow-http\n",
			"line 2: API_HTTP_PORT=80: the program ___probe___ (process 812) uses this port on this machine. Stop it, or give API_HTTP_PORT another port"},
		"inference nodes still use it": {"API_HTTPS_PORT=8443\n", "API_HTTPS_PORT=8443\nAPI_TLS_MODE=allow-http\nAPI_HTTP_PORT=443\n",
			"line 3: API_HTTP_PORT cannot be 443 now"},
	} {
		t.Run(name, func(t *testing.T) {
			operator, machine, _ := installedOperator(t)
			machine.PortHolder = func(port int) (string, bool) { return "the program ___probe___ (process 812)", port == 80 }
			operator.Machine = machine.Machine
			machine.withConfigFile(t, operator.Layout, scenario.before)
			if _, err := operator.Apply(context.Background()); err != nil {
				t.Fatal(err)
			}
			before := machine.read(t, operator.Layout.EnvironmentFile())
			machine.withConfigFile(t, operator.Layout, scenario.file)

			_, err := operator.Apply(context.Background())

			if err == nil || !strings.Contains(err.Error(), scenario.mistake) {
				t.Errorf("got %v, want %q", err, scenario.mistake)
			}
			if after := machine.read(t, operator.Layout.EnvironmentFile()); after != before {
				t.Errorf("the refused file changed the settings:\n%s", after)
			}
		})
	}
}

func TestTheReportShowsThePlainHTTPPortOnlyWhileItIsOpen(t *testing.T) {
	operator, machine, _ := installedOperator(t)
	words := func(value *string) string {
		if value == nil {
			return "-"
		}
		return *value
	}
	shown := func() string {
		t.Helper()
		report, err := operator.ReadSettings()
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for _, setting := range report.Settings {
			if setting.Name != "API_TLS_MODE" && setting.Name != "API_HTTP_PORT" {
				continue
			}
			line := words(setting.Value) + " " + setting.Source
			if setting.NotApplied {
				line += " then " + words(setting.ValueAfterApply)
			}
			lines = append(lines, line)
		}
		return strings.Join(lines, ", ") + fmt.Sprintf(", %d notes", len(report.LinesWithoutEffect))
	}
	for _, step := range []struct{ name, file, waiting, applied string }{
		{"off", "", "https-only default, - default, 0 notes", "https-only default, - default, 0 notes"},
		{"the port alone", "API_HTTP_PORT=8080\n", "https-only default, - default, 1 notes", "https-only default, - default, 1 notes"},
		{"on", "API_TLS_MODE=allow-http\n", "https-only default then allow-http, - default then 80, 0 notes", "allow-http config-file, 80 default, 0 notes"},
		{"another port", "API_TLS_MODE=allow-http\nAPI_HTTP_PORT=8080\n", "allow-http config-file, 80 default then 8080, 0 notes", "allow-http config-file, 8080 config-file, 0 notes"},
		{"off again", "", "allow-http set-before then https-only, 8080 set-before then -, 0 notes", "https-only default, - default, 0 notes"},
	} {
		machine.withConfigFile(t, operator.Layout, "ADMIN_HTTPS_PORT=9443\n"+step.file)
		if got := shown(); step.name != "off" && got != step.waiting {
			t.Errorf("%s, before apply: %s\nwant %s", step.name, got, step.waiting)
		}
		if _, err := operator.Apply(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := shown(); got != step.applied {
			t.Errorf("%s, applied: %s\nwant %s", step.name, got, step.applied)
		}
	}
}
