package controlplane

import (
	"crypto/x509"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
)

// TrustPool answers the certificate authorities this machine's own
// onprem-ai-ctl trusts on one connection it opens outside the containers: the
// machine's system roots plus the operator's own certificate authorities from
// operatorDirectory, read with the rules every reader of the machine's folder
// shares (trustedauthorities.Read): a file that cannot be used is named on
// the log with the reason and skipped, and the other files are still trusted;
// the public roots are never replaced by the operator's. The install's proxy
// check reads it (issue #348, E2), so the one request it makes through a new
// proxy sees the trust every control plane container sees: a proxy that
// inspects TLS needs its certificate authority in the folder (issue #350).
// log may be nil.
func TrustPool(operatorDirectory string, log func(format string, arguments ...any)) *x509.CertPool {
	folder := readTrustedCertificateAuthorities(operatorDirectory, log)
	pool, systemErr := folder.Pool()
	if systemErr != nil && log != nil {
		log("the machine's system certificate authorities cannot be read (%s); only the ones from %s are trusted.\n", systemErr, operatorDirectory)
	}
	return pool
}

// readTrustedCertificateAuthorities reads the operator's own certificate
// authorities from the folder with the shared rules, and names every refusal
// on the log in the project's message layout: a file that cannot be used, or
// the folder itself when it cannot be used. No directory at all and a folder
// that does not exist are silent. log may be nil.
func readTrustedCertificateAuthorities(operatorDirectory string, log func(format string, arguments ...any)) trustedauthorities.Folder {
	if operatorDirectory == "" {
		return trustedauthorities.Folder{Absent: true}
	}
	folder := trustedauthorities.Read(operatorDirectory)
	if log != nil {
		for _, refusal := range folder.Refusals() {
			log("%s\n", refusalMessage(refusal).Render())
		}
	}
	return folder
}

// refusalMessage is the shared reader's refusal as this program's operator
// message: the same parts, in the same order.
func refusalMessage(refusal trustedauthorities.Refusal) OperatorMessage {
	return OperatorMessage{What: refusal.What, Cause: refusal.Cause, Fix: refusal.Fix}
}
