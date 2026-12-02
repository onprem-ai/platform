package nodeidentity

import (
	"crypto/x509"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/machineroots"
)

// UseSystemRootsForTest stands roots in for this machine's trusted
// certificate authorities until the test ends: the stand-in for a public
// certificate authority.
func UseSystemRootsForTest(t *testing.T, roots *x509.CertPool) {
	t.Helper()
	previous := systemRoots
	systemRoots = func() (*x509.CertPool, error) { return roots, nil }
	t.Cleanup(func() { systemRoots = previous })
}

// UseTrustedAuthoritiesFolderForTest makes this machine's trusted roots the
// system roots plus the trusted certificate authorities folder at directory,
// read at every verification the way the service reads the machine's own
// folder once, until the test ends.
func UseTrustedAuthoritiesFolderForTest(t *testing.T, directory string) {
	t.Helper()
	previous := systemRoots
	systemRoots = func() (*x509.CertPool, error) {
		roots := machineroots.Read(directory)
		return roots.Pool, roots.SystemErr
	}
	t.Cleanup(func() { systemRoots = previous })
}
