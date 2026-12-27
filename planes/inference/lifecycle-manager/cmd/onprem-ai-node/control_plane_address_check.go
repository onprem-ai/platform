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

// parseControlPlaneFlag reads --control-plane-addresses: one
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
// passed, else the complete reason.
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
	ctx context.Context, addresses []string, check func(ctx context.Context, address string) error,
) []addressCheck {
	checks := make([]addressCheck, len(addresses))
	var wait sync.WaitGroup
	for index, address := range addresses {
		wait.Go(func() {
			checkContext, cancel := context.WithTimeout(ctx, controlPlaneCheckTimeout)
			defer cancel()
			checks[index] = addressCheck{address: address, err: check(checkContext, address)}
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
	// joinToken is set by a command that removes data before it joins. An address
	// passes then only when the control plane itself answers there that it takes the
	// token, and the command is refused when none does.
	joinToken string
	stdout    io.Writer
	stderr    io.Writer
}

// joinRefused is the control plane's own refusal of the join, found before
// anything changed.
type joinRefused struct{ error }

func (r joinRefused) Unwrap() error { return r.error }

// check is one address's check before the join.
func (c controlPlaneAddressesCheck) check(ctx context.Context, address string) error {
	err := grpctransport.CheckControlPlaneAgainstPinnedRoot(ctx, address, c.pinnedRootFingerprint, c.proxy)
	if err != nil || c.joinToken == "" {
		return err
	}
	if err := openAndClose(ctx, grpctransport.EnrollmentDialer(c.pinnedRootFingerprint, c.proxy), address); err != nil {
		return err
	}
	err = nodeidentity.CheckEnrollment(ctx, enrollRequest(address,
		joinCredentials{joinToken: c.joinToken, pinnedRootFingerprint: c.pinnedRootFingerprint}, c.proxy))
	var refusal *nodeidentity.Failure
	if errors.As(err, &refusal) && refusal.Code != nodeidentity.CodeControlPlaneUnreachable {
		return joinRefused{err}
	}
	return err
}

// openAndClose opens one connection up to its inner TLS, where the control plane
// proves itself with its own root, and closes it. It sends nothing.
func openAndClose(ctx context.Context, dialer grpctransport.Dialer, address string) error {
	connection, err := dialer.DialContext(ctx, address)
	if err != nil {
		return err
	}
	return connection.Close()
}

// noAddressAnswered is the refusal when no address passed.
func noAddressAnswered(checks []addressCheck, nothingChanged string) error {
	reasons := make([]string, len(checks))
	for index, check := range checks {
		reasons[index] = check.address + ": " + strings.TrimRight(check.err.Error(), ". ")
	}
	return &installer.Failure{Code: "control-plane-address-does-not-answer", Expected: true, Message: fmt.Sprintf(
		"No address answered as this inference node's control plane (%s). %s Check the address and that this machine "+
			"can reach that port.", strings.Join(reasons, "; "), nothingChanged)}
}

// joinAddress checks every address and answers the one the join goes
// through: the first that passed. An address of another control plane
// refuses the whole command (an expected failure naming every such address);
// an address that could not be checked is kept, with one warning line naming
// its complete reason. When no address passed, the join goes through the
// first address and its own failure names that address's complete reason, so
// the check adds no line for it. With a joinToken the command is refused instead.
func (c controlPlaneAddressesCheck) joinAddress(ctx context.Context) (string, error) {
	if len(c.addresses) == 0 {
		return "", nil
	}
	_, _ = fmt.Fprintln(c.stdout, "==> Checking that every control plane address presents the root certificate this command pins")
	checks := checkControlPlaneAddresses(ctx, c.addresses, c.check)
	if refusal := c.foreignAddressesRefusal(checks); refusal != nil {
		return "", refusal
	}
	joinAddress, answered := firstThatPassed(checks)
	if !answered {
		if c.joinToken != "" {
			return "", c.joinRefusal(checks)
		}
		joinAddress = c.addresses[0]
	}
	warnOfUncheckedAddresses(c.stderr, checks, joinAddress, "before joining")
	return joinAddress, nil
}

// joinRefusal is why no address takes the join: the control plane's own refusal
// (the join token), or that none answered.
func (c controlPlaneAddressesCheck) joinRefusal(checks []addressCheck) error {
	for _, check := range checks {
		var refused joinRefused
		var failure *installer.Failure
		if errors.As(check.err, &refused) && errors.As(asInstallFailure(refused.error), &failure) {
			failure.Message += " " + c.nothingChanged
			return failure
		}
	}
	return noAddressAnswered(checks, c.nothingChanged)
}

func firstThatPassed(checks []addressCheck) (string, bool) {
	for _, check := range checks {
		if check.err == nil {
			return check.address, true
		}
	}
	return "", false
}

// warnOfUncheckedAddresses names every address that did not pass, except the one
// the command goes on with.
func warnOfUncheckedAddresses(stderr io.Writer, checks []addressCheck, used, when string) {
	for _, check := range checks {
		if check.err != nil && check.address != used {
			_, _ = fmt.Fprintf(stderr, "Warning: Could not check %s %s: %s. It is kept; the inference node tries it again once it runs.\n",
				check.address, when, strings.TrimRight(check.err.Error(), ". "))
		}
	}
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
				"Remove %s from --control-plane-addresses or correct it, or copy a fresh install command from "+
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
			"Remove %s from --control-plane-addresses or correct them, or copy a fresh install command from "+
			"Servers, Add Inference Node.",
		named, what, strings.Join(issued, "; "), c.pinnedRootFingerprint, c.nothingChanged, named)}
}
