package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The files the certificate writer (control_plane.edge_certificate_writer)
// delivers into the edge-certificates volume, which this endpoint mounts
// read-only beside the edge proxy.
const (
	certificateFile    = "inference-node-transport-endpoint.crt"
	keyFile            = "inference-node-transport-endpoint.key"
	trustBundleFile    = "trust-bundle.pem"
	revokedSerialsFile = "revoked-inference-node-serials.map"
	readyFile          = "certificates.ready"
)

// fileIdentity is the endpoint's certificate, the trust bundle and the
// revoked inference node serials, read from the certificate writer's
// directory. The writer renames certificates.ready into place after every
// change; a change of its modification time makes the next handshake read
// the set again, so a renewed certificate, a rotated root or a new
// revocation reaches the next connection without a restart.
type fileIdentity struct {
	directory string

	mu          sync.Mutex
	readyStamp  time.Time
	certificate *tls.Certificate
	roots       *x509.CertPool
	revoked     map[string]bool
	loadErr     error
}

func newFileIdentity(directory string) *fileIdentity {
	return &fileIdentity{directory: directory}
}

// current answers the set as of the latest certificates.ready.
func (f *fileIdentity) current() (*tls.Certificate, *x509.CertPool, map[string]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info, err := os.Stat(filepath.Join(f.directory, readyFile)) //nolint:gosec // the directory is the endpoint's own -certificate-directory setting, the names are constants
	if err != nil {
		return nil, nil, nil, fmt.Errorf("the certificate writer has not delivered this endpoint's certificates "+
			"into %s yet (%w); the edge-certificate-writer service writes them", f.directory, err)
	}
	if f.certificate == nil || !info.ModTime().Equal(f.readyStamp) {
		f.loadErr = f.load()
		f.readyStamp = info.ModTime()
	}
	if f.loadErr != nil {
		return nil, nil, nil, f.loadErr
	}
	return f.certificate, f.roots, f.revoked, nil
}

func (f *fileIdentity) load() error {
	certificate, err := tls.LoadX509KeyPair(filepath.Join(f.directory, certificateFile), filepath.Join(f.directory, keyFile)) //nolint:gosec // the directory is the endpoint's own setting, the names are constants
	if err != nil {
		return fmt.Errorf("this endpoint's certificate in %s could not be read: %w", f.directory, err)
	}
	bundle, err := os.ReadFile(filepath.Join(f.directory, trustBundleFile)) //nolint:gosec // the directory is the endpoint's own setting, the names are constants
	if err != nil {
		return fmt.Errorf("the trust bundle in %s could not be read: %w", f.directory, err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(bundle) {
		return fmt.Errorf("the trust bundle %s holds no certificate", filepath.Join(f.directory, trustBundleFile))
	}
	revokedMap, err := os.ReadFile(filepath.Join(f.directory, revokedSerialsFile)) //nolint:gosec // the directory is the endpoint's own setting, the names are constants
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("the revoked inference node serials in %s could not be read: %w", f.directory, err)
	}
	f.certificate = &certificate
	f.roots = roots
	f.revoked = parseRevokedSerials(string(revokedMap))
	return nil
}

// parseRevokedSerials reads the nginx map the certificate writer writes: one
// "<SERIAL> 1;" line per revoked serial, uppercase hexadecimal of even
// length.
func parseRevokedSerials(content string) map[string]bool {
	revoked := map[string]bool{}
	for line := range strings.SplitSeq(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 1 && fields[0] != "" {
			revoked[fields[0]] = true
		}
	}
	return revoked
}

// serialInNginxSpelling is a certificate serial as the writer spells it.
func serialInNginxSpelling(certificate *x509.Certificate) string {
	digits := strings.ToUpper(certificate.SerialNumber.Text(16))
	if len(digits)%2 == 1 {
		digits = "0" + digits
	}
	return digits
}

// Certificate implements transport.ServerIdentity.
func (f *fileIdentity) Certificate() (*tls.Certificate, error) {
	certificate, _, _, err := f.current()
	return certificate, err
}

// InferenceNodeRoots implements transport.ServerIdentity. Without a readable
// trust bundle it answers an empty pool, which refuses every certificate.
func (f *fileIdentity) InferenceNodeRoots() *x509.CertPool {
	_, roots, _, err := f.current()
	if err != nil {
		return x509.NewCertPool()
	}
	return roots
}

// Revoked says whether an inference node certificate is revoked; an
// unreadable set counts as revoked, so the one path that relies on this
// check (the metrics writes) fails closed.
func (f *fileIdentity) Revoked(certificate *x509.Certificate) bool {
	_, _, revoked, err := f.current()
	if err != nil {
		return true
	}
	return revoked[serialInNginxSpelling(certificate)]
}
