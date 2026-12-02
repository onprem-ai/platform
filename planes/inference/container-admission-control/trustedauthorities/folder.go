// Package trustedauthorities reads the operator's own certificate
// authorities from the machine's one folder for them,
// /etc/onprem-ai/trusted-certificate-authorities
// (docs/proposals/trusted-certificate-authorities-per-machine.md), with the
// rules every Go reader of the folder shares: onprem-ai-ctl on the control
// plane's machine, the inference node, and the container admission control,
// which writes the container engine's certs.d files from it. The control
// plane backend's Python reader (control_plane/trusted_certificate_authorities.py)
// implements the same rules. Standard library only, as every importer is.
package trustedauthorities

import (
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// LinuxDirectory is the folder on a Linux machine: the control plane and the
// inference node on one machine read the same folder.
const LinuxDirectory = "/etc/onprem-ai/trusted-certificate-authorities"

// MacDirectory is the folder on a Mac, where only the control plane runs:
// Docker Desktop shares /Users with its containers and not /etc, so the
// folder sits beside the control plane's install directory.
const MacDirectory = "/Users/Shared/onprem-ai/trusted-certificate-authorities"

// DefaultDirectory is the folder on the operating system goos (runtime.GOOS),
// and whether the platform has one there. The path is fixed: no setting
// changes it.
func DefaultDirectory(goos string) (string, bool) {
	switch goos {
	case "linux":
		return LinuxDirectory, true
	case "darwin":
		return MacDirectory, true
	}
	return "", false
}

const (
	// pemCertificateBegin is the marker every PEM certificate file carries.
	pemCertificateBegin = "-----BEGIN CERTIFICATE-----"
	// pemBlockBegin starts every PEM block, whatever it holds.
	pemBlockBegin = "-----BEGIN "
	// maximumFileSize bounds one file: a certificate authority file is a few
	// kilobytes, and a reader never loads a large file someone left there.
	maximumFileSize = 1 << 20
)

// Refusal is why the folder or one file in it cannot be used: what failed,
// the reason in keywords, and the operator's next steps, in the order of the
// project's message layout (DEVELOPMENT.md, "Error messages: layout, length
// and cropping"). Each importer renders it in its own layout.
type Refusal struct {
	What  string
	Cause []string
	Fix   []string
}

// File is one file of the folder: its name, and either its content (every
// certificate in it parses) or the refusal that says why it is not trusted.
type File struct {
	Name    string
	Content []byte
	Refusal *Refusal
}

// Folder is the folder as one read found it.
type Folder struct {
	// Path is the folder that was read.
	Path string
	// Absent is true when the folder does not exist: the one silent case, in
	// which only the system roots are trusted.
	Absent bool
	// Refusal is set when the folder itself cannot be used; then no file of
	// it is trusted.
	Refusal *Refusal
	// Files are the folder's files in name order, dot files left out.
	Files []File
}

// Read reads the folder at path with the shared rules:
//
//  1. only files that end in .pem or .crt are read; a dot file is skipped in
//     silence, every other file is named as ignored;
//  2. a file holds at least one PEM certificate, every PEM block in it
//     decodes, and every certificate in it parses;
//  3. neither the folder nor a file is writable by group or others, and a
//     file's owner is the folder's owner;
//  4. a folder that does not exist is silent.
//
// A file that breaks a rule is named with its refusal; the other files are
// still trusted.
func Read(path string) Folder {
	folder := Folder{Path: path}
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		folder.Absent = true
		return folder
	case err != nil:
		folder.Refusal = folderUnreadable(path, err)
		return folder
	case !info.IsDir():
		folder.Refusal = &Refusal{
			What:  path + " is not a folder.",
			Cause: []string{"the certificate authorities are files in a folder of this name"},
			Fix:   []string{"Move the file away, then create the folder: sudo install -d -m 0755 " + path},
		}
		return folder
	case info.Mode().Perm()&0o022 != 0:
		folder.Refusal = &Refusal{
			What: path + " is writable by other users.",
			Cause: []string{
				fmt.Sprintf("mode %04o: group or others may add a certificate authority", info.Mode().Perm()),
				"no certificate authority of yours is trusted until only its owner may write it.",
			},
			Fix: []string{"sudo chmod 0755 " + path},
		}
		return folder
	}
	folderOwner, ownerKnown := ownerOf(info)
	entries, err := os.ReadDir(path)
	if err != nil {
		folder.Refusal = folderUnreadable(path, err)
		return folder
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		folder.Files = append(folder.Files, readFile(filepath.Join(path, name), name, folderOwner, ownerKnown))
	}
	return folder
}

