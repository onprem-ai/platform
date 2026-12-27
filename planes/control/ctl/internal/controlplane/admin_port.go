package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
)

// A change of ADMIN_HTTPS_PORT through the web UI or MCP locks nobody out: a
// firewall may let nobody in on the new port, and nobody has to have a shell on
// the machine. So the port before stays open, in a container of its own, until
// somebody has signed in to the web UI on the new one.

// PreviousAdminPortService keeps the port open that the web UI had before a
// change made in the web UI or through MCP.
const PreviousAdminPortService = "edge-previous-admin-port"

const previousAdminHTTPSPortVariable = "PREVIOUS_ADMIN_HTTPS_PORT"

// adminPortBefore says what a run that applies the config file does with the
// port the web UI had before.
type adminPortBefore int

const (
	// keepAdminPortBefore leaves one that is open as it is: a start.
	keepAdminPortBefore adminPortBefore = iota
	// openAdminPortBefore keeps the port of now open when it changes: a change
	// made in the web UI or through MCP.
	openAdminPortBefore
	// closeAdminPortBefore closes it: onprem-ai-ctl config apply, whose user
	// is on the machine and is not locked out.
	closeAdminPortBefore
)

// withAdminPort is the environment with the web UI's port that a config file
// gives. While a port before is open, nobody has signed in on the port of now,
// so another change keeps the one before.
func (e ComposeEnvironment) withAdminPort(port int, before adminPortBefore) ComposeEnvironment {
	after := e
	after.AdminHTTPSPort = port
	switch {
	case before == closeAdminPortBefore:
		after.PreviousAdminHTTPSPort = 0
	case before == openAdminPortBefore && port != e.AdminHTTPSPort && e.PreviousAdminHTTPSPort == 0:
		after.PreviousAdminHTTPSPort = e.AdminHTTPSPort
	}
	if after.PreviousAdminHTTPSPort == port {
		after.PreviousAdminHTTPSPort = 0
	}
	return after
}

// adminPortWords is what a start says about the web UI's port when it changed.
func adminPortWords(before, after ComposeEnvironment) []string {
	var lines []string
	if after.AdminHTTPSPort != before.AdminHTTPSPort {
		line := fmt.Sprintf("The web UI, the control plane's API and MCP are on port %d now", after.AdminHTTPSPort)
		if after.PreviousAdminHTTPSPort == 0 {
			lines = append(lines, fmt.Sprintf("%s, and no longer on port %d.", line, before.AdminHTTPSPort))
		} else {
			lines = append(lines, fmt.Sprintf("%s. Port %d stays open until somebody has signed in to the web UI on port %d. Give agents and scripts the new port before that.",
				line, after.PreviousAdminHTTPSPort, after.AdminHTTPSPort))
		}
	}
	if port := before.PreviousAdminHTTPSPort; port != 0 && !slices.Contains(after.PublishedPorts(), port) {
		lines = append(lines, fmt.Sprintf("Port %d, which the web UI had before, is closed.", port))
	}
	return lines
}

// webUIReached is what the control plane writes into the shared folder once
// somebody signed in to the web UI on its new port.
type webUIReached struct {
	AdminHTTPSPort int `json:"admin_https_port"`
}

// followAdminPortChange closes the port the web UI had before a change once
// somebody has signed in on the new one.
func (k *Keeper) followAdminPortChange() {
	environment, err := k.Machine.ComposeEnvironmentFor(k.Layout, true)
	if err == nil && environment.PreviousAdminHTTPSPort == 0 {
		return
	}
	if err == nil {
		var reached webUIReached
		if reached, err = k.Machine.readWebUIReached(k.Layout); err == nil && reached.AdminHTTPSPort != environment.AdminHTTPSPort {
			return
		}
	}
	if err == nil {
		err = k.call(ServiceStartTimeout, func(ctx context.Context) error { return k.installer().closePreviousAdminPort(ctx, environment) })
	}
	if err != nil {
		k.fail(KeeperFailure{Service: PreviousAdminPortService, Code: "previous-web-ui-port-not-closed", Message: fmt.Sprintf(
			"The port that the web UI had before the last change stays open for now (%s). It is tried again every %s; nothing is to be done unless this stays.",
			errorreportsCrop(err.Error(), 600), words(KeeperRound))})
	}
}

// readWebUIReached answers the zero value while nobody has signed in.
func (m Machine) readWebUIReached(layout Layout) (webUIReached, error) {
	var reached webUIReached
	content, err := m.readSharedFile(layout.WebUIReachedFile())
	if errors.Is(err, fs.ErrNotExist) {
		return reached, nil
	}
	if err == nil {
		err = json.Unmarshal(content, &reached)
	}
	if err != nil {
		return webUIReached{}, fmt.Errorf("could not read %s: %w", layout.WebUIReachedFile(), err)
	}
	return reached, nil
}

// closePreviousAdminPort closes the port the web UI had before. The caller holds
// the lock. A failure leaves the port open and the record as it was.
func (i Installer) closePreviousAdminPort(ctx context.Context, environment ComposeEnvironment) error {
	path := i.Layout.EnvironmentFile()
	recorded, err := i.Machine.ReadFile(path)
	if err != nil {
		return err
	}
	after := environment
	after.PreviousAdminHTTPSPort = 0
	if err := i.Machine.WriteFile(path, after.Render(), 0o600); err != nil {
		return err
	}
	// Without its variable the service has no container: this removes it.
	if err := i.Stack.StartService(ctx, installed, PreviousAdminPortService, ServiceStartTimeout); err != nil {
		return errors.Join(fmt.Errorf("port %d could not be closed: %w", environment.PreviousAdminHTTPSPort, err), i.Machine.WriteFile(path, recorded, 0o600))
	}
	i.say("Somebody has signed in to the web UI on port %d: port %d is closed.", after.AdminHTTPSPort, environment.PreviousAdminHTTPSPort)
	i.Engine = after.ContainerEngine
	return errors.Join(i.Machine.SyncLegacyFiles(i.Layout), removeIfPresent(i.Machine.path(i.Layout.WebUIReachedFile())),
		i.closeUnusedPorts(ctx, i.Firewall, after.PublishedPorts()))
}
