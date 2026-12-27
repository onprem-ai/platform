package controlplane

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// ports is a machine's ports in short: API, own node port, previous, listener.
func ports(api, node, previous, listener int) ComposeEnvironment {
	return ComposeEnvironment{APIHTTPSPort: api, AdminHTTPSPort: 3443, NodeConnectHTTPSPort: node,
		PreviousNodeConnectHTTPSPort: previous, PreviousNodeConnectPortListener: listener}
}

func TestAChangeOfThePortInferenceNodesUseKeepsThePortBeforeOpen(t *testing.T) {
	for name, scenario := range map[string]struct {
		before        ComposeEnvironment
		api, node     int
		after         ComposeEnvironment
		mistake       string
		published     []int
		saidOnPort443 string
	}{
		"nothing changes": {before: ports(443, 0, 0, 0), api: 443, node: 443, after: ports(443, 0, 0, 0), published: []int{443, 3443}},
		"the shared port moves: API clients keep it too":          {before: ports(443, 0, 0, 0), api: 8443, node: 8443, after: ports(8443, 0, 443, 443), published: []int{8443, 3443, 443}},
		"nodes get their own port: the API port takes them still": {before: ports(443, 0, 0, 0), api: 443, node: 8444, after: ports(443, 8444, 443, 0), published: []int{443, 3443, 8444}},
		"nodes go back to the API port":                           {before: ports(443, 8444, 0, 0), api: 443, node: 443, after: ports(443, 0, 8444, 444), published: []int{443, 3443, 8444}},
		"the API leaves the port its nodes stay on":               {before: ports(443, 0, 0, 0), api: 8443, node: 443, after: ports(8443, 443, 0, 0), published: []int{8443, 3443, 443}},
		"the API moves alone":                                     {before: ports(443, 8444, 0, 0), api: 9443, node: 8444, after: ports(9443, 8444, 0, 0), published: []int{9443, 3443, 8444}},
		"the nodes' own port moves":                               {before: ports(443, 8444, 0, 0), api: 443, node: 8445, after: ports(443, 8445, 8444, 444), published: []int{443, 3443, 8445, 8444}},
		"back to the port before while nodes still move":          {before: ports(8443, 0, 443, 443), api: 443, node: 443, after: ports(443, 0, 8443, 443), published: []int{443, 3443, 8443}},
		"applied again":                                           {before: ports(8443, 0, 443, 443), api: 8443, node: 8443, after: ports(8443, 0, 443, 443), published: []int{8443, 3443, 443}},
		"the API leaves a port that nodes still move away from":   {before: ports(443, 8444, 443, 0), api: 9443, node: 8444, after: ports(9443, 8444, 443, 443), published: []int{9443, 3443, 8444, 443}},
		"a third port while nodes still move": {before: ports(8443, 0, 443, 443), api: 9443, node: 9443, after: ports(8443, 0, 443, 443), published: []int{8443, 3443, 443},
			mistake: "still moving from port 443 to port 8443"},
	} {
		t.Run(name, func(t *testing.T) {
			after, mistake := scenario.before.withPorts(scenario.api, scenario.node)
			if after != scenario.after {
				t.Errorf("after %+v\nwant  %+v", after, scenario.after)
			}
			if scenario.mistake == "" && mistake != "" || !strings.Contains(mistake, scenario.mistake) {
				t.Errorf("mistake %q, want %q", mistake, scenario.mistake)
			}
			if !slices.Equal(after.PublishedPorts(), scenario.published) {
				t.Errorf("published %v, want %v", after.PublishedPorts(), scenario.published)
			}
		})
	}
}

