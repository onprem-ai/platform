package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/grpctransport"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
)

// newTestAuthority mints an independent root: the control plane a test pins,
// or another control plane.
func newTestAuthority(t *testing.T, name string) *testpki.Authority {
	t.Helper()
	authority, err := testpki.NewAuthority(name)
	if err != nil {
		t.Fatal(err)
	}
	return authority
}

// startTLSEdge starts a TLS 1.3 server on loopback presenting a certificate
// from authority for the names, the way a control-plane machine's edge
// presents its own; it completes every handshake and closes the connection.
// It answers the address the node dials.
func startTLSEdge(t *testing.T, authority *testpki.Authority, names ...string) string {
	t.Helper()
	certificate, err := authority.ServerCertificate(names...)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := tls.NewListener(plain, authority.ServerTLSConfig(certificate, false))
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			accepted, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				_ = accepted.(*tls.Conn).HandshakeContext(context.Background())
				_ = accepted.Close()
			}()
		}
	}()
	return listener.Addr().String()
}

// TestEveryAddressIsClassifiedAgainstThePinnedRoot: an address whose
// certificate the pinned root issued passes; one whose chain another control
// plane's root issued is foreign, naming that root; one that could not be
// checked (refused, or a certificate that does not name the address) is
// neither, and keeps its complete reason. The outcomes come in the given
// order.
func TestEveryAddressIsClassifiedAgainstThePinnedRoot(t *testing.T) {
	pinned := newTestAuthority(t, "onprem.ai control plane root ___probe___ pinned")
	foreign := newTestAuthority(t, "onprem.ai control plane root ___probe___ another")
	privateAuthority := newTestAuthority(t, "___probe___ router private certificate authority")
	passing := startTLSEdge(t, pinned, "127.0.0.1")
	ofAnotherControlPlane := startTLSEdge(t, foreign, "127.0.0.1")
	ofAnotherServer := startTLSEdge(t, privateAuthority, "127.0.0.1")
	wrongName := startTLSEdge(t, pinned, "localhost")
	unreachable := closedAddress(t)
	cases := []struct {
		name    string
		address string
		passes  bool
		foreign string
		reason  []string
	}{
		{"the pinned control plane passes", passing, true, "", nil},
		{"another control plane is foreign", ofAnotherControlPlane, false, foreign.Fingerprint(),
			[]string{ofAnotherControlPlane + " belongs to a different control plane", foreign.Fingerprint()}},
		{"another server with its own certificate authority is foreign, not a control plane", ofAnotherServer, false,
			privateAuthority.Fingerprint(), []string{"does not trust the certificate of " + ofAnotherServer, privateAuthority.Fingerprint(),
				"___probe___ router private certificate authority"}},
		{"a certificate that does not name the address could not be checked", wrongName, false, "",
			[]string{"does not name 127.0.0.1 (it names localhost)"}},
		{"a refused connection could not be checked", unreachable, false, "", []string{unreachable, "connection refused"}},
	}
	addresses := make([]string, len(cases))
	for index, testCase := range cases {
		addresses[index] = testCase.address
	}
	checks := checkControlPlaneAddresses(context.Background(), addresses, func(ctx context.Context, address string) error {
		return grpctransport.CheckControlPlaneAgainstPinnedRoot(ctx, address, pinned.Fingerprint(), nil)
	})
	for index, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			check := checks[index]
			if check.address != testCase.address {
				t.Fatalf("outcome %d is for %s, want %s: the outcomes must keep the given order", index, check.address, testCase.address)
			}
			if (check.err == nil) != testCase.passes {
				t.Fatalf("the check = %v, want passing %v", check.err, testCase.passes)
			}
			root, isForeign := check.anotherRoot()
			fingerprint := root.fingerprint
			if fingerprint != testCase.foreign || isForeign != (testCase.foreign != "") {
				t.Fatalf("foreign root = %q, %v; want %q", fingerprint, isForeign, testCase.foreign)
			}
			if isForeign && root.isAControlPlanes != strings.Contains(testCase.name, "another control plane is foreign") {
				t.Fatalf("the root counts as a control plane's: %v, for %q", root.isAControlPlanes, testCase.name)
			}
			for _, want := range testCase.reason {
				if !strings.Contains(check.err.Error(), want) {
					t.Fatalf("the reason %q lacks %q", check.err, want)
				}
			}
		})
	}
}

