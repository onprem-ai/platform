// The Sigstore bundle verification primitive, over sigstore-go, against the
// trusted root the release carries.

package opaimodels

import (
	"bytes"
	_ "embed"
	"fmt"

	sigstorebundle "github.com/sigstore/sigstore-go/pkg/bundle"
	sigstoreroot "github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

// onpremAITrustedRootJSON is the OnPrem AI trusted root: the OnPrem AI
// Signing Root CA certificate, the public keys of the Rekor transparency
// logs our signatures are logged in, and the certificate chain of the
// timestamp authority that timestamps them. Public material only; the
// signing keys never leave the license server. It is the license server's
// trust/onprem-ai-trusted-root.json, byte for byte, and a rotation reaches
// a node with its software update. No trusted root is fetched at run time:
// verification needs no DNS name and no route to a TUF repository.
//
//go:embed trust/onprem-ai-trusted-root.json
var onpremAITrustedRootJSON []byte

// OnpremAITrustedRoot parses the trusted root the release carries.
func OnpremAITrustedRoot() (*sigstoreroot.TrustedRoot, error) {
	trustedRoot, err := sigstoreroot.NewTrustedRootFromJSON(onpremAITrustedRootJSON)
	if err != nil {
		return nil, fmt.Errorf("the OnPrem AI trusted root the release carries does not load: %w", err)
	}
	return trustedRoot, nil
}

// anyIssuerPattern matches every OIDC issuer value, the empty one
// included: a certificate issued by a certificate authority of our own
// carries no OIDC issuer at all, so a policy without an issuer pins the
// identity alone.
const anyIssuerPattern = ".*"

// VerifySigstoreBundle verifies a Sigstore bundle over the exact artifact
// bytes: the signing certificate must chain to the trusted root, carry the
// exact identity as its subject alternative name and, when an issuer is
// given, the exact OIDC issuer; the bundle must carry one transparency log
// entry and one verified timestamp (an RFC 3161 timestamp or the log's
// integrated time). No signed certificate timestamp is required: our
// certificates come from our own certificate authority, which logs no
// certificate in a certificate transparency log.
//
// The identity is always required; an empty issuer pins the identity
// alone. The trusted root is the one the client was built with: the
// OnPrem AI root the release carries, or a test's own.
func (c *Client) VerifySigstoreBundle(artifact, bundleData []byte, identity, issuer string) error {
	if identity == "" {
		return &providerError{Message: "the Sigstore trusted identity is required"}
	}
	parsedBundle := &sigstorebundle.Bundle{}
	if err := parsedBundle.UnmarshalJSON(bundleData); err != nil {
		return &providerError{Message: fmt.Sprintf(
			"model signature verification failed: %s", redactForReport(err.Error()))}
	}
	issuerPattern := ""
	if issuer == "" {
		issuerPattern = anyIssuerPattern
	}
	certificateIdentity, err := verify.NewShortCertificateIdentity(issuer, issuerPattern, identity, "")
	if err != nil {
		return &providerError{Message: fmt.Sprintf(
			"model signature verification failed: %s", redactForReport(err.Error()))}
	}
	verifier, err := verify.NewVerifier(
		c.trustedMaterial,
		verify.WithTransparencyLog(1),
		verify.WithObserverTimestamps(1),
	)
	if err != nil {
		return &providerError{Message: fmt.Sprintf(
			"model signature verification failed: %s", redactForReport(err.Error()))}
	}
	policy := verify.NewPolicy(
		verify.WithArtifact(bytes.NewReader(artifact)),
		verify.WithCertificateIdentity(certificateIdentity),
	)
	if _, err := verifier.Verify(parsedBundle, policy); err != nil {
		return &providerError{Message: fmt.Sprintf(
			"model signature verification failed: %s", redactForReport(err.Error()))}
	}
	return nil
}