// TestTheNodePortsStayInTheGeneratedFile: an update and a start write the file
// from the one before, and must not forget the open port.
func TestTheNodePortsStayInTheGeneratedFile(t *testing.T) {
	machine, layout := newTestMachine(t), Layout{Directory: testDirectory}
	if err := machine.WriteFile(layout.EnvironmentFile(), ports(8443, 8444, 443, 443).Render(), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := machine.ComposeEnvironmentFor(layout, true)
	if err != nil {
		t.Fatal(err)
	}
	if got.NodeConnectHTTPSPort != 8444 || got.PreviousNodeConnectHTTPSPort != 443 || got.PreviousNodeConnectPortListener != 443 {
		t.Errorf("kept %+v", got)
	}
	// A service runs when its variable has a value, so none is written empty.
	if content := string(ports(443, 0, 0, 0).Render()); strings.Contains(content, "NODE_CONNECT") {
		t.Errorf("the file names a port that is not set:\n%s", content)
	}
}

// answerPreviousPort makes the control plane answer which inference nodes still
// need the port before.
func answerPreviousPort(docker *engine.Fake, answer string) {
	docker.Answer = func(operation string) string {
		if strings.HasPrefix(operation, "exec backend python -m control_plane.previous_node_connect_port ") {
			return "a line of a library\n" + answer + "\n"
		}
		return ""
	}
}

const twoNodesWait = `{"port": 443, "announced": true, "can_be_closed": false, "address_change": {
 "new_endpoint": "192.0.2.10:8443", "previous_endpoints": ["192.0.2.10:443"], "started_at": "2026-12-20T10:00:00Z",
 "waiting_for_inference_nodes": [
  {"inference_node_id": "1", "display_name": "gpu-a", "connection_status": "connected", "last_contact_at": "2026-12-20T10:00:00Z", "new_endpoint_check": null, "reachable_endpoints": null},
  {"inference_node_id": "2", "display_name": "gpu-b", "connection_status": "lost", "last_contact_at": "2026-12-19T08:30:00Z", "new_endpoint_check": null, "reachable_endpoints": null},
  {"inference_node_id": "3", "display_name": "gpu-c", "connection_status": "connected", "last_contact_at": "2026-12-20T10:00:00Z", "new_endpoint_check": {"checked_at": null, "failure_reason": "___probe___ connection refused"}, "reachable_endpoints": null}]}}`

func oneLine(text string) string { return strings.ReplaceAll(text, "\n", " ") }

func TestApplyOfAnotherPortSaysWhatMovesAndWhatDoesNot(t *testing.T) {
	operator, machine, docker := installedOperator(t)
	var said []string
	operator.Say = func(format string, arguments ...any) { said = append(said, fmt.Sprintf(format, arguments...)) }
	answerPreviousPort(docker, oneLine(twoNodesWait))
	machine.withConfigFile(t, operator.Layout, "ADMIN_HTTPS_PORT=9443\nAPI_HTTPS_PORT=8443\n")

	if _, err := operator.Apply(context.Background()); err != nil {
		t.Fatal(err)
	}

	compose := machine.read(t, operator.Layout.EnvironmentFile())
	for _, want := range []string{"\nAPI_HTTPS_PORT=8443\n", "\nPREVIOUS_NODE_CONNECT_HTTPS_PORT=443\n", "\nPREVIOUS_NODE_CONNECT_PORT_LISTENER=443\n"} {
		if !strings.Contains(compose, want) {
			t.Errorf("the generated file lacks %q:\n%s", want, compose)
		}
	}
	text := strings.Join(said, "\n")
	for _, want := range []string{
		"The port for inference nodes is 8443 now. Port 443 stays open for them until every one has moved.",
		"gpu-a: it moves by itself",
		"gpu-b: no contact since",
		"gpu-c: it cannot reach the new port: ___probe___ connection refused",
		"sudo onprem-ai-node connect --control-plane-addresses 192.0.2.10:8443",
		"API clients do not move by themselves: change their base URL to port 8443 before port 443 closes",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("apply does not say %q:\n%s", want, text)
		}
	}
	status, err := operator.ReadStatus(context.Background())
	if err != nil || status.NodePortChange == nil || len(status.NodePortChange.NotMoved) != 3 || status.NodePortChange.PreviousPort != 443 {
		t.Errorf("status %+v %v", status.NodePortChange, err)
	}
	docker.Services = []engine.ServiceState{{Service: "backend", State: "running", Health: "healthy"}}
	found := map[string]bool{}
	for _, check := range Doctor(context.Background(), docker, machine.Machine, operator.Layout, nil, nil).Checks {
		if node, isNode := strings.CutPrefix(check.Name, "inference node "); isNode {
			found[node] = check.OK
			if !check.OK && !strings.Contains(check.Fix, "sudo onprem-ai-node connect") {
				t.Errorf("no fix: %+v", check)
			}
		}
	}
	if want := map[string]bool{"gpu-a": true, "gpu-b": false, "gpu-c": false}; !maps.Equal(found, want) {
		t.Errorf("doctor's inference nodes %v, want %v", found, want)
	}
}

