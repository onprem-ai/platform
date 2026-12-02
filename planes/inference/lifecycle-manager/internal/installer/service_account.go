package installer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// ServiceAccount acts as the inference node's service account on behalf of a
// command that runs as root (docs/architecture/inference-node-file-layout.md,
// L2): every write into a tree the service account owns is one named step
// run as that account, so every file is created with the right owner and
// nothing is handed over afterwards.
//
// The production implementation re-executes this same binary under the
// account's uid and gid (SystemServiceAccount); the tests replace it with
// one that runs the same step functions in-process and records what each
// step created, which is how the invariant test models ownership.
type ServiceAccount interface {
	// RunStep runs one step as the service account. input reaches the step
	// on its stdin, never its command line, so a join token never appears
	// in the process list; the step's result comes back as JSON. A refused
	// step answers a *StepFailure with the step's own classification and
	// complete reason.
	RunStep(ctx context.Context, step string, input []byte, stdout, stderr io.Writer) (result []byte, err error)
}

// StepFailure is a step's own failure carried across the process boundary
// with its classification: Kind names the failure type the step returned
// ("installer", "updater", or "error" for an unclassified error), and the
// caller rebuilds that type, so an expected failure stays expected and a
// defect still generates its error report.
type StepFailure struct {
	Step     string `json:"step"`
	Kind     string `json:"kind"`
	Code     string `json:"code"`
	Message  string `json:"message"`
	Expected bool   `json:"expected"`
}

func (f *StepFailure) Error() string { return f.Message }

// StepFailureKinds are the Kind values a step reports.
const (
	StepFailureKindInstaller = "installer"
	StepFailureKindUpdater   = "updater"
	StepFailureKindError     = "error"
)

// StepEnvelope is what a step writes to its result descriptor.
type StepEnvelope struct {
	Result  json.RawMessage `json:"result,omitempty"`
	Failure *StepFailure    `json:"failure,omitempty"`
}

// InternalStepCommand is the hidden subcommand a step runs under:
// `onprem-ai-node internal-step <step>`. Internal machinery, never an
// operator capability, so it is absent from the usage text.
const InternalStepCommand = "internal-step"

// stepResultDescriptor is the file descriptor the step writes its envelope
// to: the first of exec.Cmd.ExtraFiles. stdout and stderr stay the
// operator's, streamed as the step runs.
const stepResultDescriptor = 3

// stepEnvironment is the environment a step keeps from the root command's:
// a fixed PATH, the locale, and what an outbound download needs (a proxy, a
// private trust store). Nothing else crosses: a step reads its inputs from
// stdin.
var stepEnvironment = []string{
	"LANG", "LC_ALL",
	"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy", "ALL_PROXY", "all_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR",
}

// SystemServiceAccount runs steps as a real account by re-executing this
// binary with that account's uid and primary gid and no supplementary
// group but the service group.
type SystemServiceAccount struct {
	account string
	group   string
	// home is the account's working directory and HOME for the step.
	home string
}

// NewSystemServiceAccount is the real account of a layout.
func NewSystemServiceAccount(account, group string) *SystemServiceAccount {
	return &SystemServiceAccount{account: account, group: group, home: "/"}
}

// RunStep re-executes this binary as the service account.
func (s *SystemServiceAccount) RunStep(ctx context.Context, step string, input []byte, stdout, stderr io.Writer) ([]byte, error) {
	credential, err := s.credential()
	if err != nil {
		return nil, err
	}
	executable, cleanup, err := stepExecutable()
	if err != nil {
		return nil, err
	}
	defer cleanup()
	resultReader, resultWriter, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("could not open the result channel for the %s step: %w", step, err)
	}
	defer func() { _ = resultReader.Close() }()
	command := exec.CommandContext(ctx, executable, InternalStepCommand, step) //nolint:gosec // this binary itself, re-executed under the service account for one of its own named steps
	command.Dir = s.home
	command.Env = trimmedEnvironment(os.Getenv, s.home)
	command.Stdin = bytes.NewReader(input)
	command.Stdout = stdout
	var stderrText bytes.Buffer
	command.Stderr = io.MultiWriter(stderr, &stderrText)
	command.ExtraFiles = []*os.File{resultWriter}
	command.SysProcAttr = stepProcessAttributes(credential)
	if err := command.Start(); err != nil {
		_ = resultWriter.Close()
		return nil, fmt.Errorf("could not start the %s step as the %s account: %w", step, s.account, err)
	}
	_ = resultWriter.Close()
	envelopeBytes, readErr := io.ReadAll(resultReader)
	waitErr := command.Wait()
	return decodeStepEnvelope(step, s.account, envelopeBytes, readErr, waitErr, stderrText.String())
}

