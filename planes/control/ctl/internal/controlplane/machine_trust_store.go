package controlplane

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The machine's trust store is the operating system's own bundle of trusted
// certificate authorities: the public ones plus every authority the machine's
// administrator added to it (update-ca-trust, update-ca-certificates), usually
// from the machine's template or configuration management. Every program the
// platform runs natively on the machine trusts it already (onprem-ai-ctl, the
// inference node, the one-line installer, the container engine); the control
// plane's containers see only their image's file system, so the compose file
// mounts the bundle's folder into the trusted-certificate-authorities-bundle
// writer, which merges it into the bundle every container trusts (issue #350).

// machineTrustStoreFiles are the system certificate bundles Go's crypto/x509
// reads on Linux, in its order (crypto/x509/root_linux.go): the first that is
// a regular file is the machine's trust store, as for every Go program on the
// machine.
var machineTrustStoreFiles = []string{
	"/etc/ssl/certs/ca-certificates.crt",                // Debian, Ubuntu, Gentoo, Arch
	"/etc/pki/tls/certs/ca-bundle.crt",                  // Fedora, RHEL 6
	"/etc/ssl/ca-bundle.pem",                            // openSUSE
	"/etc/pki/tls/cacert.pem",                           // OpenELEC
	"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem", // CentOS, RHEL 7 and later
	"/etc/ssl/cert.pem",                                 // Alpine
}

// MachineTrustStoreDirectoryVariable and MachineTrustStoreFileVariable are the
// .env variables that name the machine's trust store to the compose file: the
// folder it mounts read-only into the bundle writer, and the bundle's file
// name in it. Written by every run on the machine, never kept from the
// previous file, because they are not settings: they are where this machine's
// operating system keeps its bundle.
const (
	MachineTrustStoreDirectoryVariable = "MACHINE_TRUST_STORE_DIRECTORY"
	MachineTrustStoreFileVariable      = "MACHINE_TRUST_STORE_FILE"
)

// MachineTrustStore is where the machine's trust store is: the folder of the
// bundle file with every link resolved (the compose file mounts the folder, so
// the operating system can replace the file, as update-ca-trust does, and the
// next start reads the new one), and the file's name in it. Found is false on
// a machine with no such bundle (a Mac keeps its trust store in the keychain).
type MachineTrustStore struct {
	Directory string
	File      string
	Found     bool
}

// Path is the bundle's path on the machine, for the operator's messages.
func (s MachineTrustStore) Path() string { return filepath.Join(s.Directory, s.File) }

// MachineTrustStore finds the machine's trust store: the first bundle of Go's
// list that is, after its links, a regular file.
func (m Machine) MachineTrustStore() MachineTrustStore {
	if m.operatingSystem() != "linux" {
		return MachineTrustStore{}
	}
	for _, candidate := range machineTrustStoreFiles {
		resolved, err := filepath.EvalSymlinks(m.path(candidate))
		if err != nil {
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		hostPath := resolved
		if m.Root != "" {
			hostPath = "/" + strings.TrimPrefix(strings.TrimPrefix(resolved, filepath.Clean(m.Root)), "/")
		}
		return MachineTrustStore{Directory: filepath.Dir(hostPath), File: filepath.Base(hostPath), Found: true}
	}
	return MachineTrustStore{}
}

// MachineTrustStoreAbsentDirectory is the empty folder the compose file mounts
// in the trust store's place on a machine that has none, so the mount always
// has a source and the writer finds no bundle in it.
func (l Layout) MachineTrustStoreAbsentDirectory() string {
	return filepath.Join(l.StateDirectory(), "no-machine-trust-store")
}

// machineTrustStoreEnvironment is the two .env values for store: its folder
// and file name, or none when the machine has none (the compose file then
// mounts the empty folder MachineTrustStoreAbsentDirectory, by its path in the
// data folder).
func machineTrustStoreEnvironment(store MachineTrustStore) (directory, file string) {
	if store.Found {
		return store.Directory, store.File
	}
	return "", ""
}

// ensureMachineTrustStoreAbsentDirectory creates the empty folder a machine
// without a trust store mounts in its place.
func (m Machine) ensureMachineTrustStoreAbsentDirectory(layout Layout) error {
	if err := m.Directory(layout.MachineTrustStoreAbsentDirectory(), 0o755); err != nil {
		return Unexpected("machine-trust-store-folder-not-created", fmt.Sprintf(
			"Could not create %s (%v). Nothing was changed. Report this message.", layout.MachineTrustStoreAbsentDirectory(), err))
	}
	return nil
}
