package nodeidentity_test

import (
	"crypto/x509"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
)

func TestTheServerNameIsTheDialledHostNameAndNoneForAnIP(t *testing.T) {
	cases := map[string]string{
		"control-plane.example:443": "control-plane.example",
		"control-plane.example":     "control-plane.example",
		"192.0.2.10:443":            "",
		"[2001:db8::1]:443":         "",
		"2001:db8::1":               "",
	}
	for address, want := range cases {
		if got := nodeidentity.ServerName(address); got != want {
			t.Errorf("ServerName(%q) = %q, want %q", address, got, want)
		}
	}
	if host := nodeidentity.DialedHost("[2001:db8::1]:443"); host != "2001:db8::1" {
		t.Errorf("DialedHost = %q, want the IPv6 address without brackets", host)
	}
}

// TestARefusedChainOfAnotherControlPlaneIsNamedAsSuch: a chain that verifies
// to a root it presents, a root neither this machine nor the trust bundle
// trusts, is another control plane's; the refusal names the address, that
// root's fingerprint and the next step. Every other unknown authority keeps
// the generic refusal.
func TestARefusedChainOfAnotherControlPlaneIsNamedAsSuch(t *testing.T) {
	nodeidentity.UseSystemRootsForTest(t, x509.NewCertPool())
	own, err := testpki.NewAuthority("onprem.ai control plane root ___probe___ own")
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := testpki.NewAuthority("onprem.ai control plane root ___probe___ another")
	if err != nil {
		t.Fatal(err)
	}
	third, err := testpki.NewAuthority("___probe___ a third root")
	if err != nil {
		t.Fatal(err)
	}
	privateAuthority, err := testpki.NewAuthority("___probe___ router private certificate authority")
	if err != nil {
		t.Fatal(err)
	}
	trustBundle := x509.NewCertPool()
	trustBundle.AddCert(own.Certificate)
	chainOf := func(authority *testpki.Authority, extra ...*x509.Certificate) []*x509.Certificate {
		t.Helper()
		certificate, err := authority.ServerCertificate("10.0.0.9")
		if err != nil {
			t.Fatal(err)
		}
		return append([]*x509.Certificate{certificate.Leaf}, extra...)
	}
	const address = "10.0.0.9:443"
	cases := []struct {
		name             string
		presented        []*x509.Certificate
		foreign          string
		isAControlPlanes bool
		want             []string
	}{
		{"the chain of another control plane", chainOf(foreign, foreign.Certificate), foreign.Fingerprint(), true, []string{
			address + " belongs to a different control plane (its certificate is issued by another root, SHA-256 " + foreign.Fingerprint() + ")",
			"so this inference node did not trust the connection",
			"Remove or correct this address: copy a fresh connect command from Servers, Add Inference Node",
			"Configuration, Network, Inference node endpoints",
		}},
		{"the chain of another server with its own certificate authority", chainOf(privateAuthority, privateAuthority.Certificate),
			privateAuthority.Fingerprint(), false, []string{
				"This machine does not trust the certificate of " + address + " (it is issued by another root, " +
					`"___probe___ router private certificate authority", SHA-256 ` + privateAuthority.Fingerprint() + ")",
				"If it is your company's certificate authority, add that root certificate to /etc/onprem-ai/trusted-certificate-authorities/",
				"the address is not this control plane: copy a fresh connect command from Servers, Add Inference Node",
			}},
		{"a chain that presents no root", chainOf(foreign), "", false, []string{
			"The certificate presented by " + address + " names it but is issued neither by a certificate authority this machine trusts",
			"sudo systemctl restart onprem-ai-inference-node",
		}},
		{"a presented root that did not issue the chain", chainOf(foreign, third.Certificate), "", false, []string{
			"The certificate presented by " + address + " names it but is issued neither by a certificate authority this machine trusts",
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			err := nodeidentity.VerifyServerCertificate(testCase.presented, address, trustBundle)
			var refusal *nodeidentity.ServerCertificateRefusal
			if !errors.As(err, &refusal) {
				t.Fatalf("VerifyServerCertificate = %v, want a refusal", err)
			}
			for _, want := range testCase.want {
				if !strings.Contains(refusal.Message, want) {
					t.Fatalf("the refusal %q lacks %q", refusal.Message, want)
				}
			}
			fingerprint, isAControlPlanes, isForeign := nodeidentity.AnotherRootOf(fmt.Errorf("wrapped: %w", err))
			if fingerprint != testCase.foreign || isForeign != (testCase.foreign != "") || isAControlPlanes != testCase.isAControlPlanes {
				t.Fatalf("AnotherRootOf = %q, %v, %v; want %q, %v", fingerprint, isAControlPlanes, isForeign, testCase.foreign, testCase.isAControlPlanes)
			}
			if !testCase.isAControlPlanes && strings.Contains(refusal.Message, "different control plane") {
				t.Fatalf("an unknown authority was named another control plane: %q", refusal.Message)
			}
		})
	}
	if err := nodeidentity.VerifyServerCertificate(chainOf(own, own.Certificate), address, trustBundle); err != nil {
		t.Fatalf("the own control plane's chain was refused: %v", err)
	}
}
