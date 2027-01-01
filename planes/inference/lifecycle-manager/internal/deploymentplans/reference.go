package deploymentplans

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// The deployment plan formats: the compose subset of compose.yaml plus the
// render-time fields the control plane writes into it (device_ids,
// model_weight_directory, env_file). Format 4 mounts the profile's container
// files, the plan's container-files directory, with one read-only bind mount,
// `./container-files:<container path>:ro`, and names env files only as
// `<name>.env`. Format 5 adds env files with any filename and mounted env
// files (PinnedEnvFile.ContainerPath); its compose subset is format 4's.
// Format 6 adds the job plan: one service that runs once, joining a replica's
// network declared as an external network (reconciliation/job_plan.go). A
// replica's plan is never format 6 or 7: its subset is format 5's. Format 7
// adds a job's read-only volumes bound to cached file sets (a declared volume
// whose x-ai-deploy names `cached_file_set_path`), each one the job's start
// lists in cached_file_set_mounts. Format 8 is a replica's plan again: format
// 5 and, per service, a locked-memory limit (`ulimits.memlock`) and the
// seccomp filter file that allows the io_uring system calls (`security_opt`).

// FormatVersion is the newest format of a replica's deployment plan. A
// control plane of this release renders a plan in the oldest format that
// holds it, so a node that runs only format 4 keeps receiving every deploy
// it can run.
const FormatVersion uint32 = 8

// mountedEnvFilesFormatVersion is the replica plan format that added env
// files with any filename and mounted env files.
const mountedEnvFilesFormatVersion uint32 = 5

// JobFormatVersion is the oldest format of a job plan.
const JobFormatVersion uint32 = 6

// JobMountsFormatVersion is the job plan format that mounts cached file sets,
// the newest format of a job plan.
const JobMountsFormatVersion uint32 = 7

// baseFormatVersion is the oldest format of this major, which knows only
// `<name>.env` env files and no mounted ones.
const baseFormatVersion uint32 = 4

// SupportedFormatVersions are every deployment plan format this node runs, the
// newest last. The rule is the version compatibility rule for plans
// (docs/architecture/inference-mesh-connectivity.md, "Deployment plan
// formats"): within one major release a node runs every format the releases of
// that major rendered, so a node update never stops a running replica whose
// plan an earlier release of the major wrote. A format joins this list in the
// release that introduces it and leaves it only in a major release. Release 5
// starts with format 4.
var SupportedFormatVersions = []uint32{
	baseFormatVersion, mountedEnvFilesFormatVersion, JobFormatVersion, JobMountsFormatVersion, FormatVersion,
}

// IsJobFormat reports whether a plan of that format is a job's plan.
func IsJobFormat(formatVersion uint32) bool {
	return formatVersion == JobFormatVersion || formatVersion == JobMountsFormatVersion
}

// RunsFormatVersion reports whether this node runs plans of that format.
func RunsFormatVersion(formatVersion uint32) bool {
	return slices.Contains(SupportedFormatVersions, formatVersion)
}

func supportedFormatVersionsText() string {
	words := make([]string, 0, len(SupportedFormatVersions))
	for _, formatVersion := range SupportedFormatVersions {
		words = append(words, strconv.FormatUint(uint64(formatVersion), 10))
	}
	return strings.Join(words, ", ")
}

// digestPattern is a deployment plan digest: `tree-` and a lowercase hex
// SHA-256.
var digestPattern = regexp.MustCompile(`^tree-[0-9a-f]{64}$`)

// sha256Pattern is one file's lowercase hex SHA-256.
var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// relativePathMaxBytes bounds one plan file's relative path; a profile's
// container file paths are short, and the bound keeps a hostile index from naming a
// path no file system accepts.
const relativePathMaxBytes = 512

// File is one file of a plan as the replica's spec lists it.
type File struct {
	RelativePath string
	SizeBytes    uint64
	SHA256       string
}

// envFileNameAsRenderedPattern is an env file's filename: a bare filename
// with no path, never "." or ".." (ValidEnvFileName refuses those). A format
// 4 plan names only baseFormatEnvFileNamePattern's shape. The control plane
// renders exactly these shapes.
var envFileNameAsRenderedPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// baseFormatEnvFileNamePattern is the only env file filename a format 4 plan
// names: `<name>.env`.
var baseFormatEnvFileNamePattern = regexp.MustCompile(`^[a-z0-9_-]{1,64}\.env$`)

// ValidEnvFileName reports whether a name is one env file's filename.
func ValidEnvFileName(name string) bool {
	return envFileNameAsRenderedPattern.MatchString(name) && name != "." && name != ".."
}

