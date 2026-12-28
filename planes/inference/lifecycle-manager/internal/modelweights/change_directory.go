// Changing the cached file set directory: the one implementation behind the
// control plane's ChangeCachedFileSetDirectoryRequest and the node's local
// `onprem-ai-node cached-file-set-dir set`. It never moves or deletes model weights: it
// refuses unless the current directory holds none and no download is queued
// or running, so the previous directory it deletes at the end can only hold
// the node's own download records.

package modelweights

import (
	"context"
	"errors"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/container-admission-control/selinuxrules"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	directorypreparation "github.com/onprem-ai/platform/planes/inference/directory-preparation"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
)

// The refusal and failure codes, exactly as the contract's
// ChangeCachedFileSetDirectoryResult names them. Contract vocabulary: frozen.
const (
	ChangeDirectoryInvalid          = "cached-file-set-directory-invalid"
	ChangeDirectoryTargetNotEmpty   = "cached-file-set-directory-target-not-empty"
	ChangeDirectoryNotEmpty         = "cached-file-set-directory-not-empty"
	ChangeDirectoryDownloadsActive  = "cached-file-set-directory-downloads-active"
	ChangeDirectoryNotWritable      = "cached-file-set-directory-not-writable"
	ChangeDirectoryNotPersisted     = "cached-file-set-directory-not-persisted"
	ChangeDirectoryInspectionFailed = "cached-file-set-directory-inspection-failed"
)

// namedEntriesLimit bounds how many offending entries a refusal names.
const namedEntriesLimit = 10

// writeProbeName is the file the writability probe creates and removes in
// the new directory.
const writeProbeName = ".onprem-ai-write-probe"

// ChangeDirectoryError is a refusal or failure of ChangeDirectory: nothing
// changed. Code is contract vocabulary; Message is complete and written for
// an operator. Expected reports whether an operator action resolves it (every
// code except not-persisted and inspection-failed, which are defects or
// broken local state).
type ChangeDirectoryError struct {
	Code    string
	Message string
	Context map[string]string
	// defect marks a failure under an expected code that no operator action
	// resolves: the machine's directory preparation failed after it acted.
	defect bool
	// cause is the system's own error behind a not-writable refusal, so the
	// change can tell a permission the service account lacks from any other
	// failure.
	cause error
}

func (e *ChangeDirectoryError) Error() string { return e.Code + ": " + e.Message }

// Expected reports whether an operator action resolves the failure.
func (e *ChangeDirectoryError) Expected() bool {
	return !e.defect && e.Code != ChangeDirectoryNotPersisted && e.Code != ChangeDirectoryInspectionFailed
}

// ChangeDirectoryResult is a completed change.
type ChangeDirectoryResult struct {
	// PreviousDirectory is the directory the node used before.
	PreviousDirectory string
	// CachedFileSetDirectory is the directory now in effect.
	CachedFileSetDirectory string
	// PreviousDirectoryRemovalError is set when the previous directory could
	// not be deleted; the change stands regardless.
	PreviousDirectoryRemovalError string
}

// DirectorySettingStore persists the cached file set directory; state.Store
// implements it.
type DirectorySettingStore interface {
	SetCachedFileSetDirectory(ctx context.Context, directory string, auditRecord *audit.PreparedRecord) error
}

