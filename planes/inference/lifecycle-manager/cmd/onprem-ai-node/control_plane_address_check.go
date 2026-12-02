// The check `onprem-ai-node install` and `onprem-ai-node connect` run before
// they join: every control-plane address the command names is checked
// against the root certificate the command pins, so an address of another
// control plane is refused while nothing is installed, changed or sent yet,
// instead of becoming a fallback address that never connects.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/controlplaneaddress"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/grpctransport"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
)

// The refusals of a command that names an address whose certificate another
// root issued: an address of another control plane (its root is named as a
// control plane's root is), or an address of some other server with its own
// certificate authority.
const (
	codeControlPlaneAddressOfAnotherControlPlane = "control-plane-address-of-another-control-plane"
	codeControlPlaneAddressNotThisControlPlane   = "control-plane-address-not-this-control-plane"
)

// parseControlPlaneFlag reads --control-plane-gateway-address: one
// control-plane address or several, comma-separated, each host[:port] (the
// port 443 when none is written, an IPv6 address bracketed), in the given
// order. Empty stays empty (the command decides what that means); an
// unusable entry is an expected failure naming that entry and where the
// right command comes from.
func parseControlPlaneFlag(text string) ([]string, error) {
	addresses, err := controlplaneaddress.ParseList(text)
	if err != nil {
		return nil, &installer.Failure{Code: "control-plane-address-invalid", Expected: true, Message: err.Error()}
	}
	return addresses, nil
}

// addressCheck is how the check of one address went: nil when the address
// presented a certificate the pinned root (or this machine's trusted roots)
// issued, else the complete reason.
type addressCheck struct {
	address string
	err     error
}

// anotherRoot is a root the check's refusal names: the address presented a
// chain issued by a root that is neither this control plane's (the pinned
// one) nor one this machine trusts.
type anotherRoot struct {
	fingerprint string
	// isAControlPlanes is whether the root is named as a control plane's root
	// is: the address belongs to a different control plane, and not to some
	// other server with its own certificate authority.
	isAControlPlanes bool
}

// anotherRoot answers the root the check's refusal names. A refusal on a
// connection through the forward proxy that the proxy's decryption explains
// is the proxy's, never another root's.
func (c addressCheck) anotherRoot() (anotherRoot, bool) {
	var inspected *outboundproxy.InspectedError
	if errors.As(c.err, &inspected) {
		return anotherRoot{}, false
	}
	fingerprint, isAControlPlanes, ok := nodeidentity.AnotherRootOf(c.err)
	return anotherRoot{fingerprint: fingerprint, isAControlPlanes: isAControlPlanes}, ok
}

// checkControlPlaneAddresses checks every address concurrently, each within
// controlPlaneCheckTimeout, and answers the outcomes in the given order.
//
// errgroup is not used: it cancels the other checks at the first failure
// and keeps only that one error, while here every failure is data the
// command reports (a refusal names every foreign address, a warning names
// every address that could not be checked). A WaitGroup with one result slot
// per address is the allSettled fan-out.
func checkControlPlaneAddresses(
	ctx context.Context, addresses []string, pinnedRootFingerprint string, proxy *outboundproxy.Proxy,
) []addressCheck {
	checks := make([]addressCheck, len(addresses))
	var wait sync.WaitGroup
	for index, address := range addresses {
		wait.Go(func() {
			checkContext, cancel := context.WithTimeout(ctx, controlPlaneCheckTimeout)
			defer cancel()
			checks[index] = addressCheck{address: address,
				err: grpctransport.CheckControlPlaneAgainstPinnedRoot(checkContext, address, pinnedRootFingerprint, proxy)}
		})
	}
	wait.Wait()
	return checks
}

// controlPlaneAddressesCheck is one command's check before its join.
type controlPlaneAddressesCheck struct {
	addresses             []string
	pinnedRootFingerprint string
	proxy                 *outboundproxy.Proxy
	// nothingChanged is the command's own words for what the refusal left
	// as it was: "Nothing was installed." or "Nothing was changed.".
	nothingChanged string
	stdout         io.Writer
	stderr         io.Writer
}