// containerPathMaxBytes bounds a mounted env file's container path.
const containerPathMaxBytes = 512

// containerPathSegmentPattern is one segment of a mounted env file's
// container path; "." and ".." are refused beside it.
var containerPathSegmentPattern = regexp.MustCompile(`^[A-Za-z0-9._@+=,-]+$`)

// validateContainerPath refuses a mounted env file's container path that is
// not absolute, plain and bounded. The control plane enforces the same rule.
func validateContainerPath(containerPath string) error {
	if len(containerPath) > containerPathMaxBytes {
		return fmt.Errorf("is longer than %d bytes", containerPathMaxBytes)
	}
	if !strings.HasPrefix(containerPath, "/") {
		return fmt.Errorf("is not an absolute path")
	}
	for segment := range strings.SplitSeq(containerPath[1:], "/") {
		if segment == "." || segment == ".." || !containerPathSegmentPattern.MatchString(segment) {
			return fmt.Errorf("is not an absolute path of plain segments")
		}
	}
	return nil
}

// PinnedEnvFile is one env file version the replica is pinned to, verified:
// EnvFileBytes hash to EnvFileSHA256, or the version was deleted and there
// are no bytes. EnvFileBytes is secret; EnvFileSHA256 is what every log line
// and error names instead.
type PinnedEnvFile struct {
	EnvFileID             string
	EnvFileVersionNumber  uint64
	EnvFileNameAsRendered string
	EnvFileBytes          []byte
	EnvFileVersionDeleted bool
	EnvFileSHA256         string
	// ContainerPath is where a mounted env file appears, read-only, in every
	// container of the replica; empty for an env file the plan's env_file
	// lists name.
	ContainerPath string
}

// Mounted reports whether the env file is mounted rather than read as
// variables.
func (p PinnedEnvFile) Mounted() bool { return p.ContainerPath != "" }

// String names the env file and its SHA-256 and never its bytes, so %v and
// %+v of a PinnedEnvFile, or of a Reference holding one, print no secret.
func (p PinnedEnvFile) String() string {
	return fmt.Sprintf("env file %q version %d (SHA-256 %s)",
		p.EnvFileNameAsRendered, p.EnvFileVersionNumber, p.EnvFileSHA256)
}

// GoString is String for %#v, which would otherwise print EnvFileBytes.
func (p PinnedEnvFile) GoString() string { return p.String() }

// Reference is a plan as the replica's spec names it: its digest, its format
// version, every file, and the env file versions the replica is pinned to.
type Reference struct {
	Digest        string
	FormatVersion uint32
	// Files, sorted by relative path.
	Files []File
	// PinnedEnvFiles, in the operator's attachment order.
	PinnedEnvFiles []PinnedEnvFile
}

// EnvFileSHA256MismatchError is a pinned env file whose bytes do not hash to
// the SHA-256 the control plane recorded when the version was saved. Nothing
// an operator does causes it: the bytes changed between the control plane's
// store and this node. It names the env file and both hashes, never a byte.
type EnvFileSHA256MismatchError struct {
	EnvFileID             string
	EnvFileVersionNumber  uint64
	EnvFileNameAsRendered string
	ExpectedSHA256        string
	ReceivedSHA256        string
}

func (e *EnvFileSHA256MismatchError) Error() string {
	return fmt.Sprintf(
		"env file %q version %d arrived with bytes whose SHA-256 is %s, not the SHA-256 %s "+
			"recorded when the version was saved",
		e.EnvFileNameAsRendered, e.EnvFileVersionNumber, e.ReceivedSHA256, e.ExpectedSHA256)
}

// EnvFileVersionDeletedError is a pinned env file version an operator
// deleted on the control plane: its bytes no longer exist to send.
type EnvFileVersionDeletedError struct {
	EnvFileID             string
	EnvFileVersionNumber  uint64
	EnvFileNameAsRendered string
	EnvFileSHA256         string
}

func (e *EnvFileVersionDeletedError) Error() string {
	return fmt.Sprintf("version %d of env file %q (SHA-256 %s) was deleted",
		e.EnvFileVersionNumber, e.EnvFileNameAsRendered, e.EnvFileSHA256)
}

