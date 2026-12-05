package controlplane

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The Configuration page's Certificates card names no path, setting or command of
// the installer: it links to this guide, the one place an operator reads them. The
// guide is plain text, so nothing would tell it that the installer moved a folder;
// this test does, from the installer's own layout.
func TestTheProvisionedCertificatesGuideNamesTheInstallersPaths(t *testing.T) {
	guidePath := filepath.Join("..", "..", "..", "..", "..", "docs", "guides", "certificates-and-network", "provisioned-certificates.md")
	content, err := os.ReadFile(guidePath)
	if err != nil {
		t.Fatalf("read the guide %s: %v", guidePath, err)
	}
	guide := string(content)
	linux := Layout{
		ConfigDirectory: DefaultAdministratorConfigDirectories["linux"],
		Data:            DefaultDataDirectories["linux"],
	}
	for _, named := range []string{
		linux.AdministratorConfigFile(),
		linux.TLSDirectory() + "/",
		"tls/" + TLSCertificateFileName,
		"tls/" + TLSPrivateKeyFileName,
		"TLS_CERTIFICATE_FILE",
		"TLS_PRIVATE_KEY_FILE",
	} {
		if !strings.Contains(guide, named) {
			t.Errorf("%s does not name %q, which the installer uses: correct the guide", guidePath, named)
		}
	}
}
