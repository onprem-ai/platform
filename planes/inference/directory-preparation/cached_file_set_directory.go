package directorypreparation

import (
	"path/filepath"
	"regexp"
	"time"
)

// The inference node policy's request and result: the whole of what the
// inference node's service account asks root, and root's answer. The
// lifecycle manager writes the request and reads the result through these
// types, and the program reads the request and writes the result through
// them, so the contract has one definition
// (docs/architecture/inference-node-file-layout.md, L6).

// CachedFileSetDirectoryRequest asks root to prepare one directory as the
// inference node's cached file set directory. It names a path and nothing
// else: the owner, the mode and the label are the policy's, never the
// request's.
type CachedFileSetDirectoryRequest struct {
	// RequestID names this request, so the waiting inference node recognizes
	// the answer as its own and never mistakes an earlier run's answer for it.
	RequestID string `json:"request_id"`
	// CachedFileSetDirectory is the absolute path to prepare.
	CachedFileSetDirectory string `json:"cached_file_set_directory"`
}

// The three outcomes of a request.
const (
	// OutcomePrepared: the directory is ready for the service account. It may
	// have been ready already; the message says which.
	OutcomePrepared = "prepared"
	// OutcomeRefused: root did not act on the request. The message says why
	// and what to choose instead; an operator action resolves it.
	OutcomeRefused = "refused"
	// OutcomeFailed: root acted and could not finish. No operator action on
	// the request resolves it; it is reported as a defect.
	OutcomeFailed = "failed"
)

// CachedFileSetDirectoryResult is root's answer.
type CachedFileSetDirectoryResult struct {
	// RequestID echoes the request's id. Absent when the request was refused
	// before its id could be read, never written as an empty value.
	RequestID string `json:"request_id,omitzero"`
	// CachedFileSetDirectory echoes the path the request named, absent when it
	// could not be read.
	CachedFileSetDirectory string `json:"cached_file_set_directory,omitzero"`
	// Outcome is prepared, refused or failed.
	Outcome string `json:"outcome"`
	// Message is the complete answer for the operator, in keyword lines: what
	// happened, then Cause: and Fix: for a refusal or a failure.
	Message string `json:"message"`
	// FinishedAt is when root wrote the answer.
	FinishedAt time.Time `json:"finished_at"`
}

// ContainerLabelType is the SELinux type an engine container may read when the
// container runtime enforces SELinux on containers.
const ContainerLabelType = "container_file_t"

// ContainerFileContextSpec is the file-context rule that maps a directory and
// everything below it to the container label, as semanage records it. The
// spec is a regular expression, so every metacharacter of the path is escaped:
// a path with "." or ".*" names that one directory, never a wider tree. The
// installer records the rule for the default directory with this function and
// this program records it for a moved one, so the uninstall finds either.
func ContainerFileContextSpec(directory string) string {
	return regexp.QuoteMeta(filepath.Clean(directory)) + "(/.*)?"
}

// ContainerFileContextSpecs are the specs a rule for directory may be recorded
// under: the escaped one above, and the path as it is, which releases before
// the escaping recorded. Looking a rule up, or deleting it, tries both, so a
// rule an earlier release recorded is found; a new rule is always the escaped
// one. A path without regular-expression characters has one spec.
func ContainerFileContextSpecs(directory string) []string {
	escaped := ContainerFileContextSpec(directory)
	plain := filepath.Clean(directory) + "(/.*)?"
	if plain == escaped {
		return []string{escaped}
	}
	return []string{escaped, plain}
}

// The size a request file may have: a request is a path and an id.
const maximumRequestBytes = 4096

// maximumRequestIDLength bounds the id the result echoes.
const maximumRequestIDLength = 128

// topDirectories are refused themselves and accepted below: an operator puts
// the weights in /mnt/models or /srv/models, never in /mnt itself, which other
// mounts and other programs share.
var topDirectories = []string{"/home", "/mnt", "/opt", "/srv", "/var"}

// rootOwnedProductTrees are this product's own trees that root keeps: the
// root updater's record and cache, the installed versions and the root
// programs. A directory is prepared inside one only below a directory the
// service account owns already (its data directory, where the default model
// weights directory is), never beside root's own files.
var rootOwnedProductTrees = []string{"/var/lib/onprem-ai", "/var/cache/onprem-ai", "/opt/onprem-ai"}
