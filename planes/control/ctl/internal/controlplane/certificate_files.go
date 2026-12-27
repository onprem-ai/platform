package controlplane

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// certificateSourcePathsFileName is the file in tls/ that records which files
// were copied there: the values of TLS_CERTIFICATE_FILE and
// TLS_PRIVATE_KEY_FILE.
const certificateSourcePathsFileName = "source-paths.env"

// readCertificateFiles reads the certificate files that the settings
// TLS_CERTIFICATE_FILE and TLS_PRIVATE_KEY_FILE name, and answers the files of
// tls/ by name. Files that cannot be the pair are refused. Nil: the settings
// name none.
func readCertificateFiles(certificate, key string) (map[string][]byte, error) {
	if certificate == "" && key == "" {
		return nil, nil
	}
	if certificate == "" || key == "" {
		return nil, Expected("certificate-files-incomplete",
			"TLS_CERTIFICATE_FILE and TLS_PRIVATE_KEY_FILE go together: name both, the certificate and the private key that belongs to it")
	}
	files := map[string][]byte{certificateSourcePathsFileName: fmt.Appendf(nil, "TLS_CERTIFICATE_FILE=%s\nTLS_PRIVATE_KEY_FILE=%s\n", certificate, key)}
	for _, file := range []struct{ name, path, marker, holds string }{
		{TLSCertificateFileName, certificate, "-----BEGIN CERTIFICATE-----", "PEM certificate (no -----BEGIN CERTIFICATE----- line). Name the server certificate followed by its chain"},
		{TLSPrivateKeyFileName, key, "PRIVATE KEY-----", "PEM private key (no -----BEGIN ... PRIVATE KEY----- line). Name the key that belongs to the certificate"},
	} {
		if !filepath.IsAbs(file.path) {
			return nil, Expected("certificate-file-relative", fmt.Sprintf("The certificate files must be absolute paths, not %q", file.path))
		}
		content, err := os.ReadFile(file.path) //nolint:gosec // the certificate file the operator named
		if err != nil {
			return nil, Expected("certificate-file-unreadable", fmt.Sprintf("Cannot read %s (%v). Check the path", file.path, err))
		}
		if !bytes.Contains(content, []byte(file.marker)) {
			return nil, Expected("certificate-file-not-pem", fmt.Sprintf("%s holds no %s", file.path, file.holds))
		}
		files[file.name] = content
	}
	return files, nil
}

// checkConfigFile checks a config file as Check does, and the certificate
// files it names when they are others than the ones copied before. It answers
// the certificate files to copy, nil when there is nothing to copy: a
// certificate that was renewed in tls/ is not replaced by the older one it
// was copied from. It changes nothing.
func (m Machine) checkConfigFile(layout Layout, settings AdministratorConfig) (map[string][]byte, error) {
	err := settings.Check()
	refusal := &ConfigFileError{Path: settings.Path}
	if err != nil && !errors.As(err, &refusal) {
		return nil, err
	}
	if err == nil {
		ports, err := m.PortMistakes(layout, settings)
		if err != nil {
			return nil, err
		}
		refusal.Mistakes = append(refusal.Mistakes, ports...)
	}
	certificate, key := settings.Values["TLS_CERTIFICATE_FILE"], settings.Values["TLS_PRIVATE_KEY_FILE"]
	copied, err := m.ReadEnvironment(filepath.Join(layout.TLSDirectory(), certificateSourcePathsFileName))
	if err != nil {
		return nil, err
	}
	var files map[string][]byte
	if certificate != copied["TLS_CERTIFICATE_FILE"] || key != copied["TLS_PRIVATE_KEY_FILE"] {
		if files, err = readCertificateFiles(certificate, key); err != nil {
			refusal.Mistakes = append(refusal.Mistakes, err.Error())
		}
	}
	if len(refusal.Mistakes) > 0 {
		return nil, refusal
	}
	return files, nil
}

// ensureTLSDirectory makes tls/, which the control plane mounts, so it always
// exists.
func (m Machine) ensureTLSDirectory(layout Layout) error {
	if err := m.Directory(layout.TLSDirectory(), 0o700); err != nil {
		return err
	}
	return m.chown(layout.TLSDirectory(), ControlPlaneUID)
}

// replaceCertificateFiles writes the files of tls/, owned by the control
// plane's user, 0400, and answers their content before, to put back. A nil
// content removes the file.
func (m Machine) replaceCertificateFiles(layout Layout, files map[string][]byte) (previous map[string][]byte, err error) {
	if err := m.ensureTLSDirectory(layout); err != nil {
		return nil, err
	}
	previous = map[string][]byte{}
	for _, name := range []string{TLSCertificateFileName, TLSPrivateKeyFileName, certificateSourcePathsFileName} {
		path := filepath.Join(layout.TLSDirectory(), name)
		content, err := m.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return previous, fmt.Errorf("could not read %s: %w", path, err)
		}
		if err == nil {
			previous[name] = content
		}
		if files[name] == nil {
			if err := removeIfPresent(m.path(path)); err != nil {
				return previous, err
			}
			continue
		}
		if err := m.WriteFile(path, files[name], 0o400); err != nil {
			return previous, err
		}
		if err := m.chown(path, ControlPlaneUID); err != nil {
			return previous, err
		}
	}
	return previous, nil
}
