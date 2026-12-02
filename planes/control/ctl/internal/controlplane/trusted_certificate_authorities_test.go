package controlplane

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane/testpki"
)

// testCertificate makes one self-signed certificate authority, as the PEM
// text of its certificate, under a name no real authority has: a test value
// that cannot be mistaken for one.
func testCertificate(t *testing.T, name string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	certificate, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate})
}

// readForTest reads the folder the way the install's proxy check and the
// doctor read it, and answers the usable files' certificate names in order
// and the log.
func readForTest(t *testing.T, operatorDirectory string) (names []string, log string) {
	t.Helper()
	buffer := &bytes.Buffer{}
	folder := readTrustedCertificateAuthorities(operatorDirectory,
		func(format string, arguments ...any) { fmt.Fprintf(buffer, format, arguments...) })
	for _, content := range folder.Usable() {
		for rest := content; ; {
			var block *pem.Block
			block, rest = pem.Decode(rest)
			if block == nil {
				break
			}
			certificate, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				t.Fatal(err)
			}
			names = append(names, certificate.Subject.CommonName)
		}
	}
	return names, buffer.String()
}

// TestAFileThatCannotBeUsedIsNamedWithTheReasonAndSkipped pins the rules the
// machine's reader and the control plane's reader of the folder apply, with their own
// words in the project's message layout: a file that is neither .pem nor
// .crt, one without the certificate marker, one whose certificates do not
// all parse (truncated the way a half-copied file is, also behind one valid
// certificate, and a truncated block of any kind), and one that cannot be
// read at all, are each named with the reason as the Cause and the fix as
// the numbered Fix step, and skipped; the other files are still trusted, and
// a dot file is skipped in silence. One such file must never reach a trust
// pool, because it would make every reader refuse the whole set.
func TestAFileThatCannotBeUsedIsNamedWithTheReasonAndSkipped(t *testing.T) {
	operatorFolder := t.TempDir()
	writes := map[string][]byte{
		"operator-ca.pem": testCertificate(t, "___probe___ operator authority"),
		"junk.pem":        []byte("not a certificate at all\n"),
		"notes.txt":       []byte("a note the folder must ignore\n"),
		"truncated.pem":   []byte("-----BEGIN CERTIFICATE-----\ntruncated\n"),
		"valid-then-truncated.pem": append(testCertificate(t, "___probe___ second authority"),
			[]byte("-----BEGIN CERTIFICATE-----\ntruncated\n")...),
		"key-then-truncated.pem": append(testCertificate(t, "___probe___ third authority"),
			[]byte("-----BEGIN EC PRIVATE KEY-----\ntruncated\n")...),
		".hidden.pem": testCertificate(t, "___probe___ hidden authority"),
	}
	for name, content := range writes {
		if err := os.WriteFile(filepath.Join(operatorFolder, name), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A directory named like a certificate file: unreadable as a file
	// whatever the uid that runs the test.
	if err := os.Mkdir(filepath.Join(operatorFolder, "unreadable.pem"), 0o755); err != nil {
		t.Fatal(err)
	}
	names, log := readForTest(t, operatorFolder)

	if len(names) != 1 || names[0] != "___probe___ operator authority" {
		t.Fatalf("the usable files hold %v, want the one usable file only", names)
	}
	// Each unusable file's refusal is three lines of the layout (what
	// failed, the Cause, the one Fix step).
	lines := strings.Split(strings.TrimSuffix(log, "\n"), "\n")
	if len(lines) != 6*3 {
		t.Fatalf("the log holds %d lines, want three per unusable file (6):\n%s", len(lines), log)
	}
	for name, want := range map[string]string{
		"junk.pem": operatorFolder + "/junk.pem holds no PEM certificate.\n" +
			"Cause:   no -----BEGIN CERTIFICATE----- line in the file\n" +
			"Fix:     1. Convert it with: openssl x509 -inform der -in " + operatorFolder + "/junk.pem -out " + operatorFolder + "/junk.pem.pem",
		"notes.txt": operatorFolder + "/notes.txt is ignored.\n" +
			"Cause:   only files ending in .pem or .crt are read.\n" +
			"Fix:     1. Rename it to end in .pem or .crt, or take it out of the folder",
		"truncated.pem": operatorFolder + "/truncated.pem is not a valid certificate.\n" +
			"Cause:   bad end line: no -----END CERTIFICATE----- closes the CERTIFICATE block\n" +
			"Fix:     1. Copy the whole file again, or take it out of the folder",
		"valid-then-truncated.pem": operatorFolder + "/valid-then-truncated.pem is not a valid certificate.\n" +
			"Cause:   bad end line: no -----END CERTIFICATE----- closes the CERTIFICATE block\n" +
			"Fix:     1. Copy the whole file again, or take it out of the folder",
		"key-then-truncated.pem": operatorFolder + "/key-then-truncated.pem is not a valid certificate.\n" +
			"Cause:   bad end line: no -----END EC PRIVATE KEY----- closes the EC PRIVATE KEY block\n" +
			"Fix:     1. Copy the whole file again, or take it out of the folder",
		"unreadable.pem": operatorFolder + "/unreadable.pem is not a regular file.\n" +
			"Cause:   a link or a folder is not read: copy the certificate file itself in.\n" +
			"Fix:     1. Replace it with the file: sudo cp --remove-destination <the PEM file> " + operatorFolder + "/unreadable.pem",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the log misses %s's refusal:\n%s\nthe log:\n%s", name, want, log)
			continue
		}
		if assertOperatorMessageLayout(t, want) {
			t.Errorf("%s's refusal names a report no command wrote:\n%s", name, want)
		}
	}
	if strings.Contains(log, ".hidden.pem") {
		t.Errorf("a dot file is named, want it skipped in silence:\n%s", log)
	}
}

// TestNoFolderMountedOrAFolderAbsentIsSilent pins the two silent cases: no
// file is usable and nothing is logged.
func TestNoFolderMountedOrAFolderAbsentIsSilent(t *testing.T) {
	for name, operatorDirectory := range map[string]string{
		"no folder mounted": "",
		"a folder absent":   filepath.Join(t.TempDir(), "trusted-certificate-authorities"),
	} {
		t.Run(name, func(t *testing.T) {
			names, log := readForTest(t, operatorDirectory)
			if len(names) != 0 || log != "" {
				t.Errorf("read %v with log %q, want nothing", names, log)
			}
		})
	}
}

// TestAnUnreadableFolderIsNamedAndNoFileIsUsed pins that a folder that
// cannot be used (here: a file where the folder should be) is named with the
// reason, and none of the operator's authorities is used.
func TestAnUnreadableFolderIsNamedAndNoFileIsUsed(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "trusted-certificate-authorities")
	if err := os.WriteFile(folder, []byte("not a folder\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	names, log := readForTest(t, folder)
	if len(names) != 0 {
		t.Errorf("read %v, want nothing", names)
	}
	if !strings.Contains(log, folder+" is not a folder.") ||
		!strings.Contains(log, "Fix:     1. Move the file away, then create the folder: sudo install -d -m 0755 "+folder) {
		t.Errorf("the log = %q, want the folder named with the reason", log)
	}
}

// TestTrustPoolAddsTheOperatorsAuthoritiesToTheMachinesRoots pins what the
// install's proxy check trusts (issue #348, E2): the machine's system roots,
// with the operator's own certificate authorities from the folder added, not
// given instead of them. A certificate the folder's authority signed verifies
// with the pool; without the folder it does not, because no system root holds
// the authority. A file that cannot be used is named on the log with the
// reason and skipped, and the other files are still trusted.
func TestTrustPoolAddsTheOperatorsAuthoritiesToTheMachinesRoots(t *testing.T) {
	authority, err := testpki.NewAuthority("___probe___ operator authority")
	if err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, "operator-ca.pem"), []byte(authority.PEM), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "junk.pem"), []byte("not a certificate at all\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	log := &bytes.Buffer{}
	pool := TrustPool(folder, func(format string, arguments ...any) { fmt.Fprintf(log, format, arguments...) })
	certificate, err := authority.ServerCertificate("localhost.")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := certificate.Leaf.Verify(x509.VerifyOptions{Roots: pool}); err != nil {
		t.Fatalf("the pool does not trust the operator's authority: %v", err)
	}
	// The public roots are never replaced by the operator's: with no folder,
	// the pool is the machine's system roots alone, which do not hold the
	// test authority.
	if _, err := certificate.Leaf.Verify(x509.VerifyOptions{Roots: TrustPool("", nil)}); err == nil {
		t.Fatal("a certificate of the operator's authority verifies without the folder; the system roots alone must refuse it")
	}
	if !strings.Contains(log.String(), folder+"/junk.pem holds no PEM certificate") {
		t.Errorf("the log = %q, want the unusable file named with its reason", log.String())
	}
}
