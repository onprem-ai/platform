package trustedauthorities

// The container engine's own trust, per registry: Docker reads
// /etc/docker/certs.d/<registry>/*.crt, Podman /etc/containers/certs.d/<registry>/*.crt,
// at every pull, and adds the certificates to the system roots. The platform
// writes one file of its own there per registry it pulls from, with the
// folder's trusted certificates, and never touches any other file
// (docs/proposals/trusted-certificate-authorities-per-machine.md). No engine
// restart is needed.

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// DockerCertificatesDirectory is where Docker reads a registry's own
	// certificate authorities.
	DockerCertificatesDirectory = "/etc/docker/certs.d"
	// PodmanCertificatesDirectory is where Podman reads them (it reads
	// /etc/docker/certs.d only for a registry that has no folder here).
	PodmanCertificatesDirectory = "/etc/containers/certs.d"
	// RegistryFileName is the platform's one file in a registry's folder:
	// the name says whose it is, and .crt is what the engines read as a
	// certificate authority.
	RegistryFileName = "onprem-ai-trusted-certificate-authorities.crt"
	// DockerHub is Docker Hub's registry name in an image reference.
	DockerHub = "docker.io"
)

// registryPattern is a registry host with an optional port, as certs.d names
// a registry's folder: letters, digits, dots and dashes, never starting or
// ending with a dot or dash. It keeps a name that reaches a root program
// from an image reference from naming any other path.
var registryPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.-]{0,251}[A-Za-z0-9])?(?::[0-9]{1,5})?$`)

// RegistryOf answers the registry an image reference pulls from, as the
// engines name it: the part before the first slash when it looks like a host
// (it has a dot or a port, or is localhost), and Docker Hub otherwise
// ("vllm/vllm-openai:v0.9", "postgres:17"). index.docker.io is Docker Hub.
func RegistryOf(reference string) (string, error) {
	first, _, hasSlash := strings.Cut(reference, "/")
	registry := DockerHub
	if hasSlash && (strings.ContainsAny(first, ".:") || first == "localhost") {
		registry = first
	}
	if registry == "index.docker.io" || registry == "registry-1.docker.io" {
		registry = DockerHub
	}
	if !registryPattern.MatchString(registry) || strings.Contains(registry, "..") {
		return "", fmt.Errorf("the registry %q of the image %q is not a host name the platform writes a certs.d folder for", registry, reference)
	}
	return registry, nil
}

// DockerReadsCertificatesFor reports whether Docker reads certs.d for the
// registry. It never does for Docker Hub: moby trusts the system roots alone
// there (lookupV2Endpoints, tlsconfig.ServerDefault()). Podman reads it for
// every registry.
func DockerReadsCertificatesFor(registry string) bool {
	return registry != DockerHub
}

// WriteRegistryFile makes the platform's file in root/<registry>/ hold bundle,
// creating the registry's folder (0755) when it is missing. An empty bundle
// removes the file instead (see RemoveRegistryFile). It answers whether the
// file changed. A registry folder that is a link, or a file of that name that
// is not a regular file, is refused: root never writes through a link.
func WriteRegistryFile(root, registry string, bundle []byte) (bool, error) {
	if len(bundle) == 0 {
		return RemoveRegistryFile(root, registry)
	}
	if !registryPattern.MatchString(registry) || strings.Contains(registry, "..") {
		return false, fmt.Errorf("%q is not a registry host name", registry)
	}
	if err := ensureRealDirectory(root); err != nil {
		return false, err
	}
	folder := filepath.Join(root, registry)
	if err := ensureRealDirectory(folder); err != nil {
		return false, err
	}
	path := filepath.Join(folder, RegistryFileName)
	info, err := os.Lstat(path)
	switch {
	case err == nil && !info.Mode().IsRegular():
		return false, fmt.Errorf("%s is not a regular file; it is left as it is", path)
	case err == nil:
		current, readErr := os.ReadFile(path)
		if readErr == nil && bytes.Equal(current, bundle) && info.Mode().Perm() == 0o644 {
			return false, nil
		}
	case !errors.Is(err, fs.ErrNotExist):
		return false, err
	}
	partial, err := os.CreateTemp(folder, "."+RegistryFileName+".*")
	if err != nil {
		return false, err
	}
	partialPath := partial.Name()
	defer func() { _ = os.Remove(partialPath) }()
	if _, err := partial.Write(bundle); err != nil {
		_ = partial.Close()
		return false, err
	}
	if err := partial.Chmod(0o644); err != nil {
		_ = partial.Close()
		return false, err
	}
	if err := partial.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(partialPath, path); err != nil {
		return false, err
	}
	return true, nil
}

// RemoveRegistryFile removes the platform's file from root/<registry>/, and
// the registry's folder when that leaves it empty. It answers whether
// something was removed. Every other file stays.
func RemoveRegistryFile(root, registry string) (bool, error) {
	if !registryPattern.MatchString(registry) || strings.Contains(registry, "..") {
		return false, fmt.Errorf("%q is not a registry host name", registry)
	}
	folder := filepath.Join(root, registry)
	if info, err := os.Lstat(folder); err != nil || !info.IsDir() {
		return false, nil
	}
	path := filepath.Join(folder, RegistryFileName)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%s is not a regular file; it is left as it is", path)
	}
	if err := os.Remove(path); err != nil {
		return false, err
	}
	// Remove fails on a folder that still holds the operator's own files,
	// which is what keeps them.
	_ = os.Remove(folder)
	return true, nil
}

// RegistriesWithFile answers every registry under root that holds the
// platform's file: the ones a changed folder rewrites and an uninstall
// removes.
func RegistriesWithFile(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var registries []string
	for _, entry := range entries {
		if !entry.IsDir() || !registryPattern.MatchString(entry.Name()) {
			continue
		}
		if info, err := os.Lstat(filepath.Join(root, entry.Name(), RegistryFileName)); err == nil && info.Mode().IsRegular() {
			registries = append(registries, entry.Name())
		}
	}
	return registries, nil
}

// ensureRealDirectory creates path (0755) when it is missing, and refuses it
// when it is a link or not a folder.
func ensureRealDirectory(path string) error {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Mkdir(path, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		info, err = os.Lstat(path)
		if err != nil {
			return err
		}
	case err != nil:
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%s is not a folder (a link is not followed); the certificate authorities are not written there", path)
	}
	return nil
}
