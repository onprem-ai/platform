package modelweights

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	directorypreparation "github.com/onprem-ai/platform/planes/inference/directory-preparation"
)

// RootPreparer prepares a new cached file set directory as root, before the
// change probes that the service account can write it: it creates the
// directory under a root-owned parent, gives it to the service account and
// records its SELinux label rule. The control plane's path asks
// directory-preparation through its request file (RequestedRootPreparation);
// the CLI, which runs as root, calls the same implementation in process
// (DirectRootPreparation). One implementation, two paths.
type RootPreparer interface {
	// Available names what this machine lacks to prepare a directory as root,
	// or "" when it has it.
	Available() string
	// Prepare prepares directory. A refusal or a failure comes back as a
	// *ChangeDirectoryError with root's own message.
	Prepare(ctx context.Context, directory string) error
}

// The wait for root's answer: the same bound and pace as the root updater's
// answer (internal/updater), because the same service manager starts both.
// An unanswered request is written a second time after 10 seconds, because
// systemd does not see a file that changes while it reloads its units. The unit
// stops a run after 90 seconds (TimeoutStartSec), so a run that the second
// request starts ends inside this wait too, and root never acts after the node
// has answered "nothing changed".
const (
	rootPreparationAnswerTimeout      = 2 * time.Minute
	rootPreparationAnswerPollInterval = time.Second
	rootPreparationRequestRepeatAfter = 10 * time.Second
)

// RequestedRootPreparation asks directory-preparation, a program that runs as
// root, through the request file its watcher starts it on, and waits for the
// answer that names the request.
type RequestedRootPreparation struct {
	RequestFile  string
	ResultFile   string
	PathUnitFile string
	Program      string
	// ServiceName is the unit that runs the program, for the messages.
	ServiceName string
	// EnabledWatcherLink is the link the service manager keeps for an enabled
	// watcher; empty means the systemd default beside PathUnitFile
	// (multi-user.target.wants/<watcher>). Tests name their own.
	EnabledWatcherLink string
	// Now, Sleep and NewRequestID are nil in production; tests inject them.
	Now          func() time.Time
	Sleep        func(ctx context.Context, d time.Duration) error
	NewRequestID func() string
}

// Available names a machine part that is missing: the program, the watcher
// that starts it, or the watcher's start at boot. A machine whose root
// programs come from a release before directory-preparation has none of
// them; a watcher whose file is there but that was never enabled answers no
// request, so it counts as missing too, and the change answers with the root
// commands at once instead of waiting two minutes for an answer.
func (p RequestedRootPreparation) Available() string {
	for _, part := range []string{p.Program, p.PathUnitFile} {
		if part == "" {
			return "directory-preparation"
		}
		if _, err := os.Stat(part); err != nil {
			return part
		}
	}
	enabled := p.EnabledWatcherLink
	if enabled == "" {
		enabled = filepath.Join(filepath.Dir(p.PathUnitFile), "multi-user.target.wants", filepath.Base(p.PathUnitFile))
	}
	if _, err := os.Stat(enabled); err != nil {
		return enabled
	}
	return ""
}

// Prepare writes the request, waits for its answer and turns the answer into
// the change's outcome.
func (p RequestedRootPreparation) Prepare(ctx context.Context, directory string) error {
	requestID := p.newRequestID()
	body, err := json.Marshal(directorypreparation.CachedFileSetDirectoryRequest{
		RequestID:              requestID,
		CachedFileSetDirectory: directory,
	})
	if err != nil {
		return defectChange(directory, fmt.Sprintf("could not render the request to prepare %s: %v", directory, err))
	}
	// The request directory comes with the request, as the root updater's
	// does: it lives in the data directory, which a reset of the node's data
	// wipes, and an account creates the directories inside its own tree.
	if err := os.MkdirAll(filepath.Dir(p.RequestFile), 0o750); err != nil {
		return defectChange(directory, fmt.Sprintf("could not create the request directory %s: %v", filepath.Dir(p.RequestFile), err))
	}
	request := func() error {
		if err := writeAtomically(p.RequestFile, append(body, '\n'), 0o640); err != nil {
			return defectChange(directory, fmt.Sprintf("could not write the request %s: %v", p.RequestFile, err))
		}
		return nil
	}
	if err := request(); err != nil {
		return err
	}
	answer, err := p.await(ctx, requestID, directory, request)
	if err != nil {
		return err
	}
	switch answer.Outcome {
	case directorypreparation.OutcomePrepared:
		return nil
	case directorypreparation.OutcomeRefused:
		return &ChangeDirectoryError{
			Code:    ChangeDirectoryNotWritable,
			Message: answer.Message,
			Context: map[string]string{"requested_cached_file_set_directory": directory},
		}
	default:
		return defectChange(directory, answer.Message)
	}
}