// decodeStepEnvelope turns what a step left behind into its result or its
// classified failure. A step that died without an envelope is a defect,
// reported with its exit and the last of what it printed.
func decodeStepEnvelope(step, account string, envelopeBytes []byte, readErr, waitErr error, stderrText string) ([]byte, error) {
	var envelope StepEnvelope
	if readErr == nil && len(bytes.TrimSpace(envelopeBytes)) > 0 {
		if err := json.Unmarshal(envelopeBytes, &envelope); err != nil {
			return nil, fmt.Errorf("the %s step, run as the %s account, answered something that is not its result (%w): %q", step, account, err, envelopeBytes)
		}
		if envelope.Failure != nil {
			envelope.Failure.Step = step
			return envelope.Answer()
		}
		if waitErr == nil {
			return envelope.Answer()
		}
	}
	reason := strings.TrimSpace(stderrText)
	if len(reason) > 4096 {
		reason = "..." + reason[len(reason)-4096:]
	}
	if reason == "" {
		reason = "it printed nothing"
	}
	switch {
	case readErr != nil:
		return nil, fmt.Errorf("could not read the result of the %s step, run as the %s account (%w); it printed: %s", step, account, readErr, reason)
	case waitErr != nil:
		return nil, fmt.Errorf("the %s step, run as the %s account, ended without a result (%w); it printed: %s", step, account, waitErr, reason)
	default:
		return nil, fmt.Errorf("the %s step, run as the %s account, ended without a result; it printed: %s", step, account, reason)
	}
}

func trimmedEnvironment(getenv func(string) string, home string) []string {
	environment := []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=" + home}
	for _, name := range stepEnvironment {
		if value := getenv(name); value != "" {
			environment = append(environment, name+"="+value)
		}
	}
	return environment
}

// stepCredential is the identity a step runs under.
type stepCredential struct {
	uid uint32
	gid uint32
}

func (s *SystemServiceAccount) credential() (stepCredential, error) {
	entry, err := user.Lookup(s.account)
	if err != nil {
		return stepCredential{}, defect("service-account-unresolvable", "the %s service account does not resolve (%v), so no step can run as it.", s.account, err)
	}
	uid, uidErr := strconv.ParseUint(entry.Uid, 10, 32)
	group, groupErr := user.LookupGroup(s.group)
	if uidErr != nil || groupErr != nil {
		return stepCredential{}, defect("service-account-unresolvable",
			"the %s service account (uid %q) or its group %s does not resolve to numbers (%v, %v), so no step can run as it.",
			s.account, entry.Uid, s.group, uidErr, groupErr)
	}
	gid, err := strconv.ParseUint(group.Gid, 10, 32)
	if err != nil {
		return stepCredential{}, defect("service-account-unresolvable", "the %s group has the id %q, which is not a number.", s.group, group.Gid)
	}
	return stepCredential{uid: uint32(uid), gid: uint32(gid)}, nil
}

