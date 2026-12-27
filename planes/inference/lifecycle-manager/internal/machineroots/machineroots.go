// Package machineroots is what every outbound TLS connection of the
// inference node trusts: this machine's system roots plus the operator's own
// certificate authorities in the machine's one folder for them,
// /etc/onprem-ai/trusted-certificate-authorities
// (docs/proposals/trusted-certificate-authorities-per-machine.md). The folder
// is read once per process, at its first use: the service at its start, a
// command at each run. A change takes effect when the service restarts.
package machineroots

import (
	"crypto/x509"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/enginesetup"
	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
)

// Roots is what one read of the folder found.
type Roots struct {
	// Folder is the folder as the read found it: its trusted files and its
	// refused ones, each with the reason.
	Folder trustedauthorities.Folder
	// Pool is the system roots plus every trusted certificate of the folder.
	Pool *x509.CertPool
	// SystemErr is set when the machine's system roots could not be read:
	// Pool then holds the folder's certificates alone.
	SystemErr error
}

// Read reads the folder at directory into the roots it adds to the system's.
func Read(directory string) Roots {
	folder := trustedauthorities.Read(directory)
	pool, systemErr := folder.Pool()
	return Roots{Folder: folder, Pool: pool, SystemErr: systemErr}
}

// machine is this process's one read of the machine's folder. The path is
// fixed: no setting changes it.
var machine = sync.OnceValue(func() Roots { return Read(trustedauthorities.LinuxDirectory) })

// Machine answers this machine's roots, read at the first call of the
// process.
func Machine() Roots { return machine() }

// DockerHubOnDocker is why an image from Docker Hub on Docker does not trust
// the folder: Docker never reads certs.d for Docker Hub, only the machine's
// trust store (decision D1-c of the design).
const DockerHubOnDocker = "Docker does not read certs.d for Docker Hub (docker.io): it trusts only this machine's trust store there"

// DockerHubOnDockerFix are the steps that make Docker trust a certificate
// authority for Docker Hub: the machine's trust store, then a restart of
// Docker, which restarts every container on the machine.
// certificateFile is the certificate authority's file; Debian's tool reads
// only files ending in .crt, so the copy is named so.
func DockerHubOnDockerFix(certificateFile string) []string {
	asCRT := strings.TrimSuffix(filepath.Base(certificateFile), filepath.Ext(certificateFile)) + ".crt"
	return []string{
		"Add it to this machine's trust store. Debian, Ubuntu: sudo cp " + certificateFile +
			" /usr/local/share/ca-certificates/" + asCRT + " && sudo update-ca-certificates. RHEL: sudo cp " +
			certificateFile + " /etc/pki/ca-trust/source/anchors/" + asCRT + " && sudo update-ca-trust",
		"sudo systemctl restart docker (this restarts every container on the machine)",
	}
}

// IsCertificateRefusal reports whether an error's text is a certificate whose
// authority the engine or this node does not trust (Go's x509 errors, which
// Docker and Podman pass on in their pull errors). Only an unknown authority
// counts: a certificate authority in the folder fixes that, but not an
// expired certificate or one for another name, which keep the engine's own
// message.
func IsCertificateRefusal(text string) bool {
	lower := strings.ToLower(text)
	for _, marker := range []string{"certificate signed by unknown authority", "x509: certificate is not trusted", "unable to get local issuer certificate"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// ImagePullCertificateRefusal is the operator's message for an image pull
// the container engine refused for the registry's certificate, in the
// message layout: the folder fixes it at the next pull (the container
// admission control writes the engine's certs.d from it), except for Docker
// Hub on Docker, which only the machine's trust store fixes. unread is that
// store when it changed after Docker started: then Docker only has to be
// restarted. nil otherwise.
func ImagePullCertificateRefusal(image, detail string, unread *enginesetup.UnreadTrustStore) string {
	if unread != nil {
		return operatormessage.Message{
			What:  "Could not download the container image \"" + image + "\".",
			Cause: []string{unread.Cause(), detail},
			Fix:   []string{enginesetup.RestartDockerStep, "Retry the download under Downloads"},
		}.String()
	}
	steps := []string{
		"Copy the certificate authority of the registry, or of the proxy that inspects TLS, into " +
			trustedauthorities.LinuxDirectory + "/ on this inference node (PEM, ending in .crt or .pem): it is used at the next pull",
		"Retry the download under Downloads",
	}
	if registry, err := trustedauthorities.RegistryOf(image); err == nil && registry == trustedauthorities.DockerHub {
		steps = append(steps, "On Docker, an image from Docker Hub does not use that folder: "+
			"add the certificate authority to this machine's trust store, then sudo systemctl restart docker")
	}
	return operatormessage.Message{
		What:  "Could not download the container image \"" + image + "\".",
		Cause: []string{detail, "this machine does not trust the certificate the registry presented"},
		Fix:   steps,
	}.String()
}

// Log logs, once at the service's start, how many certificates of the
// folder are trusted, every refused file of the folder (or the folder's own
// refusal) with its reason and its next step, and that the system roots
// could not be read when so. The other files are still trusted.
func (r Roots) Log(logger *slog.Logger) {
	if certificates := r.Folder.Certificates(); len(certificates) > 0 {
		logger.Info("trusting the certificate authorities of the trusted certificate authorities folder beside the system's",
			"folder", r.Folder.Path, "certificates", len(certificates))
	}
	if r.SystemErr != nil {
		logger.Warn("could not read this machine's system certificate authorities; only the trusted certificate authorities folder is trusted",
			"folder", r.Folder.Path, "error", r.SystemErr.Error())
	}
	for _, refusal := range r.Folder.Refusals() {
		logger.Warn("a file in the trusted certificate authorities folder is not trusted",
			"folder", r.Folder.Path, "refusal", refusal.What,
			"cause", strings.Join(refusal.Cause, " "), "fix", strings.Join(refusal.Fix, " "))
	}
}
