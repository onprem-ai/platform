package controlplane

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Firewall opens the control plane's two published ports in the machine's
// firewall where the container engine does not. Docker writes its own rules for
// every port it publishes, past firewalld; Podman does not, so on a Podman
// machine with firewalld the ports answer on the machine itself and are blocked
// for every other computer. The install opens them in firewalld, records which
// ports it opened (state/firewall-ports), and the uninstall closes exactly
// those, so a rule the operator added stays.
type Firewall interface {
	// Run runs `firewall-cmd <arguments>` and answers its output.
	Run(ctx context.Context, arguments ...string) (string, error)
}

// FirewallCommand runs the real firewall-cmd.
type FirewallCommand struct{}

// errFirewallMissing says the machine has no firewall-cmd: no firewalld, so
// nothing of it blocks the ports.
var errFirewallMissing = errors.New("firewall-cmd is not installed")

// Run runs firewall-cmd with arguments.
func (FirewallCommand) Run(ctx context.Context, arguments ...string) (string, error) {
	if _, err := exec.LookPath("firewall-cmd"); err != nil {
		return "", errFirewallMissing
	}
	var output bytes.Buffer
	command := exec.CommandContext(ctx, "firewall-cmd", arguments...) //nolint:gosec // firewall-cmd with the install's own arguments
	command.Stdout, command.Stderr = &output, &output
	err := command.Run()
	text := strings.TrimSpace(output.String())
	if err != nil {
		return text, fmt.Errorf("firewall-cmd %s: %w: %s", strings.Join(arguments, " "), err, text)
	}
	return text, nil
}

// firewallPortsFile records the ports the install opened in firewalld, one
// "<port>/tcp <zone>" per line.
func (l Layout) firewallPortsFile() string { return l.StateDirectory() + "/firewall-ports" }

// openedPort is one port the install opened, in the zone it opened it in.
type openedPort struct {
	port string
	zone string
}

// OpenPublishedPorts opens the control plane's ports in
// firewalld on a Podman control plane: permanently, in the zone of each of the
// machine's interfaces (the default zone when none is bound), then reloaded.
// A machine without firewalld, or whose firewalld does not run, is left as it
// is; so is a Docker control plane. A port a zone allows already is left alone
// and not recorded, so the uninstall never closes what it did not open.
func (i Installer) OpenPublishedPorts(ctx context.Context, firewall Firewall, ports []int) error {
	if i.containerEngine().Name != EnginePodman || firewall == nil {
		return nil
	}
	if state, err := firewall.Run(ctx, "--state"); err != nil || strings.TrimSpace(state) != "running" {
		return nil
	}
	zones, err := firewallZones(ctx, firewall)
	if err != nil {
		return Expected("firewall-zones-not-read", fmt.Sprintf(
			"This machine runs firewalld, and its zones could not be read (%v), so the control plane's ports %s were not opened. "+
				"Open them yourself (sudo firewall-cmd --permanent --add-port=<port>/tcp, then sudo firewall-cmd --reload) "+
				"and run the install again.", err, portWords(ports)))
	}
	recorded, err := i.readOpenedPorts()
	if err != nil {
		return err
	}
	var opened []openedPort
	for _, zone := range zones {
		for _, port := range ports {
			portText := strconv.Itoa(port) + "/tcp"
			if answer, err := firewall.Run(ctx, "--permanent", "--zone="+zone, "--query-port="+portText); err == nil && answer == "yes" {
				continue
			}
			if _, err := firewall.Run(ctx, "--permanent", "--zone="+zone, "--add-port="+portText); err != nil {
				return Expected("firewall-port-not-opened", fmt.Sprintf(
					"Port %s could not be opened in the firewalld zone %s (%v), so other computers cannot reach the control plane. "+
						"Open it yourself (sudo firewall-cmd --permanent --zone=%s --add-port=%s, then sudo firewall-cmd --reload).",
					portText, zone, err, zone, portText))
			}
			opened = append(opened, openedPort{port: portText, zone: zone})
		}
	}
	if len(opened) == 0 {
		return nil
	}
	if _, err := firewall.Run(ctx, "--reload"); err != nil {
		return Expected("firewall-not-reloaded", fmt.Sprintf(
			"The control plane's ports were added to firewalld, but firewalld did not reload (%v), so they are not open yet. "+
				"Run sudo firewall-cmd --reload.", err))
	}
	if err := i.restorePodmanNetworks(ctx); err != nil {
		return err
	}
	if err := i.writeOpenedPorts(append(recorded, opened...)); err != nil {
		return err
	}
	for _, port := range opened {
		i.say("Opened %s in the firewalld zone %s, so other computers reach the control plane", port.port, port.zone)
	}
	return nil
}