// stepExecutable is the path the step re-executes. On Linux it is the
// running binary through /proc/self/exe, which reaches it even when it
// lives in a directory only root may enter (the bootstrap's temporary
// directory). Elsewhere a root-owned, world-executable copy is made in a
// fresh directory under /tmp (root's own temporary directory on macOS is
// closed to other accounts) and removed afterwards; the service account
// can run it and never write it, and /tmp's sticky bit keeps every other
// account from replacing it.
func stepExecutable() (string, func(), error) {
	if runtime.GOOS == "linux" {
		return "/proc/self/exe", func() {}, nil
	}
	executable, err := os.Executable()
	if err != nil {
		return "", nil, fmt.Errorf("could not find this program's own path to run a step as the service account: %w", err)
	}
	body, err := os.ReadFile(executable) //nolint:gosec // this program's own binary
	if err != nil {
		return "", nil, fmt.Errorf("could not read this program's binary %s to run a step as the service account: %w", executable, err)
	}
	directory, err := os.MkdirTemp("/tmp", "onprem-ai-step-")
	if err != nil {
		return "", nil, fmt.Errorf("could not create a directory for the step program: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(directory) }
	if err := os.Chmod(directory, 0o755); err != nil { //nolint:gosec // the service account must traverse it to run the copy; root owns it, so it cannot write there
		cleanup()
		return "", nil, fmt.Errorf("could not open the step program's directory %s: %w", directory, err)
	}
	copyPath := filepath.Join(directory, ProgramName)
	if err := os.WriteFile(copyPath, body, 0o755); err != nil { //nolint:gosec // an executable the service account runs and cannot write
		cleanup()
		return "", nil, fmt.Errorf("could not place the step program at %s: %w", copyPath, err)
	}
	return copyPath, cleanup, nil
}

// StepHandler is one step's implementation: it reads its input, writes its
// progress to stdout, and answers its result (marshalled to JSON) or its
// failure.
type StepHandler func(ctx context.Context, input []byte, stdout io.Writer) (any, error)

// RunStepChild is the child side: it runs the named step with stdin as its
// input and writes the envelope to the result descriptor. It returns the
// process exit code.
func RunStepChild(ctx context.Context, step string, handlers map[string]StepHandler, classify func(error) *StepFailure) int {
	result := os.NewFile(stepResultDescriptor, "step-result")
	if result == nil {
		fmt.Fprintf(os.Stderr, "Error: the %s step runs only when this program starts it for itself.\n", step)
		return 2
	}
	defer func() { _ = result.Close() }()
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		input = nil
	}
	envelope := ExecuteStep(ctx, step, input, os.Stdout, handlers, classify)
	if err != nil {
		envelope.Failure = &StepFailure{Kind: StepFailureKindError, Code: "step-input-unreadable", Message: fmt.Sprintf("the %s step could not read its input: %v", step, err)}
		envelope.Result = nil
	}
	encoded, encodeErr := json.Marshal(envelope)
	if encodeErr != nil {
		fmt.Fprintf(os.Stderr, "Error: the %s step could not encode its result: %v\n", step, encodeErr)
		return 1
	}
	if _, err := result.Write(encoded); err != nil {
		fmt.Fprintf(os.Stderr, "Error: the %s step could not hand back its result: %v\n", step, err)
		return 1
	}
	if envelope.Failure != nil {
		return 1
	}
	return 0
}

// ExecuteStep runs one handler and wraps its answer in the envelope both
// sides read: the production child (RunStepChild) and the tests'
// in-process service account.
func ExecuteStep(ctx context.Context, step string, input []byte, stdout io.Writer, handlers map[string]StepHandler, classify func(error) *StepFailure) StepEnvelope {
	handler, known := handlers[step]
	if !known {
		return StepEnvelope{Failure: &StepFailure{Step: step, Kind: StepFailureKindError, Code: "step-unknown",
			Message: fmt.Sprintf("this program has no step named %q", step)}}
	}
	answer, err := handler(ctx, input, stdout)
	if err != nil {
		failure := classify(err)
		if failure == nil {
			failure = &StepFailure{Kind: StepFailureKindError, Message: err.Error()}
		}
		failure.Step = step
		return StepEnvelope{Failure: failure}
	}
	encoded, err := json.Marshal(answer)
	if err != nil {
		return StepEnvelope{Failure: &StepFailure{Step: step, Kind: StepFailureKindError, Code: "step-result-unencodable",
			Message: fmt.Sprintf("the %s step could not encode its result: %v", step, err)}}
	}
	return StepEnvelope{Result: encoded}
}

// Answer is what a caller reads from an envelope: the result or the
// failure.
func (envelope StepEnvelope) Answer() ([]byte, error) {
	if envelope.Failure != nil {
		return nil, envelope.Failure
	}
	return envelope.Result, nil
}

// AsServiceAccount runs one step as the service account with input encoded
// as JSON, and decodes its result into output (nil to ignore it). Progress
// the step prints goes to the installer's stdout and stderr.
func (i *Installer) AsServiceAccount(ctx context.Context, step string, input, output any, stdout, stderr io.Writer) error {
	encoded, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("could not encode the input of the %s step: %w", step, err)
	}
	result, err := i.deps.ServiceAccount.RunStep(ctx, step, encoded, stdout, stderr)
	if err != nil {
		return err
	}
	if output == nil {
		return nil
	}
	if err := json.Unmarshal(result, output); err != nil {
		return fmt.Errorf("the %s step answered a result this program cannot read (%w): %q", step, err, result)
	}
	return nil
}