func (p RequestedRootPreparation) await(ctx context.Context, requestID, directory string, request func() error) (directorypreparation.CachedFileSetDirectoryResult, error) {
	started, repeated := p.now(), false
	deadline := started.Add(rootPreparationAnswerTimeout)
	for {
		answer, found, err := p.readAnswer(directory)
		if err != nil {
			return directorypreparation.CachedFileSetDirectoryResult{}, err
		}
		if found && answer.RequestID == requestID {
			return answer, nil
		}
		if !p.now().Before(deadline) {
			return directorypreparation.CachedFileSetDirectoryResult{}, &ChangeDirectoryError{
				Code: ChangeDirectoryNotWritable,
				Message: fmt.Sprintf("Could not change the model weights directory to %s.\n"+
					"Cause: the inference node asked the machine to prepare the directory and got no answer within %d minutes; nothing changed.\n"+
					"Fix:\n  1. On the inference node, run: sudo journalctl -u %s\n  2. Change the directory again.",
					directory, int(rootPreparationAnswerTimeout/time.Minute), p.ServiceName),
				Context: map[string]string{"requested_cached_file_set_directory": directory},
			}
		}
		if !repeated && p.now().Sub(started) >= rootPreparationRequestRepeatAfter {
			repeated = true
			if err := request(); err != nil {
				return directorypreparation.CachedFileSetDirectoryResult{}, err
			}
		}
		if err := p.sleep(ctx, rootPreparationAnswerPollInterval); err != nil {
			return directorypreparation.CachedFileSetDirectoryResult{}, &ChangeDirectoryError{
				Code: ChangeDirectoryNotWritable,
				Message: fmt.Sprintf("Could not change the model weights directory to %s.\n"+
					"Cause: the inference node stopped while it waited for the machine to prepare the directory (%v); nothing changed.\n"+
					"Fix:\n  1. Change the directory again once the inference node runs.", directory, err),
				Context: map[string]string{"requested_cached_file_set_directory": directory},
			}
		}
	}
}

// readAnswer reads the answer file. found is false while there is none. Root
// writes it by renaming a whole file into place, so a file that cannot be read
// or decoded is a defect, never half an answer to wait out.
func (p RequestedRootPreparation) readAnswer(directory string) (directorypreparation.CachedFileSetDirectoryResult, bool, error) {
	body, err := os.ReadFile(p.ResultFile)
	if errors.Is(err, fs.ErrNotExist) {
		return directorypreparation.CachedFileSetDirectoryResult{}, false, nil
	}
	if err != nil {
		return directorypreparation.CachedFileSetDirectoryResult{}, false,
			defectChange(directory, fmt.Sprintf("could not read the machine's answer %s: %v", p.ResultFile, err))
	}
	var answer directorypreparation.CachedFileSetDirectoryResult
	if err := json.Unmarshal(body, &answer); err != nil {
		return directorypreparation.CachedFileSetDirectoryResult{}, false,
			defectChange(directory, fmt.Sprintf("the machine's answer %s is not readable: %v", p.ResultFile, err))
	}
	return answer, true, nil
}

func (p RequestedRootPreparation) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p RequestedRootPreparation) sleep(ctx context.Context, d time.Duration) error {
	if p.Sleep != nil {
		return p.Sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (p RequestedRootPreparation) newRequestID() string {
	if p.NewRequestID != nil {
		return p.NewRequestID()
	}
	return uuid.NewString()
}

// DirectRootPreparation is the CLI's path: the command runs as root, so it
// runs directory-preparation's implementation in process, with the service
// account it gives the directory to and the reader group it shares the
// directory with.
type DirectRootPreparation struct {
	Owner directorypreparation.Owner
	// EnsureReaderGroup creates the reader group when the machine has none
	// and answers its id; nil is directorypreparation.EnsureReaderGroup.
	EnsureReaderGroup func(context.Context) (int, bool, error)
}

// Available answers "": a process that runs as root has everything it needs.
func (DirectRootPreparation) Available() string { return "" }

// Prepare runs the inference node policy's implementation in this process.
func (p DirectRootPreparation) Prepare(ctx context.Context, directory string) error {
	ensureReaderGroup := p.EnsureReaderGroup
	if ensureReaderGroup == nil {
		ensureReaderGroup = directorypreparation.EnsureReaderGroup
	}
	readerGroupID, _, err := ensureReaderGroup(ctx)
	if err != nil {
		return defectChange(directory, err.Error())
	}
	answer := directorypreparation.PrepareCachedFileSetDirectory(ctx, directorypreparation.CachedFileSetDirectoryRequest{
		RequestID:              "in-process",
		CachedFileSetDirectory: directory,
	}, p.Owner, readerGroupID, directorypreparation.MachineFileContextRules{})
	switch answer.Outcome {
	case directorypreparation.OutcomePrepared:
		return nil
	case directorypreparation.OutcomeRefused:
		return &ChangeDirectoryError{
			Code:    ChangeDirectoryNotWritable,
			Message: answer.Message,
			Context: map[string]string{"requested_cached_file_set_directory": directory},
		}
	default:
		return defectChange(directory, answer.Message)
	}
}

// defectChange is a preparation that failed where no operator action helps:
// the message says it is a defect, and Expected is false, so the error report
// is written.
func defectChange(directory, cause string) *ChangeDirectoryError {
	message := cause
	if !strings.HasPrefix(cause, "Could not ") {
		message = fmt.Sprintf("Could not prepare %s as the model weights directory.\nCause: %s\n"+
			"Fix:\n  1. This is a defect, not a setting. Send the error report to support.", directory, cause)
	}
	return &ChangeDirectoryError{
		Code:    ChangeDirectoryNotWritable,
		Message: message,
		Context: map[string]string{"requested_cached_file_set_directory": directory},
		defect:  true,
	}
}

// writeAtomically writes beside path, syncs, and renames into place, so root
// never reads half a request (docs/architecture/inference-node-file-layout.md,
// L5). internal/updater's atomicWrite and internal/nodeidentity's
// writeAtomically do the same and are private to their packages; importing the
// updater here would make the model weights depend on the software update for
// one helper, so this package keeps its own.
func writeAtomically(path string, body []byte, mode os.FileMode) error {
	temp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	name := temp.Name()
	if _, err := temp.Write(body); err != nil {
		_ = temp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := temp.Chmod(mode); err != nil {
		_ = temp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}