// ReferenceFromProtobuf validates a DeploymentPlanReference: the digest's
// shape, a format version this node runs, every file's path and SHA-256, no
// path listed twice, and a tree digest over the listed files that is the
// digest the reference claims. The error names what is wrong; the caller
// words it for the replica.
func ReferenceFromProtobuf(reference *platformv1.DeploymentPlanReference) (Reference, error) {
	if reference == nil {
		return Reference{}, fmt.Errorf("the deployment plan reference is missing")
	}
	digest := reference.GetDeploymentPlanDigest()
	if !ValidDigest(digest) {
		return Reference{}, fmt.Errorf(
			"the deployment plan digest %q is not tree- followed by a lowercase hex SHA-256", digest)
	}
	if !RunsFormatVersion(reference.GetDeploymentPlanFormatVersion()) {
		return Reference{}, fmt.Errorf(
			"deployment plan %s is format version %d; this inference node runs format versions %s",
			digest, reference.GetDeploymentPlanFormatVersion(), supportedFormatVersionsText())
	}
	if len(reference.GetFiles()) == 0 {
		return Reference{}, fmt.Errorf("deployment plan %s lists no files", digest)
	}
	files := make([]File, 0, len(reference.GetFiles()))
	seen := make(map[string]struct{}, len(reference.GetFiles()))
	for _, file := range reference.GetFiles() {
		relativePath := file.GetRelativePath()
		if err := ValidateRelativePath(relativePath); err != nil {
			return Reference{}, fmt.Errorf("deployment plan %s: %w", digest, err)
		}
		if _, duplicate := seen[relativePath]; duplicate {
			return Reference{}, fmt.Errorf("deployment plan %s lists the file %q twice", digest, relativePath)
		}
		seen[relativePath] = struct{}{}
		if !sha256Pattern.MatchString(file.GetSha256()) {
			return Reference{}, fmt.Errorf(
				"deployment plan %s lists the file %q with SHA-256 %q, which is not a lowercase hex SHA-256",
				digest, relativePath, file.GetSha256())
		}
		files = append(files, File{
			RelativePath: relativePath,
			SizeBytes:    file.GetSizeBytes(),
			SHA256:       file.GetSha256(),
		})
	}
	slices.SortFunc(files, func(a, b File) int { return strings.Compare(a.RelativePath, b.RelativePath) })
	if computed := TreeDigest(files); computed != digest {
		return Reference{}, fmt.Errorf(
			"deployment plan %s lists files whose tree digest is %s; the file list does not belong to the plan it names",
			digest, computed)
	}
	pinnedEnvFiles, err := pinnedEnvFilesFromProtobuf(
		digest, reference.GetDeploymentPlanFormatVersion(), reference.GetPinnedEnvFiles())
	if err != nil {
		return Reference{}, err
	}
	return Reference{
		Digest:         digest,
		FormatVersion:  reference.GetDeploymentPlanFormatVersion(),
		Files:          files,
		PinnedEnvFiles: pinnedEnvFiles,
	}, nil
}

// pinnedEnvFilesFromProtobuf validates the pinned env files' shape, in
// order: each name a bare filename (in format 4, `<name>.env`), listed once,
// with a lowercase hex SHA-256, a deleted version carrying no bytes, and a
// mounted one (format 5) at a plain absolute container path no other pinned
// env file uses. Whether the bytes are usable is VerifyPinnedEnvFiles's
// question, asked where the files are written. No error carries a byte of an
// env file.
func pinnedEnvFilesFromProtobuf(
	digest string, formatVersion uint32, messages []*platformv1.PinnedEnvFile,
) ([]PinnedEnvFile, error) {
	var pinnedEnvFiles []PinnedEnvFile
	seen := make(map[string]struct{}, len(messages))
	containerPaths := make(map[string]string, len(messages))
	for _, message := range messages {
		name := message.GetEnvFileNameAsRendered()
		if formatVersion == baseFormatVersion && !baseFormatEnvFileNamePattern.MatchString(name) {
			return nil, fmt.Errorf(
				"deployment plan %s pins the env file %q, which is not <name>.env with a name of a-z, 0-9, '-' and '_' "+
					"as format %d requires", digest, name, baseFormatVersion)
		}
		if !ValidEnvFileName(name) {
			return nil, fmt.Errorf(
				"deployment plan %s pins the env file %q, which is not one filename of 1 to 128 of A-Z, a-z, 0-9, "+
					"'.', '_' and '-' (never '.' or '..')", digest, name)
		}
		containerPath := message.GetContainerPath()
		if containerPath != "" {
			if formatVersion == baseFormatVersion {
				return nil, fmt.Errorf(
					"deployment plan %s pins the env file %q mounted at %q, but format %d has no mounted env files",
					digest, name, containerPath, baseFormatVersion)
			}
			if err := validateContainerPath(containerPath); err != nil {
				return nil, fmt.Errorf(
					"deployment plan %s mounts the env file %q at %q, which %w", digest, name, containerPath, err)
			}
			if earlier, twice := containerPaths[containerPath]; twice {
				return nil, fmt.Errorf(
					"deployment plan %s mounts the env files %q and %q both at %q", digest, earlier, name, containerPath)
			}
			containerPaths[containerPath] = name
		}
		if _, duplicate := seen[name]; duplicate {
			return nil, fmt.Errorf("deployment plan %s pins the env file %q twice", digest, name)
		}
		seen[name] = struct{}{}
		if !sha256Pattern.MatchString(message.GetEnvFileSha256()) {
			return nil, fmt.Errorf(
				"deployment plan %s pins the env file %q with SHA-256 %q, which is not a lowercase hex SHA-256",
				digest, name, message.GetEnvFileSha256())
		}
		if message.GetEnvFileVersionDeleted() && len(message.GetEnvFileBytes()) > 0 {
			return nil, fmt.Errorf(
				"deployment plan %s pins the env file %q as deleted and also carries its bytes", digest, name)
		}
		pinnedEnvFiles = append(pinnedEnvFiles, PinnedEnvFile{
			EnvFileID:             message.GetEnvFileId(),
			EnvFileVersionNumber:  message.GetEnvFileVersionNumber(),
			EnvFileNameAsRendered: name,
			EnvFileBytes:          message.GetEnvFileBytes(),
			EnvFileVersionDeleted: message.GetEnvFileVersionDeleted(),
			EnvFileSHA256:         message.GetEnvFileSha256(),
			ContainerPath:         containerPath,
		})
	}
	return pinnedEnvFiles, nil
}