// EnsureServiceDirectories creates the top-level directory of every tree
// the service account owns and gives that one empty directory to the
// account: never its contents, which are written by the account itself
// (L1, L2). A directory that already exists keeps its contents as they are;
// only its own owner is set, and on Linux systemd repairs the data and
// cache directories recursively at every start of the service (L3).
func (i *Installer) EnsureServiceDirectories(ctx context.Context) error {
	for _, directory := range i.layout.ServiceOwnedTrees() {
		if directory == "" {
			continue
		}
		// The install root is world-traversable (the operator runs the
		// command link through it); the data and cache directories are not.
		mode := os.FileMode(0o750)
		if directory == i.layout.InstallRoot {
			mode = 0o755
		}
		if err := i.ensureOwnedDirectory(ctx, directory, mode); err != nil {
			return err
		}
	}
	if i.layout.MacOSLogDir != "" {
		return i.ensureOwnedDirectory(ctx, i.layout.MacOSLogDir, 0o755)
	}
	return nil
}

// EnsureServiceOwnedDirectory creates one directory the service account owns
// (a data directory an operator configured elsewhere than the layout's, say)
// the way EnsureServiceDirectories creates the layout's.
func (i *Installer) EnsureServiceOwnedDirectory(ctx context.Context, path string) error {
	return i.ensureOwnedDirectory(ctx, path, 0o750)
}

// EnsureRootProgramDirectories creates the two directories of an update that
// replaces a program running as root
// (docs/architecture/inference-node-root-program-updates.md, "The trigger: a path
// unit" and "Decided", 2). The request directory is inside the data directory the
// service account owns and is given to that account while it is still empty, like
// every directory of its own (L1): the inference node writes the request into it
// and root only reads it. The record directory holds root's own record of the
// release its programs were installed from, which is what lets a later run refuse
// a downgrade, so it stays root's: a file the service account could write there
// would be a file a program running as root reads as fact. A machine whose
// software installs no program that runs as root has neither directory.
func (i *Installer) EnsureRootProgramDirectories(ctx context.Context) error {
	for _, directory := range []string{i.layout.RootProgramsRequestDirectory(), i.layout.DirectoryPreparationRequestDirectory()} {
		if directory == "" {
			continue
		}
		if err := i.ensureOwnedDirectory(ctx, directory, 0o750); err != nil {
			return err
		}
	}
	if i.layout.RootProgramsRecordFile == "" {
		return nil
	}
	return i.ensureRootDirectory(filepath.Dir(i.layout.RootProgramsRecordFile), 0o755)
}