// ChangeDirectory moves this node's cached file set directory to newDirectory.
// It runs under the reconciler's mutex, so no reconcile, observation, or
// download can start while it runs. The order is the contract's: validate,
// refuse unless nothing is held or downloading, create and prove the new
// directory writable, persist, switch, then delete the previous directory.
func (r *Reconciler) ChangeDirectory(
	ctx context.Context,
	settingStore DirectorySettingStore,
	newDirectory string,
) (ChangeDirectoryResult, error) {
	// Root prepares the new directory before the lock is taken: its answer can
	// take up to two minutes, and the reconciler's lock holds every reconcile
	// and download status while it is held. The path is checked first, so root
	// is never asked for a path the change refuses anyway. A change refused
	// later under the lock (the current directory still holds weights) leaves
	// the new, empty directory in place, the account's.
	r.mu.Lock()
	preparer, serviceAccount := r.rootPreparer, r.serviceAccount
	r.mu.Unlock()
	prepared := false
	if preparer != nil && preparer.Available() == "" {
		target, err := validateNewDirectory(r.location.Root(), newDirectory)
		if err != nil {
			return ChangeDirectoryResult{}, err
		}
		if err := preparer.Prepare(ctx, target); err != nil {
			return ChangeDirectoryResult{}, err
		}
		prepared = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if prepared {
		// Prepared already: under the lock, only the service account's probe.
		preparer = nil
	}
	return changeDirectoryLocked(ctx, changeDirectorySubject{
		location:      r.location,
		queue:         r.queue,
		store:         r.store,
		settingStore:  settingStore,
		auditRecorder: r.auditRecorder,
		closeQueue: func() {
			// Closed now; the factory reopens it under the new directory
			// on the next reconcile that carries a complete policy.
			lifecycle := r.queueLifecycle()
			if r.queueFactory == nil {
				// A queue attached through SetQueue is not this
				// reconciler's to close or reopen.
				return
			}
			r.queue = nil
			if lifecycle != nil {
				lifecycle.Close()
			}
		},
		reopenQueue: func() {
			if r.queueFactory != nil && r.storagePolicy != nil && r.queue == nil {
				// Stored policy, fresh opening: the policy has not
				// changed, only where the records live.
				policy := *r.storagePolicy
				r.storagePolicy = nil
				r.applyStoragePolicy(policy)
			}
		},
		invalidateScan: func() { r.diskScanResult = nil },
		rootPreparer:   preparer,
		serviceAccount: serviceAccount,
	}, newDirectory)
}

// SetRootPreparer wires the machine's directory preparation into the change
// of directory the control plane asks for, with the service account it names
// in the commands a machine without it is given.
func (r *Reconciler) SetRootPreparer(preparer RootPreparer, serviceAccount string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rootPreparer = preparer
	r.serviceAccount = serviceAccount
}

// changeDirectorySubject is everything the change touches, so the offline
// CLI path (no reconciler, no queue open) runs the same function.
type changeDirectorySubject struct {
	location      *Location
	queue         DownloadQueue
	store         stateStore
	settingStore  DirectorySettingStore
	auditRecorder *audit.Recorder
	// closeQueue closes the open download queue; reopenQueue reopens it
	// after the switch (or after a failed persist, under the old
	// directory). Nil for the offline path.
	closeQueue     func()
	reopenQueue    func()
	invalidateScan func()
	// rootPreparer prepares the new directory as root first; nil, or one
	// that is not available, leaves the change to the service account alone.
	rootPreparer RootPreparer
	// serviceAccount names the account in the commands a machine without a
	// root preparer is given.
	serviceAccount string
}

// ChangeDirectoryOffline is the node's local CLI path: the inference node
// service is not running, so there is no reconciler and no open download
// queue. The queue's records are read straight from the database file in
// the current directory, and the rest is exactly ChangeDirectory.
func ChangeDirectoryOffline(
	ctx context.Context,
	currentDirectory string,
	store stateStore,
	settingStore DirectorySettingStore,
	auditRecorder *audit.Recorder,
	openQueueRecords func(databasePath string) (DownloadQueue, func(), error),
	rootPreparer RootPreparer,
	serviceAccount string,
	newDirectory string,
) (ChangeDirectoryResult, error) {
	var queue DownloadQueue
	closeRecords := func() {}
	databasePath := filepath.Join(currentDirectory, QueueDatabaseName)
	if _, err := os.Stat(databasePath); err == nil {
		opened, closeOpened, openErr := openQueueRecords(databasePath)
		if openErr != nil {
			return ChangeDirectoryResult{}, &ChangeDirectoryError{
				Code: ChangeDirectoryInspectionFailed,
				Message: fmt.Sprintf("Could not read this inference node's download records at %s, "+
					"so it cannot tell whether a download is still running: %v", databasePath, openErr),
				Context: map[string]string{"cached_file_set_directory": currentDirectory},
			}
		}
		queue = opened
		var once sync.Once
		closeRecords = func() { once.Do(closeOpened) }
		defer closeRecords()
	} else if !errors.Is(err, os.ErrNotExist) {
		return ChangeDirectoryResult{}, &ChangeDirectoryError{
			Code: ChangeDirectoryInspectionFailed,
			Message: fmt.Sprintf("Could not inspect this inference node's download records at %s: %v",
				databasePath, err),
			Context: map[string]string{"cached_file_set_directory": currentDirectory},
		}
	}
	return changeDirectoryLocked(ctx, changeDirectorySubject{
		location:      NewLocation(currentDirectory),
		queue:         queue,
		store:         store,
		settingStore:  settingStore,
		auditRecorder: auditRecorder,
		// The records database must be released before the previous
		// directory is deleted.
		closeQueue:     closeRecords,
		rootPreparer:   rootPreparer,
		serviceAccount: serviceAccount,
	}, newDirectory)
}

func changeDirectoryLocked(
	ctx context.Context,
	subject changeDirectorySubject,
	newDirectory string,
) (ChangeDirectoryResult, error) {
	current := subject.location.Root()
	target, err := validateNewDirectory(current, newDirectory)
	if err != nil {
		return ChangeDirectoryResult{}, err
	}
	if err := refuseWhileHeld(ctx, subject, current); err != nil {
		return ChangeDirectoryResult{}, err
	}
	created, err := prepareWithRoot(ctx, subject, target)
	if err != nil {
		return ChangeDirectoryResult{}, err
	}

	var auditRecord *audit.PreparedRecord
	if subject.auditRecorder != nil {
		prepared, prepareErr := subject.auditRecorder.Prepare(audit.Record{
			Action:  audit.ActionCachedFileSetDirectoryChanged,
			Trigger: audit.InternalTrigger(audit.InternalCachedFileSetDirectory),
			Outcome: audit.OutcomeSucceeded,
			Targets: []audit.Target{{Kind: audit.TargetKindCachedFileSetDirectory, ID: target}},
			Parameters: map[string]any{
				"previous_cached_file_set_directory": current,
				"cached_file_set_directory":          target,
			},
		})
		if prepareErr != nil {
			return ChangeDirectoryResult{}, undoCreated(created, target, &ChangeDirectoryError{
				Code:    ChangeDirectoryNotPersisted,
				Message: fmt.Sprintf("Could not prepare the audit record for the change to %s: %v", target, prepareErr),
				Context: map[string]string{"cached_file_set_directory": target},
			})
		}
		auditRecord = &prepared
	}

	// The download records are closed before the switch: they move with
	// the directory (a fresh, empty database opens under the new one).
	if subject.closeQueue != nil {
		subject.closeQueue()
	}
	if err := subject.settingStore.SetCachedFileSetDirectory(ctx, target, auditRecord); err != nil {
		if subject.reopenQueue != nil {
			subject.reopenQueue()
		}
		return ChangeDirectoryResult{}, undoCreated(created, target, &ChangeDirectoryError{
			Code: ChangeDirectoryNotPersisted,
			Message: fmt.Sprintf("Could not record the new cached file set directory %s; "+
				"nothing changed and the node keeps using %s: %v", target, current, err),
			Context: map[string]string{"cached_file_set_directory": target, "previous_cached_file_set_directory": current},
		})
	}
	subject.location.set(target)
	if subject.invalidateScan != nil {
		subject.invalidateScan()
	}
	if subject.reopenQueue != nil {
		subject.reopenQueue()
	}

	result := ChangeDirectoryResult{PreviousDirectory: current, CachedFileSetDirectory: target}
	if err := writeLayoutReadme(target); err != nil {
		result.PreviousDirectoryRemovalError = fmt.Sprintf("The cached file set directory is now %s, but %v.", target, err)
	}
	if err := os.RemoveAll(current); err != nil {
		result.PreviousDirectoryRemovalError = fmt.Sprintf(
			"The cached file set directory is now %s, but the previous directory %s could not be deleted: %v. "+
				"It holds no cached file set; delete it by hand if you no longer need it.",
			target, current, err)
	}
	return result, nil
}

// validateNewDirectory checks the requested path: absolute, not the current
// directory, and neither inside it nor around it.
func validateNewDirectory(current, requested string) (string, error) {
	trimmed := strings.TrimSpace(requested)
	invalid := func(reason string) error {
		return &ChangeDirectoryError{
			Code:    ChangeDirectoryInvalid,
			Message: reason,
			Context: map[string]string{"requested_cached_file_set_directory": requested, "cached_file_set_directory": current},
		}
	}
	if trimmed == "" {
		return "", invalid("No new cached file set directory was given. Enter the absolute path of the directory the inference node should keep its cached file sets in.")
	}
	if !filepath.IsAbs(trimmed) {
		return "", invalid(fmt.Sprintf("%q is not an absolute path. Enter the full path on the inference node, starting at the root directory (for example /mnt/models).", requested))
	}
	target := filepath.Clean(trimmed)
	if target == current {
		return "", invalid(fmt.Sprintf("%s is already this inference node's cached file set directory; nothing to change.", target))
	}
	if isWithin(target, current) {
		return "", invalid(fmt.Sprintf("%s is inside the current cached file set directory %s, which is deleted after the change. Choose a directory outside it.", target, current))
	}
	if isWithin(current, target) {
		return "", invalid(fmt.Sprintf("%s contains the current cached file set directory %s. Choose a directory that does not contain it.", target, current))
	}
	return target, nil
}

// isWithin reports whether path lies strictly below directory.
func isWithin(path, directory string) bool {
	relative, err := filepath.Rel(directory, path)
	if err != nil {
		return false
	}
	return relative != "." && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// refuseWhileHeld refuses while any download is not terminal, any model
// weight is tracked, or the current directory holds anything besides the
// node's own bookkeeping: the download records, the README, an empty
// content store.
func refuseWhileHeld(ctx context.Context, subject changeDirectorySubject, current string) error {
	inspectionFailed := func(what string, err error) error {
		return &ChangeDirectoryError{
			Code:    ChangeDirectoryInspectionFailed,
			Message: fmt.Sprintf("Could not check %s before changing the cached file set directory: %v", what, err),
			Context: map[string]string{"cached_file_set_directory": current},
		}
	}
	if subject.queue != nil {
		jobs, err := subject.queue.List(ctx, 1000)
		if err != nil {
			return inspectionFailed("this inference node's downloads", err)
		}
		var active []string
		for _, job := range jobs {
			if !isTerminalJobState(job.State) {
				active = append(active, fmt.Sprintf("%s (%s)", job.Source.Repository, job.State))
			}
		}
		if len(active) > 0 {
			return &ChangeDirectoryError{
				Code: ChangeDirectoryDownloadsActive,
				Message: fmt.Sprintf("This inference node is still downloading model weights: %s. "+
					"Wait for the downloads to finish or remove those models from this inference node, "+
					"then change the directory again.", nameSome(active)),
				Context: map[string]string{"cached_file_set_directory": current},
			}
		}
	}
	if subject.store != nil {
		records, err := subject.store.ListModelWeightDirectories(ctx)
		if err != nil {
			return inspectionFailed("the model weights this inference node holds", err)
		}
		if len(records) > 0 {
			names := make([]string, 0, len(records))
			for _, record := range records {
				names = append(names, record.Provider+"/"+record.ModelWeightsCacheKey)
			}
			return notEmpty(current, names)
		}
	}
	entries, err := os.ReadDir(current)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return inspectionFailed(current, err)
	}
	var held []string
	for _, entry := range entries {
		if isDownloadRecordFile(entry.Name()) || entry.Name() == readmeName || entry.Name() == writeProbeName {
			continue
		}
		// The content store holds model weights only while a model weight
		// directory names its files; an empty or unused store is the
		// node's own bookkeeping.
		if entry.Name() == blobDirectoryName && !holdsAnyFile(filepath.Join(current, blobDirectoryName)) {
			continue
		}
		held = append(held, entry.Name())
	}
	if len(held) > 0 {
		return notEmpty(current, held)
	}
	return nil
}

// holdsAnyFile reports whether a directory tree holds a file. A tree that
// cannot be read counts as holding one, so it is never discarded unseen.
func holdsAnyFile(directory string) bool {
	found := false
	err := filepath.WalkDir(directory, func(_ string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found || (err != nil && !errors.Is(err, os.ErrNotExist))
}

func notEmpty(current string, names []string) error {
	return &ChangeDirectoryError{
		Code: ChangeDirectoryNotEmpty,
		Message: fmt.Sprintf("The cached file set directory %s is not empty: it holds %s. "+
			"The directory can only be changed while this inference node holds no cached file set. "+
			"Remove the models from this inference node first, then change the directory again.",
			current, nameSome(names)),
		Context: map[string]string{"cached_file_set_directory": current},
	}
}

// isDownloadRecordFile reports whether a name is the node's own download
// records database or one of SQLite's companion files.
func isDownloadRecordFile(name string) bool {
	return name == QueueDatabaseName ||
		name == QueueDatabaseName+"-wal" ||
		name == QueueDatabaseName+"-shm" ||
		name == QueueDatabaseName+"-journal"
}

func nameSome(names []string) string {
	sort.Strings(names)
	if len(names) <= namedEntriesLimit {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:namedEntriesLimit], ", "), len(names)-namedEntriesLimit)
}

// prepareNewDirectory creates the new directory (created=true) or adopts an
// existing empty one, then proves the node can write there.
// prepareWithRoot has root prepare the directory first when the machine can
// (directory-preparation: a root-owned parent, the owner, the SELinux label
// rule), then proves the service account can write it. A machine without it
// leaves the change to the service account, and a directory the account cannot
// create is answered with the exact root commands that do what the program
// would have done.
func prepareWithRoot(ctx context.Context, subject changeDirectorySubject, target string) (bool, error) {
	if subject.rootPreparer != nil && subject.rootPreparer.Available() == "" {
		if err := subject.rootPreparer.Prepare(ctx, target); err != nil {
			return false, err
		}
		// Root created it, so the change did not: a failure after this
		// point leaves the empty directory, which is the account's, in place.
		_, err := prepareNewDirectory(target)
		return false, err
	}
	created, err := prepareNewDirectory(target)
	var refusal *ChangeDirectoryError
	if errors.As(err, &refusal) && refusal.Code == ChangeDirectoryNotWritable && errors.Is(refusal.cause, fs.ErrPermission) {
		refusal.Message = manualPreparationMessage(target, subject.serviceAccount, refusal.cause, directorySELinuxEnabled())
	}
	return created, err
}

// manualPreparationMessage is the answer on a machine without
// directory-preparation: the root commands that create the directory, give it
// to the service account and, where SELinux is enabled, label it, one per
// step, with the path and the account filled in.
func manualPreparationMessage(target, account string, cause error, selinux bool) string {
	quoted := shellQuote(target)
	steps := []string{"sudo mkdir -p " + quoted}
	accountName := "the inference node's account"
	if account != "" {
		accountName = "the inference node's account " + account
		steps = append(steps, "sudo chown "+account+":"+account+" "+quoted)
	}
	if selinux {
		steps = append(steps,
			"sudo semanage fcontext -a -t "+selinuxrules.ContainerLabelType+" "+shellQuote(selinuxrules.Spec(target)),
			"sudo restorecon "+quoted)
	}
	var fix strings.Builder
	for index, step := range steps {
		fmt.Fprintf(&fix, "\n  %d. On the inference node, run: %s", index+1, step)
	}
	if account == "" {
		fmt.Fprintf(&fix, "\n  %d. On the inference node, give %s to the account the inference node service runs as (sudo chown).", len(steps)+1, quoted)
		steps = append(steps, "")
	}
	fmt.Fprintf(&fix, "\n  %d. Change the directory again.", len(steps)+1)
	return fmt.Sprintf("Could not change the model weights directory to %s.\n"+
		"Cause: %s cannot create or write %s (%v), and this machine "+
		"has no directory preparation program to do it as root (it comes with the inference node's next software update).\n"+
		"Fix:%s", target, accountName, target, cause, fix.String())
}

// shellQuote quotes one argument for a POSIX shell: in single quotes, with a
// single quote inside written as '\”. A path with a space or a shell
// character is one argument when the operator pastes the command.
func shellQuote(argument string) string {
	return "'" + strings.ReplaceAll(argument, "'", `'\''`) + "'"
}

// directorySELinuxEnabled reports whether this machine runs SELinux: the
// root directory carries a security context.
var directorySELinuxEnabled = func() bool {
	return directorypreparation.MachineSELinux{AreaRoot: "/"}.Enabled()
}

func prepareNewDirectory(target string) (bool, error) {
	notWritable := func(what string, err error) *ChangeDirectoryError {
		return &ChangeDirectoryError{
			Code: ChangeDirectoryNotWritable,
			Message: fmt.Sprintf("Could not change the model weights directory to %s.\n"+
				"Cause: the inference node cannot %s %s: %v.\n"+
				"Fix:\n  1. Give the inference node's account ownership of %s on the inference node, or choose a path that does not exist yet.\n"+
				"  2. Change the directory again.",
				target, what, target, err, target),
			Context: map[string]string{"requested_cached_file_set_directory": target},
			cause:   err,
		}
	}
	created := false
	info, err := os.Stat(target)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if mkdirErr := os.MkdirAll(target, cachedFileSetDirectoryMode); mkdirErr != nil {
			return false, notWritable("create", mkdirErr)
		}
		created = true
	case err != nil:
		return false, notWritable("inspect", err)
	case !info.IsDir():
		return false, &ChangeDirectoryError{
			Code:    ChangeDirectoryInvalid,
			Message: fmt.Sprintf("%s exists and is not a directory. Choose a directory path.", target),
			Context: map[string]string{"requested_cached_file_set_directory": target},
		}
	default:
		entries, readErr := os.ReadDir(target)
		if readErr != nil {
			return false, notWritable("read", readErr)
		}
		if len(entries) > 0 {
			names := make([]string, 0, len(entries))
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			return false, &ChangeDirectoryError{
				Code: ChangeDirectoryTargetNotEmpty,
				Message: fmt.Sprintf("The directory %s already exists and is not empty: it holds %s. "+
					"Choose an empty or new directory.", target, nameSome(names)),
				Context: map[string]string{"requested_cached_file_set_directory": target},
			}
		}
	}
	probe := filepath.Join(target, writeProbeName)
	if writeErr := os.WriteFile(probe, []byte("probe\n"), 0o600); writeErr != nil {
		return false, undoCreated(created, target, notWritable("write to", writeErr))
	}
	if removeErr := os.Remove(probe); removeErr != nil {
		return false, undoCreated(created, target, notWritable("remove a file in", removeErr))
	}
	return created, nil
}

// undoCreated removes a directory this change created before failing, and
// adds the reason to the failure when that removal fails too.
func undoCreated(created bool, target string, failure *ChangeDirectoryError) error {
	if !created {
		return failure
	}
	if err := os.Remove(target); err != nil {
		failure.Message += fmt.Sprintf(" The directory %s this attempt created could not be removed again: %v.", target, err)
	}
	return failure
}
