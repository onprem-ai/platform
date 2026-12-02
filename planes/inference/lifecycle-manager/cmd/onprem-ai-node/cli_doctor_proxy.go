package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/grpctransport"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
)

// controlPlaneCheckTimeout bounds one check connection to a control-plane
// machine (the doctor's, and the install and connect commands' check of each
// address before joining): long enough for a slow proxy, short enough that an
// operator who runs the command is not left waiting on a black hole.
const controlPlaneCheckTimeout = 15 * time.Second

// doctorProxyRow is the forward proxy in the doctor's report: whether one is
// in use (its address redacted), and whether the control plane is reachable
// the way the node reaches it.
type doctorProxyRow struct {
	InUse bool `json:"in_use"`
	// Address is the proxy's address with any sign-in redacted; null when
	// no proxy is configured.
	Address *string `json:"address"`
	NoProxy *string `json:"no_proxy"`
	// ControlPlaneAddress is the address the check dialled; null when the
	// node has no control-plane address configured.
	ControlPlaneAddress *string `json:"control_plane_address"`
	// ThroughProxy says whether that address goes through the proxy (false
	// when NO_PROXY exempts it or no proxy is configured).
	ThroughProxy bool `json:"through_proxy"`
	// Reachable is whether the TLS connection to the control plane
	// completed; Problem is why not, with the next step; both null when no
	// address was checked.
	Reachable *bool   `json:"reachable"`
	Problem   *string `json:"problem"`
}

// doctorProxyCheck is a seam so the doctor's tests answer without a network.
var doctorProxyCheck = grpctransport.CheckControlPlaneReachable

// doctorProxyOf reports the proxy and checks the first configured
// control-plane address through it, with the node's certificate when it
// has one.
func doctorProxyOf(ctx context.Context, settings config.Settings) doctorProxyRow {
	proxy := settings.OutboundProxy
	row := doctorProxyRow{InUse: proxy.InUse()}
	if proxy.InUse() {
		address := proxy.Address()
		row.Address = &address
		if noProxy := proxy.NoProxy(); noProxy != "" {
			row.NoProxy = &noProxy
		}
	}
	if len(settings.BootstrapControlPlaneAddresses) == 0 {
		return row
	}
	address := settings.BootstrapControlPlaneAddresses[0]
	row.ControlPlaneAddress = &address
	row.ThroughProxy = proxy.For(address) != nil
	material, err := nodeidentity.In(settings.InferenceNodeDataDirectory).Load()
	if err != nil && !errors.Is(err, nodeidentity.ErrNoCertificate) {
		material = nil
	}
	checkContext, cancel := context.WithTimeout(ctx, controlPlaneCheckTimeout)
	defer cancel()
	reachable := true
	if err := doctorProxyCheck(checkContext, material, address, proxy); err != nil {
		reachable = false
		problem := err.Error()
		row.Problem = &problem
	}
	row.Reachable = &reachable
	return row
}

// doctorProxyLines render the proxy for the operator.
func doctorProxyLines(row doctorProxyRow) []string {
	route := "directly"
	var lines []string
	if row.InUse {
		line := "Proxy: " + *row.Address
		if row.NoProxy != nil {
			line += fmt.Sprintf(" (not for: %s)", *row.NoProxy)
		}
		lines = append(lines, line+".")
		if row.ThroughProxy {
			route = "through the proxy"
		}
	} else {
		lines = append(lines, "Proxy: none, every connection goes directly.")
	}
	switch {
	case row.ControlPlaneAddress == nil:
		lines = append(lines, "  Control plane reachable: not checked, no control-plane address is configured.")
	case *row.Reachable:
		lines = append(lines, fmt.Sprintf("  Control plane reachable %s: yes, %s answered.", route, *row.ControlPlaneAddress))
	default:
		lines = append(lines, fmt.Sprintf("  Control plane reachable %s: no. %s", route, *row.Problem))
	}
	return lines
}