// ClosePublishedPorts closes the ports OpenPublishedPorts opened, and only
// those, then forgets them.
func (i Installer) ClosePublishedPorts(ctx context.Context, firewall Firewall) error {
	return i.closeUnusedPorts(ctx, firewall, nil)
}

// closeUnusedPorts closes the ports OpenPublishedPorts opened, and only those,
// but the published ones, then forgets the ones it closed.
func (i Installer) closeUnusedPorts(ctx context.Context, firewall Firewall, published []int) error {
	recorded, err := i.readOpenedPorts()
	if err != nil || firewall == nil {
		return err
	}
	var kept, unused []openedPort
	for _, port := range recorded {
		number, _ := strconv.Atoi(strings.TrimSuffix(port.port, "/tcp"))
		if slices.Contains(published, number) {
			kept = append(kept, port)
		} else {
			unused = append(unused, port)
		}
	}
	if len(unused) == 0 {
		return nil
	}
	for _, port := range unused {
		if _, err := firewall.Run(ctx, "--permanent", "--zone="+port.zone, "--remove-port="+port.port); err != nil {
			return Expected("firewall-port-not-closed", fmt.Sprintf(
				"Port %s, which the install opened in the firewalld zone %s, could not be closed (%v). "+
					"Close it yourself: sudo firewall-cmd --permanent --zone=%s --remove-port=%s, then sudo firewall-cmd --reload.",
				port.port, port.zone, err, port.zone, port.port))
		}
		i.say("Closed %s in the firewalld zone %s, which the install had opened", port.port, port.zone)
	}
	if _, err := firewall.Run(ctx, "--reload"); err != nil {
		return Expected("firewall-not-reloaded", fmt.Sprintf(
			"The ports the install opened were removed from firewalld, but firewalld did not reload (%v). Run sudo firewall-cmd --reload.", err))
	}
	if err := i.restorePodmanNetworks(ctx); err != nil {
		return err
	}
	return i.writeOpenedPorts(kept)
}

// firewallZones are the zones of the machine's interfaces, or the default
// zone when no interface is bound to one.
func firewallZones(ctx context.Context, firewall Firewall) ([]string, error) {
	active, err := firewall.Run(ctx, "--get-active-zones")
	if err != nil {
		return nil, err
	}
	var zones []string
	lines := strings.Split(active, "\n")
	for index, line := range lines {
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") || strings.TrimSpace(line) == "" {
			continue
		}
		zone := strings.Fields(line)[0]
		// A zone that holds interfaces is where the machine's own traffic
		// arrives; one bound only to source ranges (Podman's trusted zone)
		// or to a container bridge is not.
		if index+1 < len(lines) && strings.Contains(lines[index+1], "interfaces:") &&
			!strings.Contains(lines[index+1], "docker0") && !strings.Contains(lines[index+1], "podman") {
			zones = append(zones, zone)
		}
	}
	if len(zones) == 0 {
		zone, err := firewall.Run(ctx, "--get-default-zone")
		if err != nil {
			return nil, err
		}
		zones = append(zones, strings.TrimSpace(zone))
	}
	slices.Sort(zones)
	return slices.Compact(zones), nil
}

func (i Installer) readOpenedPorts() ([]openedPort, error) {
	content, err := i.Machine.ReadFile(i.Layout.firewallPortsFile())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %w", i.Layout.firewallPortsFile(), err)
	}
	var ports []openedPort
	for _, line := range strings.Split(strings.TrimSpace(string(content)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 {
			ports = append(ports, openedPort{port: fields[0], zone: fields[1]})
		}
	}
	return ports, nil
}

