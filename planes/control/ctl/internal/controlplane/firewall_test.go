package controlplane

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// fakeFirewall answers firewall-cmd as a running firewalld with one zone,
// public, on the machine's interfaces, and the trusted zone Podman binds to its
// network's source ranges. allowed are the ports public already lets in.
type fakeFirewall struct {
	running bool
	allowed map[string]bool
	calls   []string
}

func (f *fakeFirewall) Run(_ context.Context, arguments ...string) (string, error) {
	line := strings.Join(arguments, " ")
	f.calls = append(f.calls, line)
	switch {
	case line == "--state":
		if !f.running {
			return "not running", errors.New("exit status 252")
		}
		return "running", nil
	case line == "--get-active-zones":
		return "public (default)\n  interfaces: bond0 lan10g\ntrusted\n  sources: 10.89.0.0/24", nil
	case strings.HasPrefix(line, "--permanent --zone=public --query-port="):
		if f.allowed[strings.TrimPrefix(line, "--permanent --zone=public --query-port=")] {
			return "yes", nil
		}
		return "no", errors.New("exit status 1")
	}
	return "success", nil
}

func (f *fakeFirewall) ran(line string) bool {
	for _, call := range f.calls {
		if call == line {
			return true
		}
	}
	return false
}

func podmanInstaller(t *testing.T) Installer {
	t.Helper()
	root := t.TempDir()
	layout := Layout{Directory: "/opt/onprem-ai/control-plane"}
	machine := Machine{Root: root}
	if err := machine.Directory(layout.StateDirectory(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := machine.WriteFile(layout.EnvironmentFile(), []byte("CONTAINER_ENGINE=podman\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return Installer{Layout: layout, Machine: machine, Stack: &engine.Fake{Name: engine.Podman}}
}

// TestAPodmanControlPlaneOpensItsPortsInFirewalld: Podman, unlike Docker, does
// not open the ports it publishes past firewalld, so other computers could not
// reach the control plane. The install opens both ports in the zone of the
// machine's interfaces (never Podman's trusted zone), reloads, and records them;
// a port the zone allowed already is left alone and not recorded; the uninstall
// closes exactly what it opened.
func TestAPodmanControlPlaneOpensItsPortsInFirewalld(t *testing.T) {
	install := podmanInstaller(t)
	firewall := &fakeFirewall{running: true, allowed: map[string]bool{"3443/tcp": true}}
	if err := install.OpenPublishedPorts(context.Background(), firewall, []int{443, 3443}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--permanent --zone=public --add-port=443/tcp", "--reload"} {
		if !firewall.ran(want) {
			t.Fatalf("firewall-cmd was not asked %q; it was asked %v", want, firewall.calls)
		}
	}
	// A reload drops Podman's runtime entries; the install writes them again.
	if calls := install.Stack.(*engine.Fake).Calls; !slices.Contains(calls, "after-firewall-reload") {
		t.Fatalf("Podman's networks were not reloaded after firewalld's reload: %v", calls)
	}
	if firewall.ran("--permanent --zone=public --add-port=3443/tcp") || firewall.ran("--permanent --zone=trusted --add-port=443/tcp") {
		t.Fatalf("a port the zone allowed already, or Podman's trusted zone, was changed: %v", firewall.calls)
	}

	closing := &fakeFirewall{running: true}
	if err := install.ClosePublishedPorts(context.Background(), closing); err != nil {
		t.Fatal(err)
	}
	if !closing.ran("--permanent --zone=public --remove-port=443/tcp") || closing.ran("--permanent --zone=public --remove-port=3443/tcp") {
		t.Fatalf("the uninstall must close exactly the port the install opened: %v", closing.calls)
	}
	// Closed once: a second uninstall run has nothing left to close.
	again := &fakeFirewall{running: true}
	if err := install.ClosePublishedPorts(context.Background(), again); err != nil || len(again.calls) != 0 {
		t.Fatalf("a second close asked firewall-cmd %v (%v), want nothing", again.calls, err)
	}
}

// TestDockerOrNoFirewalldLeavesTheFirewallAlone: Docker opens its own ports,
// and a machine whose firewalld does not run blocks nothing.
func TestDockerOrNoFirewalldLeavesTheFirewallAlone(t *testing.T) {
	docker := podmanInstaller(t)
	if err := docker.Machine.WriteFile(docker.Layout.EnvironmentFile(), []byte("CONTAINER_ENGINE=docker\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	firewall := &fakeFirewall{running: true}
	if err := docker.OpenPublishedPorts(context.Background(), firewall, []int{443, 3443}); err != nil || len(firewall.calls) != 0 {
		t.Fatalf("on Docker firewall-cmd was asked %v (%v), want nothing", firewall.calls, err)
	}
	stopped := &fakeFirewall{running: false}
	if err := podmanInstaller(t).OpenPublishedPorts(context.Background(), stopped, []int{443, 3443}); err != nil ||
		len(stopped.calls) != 1 {
		t.Fatalf("with firewalld stopped firewall-cmd was asked %v (%v), want only its state", stopped.calls, err)
	}
}

// TestDoctorNamesAClosedPortAndTheCommandThatOpensIt: on a Podman control
// plane whose firewalld runs, doctor reports a published port the zone does
// not let in, with the command that opens it, and a port it lets in as fine.
func TestDoctorNamesAClosedPortAndTheCommandThatOpensIt(t *testing.T) {
	firewall := &fakeFirewall{running: true, allowed: map[string]bool{}}
	queryOpen := &doctorFirewall{fakeFirewall: firewall, open: map[string]bool{"3443/tcp": true}}
	checks := firewallChecks(context.Background(), queryOpen, ContainerEngine{Name: EnginePodman}, []int{443, 3443})
	if len(checks) != 2 {
		t.Fatalf("checks = %+v, want one per port", checks)
	}
	if checks[0].OK || !strings.Contains(checks[0].Fix, "--add-port=443/tcp") {
		t.Fatalf("the closed port = %+v, want a finding with the command that opens it", checks[0])
	}
	if !checks[1].OK {
		t.Fatalf("the open port = %+v, want it fine", checks[1])
	}
	if docker := firewallChecks(context.Background(), queryOpen, ContainerEngine{Name: EngineDocker}, []int{443}); docker != nil {
		t.Fatalf("on Docker doctor checked the firewall: %+v", docker)
	}
}

// doctorFirewall answers doctor's runtime query (without --permanent).
type doctorFirewall struct {
	*fakeFirewall
	open map[string]bool
}

func (f *doctorFirewall) Run(ctx context.Context, arguments ...string) (string, error) {
	line := strings.Join(arguments, " ")
	if strings.HasPrefix(line, "--zone=public --query-port=") {
		if f.open[strings.TrimPrefix(line, "--zone=public --query-port=")] {
			return "yes", nil
		}
		return "no", errors.New("exit status 1")
	}
	return f.fakeFirewall.Run(ctx, arguments...)
}

// TestTheInstallSaysWhichPortDoesNotAnswer: a port open in firewalld can still
// be blocked further out; the install connects to each published port on the
// machine's own address and names the one that does not answer.
func TestTheInstallSaysWhichPortDoesNotAnswer(t *testing.T) {
	var said []string
	install := podmanInstaller(t)
	install.Addresses = func() []string { return []string{"192.0.2.10"} }
	install.Say = func(format string, arguments ...any) { said = append(said, fmt.Sprintf(format, arguments...)) }
	install.Dial = func(_ context.Context, address string) error {
		if address == "192.0.2.10:3443" {
			return errors.New("connection timed out")
		}
		return nil
	}
	install.CheckPublishedPorts(context.Background(), []int{443, 3443})
	if len(said) != 1 || !strings.Contains(said[0], "Port 3443 does not answer on this machine's address 192.0.2.10:3443") {
		t.Fatalf("said %q, want one line naming port 3443", said)
	}
}