// TestAPortChangedWhileStoppedKeepsThePortBeforeOpen: the nodes come back on the
// port they know.
func TestAPortChangedWhileStoppedKeepsThePortBeforeOpen(t *testing.T) {
	operator, machine, _ := installedOperator(t)
	if err := operator.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	machine.withConfigFile(t, operator.Layout, "ADMIN_HTTPS_PORT=9443\nNODE_CONNECT_HTTPS_PORT=8444\n")
	if err := operator.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	compose := machine.read(t, operator.Layout.EnvironmentFile())
	if !strings.Contains(compose, "\nNODE_CONNECT_HTTPS_PORT=8444\n") || !strings.Contains(compose, "\nPREVIOUS_NODE_CONNECT_HTTPS_PORT=443\n") ||
		strings.Contains(compose, "PREVIOUS_NODE_CONNECT_PORT_LISTENER") {
		t.Errorf("the API port must take the nodes until they moved:\n%s", compose)
	}
}

// TestAnInstallWithAnotherPortKeepsThePortBeforeOpen: an install applies the
// config file too.
func TestAnInstallWithAnotherPortKeepsThePortBeforeOpen(t *testing.T) {
	installer, machine, _, distribution := newTestInstaller(t)
	options := InstallOptions{Release: "4.5.0", ManifestSHA256: distribution.publish(t, "4.5.0")}
	machine.withConfigFile(t, installer.Layout, "API_HTTPS_PORT=7443\n")
	if _, err := installer.Install(context.Background(), options); err != nil {
		t.Fatal(err)
	}
	if compose := machine.read(t, installer.Layout.EnvironmentFile()); strings.Contains(compose, "PREVIOUS") || !strings.Contains(compose, "\nAPI_HTTPS_PORT=7443\n") {
		t.Errorf("a new install has no port before:\n%s", compose)
	}
	machine.withConfigFile(t, installer.Layout, "API_HTTPS_PORT=8443\n")
	if _, err := installer.Install(context.Background(), options); err != nil {
		t.Fatal(err)
	}
	if compose := machine.read(t, installer.Layout.EnvironmentFile()); !strings.Contains(compose, "\nAPI_HTTPS_PORT=8443\n") || !strings.Contains(compose, "\nPREVIOUS_NODE_CONNECT_HTTPS_PORT=7443\n") {
		t.Errorf("the port before is not kept:\n%s", compose)
	}
}

