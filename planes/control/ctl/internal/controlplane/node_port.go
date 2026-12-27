package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// A change of the port inference nodes connect to loses no inference node
// (docs/architecture/control-plane-address.md): the control plane announces the
// new port beside the previous one, each inference node moves by itself, and
// the previous port stays open until every one of them has moved. The two
// services below publish the ports the edge proxy's own service does not, each
// a container of its own, so that opening or closing one restarts nothing else.

const (
	// NodeConnectPortService publishes NODE_CONNECT_HTTPS_PORT, the port of
	// inference nodes when they have one of their own.
	NodeConnectPortService = "edge-node-connect-port"
	// PreviousNodeConnectPortService keeps the port open that inference nodes
	// connected to before the last change.
	PreviousNodeConnectPortService = "edge-previous-node-connect-port"
)

// The edge proxy's listeners inside its container (frontend/edge/nginx.conf).
const (
	// apiPortListener serves the inference API, and inference nodes.
	apiPortListener = 443
	// nodeConnectPortListener serves inference nodes alone.
	nodeConnectPortListener = 444
)

// NodePortCheckInterval is how often the keeper asks whether the previous port
// can be closed, while there is one.
const NodePortCheckInterval = 2 * time.Minute

// NodePort is the port inference nodes connect to: their own, or the API port.
func (e ComposeEnvironment) NodePort() int {
	if e.NodeConnectHTTPSPort != 0 {
		return e.NodeConnectHTTPSPort
	}
	return e.APIHTTPSPort
}

// PublishedPorts are the machine's ports that the control plane publishes, each
// once.
func (e ComposeEnvironment) PublishedPorts() []int {
	ports := []int{e.APIHTTPSPort, e.AdminHTTPSPort}
	if e.NodeConnectHTTPSPort != 0 {
		ports = append(ports, e.NodeConnectHTTPSPort)
	}
	if e.PreviousNodeConnectPortListener != 0 {
		ports = append(ports, e.PreviousNodeConnectHTTPSPort)
	}
	if e.APIHTTPPort != 0 {
		ports = append(ports, e.APIHTTPPort)
	}
	if e.PreviousAdminHTTPSPort != 0 {
		ports = append(ports, e.PreviousAdminHTTPSPort)
	}
	return ports
}

// withPorts is the environment with the API port and the port of inference
// nodes that a config file gives. When inference nodes connect to another port
// than before, the port before is kept open for them. A second change while one
// is under way is the mistake: only two ports are open for inference nodes at a
// time, so one that never learned of the first change would lose both.
func (e ComposeEnvironment) withPorts(apiPort, nodePort int) (after ComposeEnvironment, mistake string) {
	after = e
	after.APIHTTPSPort, after.NodeConnectHTTPSPort = apiPort, nodePort
	if nodePort == apiPort {
		after.NodeConnectHTTPSPort = 0
	}
	if after.NodePort() != e.NodePort() {
		if e.PreviousNodeConnectHTTPSPort != 0 && after.NodePort() != e.PreviousNodeConnectHTTPSPort {
			return e, fmt.Sprintf("inference nodes are still moving from port %d to port %d, so their port cannot change to %d now: "+
				"wait until port %d is closed (sudo onprem-ai-ctl status shows the inference nodes that have not moved), or finish the change without them in the web UI: Configuration → Network → Inference node endpoints",
				e.PreviousNodeConnectHTTPSPort, e.NodePort(), after.NodePort(), e.PreviousNodeConnectHTTPSPort)
		}
		after.PreviousNodeConnectHTTPSPort = e.NodePort()
	}
	after.PreviousNodeConnectPortListener = after.previousPortListener(e)
	return after, ""
}

// previousPortListener is the listener that keeps the previous port open: the
// API's when API clients used it too, so they keep working until it closes. 0
// when there is none, or when the edge proxy's own service publishes it still.
func (e ComposeEnvironment) previousPortListener(before ComposeEnvironment) int {
	switch e.PreviousNodeConnectHTTPSPort {
	case 0, e.APIHTTPSPort:
		return 0
	case before.APIHTTPSPort:
		return apiPortListener
	case before.PreviousNodeConnectHTTPSPort:
		return before.PreviousNodeConnectPortListener
	default:
		return nodeConnectPortListener
	}
}