// TestTheRefusalNamesEveryAddressOfAnotherControlPlane: one foreign address
// is named with its root, the pinned root and the next step; several are
// named together in one message; the command's own words say what was left
// as it was.
func TestTheRefusalNamesEveryAddressOfAnotherControlPlane(t *testing.T) {
	pinned := newTestAuthority(t, "onprem.ai control plane root ___probe___ pinned")
	foreign := newTestAuthority(t, "onprem.ai control plane root ___probe___ another")
	third := newTestAuthority(t, "onprem.ai control plane root ___probe___ third")
	privateAuthority := newTestAuthority(t, "___probe___ router private certificate authority")
	passing := startTLSEdge(t, pinned, "127.0.0.1")
	firstForeign := startTLSEdge(t, foreign, "127.0.0.1")
	secondForeign := startTLSEdge(t, third, "127.0.0.1")
	otherServer := startTLSEdge(t, privateAuthority, "127.0.0.1")
	cases := []struct {
		name           string
		addresses      []string
		nothingChanged string
		code           string
		want           []string
	}{
		{"one address, install", []string{passing, firstForeign}, "Nothing was installed.", codeControlPlaneAddressOfAnotherControlPlane, []string{
			firstForeign + " belongs to a different control plane: its certificate is issued by another root (SHA-256 " +
				foreign.Fingerprint() + "), not by the root this command pins (" + pinned.Fingerprint() + "). Nothing was installed. " +
				"Remove " + firstForeign + " from --control-plane-addresses or correct it, or copy a fresh install command " +
				"from Servers, Add Inference Node.",
		}},
		{"another server's root is not called a control plane", []string{passing, otherServer}, "Nothing was installed.",
			codeControlPlaneAddressNotThisControlPlane, []string{
				otherServer + " is not this control plane: its certificate is issued by another root (SHA-256 " +
					privateAuthority.Fingerprint() + "), not by the root this command pins (" + pinned.Fingerprint() + ").",
				"Remove " + otherServer + " from --control-plane-addresses",
			}},
		{"two addresses, connect", []string{firstForeign, passing, secondForeign}, "Nothing was changed.", codeControlPlaneAddressOfAnotherControlPlane, []string{
			firstForeign + " and " + secondForeign + " belong to a different control plane",
			firstForeign + ": SHA-256 " + foreign.Fingerprint(), secondForeign + ": SHA-256 " + third.Fingerprint(),
			"not by the root this command pins (" + pinned.Fingerprint() + "). Nothing was changed.",
			"Remove " + firstForeign + " and " + secondForeign + " from --control-plane-addresses",
			"Servers, Add Inference Node",
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			address, err := controlPlaneAddressesCheck{
				addresses: testCase.addresses, pinnedRootFingerprint: pinned.Fingerprint(),
				nothingChanged: testCase.nothingChanged, stdout: &stdout, stderr: &stderr,
			}.joinAddress(context.Background())
			var failure *installer.Failure
			if !errors.As(err, &failure) || !failure.Expected || failure.Code != testCase.code || address != "" {
				t.Fatalf("joinAddress = %q, %v; want the expected refusal %s", address, err, testCase.code)
			}
			if testCase.code == codeControlPlaneAddressNotThisControlPlane && strings.Contains(failure.Message, "different control plane") {
				t.Fatalf("another server was called a control plane: %q", failure.Message)
			}
			for _, want := range testCase.want {
				if !strings.Contains(failure.Message, want) {
					t.Fatalf("the refusal %q lacks %q", failure.Message, want)
				}
			}
			if len(failure.Message) > 1000 {
				t.Fatalf("the refusal is %d characters, more than an operator message may be", len(failure.Message))
			}
		})
	}
}

