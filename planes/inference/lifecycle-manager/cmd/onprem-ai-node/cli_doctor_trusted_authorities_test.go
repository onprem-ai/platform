package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
)

// trustedAuthoritiesFixture is a folder with one trusted certificate
// authority and one refused file, and a certs.d with the platform's file for
// one registry and the operator's own file for another.
func trustedAuthoritiesFixture(t *testing.T) (trustedauthorities.Folder, string) {
	t.Helper()
	base := t.TempDir()
	folder := filepath.Join(base, "trusted-certificate-authorities")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	authority, err := testpki.NewAuthority("___probe___ company certificate authority")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "company.pem"), []byte(authority.PEM), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "notes.txt"), []byte("___probe___"), 0o644); err != nil {
		t.Fatal(err)
	}
	certificates := filepath.Join(base, "certs.d")
	if _, err := trustedauthorities.WriteRegistryFile(certificates, "registry.example.com", []byte(authority.PEM)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(certificates, "operators.example.com"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certificates, "operators.example.com", "ca.crt"), []byte(authority.PEM), 0o644); err != nil {
		t.Fatal(err)
	}
	return trustedauthorities.Read(folder), certificates
}

func TestTheDoctorListsTheTrustedCertificateAuthoritiesAndTheRefusedFiles(t *testing.T) {
	folder, certificates := trustedAuthoritiesFixture(t)

	row := doctorTrustedAuthoritiesOf(folder, config.EngineDocker, nil, certificates)

	if !row.Present || len(row.Certificates) != 1 || row.Certificates[0].File != "company.pem" ||
		!strings.Contains(row.Certificates[0].Subject, "___probe___ company certificate authority") || row.Certificates[0].NotAfter == "" {
		t.Fatalf("certificates = %+v", row.Certificates)
	}
	if len(row.RefusedFiles) != 1 || !strings.Contains(row.RefusedFiles[0].What, "notes.txt is ignored") || len(row.RefusedFiles[0].Fix) == 0 {
		t.Fatalf("refused = %+v", row.RefusedFiles)
	}
	if row.ContainerEngine != "docker" || len(row.Registries) != 1 || row.Registries[0] != "registry.example.com" {
		t.Fatalf("the certs.d files = %q %v", row.ContainerEngine, row.Registries)
	}
	if row.DockerHub == nil || !strings.Contains(row.DockerHub.Cause[0], "Docker does not read certs.d for Docker Hub") ||
		!strings.Contains(strings.Join(row.DockerHub.Fix, "\n"), "sudo systemctl restart docker") {
		t.Fatalf("the Docker Hub note = %+v", row.DockerHub)
	}

	lines := strings.Join(doctorTrustedAuthoritiesLines(row), "\n")
	for _, want := range []string{
		"Trusted certificate authorities: " + folder.Path + ", beside the system's:",
		"  company.pem: CN=___probe___ company certificate authority, valid until ",
		"  Not trusted: " + filepath.Join(folder.Path, "notes.txt") + " is ignored.",
		"               Cause:   only files ending in .pem or .crt are read.",
		"               Fix:     1. Rename it to end in .pem or .crt",
		"  Image pulls (docker): the folder's certificates are in " + certificates + " for: registry.example.com",
		"  Images from Docker Hub do not trust " + folder.Path + ".",
		"/usr/local/share/ca-certificates/company.crt && sudo update-ca-certificates",
		"           2. sudo systemctl restart docker",
	} {
		if !strings.Contains(lines, want) {
			t.Fatalf("lines =\n%s\nwant %q", lines, want)
		}
	}

	encoded, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"folder":`, `"certificates":[{"file":"company.pem"`, `"refused":[{"what":`, `"registries":["registry.example.com"]`, `"docker_hub":{`} {
		if !strings.Contains(string(encoded), want) {
			t.Fatalf("JSON = %s\nwant %s", encoded, want)
		}
	}
}

func TestTheDoctorOnPodmanHasNoDockerHubNote(t *testing.T) {
	folder, certificates := trustedAuthoritiesFixture(t)
	row := doctorTrustedAuthoritiesOf(folder, config.EnginePodman, nil, certificates)
	if row.DockerHub != nil || row.ContainerEngine != "podman" {
		t.Fatalf("row = %+v", row)
	}
}

func TestTheDoctorSaysAMissingFolderTrustsOnlyTheSystem(t *testing.T) {
	missing := trustedauthorities.Read(filepath.Join(t.TempDir(), "trusted-certificate-authorities"))
	row := doctorTrustedAuthoritiesOf(missing, config.EngineDocker, nil, filepath.Join(t.TempDir(), "certs.d"))
	if row.Present || row.DockerHub != nil || len(row.Registries) != 0 {
		t.Fatalf("row = %+v", row)
	}
	lines := strings.Join(doctorTrustedAuthoritiesLines(row), "\n")
	for _, want := range []string{"does not exist; only the system's are trusted.", "for: none yet (each registry's file is written at its next pull)"} {
		if !strings.Contains(lines, want) {
			t.Fatalf("lines =\n%s\nwant %q", lines, want)
		}
	}
}

func TestTheDoctorNamesAConfigurationWithAnUnknownEngine(t *testing.T) {
	folder, _ := trustedAuthoritiesFixture(t)
	row := doctorTrustedAuthoritiesOf(folder, "", errors.New("CONTAINER_ENGINE is \"containerd\""), "")
	if row.RegistriesProblem == nil || !strings.Contains(strings.Join(doctorTrustedAuthoritiesLines(row), "\n"), "Image pulls: CONTAINER_ENGINE is") {
		t.Fatalf("row = %+v", row)
	}
}
