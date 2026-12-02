package main

// Before it forwards an image pull of the inference node, the container
// admission control writes the machine's trusted certificate authorities
// into the container engine's certs.d file for the image's registry
// (docs/proposals/trusted-certificate-authorities-per-machine.md): the
// engine reads that file at the pull, so a registry behind a proxy that
// inspects TLS, or one with a company certificate authority, is trusted with
// no engine restart and no list of registries to keep. The folder is read at
// every pull, so a change takes effect at the next one. It runs as root, which
// the inference node's service account never is: the account cannot write
// /etc.

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
)

const (
	// engineDocker and enginePodman are the -container-engine values: the
	// inference node's CONTAINER_ENGINE.
	engineDocker = "docker"
	enginePodman = "podman"
)

// registryCertificates writes the certs.d file of one pull's registry.
type registryCertificates struct {
	// trustedDirectory is the machine's trusted certificate authorities
	// folder (trustedauthorities.LinuxDirectory).
	trustedDirectory string
	// certificatesDirectory is the engine's certs.d.
	certificatesDirectory string
	// docker is true on Docker, which never reads certs.d for Docker Hub.
	docker bool
}

// newRegistryCertificates answers the writer for the engine the inference
// node runs its containers on, or nil when the command line names none: the
// pulls are then forwarded with only the engine's own trust.
func newRegistryCertificates(engine string) (*registryCertificates, error) {
	switch engine {
	case "":
		return nil, nil
	case engineDocker:
		return &registryCertificates{trustedDirectory: trustedauthorities.LinuxDirectory,
			certificatesDirectory: trustedauthorities.DockerCertificatesDirectory, docker: true}, nil
	case enginePodman:
		return &registryCertificates{trustedDirectory: trustedauthorities.LinuxDirectory,
			certificatesDirectory: trustedauthorities.PodmanCertificatesDirectory}, nil
	}
	return nil, fmt.Errorf("-container-engine %q is neither %s nor %s", engine, engineDocker, enginePodman)
}

// prepare makes the engine's certs.d file for image's registry hold the
// folder's trusted certificates, or removes the platform's file when the
// folder holds none. Nothing here blocks the pull: a write that fails is
// logged and the pull is forwarded, since it may still work (a public
// registry needs no certificate of the operator's), and the engine's own
// error names the certificate when it does not. A registry name certs.d
// cannot hold is the engine's to judge. Docker Hub on Docker gets no file:
// Docker never reads one for it.
func (c *registryCertificates) prepare(image string, logger *slog.Logger) {
	if image == "" {
		return
	}
	registry, err := trustedauthorities.RegistryOf(image)
	if err != nil {
		logger.Warn("forwarded an image pull without writing its registry's certificate authorities",
			"image", image, "reason", err.Error())
		return
	}
	if c.docker && !trustedauthorities.DockerReadsCertificatesFor(registry) {
		return
	}
	folder := trustedauthorities.Read(c.trustedDirectory)
	for _, refusal := range folder.Refusals() {
		logger.Warn("a file in the trusted certificate authorities folder is not trusted",
			"folder", c.trustedDirectory, "refusal", refusal.What,
			"cause", strings.Join(refusal.Cause, " "), "fix", strings.Join(refusal.Fix, " "))
	}
	changed, err := trustedauthorities.WriteRegistryFile(c.certificatesDirectory, registry, folder.Bundle())
	if err != nil {
		logger.Warn("could not write the registry's certificate authorities before an image pull; the pull is forwarded with the engine's own trust",
			"image", image, "registry", registry, "certificates_directory", c.certificatesDirectory, "error", err.Error())
		return
	}
	switch certificates := len(folder.Certificates()); {
	case changed && certificates == 0:
		logger.Info("removed the platform's certificate authorities file for the registry of an image pull: the trusted certificate authorities folder holds none",
			"image", image, "registry", registry, "certificates_directory", c.certificatesDirectory)
	case changed:
		logger.Info("wrote the trusted certificate authorities for the registry of an image pull",
			"image", image, "registry", registry, "certificates_directory", c.certificatesDirectory,
			"certificates", certificates)
	}
}