// TestInstallWithAnAddressOfAnotherControlPlaneInstallsNothing: the install
// refuses before anything is installed, written or sent: no service account,
// no configuration file, no identity, and the join token never reached
// either control plane.
func TestInstallWithAnAddressOfAnotherControlPlaneInstallsNothing(t *testing.T) {
	fake := startJoinFake(t)
	fake.AddJoinToken("___probe___join-token")
	foreignRoot := newTestAuthority(t, "onprem.ai control plane root ___probe___ another")
	foreign := startJoinFake(t, fakecontrolplane.WithAuthority(foreignRoot))
	foreign.AddJoinToken("___probe___join-token")
	fixture := newInstallFixture(t, "3.2.0")
	code := fixture.runWith(t, fixture.joinSettings(), "--control-plane-addresses", fake.Address()+","+foreign.Address(),
		"--join-token", "___probe___join-token", "--control-plane-root-certificate-sha256", fake.Authority().Fingerprint())
	if code != 1 {
		t.Fatalf("exit %d, want 1\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	for _, want := range []string{
		"Error: " + foreign.Address() + " belongs to a different control plane: its certificate is issued by another root (SHA-256 " +
			foreignRoot.Fingerprint() + "), not by the root this command pins (" + fake.Authority().Fingerprint() + ").",
		"Nothing was installed.", "Remove " + foreign.Address() + " from --control-plane-addresses",
	} {
		if !strings.Contains(fixture.stderr.String(), want) {
			t.Fatalf("stderr lacks %q:\n%s", want, fixture.stderr.String())
		}
	}
	if len(fake.Enrollments()) != 0 || len(foreign.Enrollments()) != 0 {
		t.Fatalf("the join token was sent: %+v %+v", fake.Enrollments(), foreign.Enrollments())
	}
	for _, call := range fixture.runner.calls {
		if (strings.HasPrefix(call, "useradd ") || strings.HasPrefix(call, "groupadd ")) && !strings.HasSuffix(call, " --help") {
			t.Fatalf("the refused install created the service account: %v", fixture.runner.calls)
		}
	}
	if _, err := os.Lstat(filepath.Join(fixture.root, fixture.layout.EnvFile)); !os.IsNotExist(err) {
		t.Fatalf("the refused install wrote the configuration file: %v", err)
	}
	if joined, err := nodeidentity.In(filepath.Join(fixture.root, fixture.layout.DataDirectory)).HasCertificate(); err != nil || joined {
		t.Fatalf("the refused install wrote an identity: %v, %v", joined, err)
	}
	if fixture.downloads.Load() != 0 {
		t.Fatalf("%d downloads after the refusal, want none", fixture.downloads.Load())
	}
}

// TestInstallKeepsAnAddressItCouldNotCheckAndJoinsThroughTheNext: an
// address that does not answer gets one warning line with its complete
// reason, the join goes through the next address, and the configuration
// file keeps every address in the given order.
func TestInstallKeepsAnAddressItCouldNotCheckAndJoinsThroughTheNext(t *testing.T) {
	fake := startJoinFake(t)
	fake.AddJoinToken("___probe___join-token")
	unreachable := closedAddress(t)
	fixture := newInstallFixture(t, "3.2.0")
	fixture.node.set(true, true)
	code := fixture.runWith(t, fixture.joinSettings(), "--control-plane-addresses", unreachable+","+fake.Address(),
		"--join-token", "___probe___join-token", "--control-plane-root-certificate-sha256", fake.Authority().Fingerprint())
	if code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	stderr := fixture.stderr.String()
	warning := "Warning: Could not check " + unreachable + " before joining: "
	if strings.Count(stderr, warning) != 1 || !strings.Contains(stderr, "connection refused") ||
		!strings.Contains(stderr, "It is kept; the inference node tries it again once it runs.") {
		t.Fatalf("stderr lacks the one warning with its complete reason:\n%s", stderr)
	}
	if !strings.Contains(fixture.stdout.String(), "==> Joining the control plane at "+fake.Address()+"\n") {
		t.Fatalf("the join did not go through the address that passed:\n%s", fixture.stdout.String())
	}
	if len(fake.Enrollments()) != 1 {
		t.Fatalf("enrollments = %d, want 1", len(fake.Enrollments()))
	}
	content, err := os.ReadFile(filepath.Join(fixture.root, fixture.layout.EnvFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "CONTROL_PLANE_ADDRESSES="+unreachable+","+fake.Address()+"\n") {
		t.Fatalf("the configuration lacks both addresses in the given order:\n%s", content)
	}
}

// TestInstallWhereNoAddressPassesFailsAsTheJoinDoes: with no address that
// passes, the join through the first one fails with its complete reason, and
// the check adds no second, vaguer line about that address.
func TestInstallWhereNoAddressPassesFailsAsTheJoinDoes(t *testing.T) {
	unreachable := closedAddress(t)
	fixture := newInstallFixture(t, "3.2.0")
	pinned := newTestAuthority(t, "onprem.ai control plane root ___probe___ pinned")
	code := fixture.runWith(t, fixture.joinSettings(), "--control-plane-addresses", unreachable,
		"--join-token", "___probe___join-token", "--control-plane-root-certificate-sha256", pinned.Fingerprint())
	if code != 1 {
		t.Fatalf("exit %d, want 1\nstderr:\n%s", code, fixture.stderr.String())
	}
	stderr := fixture.stderr.String()
	if !strings.Contains(stderr, "Could not reach the control plane at "+unreachable+" to join it") || !strings.Contains(stderr, "connection refused") {
		t.Fatalf("stderr lacks the join's complete reason:\n%s", stderr)
	}
	if strings.Contains(stderr, "Could not check") {
		t.Fatalf("the check added a second line about the same address:\n%s", stderr)
	}
}

// TestConnectWithAnAddressOfAnotherControlPlaneChangesNothing: connect
// refuses before it stops the service, joins or writes anything, in its own
// words.
func TestConnectWithAnAddressOfAnotherControlPlaneChangesNothing(t *testing.T) {
	fixture := newMembershipFixture(t)
	foreignRoot := newTestAuthority(t, "onprem.ai control plane root ___probe___ another")
	foreign := startJoinFake(t, fakecontrolplane.WithAuthority(foreignRoot))
	fixture.fake.AddJoinToken("___probe___token")
	envPath := filepath.Join(fixture.root, fixture.layout.EnvFile)
	before, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	code := fixture.runCommand(t, runConnectCommandWith, "--join-token", "___probe___token",
		"--control-plane-root-certificate-sha256", fixture.fake.Authority().Fingerprint(),
		"--control-plane-addresses", foreign.Address()+","+fixture.fake.Address())
	if code != 1 {
		t.Fatalf("exit %d, want 1\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	for _, want := range []string{
		foreign.Address() + " belongs to a different control plane", foreignRoot.Fingerprint(),
		"Nothing was changed.", "Servers, Add Inference Node",
	} {
		if !strings.Contains(fixture.stderr.String(), want) {
			t.Fatalf("stderr lacks %q:\n%s", want, fixture.stderr.String())
		}
	}
	if fixture.runner.has("systemctl") || len(fixture.fake.Enrollments()) != 0 || len(foreign.Enrollments()) != 0 {
		t.Fatalf("the refused connect changed something: %v, %+v", fixture.runner.calls, fixture.fake.Enrollments())
	}
	after, err := os.ReadFile(envPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the refused connect changed the configuration file (%v):\n%s", err, after)
	}
}

// TestConnectWritesEveryAddress: the configuration file gets the given
// addresses in their order, and the database's endpoints become exactly
// those addresses (the database orders its candidates itself).
func TestConnectWritesEveryAddress(t *testing.T) {
	fixture := newMembershipFixture(t)
	fixture.fake.RemoveInferenceNode(fixture.nodeID)
	fixture.fake.AddJoinToken("___probe___token")
	fixture.connected = true
	_, port, err := net.SplitHostPort(fixture.fake.Address())
	if err != nil {
		t.Fatal(err)
	}
	second := net.JoinHostPort("localhost", port)
	if code := fixture.runCommand(t, runConnectCommandWith, "--join-token", "___probe___token",
		"--control-plane-root-certificate-sha256", fixture.fake.Authority().Fingerprint(),
		"--control-plane-addresses", fixture.fake.Address()+","+second); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	content, err := os.ReadFile(filepath.Join(fixture.root, fixture.layout.EnvFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "CONTROL_PLANE_ADDRESSES="+fixture.fake.Address()+","+second+"\n") {
		t.Fatalf("configuration:\n%s", content)
	}
	recorded, err := readNodeDatabase(context.Background(), filepath.Join(fixture.rootedDataDirectory(), "inference-node.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	got := slices.Sorted(slices.Values(recorded.ControlPlaneAddresses))
	if want := slices.Sorted(slices.Values([]string{fixture.fake.Address(), second})); !slices.Equal(got, want) {
		t.Fatalf("the database's endpoints = %v, want both addresses", recorded.ControlPlaneAddresses)
	}
}