// joinAddress checks every address and answers the one the join goes
// through: the first that passed. An address of another control plane
// refuses the whole command (an expected failure naming every such address);
// an address that could not be checked is kept, with one warning line naming
// its complete reason. When no address passed, the join goes through the
// first address and its own failure names that address's complete reason, so
// the check adds no line for it.
func (c controlPlaneAddressesCheck) joinAddress(ctx context.Context) (string, error) {
	if len(c.addresses) == 0 {
		return "", nil
	}
	_, _ = fmt.Fprintln(c.stdout, "==> Checking that every control plane address presents the root certificate this command pins")
	checks := checkControlPlaneAddresses(ctx, c.addresses, c.pinnedRootFingerprint, c.proxy)
	if refusal := c.foreignAddressesRefusal(checks); refusal != nil {
		return "", refusal
	}
	joinAddress := c.addresses[0]
	for _, check := range checks {
		if check.err == nil {
			joinAddress = check.address
			break
		}
	}
	for _, check := range checks {
		if check.err != nil && check.address != joinAddress {
			_, _ = fmt.Fprintf(c.stderr, "Warning: Could not check %s before joining: %s. It is kept; the inference node tries it again once it runs.\n",
				check.address, strings.TrimRight(check.err.Error(), ". "))
		}
	}
	return joinAddress, nil
}

// foreignAddressesRefusal is the refusal naming every checked address whose
// certificate a root other than the pinned one issued, that root presented by
// the address itself; nil when there is none. An address whose root is named
// as a control plane's root belongs to a different control plane; any other is
// not this control plane, and the refusal says only that.
func (c controlPlaneAddressesCheck) foreignAddressesRefusal(checks []addressCheck) error {
	var foreign []string
	var roots []anotherRoot
	for _, check := range checks {
		if root, ok := check.anotherRoot(); ok {
			foreign = append(foreign, check.address)
			roots = append(roots, root)
		}
	}
	if len(foreign) == 0 {
		return nil
	}
	allControlPlanes := true
	for _, root := range roots {
		allControlPlanes = allControlPlanes && root.isAControlPlanes
	}
	code := codeControlPlaneAddressOfAnotherControlPlane
	if !allControlPlanes {
		code = codeControlPlaneAddressNotThisControlPlane
	}
	if len(foreign) == 1 {
		what := "belongs to a different control plane"
		if !allControlPlanes {
			what = "is not this control plane"
		}
		return &installer.Failure{Code: code, Expected: true, Message: fmt.Sprintf(
			"%s %s: its certificate is issued by another root (SHA-256 %s), not by the root this command pins (%s). %s "+
				"Remove %s from --control-plane-gateway-address or correct it, or copy a fresh install command from "+
				"Servers, Add Inference Node.",
			foreign[0], what, roots[0].fingerprint, c.pinnedRootFingerprint, c.nothingChanged, foreign[0])}
	}
	what := "belong to a different control plane"
	if !allControlPlanes {
		what = "are not this control plane"
	}
	issued := make([]string, len(foreign))
	for index := range foreign {
		issued[index] = fmt.Sprintf("%s: SHA-256 %s", foreign[index], roots[index].fingerprint)
	}
	named := strings.Join(foreign[:len(foreign)-1], ", ") + " and " + foreign[len(foreign)-1]
	return &installer.Failure{Code: code, Expected: true, Message: fmt.Sprintf(
		"%s %s: their certificates are issued by another root (%s), not by the root this command pins (%s). %s "+
			"Remove %s from --control-plane-gateway-address or correct them, or copy a fresh install command from "+
			"Servers, Add Inference Node.",
		named, what, strings.Join(issued, "; "), c.pinnedRootFingerprint, c.nothingChanged, named)}
}