// withoutPreviousNodePort is the environment once the previous port is closed.
func (e ComposeEnvironment) withoutPreviousNodePort() ComposeEnvironment {
	e.PreviousNodeConnectHTTPSPort, e.PreviousNodeConnectPortListener = 0, 0
	return e
}

// PortMistakes are why the ports of the config file cannot be used on this
// machine now: another program has one, or inference nodes still need one. A
// machine that never ran the control plane has no port of its own yet, so its
// defaults are checked too.
func (m Machine) PortMistakes(layout Layout, settings AdministratorConfig) ([]string, error) {
	if !m.Exists(layout.EnvironmentFile()) && !m.Exists(layout.ComposeFile()) {
		return settings.portMistakes(m, ComposeEnvironment{APIHTTPSPort: settings.apiPort(), NodeConnectHTTPSPort: settings.nodePort()}, nil), nil
	}
	before, err := m.ComposeEnvironmentFor(layout, true)
	if err != nil {
		return nil, err
	}
	return settings.portMistakes(m, before, before.PublishedPorts()), nil
}

// portMistakes are the mistakes with the ports before; own are the ports that
// the control plane has now, which are never another program's.
func (s AdministratorConfig) portMistakes(machine Machine, before ComposeEnvironment, own []int) []string {
	after, mistake := before.withPorts(s.apiPort(), s.nodePort())
	if mistake != "" {
		return []string{s.atLine("NODE_CONNECT_HTTPS_PORT", "API_HTTPS_PORT") + mistake}
	}
	after = after.withAdminPort(s.port("ADMIN_HTTPS_PORT", DefaultAdminHTTPSPort), s.adminPortBefore)
	after.APIHTTPPort = s.apiHTTPPort()
	var mistakes []string
	for _, setting := range []struct {
		name string
		port int
	}{{"API_HTTPS_PORT", after.APIHTTPSPort}, {"NODE_CONNECT_HTTPS_PORT", after.NodeConnectHTTPSPort}, {"API_HTTP_PORT", after.APIHTTPPort}} {
		// A person on the machine takes the port: only a change made in the web
		// UI or through MCP could lock its own user out.
		if s.adminPortBefore == openAdminPortBefore && setting.port != 0 && setting.port == after.PreviousAdminHTTPSPort {
			mistakes = append(mistakes, fmt.Sprintf("%s%s cannot be %d now: this port stays open for the web UI until somebody has signed in on port %d. Do that first, or give another port",
				s.atLine(setting.name), setting.name, setting.port, after.AdminHTTPSPort))
		}
	}
	for _, setting := range []struct {
		name string
		port int
	}{{"ADMIN_HTTPS_PORT", after.AdminHTTPSPort}, {"API_HTTP_PORT", after.APIHTTPPort}} {
		if setting.port != 0 && setting.port == after.PreviousNodeConnectHTTPSPort {
			mistakes = append(mistakes, fmt.Sprintf("%s%s cannot be %d now: this port stays open until every inference node has moved to port %d. Write another port, or wait until it is closed (sudo onprem-ai-ctl status shows the inference nodes that have not moved)",
				s.atLine(setting.name), setting.name, setting.port, after.NodePort()))
		}
	}
	for _, setting := range []struct {
		name string
		port int
	}{
		{"API_HTTPS_PORT", after.APIHTTPSPort},
		{"NODE_CONNECT_HTTPS_PORT", after.NodeConnectHTTPSPort},
		{"ADMIN_HTTPS_PORT", after.AdminHTTPSPort},
		{"API_HTTP_PORT", after.APIHTTPPort},
	} {
		if setting.port == 0 || slices.Contains(own, setting.port) {
			continue
		}
		if holder, taken := machine.portHolder(setting.port); taken {
			line := s.atLine(setting.name)
			if setting.name == "API_HTTP_PORT" {
				line = s.atLine("API_HTTP_PORT", "API_TLS_MODE")
			}
			mistakes = append(mistakes, fmt.Sprintf("%s%s=%d: %s uses this port on this machine. Stop it, or give %s another port",
				line, setting.name, setting.port, holder, setting.name))
		}
	}
	return mistakes
}