// ValidDigest reports whether a string is a deployment plan digest.
func ValidDigest(digest string) bool { return digestPattern.MatchString(digest) }

// ValidateRelativePath refuses a plan file path that is not a plain relative
// path: empty, absolute, with an empty, '.' or '..' segment, a backslash, a
// NUL byte, or longer than relativePathMaxBytes. os.Root enforces the
// directory boundary again on every open; this refusal names the path before
// anything is fetched.
func ValidateRelativePath(relativePath string) error {
	if relativePath == "" {
		return fmt.Errorf("a plan file has an empty relative path")
	}
	if len(relativePath) > relativePathMaxBytes {
		return fmt.Errorf("the plan file path %q is longer than %d bytes", relativePath, relativePathMaxBytes)
	}
	if strings.ContainsAny(relativePath, "\\\x00") {
		return fmt.Errorf("the plan file path %q contains a backslash or a NUL byte", relativePath)
	}
	for segment := range strings.SplitSeq(relativePath, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf(
				"the plan file path %q is not a plain relative path; it has an empty, '.' or '..' segment",
				relativePath)
		}
	}
	return nil
}

// TreeDigest is `tree-<sha256>` over the files sorted by path: per file, the
// UTF-8 path, a NUL byte, the lowercase hex SHA-256 of the file's bytes, and
// a newline — the digest the control plane computes over the same files.
func TreeDigest(files []File) string {
	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b File) int { return strings.Compare(a.RelativePath, b.RelativePath) })
	digest := sha256.New()
	for _, file := range sorted {
		digest.Write([]byte(file.RelativePath))
		digest.Write([]byte{0})
		digest.Write([]byte(file.SHA256))
		digest.Write([]byte{'\n'})
	}
	return "tree-" + hex.EncodeToString(digest.Sum(nil))
}

// VerifyPinnedEnvFiles checks each pinned env file, in order, before its
// bytes are written: a deleted version is an *EnvFileVersionDeletedError (an
// operator's deletion; a new version resolves it) and bytes that do not hash
// to the recorded SHA-256 an *EnvFileSHA256MismatchError (a defect). Neither
// carries a byte of an env file.
func VerifyPinnedEnvFiles(pinnedEnvFiles []PinnedEnvFile) error {
	for _, pinned := range pinnedEnvFiles {
		if pinned.EnvFileVersionDeleted {
			return &EnvFileVersionDeletedError{
				EnvFileID:             pinned.EnvFileID,
				EnvFileVersionNumber:  pinned.EnvFileVersionNumber,
				EnvFileNameAsRendered: pinned.EnvFileNameAsRendered,
				EnvFileSHA256:         pinned.EnvFileSHA256,
			}
		}
		sum := sha256.Sum256(pinned.EnvFileBytes)
		if received := hex.EncodeToString(sum[:]); received != pinned.EnvFileSHA256 {
			return &EnvFileSHA256MismatchError{
				EnvFileID:             pinned.EnvFileID,
				EnvFileVersionNumber:  pinned.EnvFileVersionNumber,
				EnvFileNameAsRendered: pinned.EnvFileNameAsRendered,
				ExpectedSHA256:        pinned.EnvFileSHA256,
				ReceivedSHA256:        received,
			}
		}
	}
	return nil
}