func TestAPortThatCannotBeUsedNowIsAMistakeOfTheConfigFile(t *testing.T) {
	for name, scenario := range map[string]struct {
		before, file string
		mistakes     []string
	}{
		"another program has the port": {"ADMIN_HTTPS_PORT=9443\n", "ADMIN_HTTPS_PORT=9443\nAPI_HTTPS_PORT=8080\n",
			[]string{"line 2: API_HTTPS_PORT=8080: the program ___probe___ (process 812) uses this port on this machine"}},
		"the control plane's own port is no conflict": {"ADMIN_HTTPS_PORT=9443\nAPI_HTTPS_PORT=8443\n", "ADMIN_HTTPS_PORT=9443\nAPI_HTTPS_PORT=443\n", nil},
		"a third port while inference nodes move": {"API_HTTPS_PORT=8443\n", "API_HTTPS_PORT=7443\n",
			[]string{"line 1: inference nodes are still moving from port 443 to port 8443", "wait until port 443 is closed"}},
		"the admin port on the port still open": {"API_HTTPS_PORT=8443\n", "API_HTTPS_PORT=8443\nADMIN_HTTPS_PORT=443\n",
			[]string{"line 2: ADMIN_HTTPS_PORT cannot be 443 now"}},
		"the admin port as the port of inference nodes": {"ADMIN_HTTPS_PORT=9443\n", "ADMIN_HTTPS_PORT=9443\nNODE_CONNECT_HTTPS_PORT=9443\n",
			[]string{"NODE_CONNECT_HTTPS_PORT and ADMIN_HTTPS_PORT are both 9443"}},
	} {
		t.Run(name, func(t *testing.T) {
			operator, machine, _ := installedOperator(t)
			machine.PortHolder = func(port int) (string, bool) {
				return "the program ___probe___ (process 812)", port == 8080 || port == 443
			}
			operator.Machine = machine.Machine
			machine.withConfigFile(t, operator.Layout, scenario.before)
			if _, err := operator.Apply(context.Background()); err != nil {
				t.Fatal(err)
			}
			before := machine.read(t, operator.Layout.EnvironmentFile())
			machine.withConfigFile(t, operator.Layout, scenario.file)

			_, err := operator.Apply(context.Background())

			if scenario.mistakes == nil {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			for _, want := range scenario.mistakes {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("want %q, got %v", want, err)
				}
			}
			if after := machine.read(t, operator.Layout.EnvironmentFile()); after != before {
				t.Errorf("the refused file changed the settings:\n%s", after)
			}
		})
	}
}

// TestTheKeeperClosesThePortBeforeOnceEveryInferenceNodeMoved, and not earlier.
func TestTheKeeperClosesThePortBeforeOnceEveryInferenceNodeMoved(t *testing.T) {
	fixture := newKeeperFixture(t)
	fixture.withSettings(t)
	fixture.machine.withConfigFile(t, fixture.keeper.Layout, "ADMIN_HTTPS_PORT=9443\nAPI_HTTPS_PORT=8443\n")
	environment := ports(8443, 0, 443, 443)
	environment.AdminHTTPSPort = 9443
	if err := fixture.machine.WriteFile(fixture.keeper.Layout.EnvironmentFile(), environment.Render(), 0o600); err != nil {
		t.Fatal(err)
	}
	round := func(answer string) string {
		t.Helper()
		answerPreviousPort(fixture.fake, oneLine(answer))
		fixture.now = fixture.now.Add(NodePortCheckInterval)
		if _, err := fixture.keeper.Round(context.Background()); err != nil {
			t.Fatal(err)
		}
		return fixture.machine.read(t, fixture.keeper.Layout.EnvironmentFile())
	}

	if compose := round(twoNodesWait); !strings.Contains(compose, "PREVIOUS_NODE_CONNECT_HTTPS_PORT=443") {
		t.Errorf("the port was closed while inference nodes need it:\n%s", compose)
	}
	if compose := round("this is no answer"); !strings.Contains(compose, "PREVIOUS_NODE_CONNECT_HTTPS_PORT=443") || len(fixture.reports) != 1 {
		t.Errorf("an answer that cannot be read must close nothing and be reported: %+v\n%s", fixture.reports, compose)
	}

	fixture.fake.Fail = func(operation string) error {
		if operation == "start-service "+PreviousNodeConnectPortService {
			return errors.New("___probe___ the engine did not answer")
		}
		return nil
	}
	const everyNodeMoved = `{"port": 443, "announced": false, "can_be_closed": true, "address_change": null}`
	if compose := round(everyNodeMoved); !strings.Contains(compose, "PREVIOUS_NODE_CONNECT_HTTPS_PORT=443") {
		t.Errorf("a port that could not be closed must stay recorded:\n%s", compose)
	}
	fixture.fake.Fail = nil
	fixture.fake.Reset()
	if compose := round(everyNodeMoved); strings.Contains(compose, "PREVIOUS") || !strings.Contains(compose, "API_HTTPS_PORT=8443") {
		t.Errorf("the port is not closed:\n%s", compose)
	}
	if !fixture.fake.Ran("start-service " + PreviousNodeConnectPortService) {
		t.Errorf("the port's container was not removed: %v", fixture.fake.Calls)
	}
	fixture.fake.Reset()
	round(everyNodeMoved)
	if fixture.fake.Ran("exec backend") {
		t.Errorf("no change is under way, and the control plane was asked: %v", fixture.fake.Calls)
	}
}

