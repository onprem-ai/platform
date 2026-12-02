package machineroots_test

import (
	"bytes"
	"crypto/x509"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/machineroots"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
)

func TestReadTrustsTheFoldersCertificatesAndLogsEveryRefusedFile(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "trusted-certificate-authorities")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	authority, err := testpki.NewAuthority("___probe___ company certificate authority")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "company.crt"), []byte(authority.PEM), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "half.pem"), []byte("-----BEGIN CERTIFICATE-----\nAAAA\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	roots := machineroots.Read(folder)
	certificate, err := authority.ServerCertificate("registry.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := certificate.Leaf.Verify(x509.VerifyOptions{Roots: roots.Pool, DNSName: "registry.example.com"}); err != nil {
		t.Fatalf("the pool does not trust the folder's certificate authority: %v", err)
	}

	var logged bytes.Buffer
	roots.Log(slog.New(slog.NewTextHandler(&logged, nil)))
	for _, want := range []string{"certificates=1", "half.pem is not a valid certificate", "fix="} {
		if !strings.Contains(logged.String(), want) {
			t.Fatalf("the log lacks %q:\n%s", want, logged.String())
		}
	}
}

func TestAMissingFolderTrustsTheSystemAloneAndLogsNothing(t *testing.T) {
	roots := machineroots.Read(filepath.Join(t.TempDir(), "absent"))
	if roots.Pool == nil || !roots.Folder.Absent {
		t.Fatalf("roots = %+v", roots)
	}
	var logged bytes.Buffer
	roots.Log(slog.New(slog.NewTextHandler(&logged, nil)))
	if roots.SystemErr == nil && logged.Len() != 0 {
		t.Fatalf("a missing folder is silent, got:\n%s", logged.String())
	}
}

func TestCertificateRefusalsAreToldFromOtherPullErrors(t *testing.T) {
	for text, want := range map[string]bool{
		"x509: certificate signed by unknown authority": true,
		"Get \"https://registry-1.docker.io/v2/\": tls: failed to verify certificate: X509: Certificate Signed By Unknown Authority": true,
		"x509: certificate is not trusted":       true,
		"unable to get local issuer certificate": true,
		// A certificate authority in the folder fixes neither of these two.
		"tls: failed to verify certificate: x509: certificate is valid for a.example":          false,
		"Error response from daemon: Get https://r.example/v2/: x509: certificate has expired": false,
		"Get \"https://registry.example.com/v2/\": dial tcp: connection refused":               false,
		"toomanyrequests: You have reached your pull rate limit":                               false,
		"failed to register layer: write /var/lib/docker: no space left on device":             false,
	} {
		if got := machineroots.IsCertificateRefusal(text); got != want {
			t.Errorf("IsCertificateRefusal(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestTheDockerHubStepsNameACopyEndingInCRT(t *testing.T) {
	steps := strings.Join(machineroots.DockerHubOnDockerFix("/etc/onprem-ai/trusted-certificate-authorities/proxy.pem"), "\n")
	for _, want := range []string{
		"sudo cp /etc/onprem-ai/trusted-certificate-authorities/proxy.pem /usr/local/share/ca-certificates/proxy.crt && sudo update-ca-certificates",
		"/etc/pki/ca-trust/source/anchors/proxy.crt && sudo update-ca-trust",
		"sudo systemctl restart docker",
	} {
		if !strings.Contains(steps, want) {
			t.Fatalf("steps =\n%s\nwant %q", steps, want)
		}
	}
}