// atLine is where the file sets the first of the settings it holds, to begin a
// mistake with; empty when it holds none of them.
func (s AdministratorConfig) atLine(names ...string) string {
	for _, name := range names {
		if line := s.Lines[name]; line != 0 {
			return fmt.Sprintf("line %d: ", line)
		}
	}
	return ""
}

func (s AdministratorConfig) apiPort() int { return s.port("API_HTTPS_PORT", DefaultAPIHTTPSPort) }

// nodePort is the port the file gives inference nodes: the API port when it
// gives them none of their own.
func (s AdministratorConfig) nodePort() int { return s.port("NODE_CONNECT_HTTPS_PORT", s.apiPort()) }

// NodePortChange is a change of the port inference nodes connect to that is not
// finished: some inference node may still need the previous port.
type NodePortChange struct {
	NewPort      int `json:"new_port"`
	PreviousPort int `json:"previous_port"`
	// ControlPlaneAddress is what an inference node is given to connect to the
	// new port, host:port; empty when the control plane has no address for
	// inference nodes.
	ControlPlaneAddress string `json:"control_plane_address"`
	// Announced is false until the control plane has told the inference nodes the
	// new port: within 10 seconds of its start. NotMoved is empty until then.
	Announced bool `json:"new_port_announced"`
	// NotMoved are the inference nodes that have not reached the new port. With
	// none, the previous port closes within minutes.
	NotMoved []InferenceNodeNotMoved `json:"inference_nodes_not_moved"`
	// ReadingProblem is why NotMoved could not be read; empty when it was.
	ReadingProblem string `json:"reading_problem,omitempty"`

	canBeClosed bool
}

// InferenceNodeNotMoved is one inference node that has not reached the new port.
type InferenceNodeNotMoved struct {
	Name             string     `json:"name"`
	ConnectionStatus string     `json:"connection_status"`
	LastContactAt    *time.Time `json:"last_contact_at"`
	// FailureReason is why its last try of the new port failed; empty when it
	// has not tried yet.
	FailureReason string `json:"failure_reason,omitempty"`
}

// previousNodeConnectPortAnswer is the line that python -m
// control_plane.previous_node_connect_port prints.
type previousNodeConnectPortAnswer struct {
	Announced     bool `json:"announced"`
	CanBeClosed   bool `json:"can_be_closed"`
	AddressChange *struct {
		NewEndpoint              string `json:"new_endpoint"`
		WaitingForInferenceNodes []struct {
			DisplayName      string     `json:"display_name"`
			ConnectionStatus string     `json:"connection_status"`
			LastContactAt    *time.Time `json:"last_contact_at"`
			NewEndpointCheck *struct {
				FailureReason string `json:"failure_reason"`
			} `json:"new_endpoint_check"`
		} `json:"waiting_for_inference_nodes"`
	} `json:"address_change"`
}

// readNodePortChange answers the change under way, or nil when there is none.
// The control plane knows which inference nodes have moved.
func readNodePortChange(ctx context.Context, stack engine.Stack, environment ComposeEnvironment) *NodePortChange {
	if environment.PreviousNodeConnectHTTPSPort == 0 {
		return nil
	}
	change := &NodePortChange{NewPort: environment.NodePort(), PreviousPort: environment.PreviousNodeConnectHTTPSPort, NotMoved: []InferenceNodeNotMoved{}}
	output, err := stack.Exec(ctx, "backend", []string{"python", "-m", "control_plane.previous_node_connect_port", fmt.Sprint(change.PreviousPort)})
	if err != nil {
		change.ReadingProblem = errorreportsCrop(strings.TrimSpace(err.Error()+" "+output), 300)
		return change
	}
	var answer previousNodeConnectPortAnswer
	if err := json.Unmarshal([]byte(engine.LastLines(output, 1)), &answer); err != nil {
		change.ReadingProblem = fmt.Sprintf("the control plane's answer cannot be read (%v)", err)
		return change
	}
	change.canBeClosed = answer.CanBeClosed
	change.Announced = answer.AddressChange != nil || !answer.Announced
	if answer.AddressChange != nil {
		change.ControlPlaneAddress = answer.AddressChange.NewEndpoint
		for _, node := range answer.AddressChange.WaitingForInferenceNodes {
			waiting := InferenceNodeNotMoved{Name: node.DisplayName, ConnectionStatus: node.ConnectionStatus, LastContactAt: node.LastContactAt}
			if node.NewEndpointCheck != nil {
				waiting.FailureReason = node.NewEndpointCheck.FailureReason
			}
			change.NotMoved = append(change.NotMoved, waiting)
		}
	}
	return change
}

