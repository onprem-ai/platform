package controlplane

// The container engine's own trust for the control plane's image downloads
// (docs/proposals/trusted-certificate-authorities-per-machine.md): before
// every pull onprem-ai-ctl runs on the machine (install, update, start and
// restart), the usable certificates of the machine's
// trusted-certificate-authorities folder are written into one file per
// registry the release's images come from, in the engine's certs.d. The
// engine reads them at each pull and adds them to the system roots, so no
// engine restart is needed. Only the platform's own file is ever written or
// removed (trustedauthorities.RegistryFileName); the host trust store and
// every other file stay as they are.

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
)

// RegistryCertificatesRoot is where the engine reads a registry's own
// certificate authorities on this machine: /etc/containers/certs.d for
// Podman, /etc/docker/certs.d for Docker.
func RegistryCertificatesRoot(containerEngine ContainerEngine) string {
	if containerEngine.Name == EnginePodman {
		return trustedauthorities.PodmanCertificatesDirectory
	}
	return trustedauthorities.DockerCertificatesDirectory
}

// registryCertificates writes the machine's certificate authorities into the
// engine's certs.d for one run on the machine.
type registryCertificates struct {
	Machine Machine
	Layout  Layout
	Stack   engine.Stack
	Engine  ContainerEngine
	// Run is the command that runs, install, update or start: the Fix step
	// of a failure names it.
	Run string
	// Say receives one line per file written or removed; never nil.
	Say func(format string, arguments ...any)
}

// Sync writes the folder's usable certificates into the engine's certs.d,
// one file per registry the release's images come from, before the release
// is pulled or started. Every registry that already holds the platform's
// file is written again too, so a changed folder replaces its content and a
// folder without a usable certificate removes it: the inference node's
// container admission control writes its registries' files on the same
// machine, and they follow the same folder. Docker never reads certs.d for
// Docker Hub, so on Docker no file is written for docker.io; Podman reads it
// there too. On a Mac (Docker Desktop) nothing is written: the engine runs in
// its own virtual machine. A machine without the engine's configuration
// folder (/etc/docker, /etc/containers) is skipped. A file that cannot be
// written stops the run with the path and the fix.
func (r registryCertificates) Sync(ctx context.Context, release engine.Release) error {
	if r.Machine.operatingSystem() != "linux" {
		return nil
	}
	root := RegistryCertificatesRoot(r.Engine)
	existing, err := trustedauthorities.RegistriesWithFile(r.Machine.Path(root))
	if err != nil {
		return r.failure(root, "read", err)
	}
	folder := readTrustedCertificateAuthorities(r.Machine.Path(r.Layout.TrustedCertificateAuthoritiesDirectory()), r.Say)
	bundle := folder.Bundle()
	if len(bundle) == 0 && len(existing) == 0 {
		// Nothing to write and nothing of the platform's to remove: the
		// release's images are not even listed.
		return nil
	}
	if configuration := filepath.Dir(root); !r.Machine.Exists(configuration) {
		r.Say("    %s does not exist on this machine, so %s reads no certificate authority of yours for image downloads", configuration, r.Engine.Words())
		return nil
	}
	images, err := r.Stack.ReleaseImages(ctx, release)
	if err != nil {
		return ExpectedLayout("release-images-not-listed", OperatorMessage{
			What:  "Could not list the images of the release, to write your certificate authorities for their registries.",
			Cause: []string{errorreportsCrop(err.Error(), pullReasonLimit)},
			Fix:   []string{"Check that " + r.Engine.Words() + " runs: sudo onprem-ai-ctl doctor", fmt.Sprintf("Run sudo onprem-ai-ctl %s again.", r.Run)},
		})
	}
	registries := slices.Clone(existing)
	dockerHubSkipped := false
	for _, image := range images {
		registry, err := trustedauthorities.RegistryOf(image)
		if err != nil {
			r.Say("    %v; no certificate authority is written for it", err)
			continue
		}
		if r.Engine.Name != EnginePodman && !trustedauthorities.DockerReadsCertificatesFor(registry) {
			dockerHubSkipped = true
			continue
		}
		if !slices.Contains(registries, registry) {
			registries = append(registries, registry)
		}
	}
	slices.Sort(registries)
	if dockerHubSkipped && len(bundle) > 0 {
		r.Say("    Docker does not read %s for %s: its images trust this machine's system trust store alone", root, trustedauthorities.DockerHub)
	}
	for _, registry := range registries {
		path := filepath.Join(root, registry, trustedauthorities.RegistryFileName)
		changed, err := trustedauthorities.WriteRegistryFile(r.Machine.Path(root), registry, bundle)
		switch {
		case err != nil && len(bundle) == 0:
			return r.failure(path, "remove", err)
		case err != nil:
			return r.failure(path, "write", err)
		case changed && len(bundle) == 0:
			r.Say("    removed %s: the folder holds no usable certificate authority", path)
		case changed:
			r.Say("    wrote %s", path)
		}
	}
	return nil
}

// failure is a certs.d file or folder that could not be read, written or
// removed, in the project's message layout.
func (r registryCertificates) failure(path, action string, err error) error {
	return ExpectedLayout("registry-certificates-not-written", OperatorMessage{
		What: fmt.Sprintf("Could not %s %s.", action, path),
		Cause: []string{
			errorreportsCrop(err.Error(), pullReasonLimit),
			r.Engine.Words() + " needs it to trust your certificate authorities for image downloads.",
		},
		Fix: []string{
			fmt.Sprintf("Make %s a folder, not a link, that root may write", filepath.Dir(path)),
			fmt.Sprintf("Run sudo onprem-ai-ctl %s again.", r.Run),
		},
	})
}

// RemoveRegistryCertificates removes the platform's file from every registry
// folder in both engines' certs.d, at uninstall: the operator's own files
// stay. A file that cannot be removed is said, never a failed uninstall.
func RemoveRegistryCertificates(machine Machine, say func(format string, arguments ...any)) {
	if machine.operatingSystem() != "linux" {
		return
	}
	for _, root := range []string{trustedauthorities.DockerCertificatesDirectory, trustedauthorities.PodmanCertificatesDirectory} {
		registries, err := trustedauthorities.RegistriesWithFile(machine.Path(root))
		if err != nil {
			say("    could not read %s (%v); remove the files %s in it by hand", root, err, trustedauthorities.RegistryFileName)
			continue
		}
		for _, registry := range registries {
			path := filepath.Join(root, registry, trustedauthorities.RegistryFileName)
			if removed, err := trustedauthorities.RemoveRegistryFile(machine.Path(root), registry); err != nil {
				say("    could not remove %s (%v); remove it by hand", path, err)
			} else if removed {
				say("    removed %s", path)
			}
		}
	}
}
