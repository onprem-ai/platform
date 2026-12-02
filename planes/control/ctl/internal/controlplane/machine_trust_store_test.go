package controlplane

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeMachineFile writes content at path under the machine's root.
func writeMachineFile(t *testing.T, machine Machine, path, content string) {
	t.Helper()
	full := machine.Path(path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestTheMachineTrustStoreIsTheBundleGoReads pins where the control plane
// looks for the machine's trust store (issue #350): the first bundle of Go's
// own list, its links resolved, so the compose file mounts the folder the
// operating system really writes, and nothing on a machine without one.
func TestTheMachineTrustStoreIsTheBundleGoReads(t *testing.T) {
	t.Run("RHEL: the link to the extracted bundle is followed", func(t *testing.T) {
		machine := Machine{Root: t.TempDir(), OperatingSystem: "linux"}
		writeMachineFile(t, machine, "/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem", "___probe___ bundle\n")
		if err := os.MkdirAll(machine.Path("/etc/pki/tls/certs"), 0o755); err != nil {
			t.Fatal(err)
		}
		// The link is absolute, as on a RHEL machine; under the test's root it
		// names the root's copy.
		if err := os.Symlink(machine.Path("/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem"), machine.Path("/etc/pki/tls/certs/ca-bundle.crt")); err != nil {
			t.Fatal(err)
		}
		got := machine.MachineTrustStore()
		want := MachineTrustStore{Directory: "/etc/pki/ca-trust/extracted/pem", File: "tls-ca-bundle.pem", Found: true}
		if got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})
	t.Run("Debian and Ubuntu", func(t *testing.T) {
		machine := Machine{Root: t.TempDir(), OperatingSystem: "linux"}
		writeMachineFile(t, machine, "/etc/ssl/certs/ca-certificates.crt", "___probe___ bundle\n")
		got := machine.MachineTrustStore()
		if got.Path() != "/etc/ssl/certs/ca-certificates.crt" || !got.Found {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("no bundle", func(t *testing.T) {
		machine := Machine{Root: t.TempDir(), OperatingSystem: "linux"}
		if err := os.MkdirAll(machine.Path("/etc/ssl/certs/ca-certificates.crt"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := machine.MachineTrustStore(); got.Found {
			t.Fatalf("a folder in the bundle's place is no trust store, got %+v", got)
		}
	})
	t.Run("a Mac keeps its trust store in the keychain", func(t *testing.T) {
		machine := Machine{Root: t.TempDir(), OperatingSystem: "darwin"}
		writeMachineFile(t, machine, "/etc/ssl/cert.pem", "___probe___ bundle\n")
		if got := machine.MachineTrustStore(); got.Found {
			t.Fatalf("got %+v, want none", got)
		}
	})
}

// TestTheComposeEnvironmentNamesTheMachineTrustStore pins the two .env lines
// the compose file mounts the trust store from, and none for a machine
// without one: the compose file mounts the empty folder by its path in the
// data folder then.
func TestTheComposeEnvironmentNamesTheMachineTrustStore(t *testing.T) {
	directory, file := machineTrustStoreEnvironment(MachineTrustStore{Directory: "/etc/ssl/certs", File: "ca-certificates.crt", Found: true})
	rendered := string(ComposeEnvironment{MachineTrustStoreDirectory: directory, MachineTrustStoreFile: file}.Render())
	for _, want := range []string{"MACHINE_TRUST_STORE_DIRECTORY=/etc/ssl/certs\n", "MACHINE_TRUST_STORE_FILE=ca-certificates.crt\n"} {
		if !strings.Contains(rendered, want) {
			t.Errorf(".env lacks %q:\n%s", want, rendered)
		}
	}
	directory, file = machineTrustStoreEnvironment(MachineTrustStore{})
	if directory != "" || file != "" {
		t.Fatalf("a machine without a trust store names none, got %q %q", directory, file)
	}
}

// TestTheUpdateJobKeepsTheTrustStoreTheMachineNamed pins the update job's
// rule: inside its container it sees the job's own file system, so it keeps
// the lines a run on the machine wrote, and only a run on the machine
// replaces them.
func TestTheUpdateJobKeepsTheTrustStoreTheMachineNamed(t *testing.T) {
	machine := Machine{Root: t.TempDir(), OperatingSystem: "linux"}
	layout := Layout{Directory: "/opt/onprem-ai/control-plane"}
	writeMachineFile(t, machine, layout.EnvironmentFile(), "MACHINE_TRUST_STORE_DIRECTORY=/etc/pki/ca-trust/extracted/pem\nMACHINE_TRUST_STORE_FILE=tls-ca-bundle.pem\n")
	writeMachineFile(t, machine, "/etc/ssl/certs/ca-certificates.crt", "___probe___ the job's own bundle\n")

	if _, err := machine.WriteComposeEnvironment(layout, false); err != nil {
		t.Fatal(err)
	}
	kept, err := machine.ReadFile(layout.EnvironmentFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(kept), "MACHINE_TRUST_STORE_DIRECTORY=/etc/pki/ca-trust/extracted/pem\n") {
		t.Fatalf("the update job replaced the machine's trust store:\n%s", kept)
	}

	if _, err := machine.WriteComposeEnvironment(layout, true); err != nil {
		t.Fatal(err)
	}
	replaced, err := machine.ReadFile(layout.EnvironmentFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(replaced), "MACHINE_TRUST_STORE_DIRECTORY=/etc/ssl/certs\n") ||
		!strings.Contains(string(replaced), "MACHINE_TRUST_STORE_FILE=ca-certificates.crt\n") {
		t.Fatalf("a run on the machine must name the trust store it finds:\n%s", replaced)
	}
}
