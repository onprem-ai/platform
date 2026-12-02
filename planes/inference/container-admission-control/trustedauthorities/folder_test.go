package trustedauthorities

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// authorityPEM is a fresh self-signed certificate authority as PEM text.
func authorityPEM(t *testing.T, name string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Date(2036, 1, 2, 0, 0, 0, 0, time.UTC),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func writeFile(t *testing.T, path string, content []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, content, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil { // the umask does not narrow it
		t.Fatal(err)
	}
}

func newFolder(t *testing.T) string {
	t.Helper()
	folder := filepath.Join(t.TempDir(), "trusted-certificate-authorities")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	return folder
}

func TestTheFixedFolderPerOperatingSystem(t *testing.T) {
	if path, ok := DefaultDirectory("linux"); !ok || path != "/etc/onprem-ai/trusted-certificate-authorities" {
		t.Fatalf("linux: %q %v", path, ok)
	}
	if path, ok := DefaultDirectory("darwin"); !ok || path != "/Users/Shared/onprem-ai/trusted-certificate-authorities" {
		t.Fatalf("darwin: %q %v", path, ok)
	}
	if _, ok := DefaultDirectory("windows"); ok {
		t.Fatal("windows has no folder")
	}
}

func TestAnAbsentFolderIsSilentAndTrustsNothingOfTheOperators(t *testing.T) {
	folder := Read(filepath.Join(t.TempDir(), "missing"))
	if !folder.Absent || folder.Refusal != nil || len(folder.Usable()) != 0 || folder.Bundle() != nil {
		t.Fatalf("an absent folder: %+v", folder)
	}
}

func TestEveryUsableFileIsTrustedAndEveryOtherIsNamedWithItsReason(t *testing.T) {
	folder := newFolder(t)
	first := authorityPEM(t, "Corp Root")
	second := authorityPEM(t, "Corp Proxy")
	writeFile(t, filepath.Join(folder, "a-root.pem"), first, 0o644)
	writeFile(t, filepath.Join(folder, "b-proxy.crt"), second, 0o644)
	writeFile(t, filepath.Join(folder, "c-notes.txt"), []byte("notes"), 0o644)
	writeFile(t, filepath.Join(folder, "d-der.crt"), []byte{0x30, 0x82, 0x01}, 0o644)
	writeFile(t, filepath.Join(folder, "e-truncated.pem"), first[:len(first)-40], 0o644)
	writeFile(t, filepath.Join(folder, "f-writable.pem"), first, 0o666)
	writeFile(t, filepath.Join(folder, ".hidden.pem"), first, 0o644)

	read := Read(folder)
	if read.Refusal != nil {
		t.Fatalf("folder refused: %+v", read.Refusal)
	}
	if usable := read.Usable(); len(usable) != 2 {
		t.Fatalf("usable files: %d, want 2", len(usable))
	}
	whats := []string{}
	for _, refusal := range read.Refusals() {
		whats = append(whats, refusal.What)
	}
	joined := strings.Join(whats, "\n")
	for _, want := range []string{"c-notes.txt is ignored.", "d-der.crt holds no PEM certificate.", "e-truncated.pem is not a valid certificate.", "f-writable.pem is writable by other users."} {
		if !strings.Contains(joined, want) {
			t.Errorf("refusals %q lack %q", joined, want)
		}
	}
	if strings.Contains(joined, ".hidden.pem") {
		t.Errorf("a dot file is skipped in silence: %q", joined)
	}
	bundle := string(read.Bundle())
	if strings.Count(bundle, "-----BEGIN CERTIFICATE-----") != 2 || !strings.HasSuffix(bundle, "-----\n") {
		t.Fatalf("bundle: %q", bundle)
	}
	certificates := read.Certificates()
	if len(certificates) != 2 || certificates[0].Subject != "CN=Corp Root" || certificates[1].File != "b-proxy.crt" || certificates[0].NotAfter != "2036-01-02" {
		t.Fatalf("certificates: %+v", certificates)
	}
}

func TestAFolderOthersMayWriteTrustsNoFile(t *testing.T) {
	folder := newFolder(t)
	writeFile(t, filepath.Join(folder, "root.pem"), authorityPEM(t, "Corp Root"), 0o644)
	if err := os.Chmod(folder, 0o777); err != nil {
		t.Fatal(err)
	}
	read := Read(folder)
	if read.Refusal == nil || !strings.Contains(read.Refusal.What, "is writable by other users") || len(read.Usable()) != 0 {
		t.Fatalf("a world-writable folder: %+v", read)
	}
}

func TestALinkInTheFolderIsNotFollowed(t *testing.T) {
	folder := newFolder(t)
	outside := filepath.Join(t.TempDir(), "elsewhere.pem")
	writeFile(t, outside, authorityPEM(t, "Elsewhere"), 0o644)
	if err := os.Symlink(outside, filepath.Join(folder, "linked.pem")); err != nil {
		t.Fatal(err)
	}
	read := Read(folder)
	if len(read.Usable()) != 0 || len(read.Refusals()) != 1 || !strings.Contains(read.Refusals()[0].What, "is not a regular file") {
		t.Fatalf("a linked file: %+v", read)
	}
}

func TestAFolderThatIsAFileIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trusted-certificate-authorities")
	writeFile(t, path, []byte("x"), 0o644)
	if read := Read(path); read.Refusal == nil || !strings.Contains(read.Refusal.What, "is not a folder") {
		t.Fatalf("a file: %+v", read)
	}
}

func TestThePoolAddsTheFoldersAuthoritiesToTheSystemRoots(t *testing.T) {
	folder := newFolder(t)
	writeFile(t, filepath.Join(folder, "root.pem"), authorityPEM(t, "Corp Root"), 0o644)
	pool, _ := Read(folder).Pool()
	empty, _ := Read(filepath.Join(t.TempDir(), "missing")).Pool()
	if pool.Equal(empty) {
		t.Fatal("the folder's authority is not in the pool")
	}
}
