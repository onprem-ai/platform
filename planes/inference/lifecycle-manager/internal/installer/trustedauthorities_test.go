//go:build !windows

package installer

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
)

func TestTheInstallCreatesTheTrustedCertificateAuthoritiesFolder(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	if layout.TrustedCertificateAuthoritiesDirectory != trustedauthorities.LinuxDirectory {
		t.Fatalf("the folder = %q, want %q", layout.TrustedCertificateAuthoritiesDirectory, trustedauthorities.LinuxDirectory)
	}
	previous := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(previous) })
	if err := install.EnsureTrustedCertificateAuthoritiesDirectory(); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(root, layout.TrustedCertificateAuthoritiesDirectory)
	info, err := os.Stat(folder)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o755 {
		t.Fatalf("the folder = %v, %v; want a 0755 folder whatever the umask", info, err)
	}
}

// TestTheInstallKeepsAnExistingTrustedCertificateAuthoritiesFolder: the
// folder is the operator's, so an install over it changes neither its files
// nor its mode (doctor names a mode the node refuses).
func TestTheInstallKeepsAnExistingTrustedCertificateAuthoritiesFolder(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	folder := filepath.Join(root, layout.TrustedCertificateAuthoritiesDirectory)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	certificate := filepath.Join(folder, "company.pem")
	if err := os.WriteFile(certificate, []byte("___probe___ the operator's file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := install.EnsureTrustedCertificateAuthoritiesDirectory(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(folder)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("the existing folder's mode was changed: %v, %v", info, err)
	}
	if content, err := os.ReadFile(certificate); err != nil || string(content) != "___probe___ the operator's file" {
		t.Fatalf("the operator's file was changed: %q, %v", content, err)
	}
}

// TestUninstallLeavesTheTrustedCertificateAuthoritiesFolder: the folder is
// the operator's, and a control plane on the same machine reads it too.
func TestUninstallLeavesTheTrustedCertificateAuthoritiesFolder(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	if _, err := install.WriteConfiguration(nil, "", ForwardProxy{}); err != nil {
		t.Fatal(err)
	}
	if err := install.EnsureTrustedCertificateAuthoritiesDirectory(); err != nil {
		t.Fatal(err)
	}
	if _, err := install.RemovePaths(install.UninstallPaths(layout.DataDirectory, false)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, layout.EnvFile)); !os.IsNotExist(err) {
		t.Fatalf("the configuration file must be removed: %v", err)
	}
	if info, err := os.Stat(filepath.Join(root, layout.TrustedCertificateAuthoritiesDirectory)); err != nil || !info.IsDir() {
		t.Fatalf("the uninstall removed the trusted certificate authorities folder: %v", err)
	}
}

func TestAMacOSInstallHasNoTrustedCertificateAuthoritiesFolder(t *testing.T) {
	install, layout, root := newTestInstaller(t, "darwin", newFakeRunner())
	if layout.TrustedCertificateAuthoritiesDirectory != "" {
		t.Fatalf("the macOS layout names a folder: %q", layout.TrustedCertificateAuthoritiesDirectory)
	}
	if err := install.EnsureTrustedCertificateAuthoritiesDirectory(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, trustedauthorities.LinuxDirectory)); !os.IsNotExist(err) {
		t.Fatalf("a macOS install created the Linux folder: %v", err)
	}
}