func folderUnreadable(path string, err error) *Refusal {
	return &Refusal{
		What: path + " cannot be read.",
		Cause: []string{
			err.Error(),
			"no certificate authority of yours is trusted until it can.",
		},
		Fix: []string{"Check the folder's owner and mode: it must be root's, mode 0755"},
	}
}

func readFile(path, name string, folderOwner int, ownerKnown bool) File {
	file := File{Name: name}
	if !strings.HasSuffix(name, ".pem") && !strings.HasSuffix(name, ".crt") {
		file.Refusal = &Refusal{
			What:  path + " is ignored.",
			Cause: []string{"only files ending in .pem or .crt are read."},
			Fix:   []string{"Rename it to end in .pem or .crt, or take it out of the folder"},
		}
		return file
	}
	// Lstat: a link in the folder is judged as the link, never followed to a
	// file someone else may write.
	info, err := os.Lstat(path)
	if err != nil {
		file.Refusal = fileUnreadable(path, err)
		return file
	}
	if !info.Mode().IsRegular() {
		file.Refusal = &Refusal{
			What:  path + " is not a regular file.",
			Cause: []string{"a link or a folder is not read: copy the certificate file itself in."},
			Fix:   []string{"Replace it with the file: sudo cp --remove-destination <the PEM file> " + path},
		}
		return file
	}
	if info.Mode().Perm()&0o022 != 0 {
		file.Refusal = &Refusal{
			What:  path + " is writable by other users.",
			Cause: []string{fmt.Sprintf("mode %04o: group or others may change the certificate authority", info.Mode().Perm())},
			Fix:   []string{"sudo chmod 0644 " + path},
		}
		return file
	}
	if owner, known := ownerOf(info); ownerKnown && known && owner != folderOwner {
		file.Refusal = &Refusal{
			What:  path + " belongs to another user than the folder.",
			Cause: []string{fmt.Sprintf("its owner is user id %d, the folder's is user id %d: that user may change the certificate authority", owner, folderOwner)},
			Fix:   []string{fmt.Sprintf("sudo chown %d:%d %s", folderOwner, folderOwner, path)},
		}
		return file
	}
	if info.Size() > maximumFileSize {
		file.Refusal = &Refusal{
			What:  path + " is too large.",
			Cause: []string{fmt.Sprintf("%d bytes; a certificate authority file has at most %d", info.Size(), maximumFileSize)},
			Fix:   []string{"Copy only the certificate authority's PEM file into the folder"},
		}
		return file
	}
	content, err := os.ReadFile(path)
	if err != nil {
		file.Refusal = fileUnreadable(path, err)
		return file
	}
	if !bytes.Contains(content, []byte(pemCertificateBegin)) {
		file.Refusal = &Refusal{
			What:  path + " holds no PEM certificate.",
			Cause: []string{"no " + pemCertificateBegin + " line in the file"},
			Fix:   []string{"Convert it with: openssl x509 -inform der -in " + path + " -out " + path + ".pem"},
		}
		return file
	}
	if problem := CertificateProblem(content); problem != "" {
		file.Refusal = &Refusal{
			What:  path + " is not a valid certificate.",
			Cause: []string{problem},
			Fix:   []string{"Copy the whole file again, or take it out of the folder"},
		}
		return file
	}
	file.Content = content
	return file
}

func fileUnreadable(path string, err error) *Refusal {
	return &Refusal{
		What:  path + " cannot be read.",
		Cause: []string{err.Error()},
		Fix:   []string{"Give it mode 0644, so it can be read: sudo chmod 0644 " + path},
	}
}

// Usable answers the content of every trusted file, in name order.
func (f Folder) Usable() [][]byte {
	if f.Refusal != nil {
		return nil
	}
	var usable [][]byte
	for _, file := range f.Files {
		if file.Refusal == nil {
			usable = append(usable, file.Content)
		}
	}
	return usable
}

// Refusals answers the folder's refusal, or every refused file's.
func (f Folder) Refusals() []Refusal {
	if f.Refusal != nil {
		return []Refusal{*f.Refusal}
	}
	var refusals []Refusal
	for _, file := range f.Files {
		if file.Refusal != nil {
			refusals = append(refusals, *file.Refusal)
		}
	}
	return refusals
}

// Bundle is every trusted file's PEM text, one after the other, each ending
// with a line end: the content of a certs.d file. No trusted file answers
// nil.
func (f Folder) Bundle() []byte {
	var bundle []byte
	for _, content := range f.Usable() {
		bundle = append(bundle, bytes.TrimSpace(content)...)
		bundle = append(bundle, '\n')
	}
	return bundle
}