// EnsureTrustedCertificateAuthoritiesDirectory creates the machine's
// trusted certificate authorities folder, root's and 0755, when it does not
// exist, so the operator has the place to copy a certificate authority into
// (docs/proposals/trusted-certificate-authorities-per-machine.md). An
// existing folder is the operator's and stays as it is, its files and its
// mode included: doctor names a folder the node cannot use. A layout with no
// folder (macOS) creates nothing.
func (i *Installer) EnsureTrustedCertificateAuthoritiesDirectory() error {
	directory := i.layout.TrustedCertificateAuthoritiesDirectory
	if directory == "" {
		return nil
	}
	full := i.path(directory)
	if _, err := os.Lstat(full); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("could not inspect %s: %w", directory, err)
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil { //nolint:gosec // /etc/onprem-ai is root's and world-traversable
		return fmt.Errorf("could not create %s: %w", filepath.Dir(directory), err)
	}
	if err := os.Mkdir(full, 0o755); err != nil { //nolint:gosec // the folder holds certificates, which every reader may read; only root may write it
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return fmt.Errorf("could not create %s: %w", directory, err)
	}
	// Mkdir's mode passes through the umask: the folder is 0755 whatever
	// the umask of the shell that ran the install.
	if err := os.Chmod(full, 0o755); err != nil { //nolint:gosec // as above
		return fmt.Errorf("could not set the mode of %s: %w", directory, err)
	}
	i.say("Created %s: copy your own certificate authorities there (PEM files ending in .crt or .pem)", directory)
	return nil
}

// ensureRootDirectory creates one directory root keeps for itself, with its
// parents, and gives it to no one. An existing directory's mode is set to what
// the layout names: the record it holds decides whether a release may be
// installed, so how tight the directory is is this installation's decision and
// not whoever happened to create it first. A link in its place is refused, the
// way ensureOwnedDirectory refuses one: writing through it would put root's
// record wherever the link points.
func (i *Installer) ensureRootDirectory(path string, mode os.FileMode) error {
	full := i.path(path)
	if err := os.MkdirAll(full, mode); err != nil { //nolint:gosec // the mode is the layout's for this directory (/var/lib/onprem-ai is world-traversable; what is inside it is not)
		return fmt.Errorf("could not create %s: %w", path, err)
	}
	info, err := os.Lstat(full)
	if err != nil {
		return fmt.Errorf("could not inspect %s: %w", path, err)
	}
	if !info.IsDir() {
		return expected("root-directory-not-a-directory",
			"%s is not a directory (it is %s), so the programs that run as root cannot keep their record of the installed release there. Check who placed it, remove it (sudo rm %s), and run the command again.",
			path, info.Mode().Type().String(), path)
	}
	if err := os.Chmod(full, mode); err != nil {
		return fmt.Errorf("could not set the mode of %s: %w", path, err)
	}
	return nil
}

// ensureOwnedDirectory creates one directory as root with its parents (root's,
// world-traversable) and gives the directory itself to the service account.
// A link in its place is refused: chown -h would change the link, not a
// directory, and the service would then write wherever it points.
func (i *Installer) ensureOwnedDirectory(ctx context.Context, path string, mode os.FileMode) error {
	full := i.path(path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil { //nolint:gosec // the parents (/opt/onprem-ai, /var/lib/onprem-ai) are root's and world-traversable
		return fmt.Errorf("could not create %s: %w", filepath.Dir(path), err)
	}
	if err := os.Mkdir(full, mode); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("could not create %s: %w", path, err)
	}
	info, err := os.Lstat(full)
	if err != nil {
		return fmt.Errorf("could not inspect %s: %w", path, err)
	}
	if !info.IsDir() {
		return expected("service-directory-not-a-directory",
			"%s is not a directory (it is %s), so the inference node cannot keep its files there. Check who placed it, remove it (sudo rm %s), and run the command again.",
			path, info.Mode().Type().String(), path)
	}
	if err := os.Chmod(full, mode); err != nil {
		return fmt.Errorf("could not set the mode of %s: %w", path, err)
	}
	spec := i.layout.ServiceAccount + ":" + i.layout.ServiceGroup
	if output, err := i.run(ctx, "chown", "-h", spec, full); err != nil {
		return defect("service-directory-owner-not-set", "giving the directory %s to %s failed: %s", path, spec, commandReason(output, err))
	}
	return nil
}