// Why says in one phrase why the inference node has not moved.
func (n InferenceNodeNotMoved) Why() string {
	switch {
	case n.FailureReason != "":
		return "it cannot reach the new port: " + errorreportsCrop(n.FailureReason, 300)
	case n.LastContactAt == nil:
		return "it never connected to the control plane"
	case n.ConnectionStatus == "lost":
		return "no contact since " + clock(*n.LastContactAt)
	case n.ConnectionStatus == "disconnected":
		return "not connected since " + clock(*n.LastContactAt) + "; it moves by itself when it connects again"
	default:
		return "it moves by itself within about a minute"
	}
}

// movesByItself says whether nothing is to be done for the inference node.
func (n InferenceNodeNotMoved) movesByItself() bool {
	return n.FailureReason == "" && n.LastContactAt != nil && n.ConnectionStatus != "lost"
}

// WhatToDo are the steps for the inference nodes that do not move by
// themselves; none when every one does.
func (c NodePortChange) WhatToDo() []string {
	if !slices.ContainsFunc(c.NotMoved, func(node InferenceNodeNotMoved) bool { return !node.movesByItself() }) {
		return nil
	}
	address := c.ControlPlaneAddress
	if address == "" {
		address = fmt.Sprintf("<address of this machine>:%d", c.NewPort)
	}
	return []string{
		fmt.Sprintf("Start the inference node, or let its network reach port %d: it then moves by itself.", c.NewPort),
		fmt.Sprintf("Or connect it by hand, on its machine: sudo onprem-ai-node connect --control-plane-addresses %s", address),
		"Or finish the change without it, in the web UI: Configuration → Network → Inference node endpoints.",
	}
}

// Summary says in one sentence how far the change is.
func (c NodePortChange) Summary() string {
	switch {
	case c.ReadingProblem != "":
		return fmt.Sprintf("port %d is still open beside port %d; the inference nodes that use it could not be read: %s", c.PreviousPort, c.NewPort, c.ReadingProblem)
	case !c.Announced:
		return fmt.Sprintf("inference nodes learn port %d within a minute; port %d stays open until every one has moved", c.NewPort, c.PreviousPort)
	case len(c.NotMoved) == 0:
		return fmt.Sprintf("every inference node uses port %d; port %d closes for them within 5 minutes", c.NewPort, c.PreviousPort)
	default:
		waiting := "1 inference node has"
		if len(c.NotMoved) > 1 {
			waiting = fmt.Sprintf("%d inference nodes have", len(c.NotMoved))
		}
		return fmt.Sprintf("%s not moved from port %d to port %d; port %d stays open until then", waiting, c.PreviousPort, c.NewPort, c.PreviousPort)
	}
}

// Lines are the change as a person reads it: the summary, at most shown
// inference nodes that have not moved, each with the reason, and what to do.
func (c NodePortChange) Lines(shown int) []string {
	lines := []string{c.Summary()}
	for _, node := range c.NotMoved[:min(shown, len(c.NotMoved))] {
		lines = append(lines, "  "+node.Name+": "+node.Why())
	}
	if more := len(c.NotMoved) - shown; more > 0 {
		lines = append(lines, fmt.Sprintf("  and %d more: sudo onprem-ai-ctl status shows every one", more))
	}
	for _, step := range c.WhatToDo() {
		lines = append(lines, "  "+step)
	}
	return lines
}

// apiPorts are the ports the API answers on: its own, and the one before while it
// stays open for inference nodes.
func (e ComposeEnvironment) apiPorts() []int {
	ports := []int{e.APIHTTPSPort}
	if e.PreviousNodeConnectPortListener == apiPortListener {
		ports = append(ports, e.PreviousNodeConnectHTTPSPort)
	}
	return ports
}

