package nodeidentity_test

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
)

// TestTheControlPlaneConnectionTrustsTheFoldersCertificateAuthority: a
// control plane whose certificate is issued by a certificate authority the
// operator copied into the trusted certificate authorities folder (a company
// authority, or a proxy that inspects TLS) is trusted with no trust bundle;
// without that file it is refused.
func TestTheControlPlaneConnectionTrustsTheFoldersCertificateAuthority(t *testing.T) {
	company, err := testpki.NewAuthority("___probe___ company certificate authority")
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := company.ServerCertificate("control-plane.example")
	if err != nil {
		t.Fatal(err)
	}
	const address = "control-plane.example:443"
	presented := []*x509.Certificate{certificate.Leaf}
	folder := filepath.Join(t.TempDir(), "trusted-certificate-authorities")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	nodeidentity.UseTrustedAuthoritiesFolderForTest(t, folder)

	refused := nodeidentity.VerifyServerCertificate(presented, address, nil)
	if refused == nil || !strings.Contains(refused.Error(), "is issued neither by a certificate authority this machine trusts") {
		t.Fatalf("without the folder's file the certificate must be refused, got %v", refused)
	}

	if err := os.WriteFile(filepath.Join(folder, "company.crt"), []byte(company.PEM), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := nodeidentity.VerifyServerCertificate(presented, address, nil); err != nil {
		t.Fatalf("a certificate issued by the folder's certificate authority must be trusted, got %v", err)
	}
}