// Pool answers the machine's system roots plus every trusted certificate of
// the folder: the roots of every outbound TLS connection. The public roots
// are never replaced. A machine whose system roots cannot be read trusts the
// folder's certificates alone; systemErr says so.
func (f Folder) Pool() (pool *x509.CertPool, systemErr error) {
	pool, systemErr = x509.SystemCertPool()
	if systemErr != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	for _, content := range f.Usable() {
		// CertificateProblem proved every certificate in the file parses.
		_ = pool.AppendCertsFromPEM(content)
	}
	return pool, systemErr
}

// Certificate is one trusted certificate's facts, for doctor's list.
type Certificate struct {
	File     string
	Subject  string
	NotAfter string
}

// Certificates answers every trusted certificate's facts, in file order.
func (f Folder) Certificates() []Certificate {
	if f.Refusal != nil {
		return nil
	}
	var certificates []Certificate
	for _, file := range f.Files {
		if file.Refusal != nil {
			continue
		}
		forEachCertificate(file.Content, func(certificate *x509.Certificate) {
			certificates = append(certificates, Certificate{
				File:     file.Name,
				Subject:  certificate.Subject.String(),
				NotAfter: certificate.NotAfter.UTC().Format("2006-01-02"),
			})
		})
	}
	return certificates
}

// CertificateProblem proves that every PEM block in a file is closed and
// decodes, and every certificate among them parses: the check OpenSSL and the
// Python reader make. A file whose certificates do not all parse --
// truncated, corrupted, half-copied -- must never reach a trust pool, because
// one such file makes some readers refuse the whole set, the public roots
// included. It answers empty when every certificate parses, and the reason
// when one does not. Blocks that hold no certificate (a private key beside
// its certificate) are not parsed; text beside the blocks is not parsed
// either.
//
// The scan is line-oriented, not encoding/pem's Decode: Decode silently skips
// a block that is malformed and answers the next well-formed one, so a file
// whose first certificate is truncated and whose second is whole would pass.
func CertificateProblem(certificateFile []byte) string {
	certificates := 0
	problem := scanBlocks(certificateFile, func(kind string, decoded []byte) string {
		if kind != "CERTIFICATE" {
			return ""
		}
		if _, err := x509.ParseCertificate(decoded); err != nil {
			return err.Error()
		}
		certificates++
		return ""
	})
	if problem != "" {
		return problem
	}
	if certificates == 0 {
		return "no start line: no PEM certificate decodes"
	}
	return ""
}

func forEachCertificate(content []byte, each func(*x509.Certificate)) {
	_ = scanBlocks(content, func(kind string, decoded []byte) string {
		if kind != "CERTIFICATE" {
			return ""
		}
		if certificate, err := x509.ParseCertificate(decoded); err == nil {
			each(certificate)
		}
		return ""
	})
}

// scanBlocks walks every PEM block of content, every BEGIN line meeting its
// END line, and hands each block's kind and decoded bytes to block, which
// answers a problem to stop at. It answers the first problem.
func scanBlocks(content []byte, block func(kind string, decoded []byte) string) string {
	rest := content
	for {
		begin := bytes.Index(rest, []byte(pemBlockBegin))
		if begin < 0 {
			return ""
		}
		rest = rest[begin+len(pemBlockBegin):]
		lineEnd := bytes.IndexByte(rest, '\n')
		if lineEnd < 0 {
			return "bad end line: a BEGIN line is not ended"
		}
		header := strings.TrimRight(string(rest[:lineEnd]), "\r") // "CERTIFICATE-----", "PRIVATE KEY-----", ...
		rest = rest[lineEnd+1:]
		if !strings.HasSuffix(header, "-----") {
			return "bad start line: -----BEGIN " + header + " is not a block header"
		}
		kind := strings.TrimSuffix(header, "-----")
		endMarker := "-----END " + header
		end := bytes.Index(rest, []byte(endMarker))
		if end < 0 {
			return "bad end line: no " + endMarker + " closes the " + kind + " block"
		}
		body := rest[:end]
		rest = rest[end+len(endMarker):]
		if lineRest := bytes.IndexByte(rest, '\n'); lineRest >= 0 {
			rest = rest[lineRest+1:]
		} else {
			rest = nil
		}
		decoded, err := decodeBase64Lines(body)
		if err != nil {
			return "the " + kind + " block does not decode: " + err.Error()
		}
		if problem := block(kind, decoded); problem != "" {
			return problem
		}
	}
}

// decodeBase64Lines decodes one PEM block's body: base64 broken across lines.
func decodeBase64Lines(body []byte) ([]byte, error) {
	cleaned := make([]byte, 0, len(body))
	for _, character := range body {
		switch character {
		case ' ', '\t', '\r', '\n':
		default:
			cleaned = append(cleaned, character)
		}
	}
	return base64.StdEncoding.DecodeString(string(cleaned))
}