func (i Installer) writeOpenedPorts(ports []openedPort) error {
	var content strings.Builder
	for _, port := range ports {
		fmt.Fprintf(&content, "%s %s\n", port.port, port.zone)
	}
	return i.Machine.WriteFile(i.Layout.firewallPortsFile(), []byte(content.String()), 0o644)
}

func portWords(ports []int) string {
	words := make([]string, 0, len(ports))
	for _, port := range ports {
		words = append(words, strconv.Itoa(port)+"/tcp")
	}
	return strings.Join(words, " and ")
}

// firewallChecks are doctor's findings for a Podman control plane whose
// firewalld runs: each published port the zone of the machine's interfaces
// does not let in, with the command that opens it. Docker opens its own ports,
// and a machine without a running firewalld blocks none, so both get none.
func firewallChecks(ctx context.Context, firewall Firewall, engine ContainerEngine, ports []int) []Check {
	if engine.Name != EnginePodman || firewall == nil {
		return nil
	}
	if state, err := firewall.Run(ctx, "--state"); err != nil || strings.TrimSpace(state) != "running" {
		return nil
	}
	zones, err := firewallZones(ctx, firewall)
	if err != nil {
		return []Check{{Name: "firewall", Detail: fmt.Sprintf("firewalld runs, and its zones could not be read (%v)", err),
			Fix: "Check firewalld (sudo firewall-cmd --get-active-zones), then run onprem-ai-ctl doctor again."}}
	}
	var checks []Check
	for _, zone := range zones {
		for _, port := range ports {
			portText := strconv.Itoa(port) + "/tcp"
			if answer, err := firewall.Run(ctx, "--zone="+zone, "--query-port="+portText); err == nil && answer == "yes" {
				checks = append(checks, Check{Name: "firewall " + portText, OK: true,
					Detail: fmt.Sprintf("firewalld zone %s lets %s in", zone, portText)})
				continue
			}
			checks = append(checks, Check{Name: "firewall " + portText,
				Detail: fmt.Sprintf("firewalld zone %s does not let %s in, so other computers cannot reach the control plane on it", zone, portText),
				Fix: fmt.Sprintf("Run sudo onprem-ai-ctl install again, which opens it, or open it yourself: "+
					"sudo firewall-cmd --permanent --zone=%s --add-port=%s, then sudo firewall-cmd --reload.", zone, portText)})
		}
	}
	return checks
}

// CheckPublishedPorts connects to each published port on this machine's own
// network address, the one other computers use, and says the next step for
// each that does not answer. It changes nothing: a port can be open in
// firewalld and still be blocked further out (another firewall, a cloud
// security group), and the install says so rather than claim the control plane
// is reachable.
func (i Installer) CheckPublishedPorts(ctx context.Context, ports []int) {
	addresses := i.Addresses
	if addresses == nil {
		addresses = MachineAddresses
	}
	host := AddressToOpen(addresses())
	if host == "" {
		return
	}
	dial := i.Dial
	if dial == nil {
		dial = dialTCP
	}
	for _, port := range ports {
		address := net.JoinHostPort(host, strconv.Itoa(port))
		if err := dial(ctx, address); err != nil {
			i.say("Port %d does not answer on this machine's address %s (%v). Other computers cannot reach the control plane "+
				"on it: check the firewalls between them and this machine (onprem-ai-ctl doctor checks firewalld).", port, address, err)
		}
	}
}

func dialTCP(ctx context.Context, address string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	connection, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return err
	}
	return connection.Close()
}

// restorePodmanNetworks writes Podman's own firewall entries again after a
// firewalld reload. Podman puts its networks' address ranges into firewalld's
// trusted zone at runtime, and a reload drops runtime entries: the
// containers then cannot reach each other's names, and the control plane
// stops answering.
func (i Installer) restorePodmanNetworks(ctx context.Context) error {
	if err := i.Stack.AfterFirewallReload(ctx); err != nil {
		return Expected("podman-networks-not-restored", fmt.Sprintf(
			"firewalld was reloaded to open the control plane's ports, and Podman's networks could not be set up again (%v), "+
				"so the control plane's services may not reach each other. Run sudo podman network reload --all.", err))
	}
	return nil
}