// TestAServiceThatIsSwitchedOffIsNotRepaired: the compose file has the service,
// and this machine's settings give it no container.
func TestAServiceThatIsSwitchedOffIsNotRepaired(t *testing.T) {
	fixture := newKeeperFixture(t)
	fixture.withSettings(t)
	compose := strings.Replace(keeperCompose, "volumes:\n", `  edge-node-connect-port:
    image: "edge"
    restart: on-failure
    deploy:
      replicas: "0${NODE_CONNECT_HTTPS_PORT:+1}"
volumes:
`, 1)
	if err := fixture.machine.WriteFile(fixture.keeper.Layout.ComposeFile(), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	fixture.fake.Services = []engine.ServiceState{{Service: "postgres", State: "running", Health: "healthy"}, {Service: "backend", State: "running", Health: "healthy"}}
	if _, err := fixture.keeper.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fixture.fake.Ran("start") {
		t.Errorf("a switched-off service was started: %v", fixture.fake.Calls)
	}
	if state := fixture.keeper.running(); state != runsWhole {
		t.Errorf("the control plane runs whole, got %v", state)
	}

	path := fixture.keeper.Layout.EnvironmentFile()
	if err := fixture.machine.WriteFile(path, ports(443, 8444, 0, 0).Render(), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.keeper.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !fixture.fake.Ran("start-service edge-node-connect-port") {
		t.Errorf("the switched-on service is missing and was not started: %v", fixture.fake.Calls)
	}
}

// TestAPodmanControlPlaneFollowsItsPortsInFirewalld: a changed port is opened,
// and the one before is closed, only when it is no longer published.
func TestAPodmanControlPlaneFollowsItsPortsInFirewalld(t *testing.T) {
	install := podmanInstaller(t)
	firewall := &fakeFirewall{running: true, allowed: map[string]bool{}}
	install.Firewall = firewall
	if err := install.OpenPublishedPorts(context.Background(), firewall, []int{443, 3443}); err != nil {
		t.Fatal(err)
	}
	podman := ContainerEngine{Name: EnginePodman}
	before, during, after := ports(443, 0, 0, 0), ports(8443, 0, 443, 443), ports(8443, 0, 0, 0)
	before.ContainerEngine, during.ContainerEngine, after.ContainerEngine = podman, podman, podman

	firewall.calls = nil
	if err := install.followPorts(context.Background(), GeneratedSettings{Before: before, After: during}); err != nil {
		t.Fatal(err)
	}
	if !firewall.ran("--permanent --zone=public --add-port=8443/tcp") || firewall.ran("--permanent --zone=public --remove-port=443/tcp") {
		t.Errorf("the new port opens beside the one before: %v", firewall.calls)
	}
	firewall.calls = nil
	if err := install.closeUnusedPorts(context.Background(), firewall, after.PublishedPorts()); err != nil {
		t.Fatal(err)
	}
	if !firewall.ran("--permanent --zone=public --remove-port=443/tcp") || firewall.ran("--permanent --zone=public --remove-port=8443/tcp") {
		t.Errorf("only the port before closes: %v", firewall.calls)
	}
	if content, err := install.Machine.ReadFile(install.Layout.firewallPortsFile()); err != nil || strings.Contains(string(content), "443/tcp public\n443") || !strings.Contains(string(content), "3443/tcp public") || !strings.Contains(string(content), "8443/tcp public") {
		t.Errorf("record %q %v", content, err)
	}
}

func TestThePortOfInferenceNodesIsShownWithTheAPIPortAsItsDefault(t *testing.T) {
	operator, machine, _ := installedOperator(t)
	node := func() SettingInEffect {
		t.Helper()
		report, err := operator.ReadSettings()
		if err != nil {
			t.Fatal(err)
		}
		return report.Settings[slices.IndexFunc(report.Settings, func(setting SettingInEffect) bool { return setting.Name == "NODE_CONNECT_HTTPS_PORT" })]
	}
	if setting := node(); setting.Value == nil || *setting.Value != "443" || setting.Source != SettingFromDefault || setting.NotApplied {
		t.Errorf("default %+v", setting)
	}
	machine.withConfigFile(t, operator.Layout, "ADMIN_HTTPS_PORT=9443\nNODE_CONNECT_HTTPS_PORT=443\n")
	if setting := node(); setting.NotApplied || setting.Source != SettingFromConfigFile {
		t.Errorf("the API port written out is no edit: %+v", setting)
	}
	machine.withConfigFile(t, operator.Layout, "ADMIN_HTTPS_PORT=9443\nAPI_HTTPS_PORT=8443\n")
	if setting := node(); !setting.NotApplied || setting.ValueAfterApply == nil || *setting.ValueAfterApply != "8443" {
		t.Errorf("the shared port moves with the API port: %+v", setting)
	}
}

// TestTheProgramThatHasAPortIsNamed reads a process list as Linux shows it.
func TestTheProgramThatHasAPortIsNamed(t *testing.T) {
	proc := t.TempDir()
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(proc, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(proc, path), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	socket := func(process, inode, name string) {
		t.Helper()
		write(process+"/comm", name+"\n")
		if err := os.MkdirAll(filepath.Join(proc, process, "fd"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("socket:["+inode+"]", filepath.Join(proc, process, "fd", "5")); err != nil {
			t.Fatal(err)
		}
	}
	const head = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	write("net/tcp", head+
		"   0: 00000000:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 4711 1\n"+
		"   1: 0100007F:20FB 0100007F:9999 01 00000000:00000000 00:00000000 00000000     0        0 4712 1\n")
	write("net/tcp6", head+
		"   0: 00000000000000000000000000000000:01BB 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 4713 1\n")
	socket("812", "4711", "nginx")
	socket("901", "4713", "docker-proxy")
	for port, want := range map[int]string{
		8080: "the program nginx (process 812)",
		443:  "another container (sudo docker ps --filter publish=443 names it)",
		8443: "another program", // a connection, not a listening socket
	} {
		if got := listeningProgram(proc, port); got != want {
			t.Errorf("port %d: %q, want %q", port, got, want)
		}
	}
}

func TestAPortInUseIsFound(t *testing.T) {
	listener, err := net.Listen("tcp", ":0") //nolint:gosec // the check tries the port on every address, as the engine publishes it
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if holder, taken := (Machine{}).portHolder(port); !taken || holder == "" {
		t.Errorf("port %d is in use: %q %v", port, holder, taken)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if _, taken := (Machine{}).portHolder(port); taken {
		t.Errorf("port %d is free", port)
	}
}

func TestWhyAnInferenceNodeHasNotMoved(t *testing.T) {
	contact := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	never := NodePortChange{NewPort: 8443, PreviousPort: 443, Announced: true, NotMoved: []InferenceNodeNotMoved{{Name: "gpu-a", ConnectionStatus: "lost"}}}
	if lines := strings.Join(never.Lines(10), "\n"); !strings.Contains(lines, "gpu-a: it never connected") || !strings.Contains(lines, "<address of this machine>:8443") {
		t.Error(lines)
	}
	moving := NodePortChange{NewPort: 8443, PreviousPort: 443, Announced: true, NotMoved: []InferenceNodeNotMoved{
		{Name: "gpu-a", ConnectionStatus: "connected", LastContactAt: &contact}, {Name: "gpu-b", ConnectionStatus: "disconnected", LastContactAt: &contact}}}
	if steps := moving.WhatToDo(); steps != nil {
		t.Errorf("nothing is to be done: %v", steps)
	}
	if lines := strings.Join(moving.Lines(1), "\n"); strings.Contains(lines, "gpu-b") || !strings.Contains(lines, "and 1 more") {
		t.Error(lines)
	}
	// An inference node that is switched off does not move within a minute.
	all := strings.Join(moving.Lines(10), "\n")
	for _, want := range []string{"2 inference nodes have not moved", "gpu-a: it moves by itself within about a minute", "gpu-b: not connected since "} {
		if !strings.Contains(all, want) {
			t.Errorf("%q is missing:\n%s", want, all)
		}
	}
}