// portChangeWords is what a start says about the ports it changed: what moves by
// itself, what stays open until when, and what the administrator must do. change
// is nil in a text that is read later too.
func portChangeWords(before, after ComposeEnvironment, change *NodePortChange) []string {
	var lines []string
	if after.NodePort() != before.NodePort() {
		if change == nil {
			lines = append(lines, fmt.Sprintf("The port for inference nodes is %d now. Port %d closes by itself when every one has moved.",
				after.NodePort(), after.PreviousNodeConnectHTTPSPort))
		} else {
			lines = append(lines, fmt.Sprintf("The port for inference nodes is %d now. Port %d stays open for them until every one has moved.",
				after.NodePort(), after.PreviousNodeConnectHTTPSPort))
			lines = append(lines, change.Lines(10)...)
		}
	}
	for _, port := range before.apiPorts() {
		switch {
		case port == after.APIHTTPSPort:
		case slices.Contains(after.apiPorts(), port):
			if after.APIHTTPSPort != before.APIHTTPSPort {
				lines = append(lines, fmt.Sprintf("API clients do not move by themselves: change their base URL to port %d before port %d closes. It closes when every inference node has moved.",
					after.APIHTTPSPort, port))
			}
		default:
			lines = append(lines, fmt.Sprintf("The API is on port %d, and no longer on port %d: change the base URL of every API client that uses port %d.", after.APIHTTPSPort, port, port))
		}
	}
	return append(append(lines, apiHTTPPortWords(before, after)...), adminPortWords(before, after)...)
}

// followPorts finishes a start that became healthy and may have changed the ports: the machine's
// firewall lets the published ports in and no other of ours, and the change is
// said. Nothing is done when no port changed.
func (i Installer) followPorts(ctx context.Context, generated GeneratedSettings) error {
	before, after := generated.Before, generated.After
	if slices.Equal(before.PublishedPorts(), after.PublishedPorts()) && before.NodePort() == after.NodePort() {
		return nil
	}
	i.Engine = after.ContainerEngine
	err := i.OpenPublishedPorts(ctx, i.Firewall, after.PublishedPorts())
	err = errors.Join(err, i.closeUnusedPorts(ctx, i.Firewall, after.PublishedPorts()))
	var change *NodePortChange
	if !i.SaysOnlyWhatLasts {
		change = readNodePortChange(ctx, i.Stack, after)
	}
	for _, line := range portChangeWords(before, after, change) {
		i.say("%s", line)
	}
	return err
}

// closePreviousNodePort closes the port inference nodes used before a change
// once none of them needs it. The caller holds the lock. A failure leaves the
// port open and the record as it was.
func (i Installer) closePreviousNodePort(ctx context.Context) error {
	environment, err := i.Machine.ComposeEnvironmentFor(i.Layout, true)
	if err != nil {
		return err
	}
	change := readNodePortChange(ctx, i.Stack, environment)
	if change == nil {
		return nil
	}
	if change.ReadingProblem != "" {
		return fmt.Errorf("the inference nodes that still use port %d could not be read: %s", change.PreviousPort, change.ReadingProblem)
	}
	if !change.canBeClosed {
		return nil
	}
	path := i.Layout.EnvironmentFile()
	recorded, err := i.Machine.ReadFile(path)
	if err != nil {
		return err
	}
	after := environment.withoutPreviousNodePort()
	if err := i.Machine.WriteFile(path, after.Render(), 0o600); err != nil {
		return err
	}
	if environment.PreviousNodeConnectPortListener != 0 {
		// Without its variable the service has no container: this removes it.
		if err := i.Stack.StartService(ctx, installed, PreviousNodeConnectPortService, ServiceStartTimeout); err != nil {
			return errors.Join(fmt.Errorf("port %d could not be closed: %w", change.PreviousPort, err), i.Machine.WriteFile(path, recorded, 0o600))
		}
	}
	if slices.Contains(after.PublishedPorts(), change.PreviousPort) {
		i.say("Every inference node connects to port %d: port %d takes API clients only now.", change.NewPort, change.PreviousPort)
	} else {
		i.say("Every inference node connects to port %d: port %d is closed.", change.NewPort, change.PreviousPort)
	}
	i.Engine = after.ContainerEngine
	return errors.Join(i.Machine.SyncLegacyFiles(i.Layout), i.closeUnusedPorts(ctx, i.Firewall, after.PublishedPorts()))
}
