package trustedauthorities

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTheRegistryOfAnImageReference(t *testing.T) {
	for reference, want := range map[string]string{
		"postgres:17.11-alpine@sha256:b0f9":                                 "docker.io",
		"vllm/vllm-openai:v0.9.2":                                           "docker.io",
		"docker.io/library/busybox":                                         "docker.io",
		"index.docker.io/library/alpine":                                    "docker.io",
		"ghcr.io/ggml-org/llama.cpp:server":                                 "ghcr.io",
		"nvcr.io/nvidia/vllm:25.09-py3":                                     "nvcr.io",
		"platform.registry.onprem.ai/platform/control-plane/backend@sha256": "platform.registry.onprem.ai",
		"harbor.corp.example:8443/mirror/vllm":                              "harbor.corp.example:8443",
		"localhost/model:1":                                                 "localhost",
	} {
		got, err := RegistryOf(reference)
		if err != nil || got != want {
			t.Errorf("RegistryOf(%q) = %q, %v; want %q", reference, got, err, want)
		}
	}
	for _, reference := range []string{"..:1/x", "a..b.example/x", "-bad.example/x", "[::1]:5000/x"} {
		if registry, err := RegistryOf(reference); err == nil {
			t.Errorf("RegistryOf(%q) = %q, want a refusal", reference, registry)
		}
	}
}

func TestDockerReadsCertsDForEveryRegistryButDockerHub(t *testing.T) {
	if DockerReadsCertificatesFor("docker.io") || !DockerReadsCertificatesFor("ghcr.io") {
		t.Fatal("Docker reads certs.d for every registry but Docker Hub")
	}
}

func TestTheRegistryFileIsWrittenReplacedAndRemovedAndNothingElseIsTouched(t *testing.T) {
	root := filepath.Join(t.TempDir(), "certs.d")
	changed, err := WriteRegistryFile(root, "ghcr.io", []byte("first\n"))
	if err != nil || !changed {
		t.Fatalf("first write: %v %v", changed, err)
	}
	path := filepath.Join(root, "ghcr.io", RegistryFileName)
	if content, _ := os.ReadFile(path); string(content) != "first\n" {
		t.Fatalf("content %q", content)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v", info.Mode())
	}
	if changed, err := WriteRegistryFile(root, "ghcr.io", []byte("first\n")); err != nil || changed {
		t.Fatalf("the same content changes nothing: %v %v", changed, err)
	}
	operators := filepath.Join(root, "ghcr.io", "ca.crt")
	writeFile(t, operators, []byte("the operator's own"), 0o644)
	if changed, err := WriteRegistryFile(root, "ghcr.io", []byte("second\n")); err != nil || !changed {
		t.Fatalf("a new bundle: %v %v", changed, err)
	}
	if registries, err := RegistriesWithFile(root); err != nil || len(registries) != 1 || registries[0] != "ghcr.io" {
		t.Fatalf("registries %v %v", registries, err)
	}
	if removed, err := WriteRegistryFile(root, "ghcr.io", nil); err != nil || !removed {
		t.Fatalf("an empty bundle removes the file: %v %v", removed, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("the platform's file is still there")
	}
	if content, err := os.ReadFile(operators); err != nil || string(content) != "the operator's own" {
		t.Fatal("the operator's own file was touched")
	}
	if _, err := WriteRegistryFile(root, "nvcr.io", []byte("x\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveRegistryFile(root, "nvcr.io"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "nvcr.io")); !os.IsNotExist(err) {
		t.Fatal("a registry folder the removal left empty is removed")
	}
}

func TestALinkedRegistryFolderIsNeverWrittenThrough(t *testing.T) {
	root := filepath.Join(t.TempDir(), "certs.d")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(root, "ghcr.io")); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteRegistryFile(root, "ghcr.io", []byte("x\n")); err == nil {
		t.Fatal("a linked registry folder is refused")
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatal("something was written through the link")
	}
	if _, err := WriteRegistryFile(root, "../escape", []byte("x\n")); err == nil {
		t.Fatal("a name that is no host is refused")
	}
}
