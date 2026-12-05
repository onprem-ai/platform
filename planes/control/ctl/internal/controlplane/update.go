package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/errorreports"
)

// The phases the control plane reads from the update's status file: in flight,
// then one terminal phase. Queued is the first: the update was accepted on the
// machine and waits for another command on this control plane to finish.
const (
	PhaseQueued      = "queued"
	PhaseDownloading = "downloading"
	PhaseMigrating   = "migrating"
	PhaseSwitching   = "switching"
	PhaseVerifying   = "verifying"
	PhaseHealthy     = "healthy"
	PhaseFailed      = "failed"
	PhaseRolledBack  = "rolled-back"
)

// The cause classifies a terminal failure: expected when a retry or a wait
// fixes it, unexpected when nothing the operator does can; the control plane
// writes an error report for the unexpected ones.
const (
	CauseExpected   = "expected"
	CauseUnexpected = "unexpected"
)

// UpdateHealthTimeout is how long the new release may take to report healthy
// before it is rolled back: the images are already pulled.
const UpdateHealthTimeout = 5 * time.Minute

// The longest the images of a release may take to download. Part 4 of the update
// run replaces this total limit with a stall limit per image.
const UpdateImagePullTimeout = 60 * time.Minute

// The longest the database save may take. The migrations' limit starts after
// it, so a save that takes its whole time leaves them theirs. Both run while
// the installed release still serves, so ending them does not stop it. A
// database that needs longer to save raises it.
const UpdateDatabaseSaveTimeout = 30 * time.Minute

// The longest the migrations of this release may take, counted from the end of
// the save. A release with a longer migration raises it.
const UpdateMigrationTimeout = 30 * time.Minute

var imageDigestPattern = regexp.MustCompile(`sha256:[0-9a-f]{64}`)

// UpdateStatus is the status file the control plane reads through the
// update-sidecar.
type UpdateStatus struct {
	UpdateRequestID string `json:"update_request_id"`
	TargetRelease   string `json:"target_release"`
	PreviousRelease string `json:"previous_release"`
	Phase           string `json:"phase"`
	Cause           string `json:"cause"`
	Message         string `json:"message"`
	UpdatedAt       string `json:"updated_at"`
	// ComposeSHA256 is the digest of the release's compose file, recorded
	// from the switch on: a compose.yaml with this digest is the new release,
	// which RecoverInterruptedUpdate takes back when the update stopped.
	ComposeSHA256 string `json:"compose_sha256,omitempty"`
	// DatabaseDump is the dump of the database taken before the migrations
	// (Layout.DatabaseDumpFile), recorded before the migrations start: from
	// then on the database may be migrated, and RecoverInterruptedUpdate puts
	// this dump back when the update stopped without its outcome.
	DatabaseDump string `json:"database_dump,omitempty"`
	// Detail is the complete text of an unexpected failure, which the message
	// crops: the control plane's error report keeps it for support
	// (Failure.Detail). Empty when the message holds everything.
	Detail string `json:"detail,omitempty"`
}

// InFlightPhases are the phases of an update that has not ended.
var InFlightPhases = []string{PhaseQueued, PhaseDownloading, PhaseMigrating, PhaseSwitching, PhaseVerifying}

// UpdateRequest is one update: the release, its record's digest, and the
// control plane's record of the request (or one this program made, for an
// update run on the machine).
type UpdateRequest struct {
	Release         string
	ManifestSHA256  string
	UpdateRequestID string
}

// Updater replaces the running control plane with one release, from outside the
// compose stack it replaces: the update job runs it in its own container, and a
// person on the machine runs it as onprem-ai-ctl update.
type Updater struct {
	Installer
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Log receives every line, as the update's log does.
	Log io.Writer

	request  UpdateRequest
	previous string
	work     string
	// databaseDump is the dump taken before the migrations; empty before them.
	databaseDump string
	// detail is the complete text of the failure the update ends with, written
	// into the status beside the message (UpdateStatus.Detail).
	detail        string
	logFile       *os.File
	composeSHA256 string
	// dataMove is what this update moved out of the install directory into
	// the data folder; dataMovedBack says it was moved back.
	dataMove      DataMove
	dataMovedBack bool
	// generatedBefore is every generated file as the update found it
	// (savedGeneratedFiles), which going back puts back unchanged.
	generatedBefore  savedGeneratedFiles
	generatedPutBack bool
	// Refusal, when set, is why this machine cannot take the update: the
	// update writes it as its outcome, in the status the control plane
	// reads, and changes nothing.
	Refusal string
}

// UpdateFailure is the terminal phase and cause an update stopped in.
type UpdateFailure struct {
	Phase   string
	Cause   string
	Message string
}

func (f *UpdateFailure) Error() string { return f.Message }

// Update carries out the update. Every step records its phase in the status
// file; a failure before the switch changes nothing, and one after it goes back
// to the previous release.
func (u *Updater) Update(ctx context.Context, request UpdateRequest) (err error) {
	u.request = request
	if err := ValidateRelease(request.Release, request.ManifestSHA256); err != nil {
		return err
	}
	if !u.Machine.Exists(u.Layout.ComposeFile()) {
		return Expected("not-installed", fmt.Sprintf(
			"No control plane is installed in %s, so there is nothing to update. Install one with onprem-ai-ctl install.", u.Layout.Directory))
	}
	// A release that keeps its data in the data folder takes the machine's
	// data out of the install directory first: everything below reads it
	// there. An update that does not finish with that release running moves
	// it back, so the release before finds it where it keeps it.
	if u.Refusal == "" {
		saved, saveErr := u.Machine.saveGeneratedFiles(u.Layout)
		if saveErr != nil {
			return Unexpected("generated-files-not-saved", fmt.Sprintf(
				"Could not read the generated files in %s before the update (%v). Nothing was changed. Report this message.", u.Layout.DataDirectory(), saveErr))
		}
		u.generatedBefore = saved
		moved, move, moveErr := u.moveDataFor(ctx, request.Release, "onprem-ai-ctl update")
		if moveErr != nil {
			return errors.Join(moveErr, u.putBackGeneratedFiles())
		}
		u.Installer, u.dataMove = moved, move
		// The lock of the release before stays held until this update ends,
		// whatever its outcome: the last thing it does.
		defer func() { u.releaseInstallFolderLock(u.dataMove, false) }()
		defer func() {
			if err != nil {
				if !u.dataMovedBack {
					err = errors.Join(err, u.moveDataBack(context.WithoutCancel(ctx), false))
				}
				err = errors.Join(err, u.putBackGeneratedFiles())
			}
		}()
	}
	u.work = filepath.Join(u.Layout.UpdatesDirectory(), request.UpdateRequestID)
	if err := u.Machine.Directory(u.work, 0o755); err != nil {
		return err
	}
	logFile, err := os.OpenFile(u.Machine.path(filepath.Join(u.Layout.UpdatesDirectory(), request.UpdateRequestID+".log")), //nolint:gosec // the update's own log in the state directory
		os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("could not open the update's log: %w", err)
	}
	u.logFile = logFile
	defer func() { err = errors.Join(err, logFile.Close()) }()
	u.readInstalledRelease()
	u.log("Updating the control plane from %s to %s (request %s).", u.previousOr("an unrecorded release"), request.Release, request.UpdateRequestID)
	if u.Refusal != "" {
		return u.stop(PhaseFailed, CauseExpected, u.Refusal)
	}
	// An earlier update that stopped without its outcome is closed first,
	// and taken back when it had switched: its status is about to be
	// replaced by this request's, and this update must start from the
	// release that ran before it, never from one half switched, with the
	// database as that release left it. Nothing is done while another
	// update's process runs (RecoverInterruptedUpdate). The lock is taken
	// first only then: otherwise this request's status names it before the
	// wait, so the control plane sees the update it asked for at once.
	var lock *Lock
	defer func() { lock.Release() }()
	recovered, err := u.recoverInterruptedUpdate(ctx, &lock)
	if err != nil {
		return err
	}
	if recovered.WentBack {
		u.readInstalledRelease()
	}
	alive, err := u.Machine.holdUpdateAlive(u.Layout)
	if err != nil {
		return u.stop(PhaseFailed, CauseUnexpected, err.Error())
	}
	defer alive.release()
	if recovered.DatabasePutBack {
		u.status(PhaseQueued, "", fmt.Sprintf("An earlier update did not finish; %s is started again on the database as it was before that update. The update to %s starts then.",
			u.previousOr("the installed release"), request.Release))
		if err := u.Stack.StartAndWaitHealthy(ctx, installed, nil, HealthTimeout, u.logWriter()); err != nil {
			u.keepStartDiagnostics("failed-start-after-the-database-was-put-back", u.previousOr("the installed release"), err)
			return u.stop(PhaseFailed, CauseUnexpected, fmt.Sprintf(
				"An earlier update of this control plane did not finish; its database was put back to how it was before it, but %s did not become healthy afterwards (%s). The update to %s did not start. Run sudo onprem-ai-ctl doctor on the machine, then sudo onprem-ai-ctl start, then start the update again.",
				u.previousOr("the installed release"), errorreportsCrop(err.Error(), 400), request.Release))
		}
	} else if lock == nil {
		u.status(PhaseQueued, "", fmt.Sprintf("The update to %s waits for another command on this control plane to finish.", request.Release))
	} else {
		u.status(PhaseQueued, "", fmt.Sprintf("The update to %s starts.", request.Release))
	}
	if lock == nil {
		if lock, err = u.lock(ctx, "onprem-ai-ctl update"); err != nil {
			return u.stop(PhaseFailed, CauseExpected, err.Error())
		}
	}
	if err := u.Machine.PrepareInstalledReleaseDirectory(u.Layout); err != nil {
		return u.stop(PhaseFailed, CauseUnexpected, fmt.Sprintf("The update did not start: %v. Nothing was changed. Report this message.", err))
	}
	u.removeFinishedJobs(ctx)
	return u.carryOut(ctx)
}

// recoverInterruptedUpdate closes an earlier update that stopped without its
// outcome (RecoverInterruptedUpdate), under the lock, which it leaves held in
// *lock for the rest of the update. It takes the lock only when the status
// file says an update is in flight. A failure is this update's: its status
// says why and that it did not start. When the lock could not be taken, the
// earlier update's status is left as it is (it names the save its database
// may need) and the reason is only logged and answered.
func (u *Updater) recoverInterruptedUpdate(ctx context.Context, lock **Lock) (RecoveredUpdate, error) {
	if !u.updateInFlight() {
		return RecoveredUpdate{}, nil
	}
	held, err := u.lock(ctx, "onprem-ai-ctl update")
	if err != nil {
		u.log("%v", err)
		return RecoveredUpdate{}, err
	}
	*lock = held
	recovered, err := RecoverInterruptedUpdate(ctx, u.Machine, u.Layout, u.Stack, u.now())
	var failure *Failure
	switch {
	case errors.As(err, &failure):
		return recovered, u.stop(PhaseFailed, CauseUnexpected, failure.Message)
	case err != nil:
		return recovered, u.stop(PhaseFailed, CauseUnexpected, fmt.Sprintf("An earlier update of this control plane stopped without finishing, and closing it failed (%v). Nothing was changed. Run sudo onprem-ai-ctl doctor on the machine, then start the update again.", err))
	}
	if recovered.Closed {
		u.log("%s", recovered.Message)
	}
	return recovered, nil
}

// readInstalledRelease takes the release the update starts from, and the
// machine's program target, from the installed release's record.
func (u *Updater) readInstalledRelease() {
	record, err := u.Machine.ReadFile(u.Layout.ReleaseFile())
	if err != nil {
		return
	}
	var installed ReleaseRecord
	if json.Unmarshal(record, &installed) == nil {
		u.previous = installed.Release
		if installed.ProgramTarget != "" {
			u.Target = installed.ProgramTarget
		}
	}
}

// updateInFlight reports whether the status file names an update that has
// not ended; an unreadable one counts, so RecoverInterruptedUpdate names why.
func (u *Updater) updateInFlight() bool {
	content, err := u.Machine.ReadFile(u.Layout.UpdateStatusFile())
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	var status UpdateStatus
	if err != nil || json.Unmarshal(content, &status) != nil {
		return true
	}
	return slices.Contains(InFlightPhases, status.Phase)
}

func (u *Updater) carryOut(ctx context.Context) error {
	// The config file is the only place of the administrator's settings. A
	// machine that still has settings in effect from a file of an earlier
	// release would lose them, so the update stops here, before it reads or
	// writes anything, and names them.
	if err := u.Machine.RefuseSettingsOutsideTheConfigFile(u.Layout, u.request.Release); err != nil {
		return u.stopBefore(err)
	}
	u.status(PhaseDownloading, "", fmt.Sprintf("Reading the release manifest of %s.", u.request.Release))
	release, err := u.Distribution.FetchRelease(ctx, u.request.Release, u.request.ManifestSHA256)
	if err != nil {
		return u.stopBefore(err)
	}
	if err := u.Machine.WriteFile(filepath.Join(u.work, "manifest.json"), release.ManifestBytes, 0o644); err != nil {
		return u.stopBefore(err)
	}
	composeFile, err := u.Distribution.ComposeFile(ctx, release)
	if err != nil {
		return u.stopBefore(err)
	}
	program, err := u.Distribution.Program(ctx, release, u.target())
	if err != nil {
		return u.stopBefore(err)
	}
	// A machine installed before 5.7.0 gets its generated files from the
	// files of that release, which stay for going back to it.
	if adopted, err := u.Machine.AdoptLegacyFiles(u.Layout); err != nil {
		return u.stopBefore(Unexpected("generated-files-not-written", fmt.Sprintf(
			"Could not write the generated config files in %s (%v). Nothing was changed. Report this message.", u.Layout.Directory, err)))
	} else {
		for _, path := range adopted {
			u.log("Created %s from the file of the release before.", path)
		}
	}
	// config.generated.env written whole for this machine, as every run
	// writes it (ComposeEnvironmentFor): the next release's compose file is
	// checked against it below.
	if changed, err := u.Machine.WriteComposeEnvironment(u.Layout, !u.InJob); err != nil {
		return u.stopBefore(Unexpected("environment-not-written", fmt.Sprintf(
			"Could not write %s (%v). Nothing was changed. Report this message.", u.Layout.EnvironmentFile(), err)))
	} else if changed {
		u.log("Wrote %s for this machine.", u.Layout.EnvironmentFile())
	}
	// The secrets a release added since this machine was installed: made the way
	// the install makes them; an existing value is never replaced.
	created, err := u.Machine.EnsureSecrets(u.Layout, false)
	if err != nil {
		return u.stopBefore(Unexpected("secrets-not-created", fmt.Sprintf(
			"Could not create the secrets %s needs in %s (%v). Nothing was changed. Report this message.", release.Name, u.Layout.SecretsDirectory(), err)))
	}
	for _, name := range created {
		u.log("Created %s in %s.", name, u.Layout.SecretsDirectory())
	}
	if written, err := u.Machine.EnsureOverrideNotice(u.Layout); err != nil {
		return u.stopBefore(Unexpected("override-notice-not-written", fmt.Sprintf(
			"Could not write %s (%v). Nothing was changed. Report this message.", u.Layout.OverrideFile(), err)))
	} else if written {
		u.log("Created %s, a notice that settings belong elsewhere.", u.Layout.OverrideFile())
	}
	if err := u.Machine.SyncLegacyFiles(u.Layout); err != nil {
		return u.stopBefore(Unexpected("generated-files-not-written", fmt.Sprintf(
			"Could not keep the settings of the release before in %s (%v). Nothing was changed. Report this message.", u.Layout.Directory, err)))
	}

	// The new file is checked against the machine's own settings before anything
	// changes: a release that needs a setting this machine lacks stops here.
	if err := u.Machine.WriteFile(u.Layout.NextComposeFile(), composeFile, 0o644); err != nil {
		return u.stopBefore(err)
	}
	next := u.nextRelease()
	if err := u.Stack.Validate(ctx, next); err != nil {
		return u.stopBefore(Unexpected("release-does-not-fit", fmt.Sprintf(
			"The control plane of %s does not fit this machine's settings (%v). Nothing was changed. Report this message.", release.Name, err)))
	}
	if err := u.syncRegistryCertificates(ctx, next); err != nil {
		return u.stopBefore(err)
	}
	u.status(PhaseDownloading, "", fmt.Sprintf("Downloading the images of %s; the control plane keeps serving.", release.Name))
	if err := u.pullImages(ctx, release, next); err != nil {
		return u.stopBefore(err)
	}
	if err := u.saveAndMigrateDatabase(ctx, release, next); err != nil {
		return u.stopBefore(err)
	}

	u.composeSHA256 = fmt.Sprintf("%x", sha256.Sum256(composeFile))
	u.status(PhaseSwitching, "", fmt.Sprintf("Switching the control plane to %s; the page reconnects in a moment.", release.Name))
	if err := u.switchRelease(composeFile, release); err != nil {
		return u.stopBefore(err)
	}

	u.status(PhaseVerifying, "", fmt.Sprintf("Waiting for %s to report healthy.", release.Name))
	upErr := u.Stack.StartAndWaitHealthy(ctx, installed, nil, UpdateHealthTimeout, u.logWriter())
	if upErr == nil {
		placed := true
		if err := u.placeProgram(program); err != nil {
			placed = false
			u.log("The control plane runs %s, but its command line was not replaced: %v. Run curl -fsSL https://get.onprem.ai/control-plane | sh -s -- --release %s on this machine to place it.", release.Name, err, release.Name)
		}
		message := fmt.Sprintf("The control plane runs %s", release.Name)
		if u.previous != "" {
			message += fmt.Sprintf(" (was %s)", u.previous)
		}
		u.status(PhaseHealthy, "", message+".")
		if removed, err := u.Machine.RemoveLegacyFiles(u.Layout); err != nil {
			u.log("The control plane runs %s, but the files it no longer reads in %s were not all removed: %v.", release.Name, u.Layout.Directory, err)
		} else if len(removed) > 0 {
			u.log("Removed %s from %s: no release on this machine reads them any more.", strings.Join(removed, ", "), u.Layout.Directory)
		}
		u.openPublishedPorts(ctx)
		u.removeUnusedImages(ctx)
		// The keeper on the machine starts the new program at its next round,
		// before it does anything else: the lock of the release before goes.
		if placed {
			if left := u.releaseInstallFolderLock(u.dataMove, true); left != "" {
				u.log("%s was not removed: it holds files this update did not put there. No program of %s reads it.", left, release.Name)
			}
		}
		return nil
	}
	return u.rollBack(ctx, release, upErr)
}

// pullImages downloads the next release's images, for at most
// UpdateImagePullTimeout. The command runs with the limit's context, so
// reaching the limit ends it.
func (u *Updater) pullImages(ctx context.Context, release Release, next engine.Release) error {
	pullCtx, cancel := context.WithTimeout(ctx, UpdateImagePullTimeout)
	defer cancel()
	started := time.Now()
	err := u.Stack.PullImages(engine.EndAtDeadline(pullCtx), next, u.logWriter())
	switch {
	case err == nil:
		return nil
	case phaseLimitReached(ctx, pullCtx):
		return u.limitReached("image-download-limit-reached", release, UpdateImagePullTimeout,
			"downloading its container images", err,
			[]string{
				"A slow connection to the release server can also cause this.",
				fmt.Sprintf("%s keeps serving; the control plane was not switched.", u.previousOr("the running release")),
			},
			[]string{fmt.Sprintf("The image download took %s before the limit ended it.", time.Since(started).Round(time.Second))},
			nil)
	}
	// The same diagnosis as the install's (issue #348), classified from
	// the engine's own answer with the two proxy settings read only now,
	// after the failure; its message goes into the update's status, which
	// the Configuration page shows.
	return u.imagesNotDownloaded(ctx, release, err, "update")
}

// saveAndMigrateDatabase saves the database as the running release left it and
// runs the next release's migrations on it: the save for at most
// UpdateDatabaseSaveTimeout, then the migrations for at most
// UpdateMigrationTimeout, each on its own clock. Nothing is switched yet and
// the running release keeps serving.
func (u *Updater) saveAndMigrateDatabase(ctx context.Context, release Release, next engine.Release) error {
	// The database as the running release left it, before any migration: going
	// back after the migrations restores it, because the previous release refuses
	// a database a newer one migrated.
	u.status(PhaseMigrating, "", fmt.Sprintf("Saving the database before updating it for %s; the control plane keeps serving.", release.Name))
	saveCtx, cancelSave := context.WithTimeout(ctx, UpdateDatabaseSaveTimeout)
	saveStarted := time.Now()
	dump, err := u.dumpDatabase(engine.EndAtDeadline(saveCtx), u.request.UpdateRequestID)
	saveLimitReached := err != nil && phaseLimitReached(ctx, saveCtx)
	saveTook := time.Since(saveStarted)
	cancelSave()
	if err != nil {
		if saveLimitReached {
			return u.databaseSaveLimitReached(ctx, release, err, saveTook)
		}
		return Unexpected("database-not-saved", fmt.Sprintf(
			"The database could not be saved before the update to %s, so nothing was changed and %s keeps serving. Saving it said: %v",
			release.Name, u.previousOr("the running release"), err))
	}
	u.databaseDump = dump
	u.log("Saved the database to %s in %s; the newest %d saves are kept.", dump, time.Since(saveStarted).Round(time.Second), DatabaseDumpsKept)
	// The new release's init step, against the running database, before any of
	// its services start: migrations only add, so the running release keeps
	// working on the migrated database. The status names the dump before the
	// migrations begin, so an update that stops from here on without its
	// outcome has its database put back (RecoverInterruptedUpdate); without
	// that record the migrations do not run.
	if err := u.writeStatus(PhaseMigrating, "", fmt.Sprintf("Updating the database for %s; the control plane keeps serving.", release.Name)); err != nil {
		return Unexpected("update-status-not-written", fmt.Sprintf(
			"The update to %s could not record its progress in %s (%v), so the database was not updated, nothing was changed and %s keeps serving. Report this message.",
			release.Name, u.Layout.UpdateStatusFile(), err, u.previousOr("the running release")))
	}
	migrationCtx, cancelMigration := context.WithTimeout(ctx, UpdateMigrationTimeout)
	defer cancelMigration()
	migrationStarted := time.Now()
	output, err := u.Stack.RunOnce(engine.EndAtDeadline(migrationCtx), next, "init", nil, nil)
	// The init step's own lines name the schema revisions it applied and the
	// one it ended at, so the update's log says what changed in the database.
	for line := range strings.Lines(output) {
		u.log("%s", line)
	}
	if err != nil {
		if phaseLimitReached(ctx, migrationCtx) {
			return u.migrationLimitReached(ctx, release, err, saveTook, time.Since(migrationStarted))
		}
		return Unexpected("migration-failed", fmt.Sprintf(
			"The database update for %s failed, so the control plane was not switched and %s keeps serving. The database update said: %v",
			release.Name, u.previousOr("the running release"), err))
	}
	return nil
}

// UpdateLimitCleanupTimeout is how long the update job takes, after a limit
// ended a phase, to end what the phase left running (the container of the
// migrations, the database sessions): a context of its own, because the
// phase's has ended.
const UpdateLimitCleanupTimeout = 2 * time.Minute

// The operator message of a limit holds at most these many characters of an
// error text, so the whole message stays within its 1000 characters; the
// complete texts go into the status's detail (UpdateStatus.Detail), which the
// control plane's error report keeps, and the commands to end by hand what is
// left are in the update's log, whose path the message names.
const (
	limitSaidCrop     = 100
	limitNotEndedCrop = 140
	// updateDetailLimit is the longest text a status carries as detail: an
	// error's text with its context is cropped at 5000 characters when stored.
	updateDetailLimit = 5000
)

// updateLogFile is the update's own log, where the complete texts are.
func (u *Updater) updateLogFile() string {
	return filepath.Join(u.Layout.UpdatesDirectory(), u.request.UpdateRequestID+".log")
}

// byHandFix is the Fix step of a limit whose cleanup did not finish: the
// commands to end what is left are in the update's log after "End by hand:",
// where their full text fits, never in the message.
func (u *Updater) byHandFix() string {
	return fmt.Sprintf("End what is left: run the commands after \"End by hand:\" in %s", u.updateLogFile())
}

// sessionsGone says what the job checked about a phase's database sessions:
// that the ones it ended are gone, or that none was left.
func sessionsGone(what string, ended int) string {
	if ended > 0 {
		return "its database session is gone"
	}
	return fmt.Sprintf("no database session of the %s is left", what)
}

// databaseSaveLimitReached is the failure of the database save that passed
// UpdateDatabaseSaveTimeout. Ending the save's client does not end its session
// inside the database, which would keep its locks, so the session is ended and
// checked gone before the message says so.
func (u *Updater) databaseSaveLimitReached(ctx context.Context, release Release, err error, saveTook time.Duration) *Failure {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), UpdateLimitCleanupTimeout)
	defer cancel()
	serving := fmt.Sprintf("%s keeps serving; the control plane was not switched.", u.previousOr("the running release"))
	took := fmt.Sprintf("The database save took %s before the limit ended it.", saveTook.Round(time.Second))
	ended, sessionsErr := u.endDatabaseSessions(cleanupCtx, UpdateDatabaseSaveApplicationName)
	if sessionsErr != nil {
		byHand := u.Stack.ExecHint(databaseService, databaseSessionCommand(endSessionsStatement(UpdateDatabaseSaveApplicationName)))
		u.log("The database save's session could not be ended: %v", sessionsErr)
		u.log("End by hand: %s", byHand)
		return u.limitReached("database-save-limit-reached", release, UpdateDatabaseSaveTimeout, "saving the database", err,
			[]string{"Not ended, so the save may still run: " + crop(sessionsErr, limitNotEndedCrop), serving},
			[]string{took, "Not ended by the job: " + sessionsErr.Error(), "End by hand: " + byHand},
			[]string{u.byHandFix()})
	}
	u.log("The database save was ended: %s.", sessionsGone("save", ended))
	return u.limitReached("database-save-limit-reached", release, UpdateDatabaseSaveTimeout, "saving the database", err,
		[]string{"The save was ended: " + sessionsGone("save", ended) + ".", serving},
		[]string{took, "Ended by the job: the save's " + sessionsGone("save", ended) + "."},
		nil)
}

// migrationLimitReached is the failure of the database update that passed
// UpdateMigrationTimeout. Ending the phase's context ends only the engine's
// client program, not the container it started, and removing the container
// does not end a statement inside the database, which keeps running with its
// locks until it ends. So the job removes the container, then ends the
// migration's database sessions and checks them gone, and the message claims
// only what that checked. The migrations run as one transaction
// (migrations/env.py: no transaction per migration, one commit after the
// last), so the database is at its old schema, or at the new one when the
// commit had happened: starting the update again is safe either way. What
// could not be done is kept in full in the update's log with the commands to
// do it by hand; the message names the log.
func (u *Updater) migrationLimitReached(ctx context.Context, release Release, err error, saveTook, migrationTook time.Duration) *Failure {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), UpdateLimitCleanupTimeout)
	defer cancel()
	serving := u.previousOr("the running release")
	took := []string{
		fmt.Sprintf("The database save took %s.", saveTook.Round(time.Second)),
		fmt.Sprintf("The migrations took %s before the limit ended them.", migrationTook.Round(time.Second)),
	}
	removeErr := u.Stack.StopRunOnce(cleanupCtx, "init")
	ended, sessionsErr := u.endDatabaseSessions(cleanupCtx, UpdateMigrationApplicationName)
	if removeErr != nil || sessionsErr != nil {
		notEnded := errors.Join(removeErr, sessionsErr)
		detail := append(took, "Not ended by the job: "+notEnded.Error())
		u.log("The database update could not be ended completely: %v", notEnded)
		if removeErr != nil {
			byHand := u.Stack.RunOnceContainersHint("init")
			u.log("End by hand: %s", byHand)
			detail = append(detail, "End by hand: "+byHand)
		}
		if sessionsErr != nil {
			byHand := u.Stack.ExecHint(databaseService, databaseSessionCommand(endSessionsStatement(UpdateMigrationApplicationName)))
			u.log("End by hand: %s", byHand)
			detail = append(detail, "End by hand: "+byHand)
		}
		return u.limitReached("migration-limit-reached", release, UpdateMigrationTimeout, "updating the database", err,
			[]string{
				"Not ended, so the update may still run: " + crop(notEnded, limitNotEndedCrop),
				fmt.Sprintf("%s keeps serving; the control plane was not switched.", serving),
			},
			detail, []string{u.byHandFix()})
	}
	u.log("The database update was ended: its container is removed and %s.", sessionsGone("migration", ended))
	return u.limitReached("migration-limit-reached", release, UpdateMigrationTimeout, "updating the database", err,
		[]string{
			"The update was ended: its container is removed and " + sessionsGone("migration", ended) + ".",
			fmt.Sprintf("%s keeps serving. The database is at its old schema, or the new one if the update had finished.", serving),
		},
		append(took, "Ended by the job: the migration's container is removed and "+sessionsGone("migration", ended)+"."), nil)
}

// crop is an error's text as an operator message holds it: redacted, on one
// line, cropped.
func crop(err error, limit int) string {
	return errorreportsCrop(errorreports.RedactText(err.Error(), limit), limit)
}

// phaseLimitReached reports whether the phase's own limit ended it: the
// phase's context ran out while the update's context did not. A stop of the
// whole update (the parent's context) is not a limit.
func phaseLimitReached(parent, phase context.Context) bool {
	return parent.Err() == nil && errors.Is(phase.Err(), context.DeadlineExceeded)
}

// limitReached is the failure of a phase that passed its limit. It is an
// unexpected one: the limit is the update job's own, no operator action made
// the phase slow, so the update's status carries the unexpected cause and the
// control plane writes the error report (record_finished_update). The message
// says so, what state the stack is in, that starting the update again is safe,
// and sends the operator to the error report the control plane lists beside
// the failure (the job cannot know its id; it is written afterwards, the way
// every unexpected failure of this job is). state are the Cause lines about
// what the job ended or could not end, detail the complete facts for the
// report (with the ended step's complete text), extraFix the steps that come
// before the two every limit gives.
func (u *Updater) limitReached(code string, release Release, limit time.Duration, doing string, err error, state, detail, extraFix []string) *Failure {
	minutes := fmt.Sprintf("%d minutes", int(limit/time.Minute))
	cause := append([]string{fmt.Sprintf("The step reached its limit of %s. This is not an error of yours.", minutes)}, state...)
	fix := append(slices.Clone(extraFix),
		"Start the update again: this is safe.",
		"Send the error report of this update to support: its id is shown beside this failure.")
	facts := append([]string{
		fmt.Sprintf("Time limit reached (%s): %s took longer than %s.", code, doing, minutes),
		fmt.Sprintf("The limits of the update job: image download %d minutes; database save %d minutes; migrations %d minutes, counted from the end of the save.",
			int(UpdateImagePullTimeout/time.Minute), int(UpdateDatabaseSaveTimeout/time.Minute), int(UpdateMigrationTimeout/time.Minute)),
	}, detail...)
	facts = append(facts, "The ended step said (complete): "+err.Error())
	return UnexpectedLayout(code, OperatorMessage{
		What:  fmt.Sprintf("The update to %s stopped: %s took longer than %s.", release.Name, doing, minutes),
		Cause: append(cause, "The ended step said: "+crop(err, limitSaidCrop)),
		Fix:   fix,
	}, errorreports.RedactText(strings.Join(facts, "\n"), updateDetailLimit))
}

// rollBack puts the previous release back after the new one did not become
// healthy, with the database as it was before the update's migrations.
func (u *Updater) rollBack(ctx context.Context, release Release, reason error) error {
	if !u.Machine.Exists(u.Layout.PreviousComposeFile()) {
		u.keepStartDiagnostics("failed-start", release.Name, reason)
		return u.stop(PhaseFailed, CauseUnexpected, fmt.Sprintf(
			"%s did not become healthy, and there is no previous control plane on this machine to go back to. Start the update again, or reinstall with onprem-ai-ctl install. It said: %v",
			release.Name, reason))
	}
	u.log("%s did not become healthy; going back to %s.", release.Name, u.previousOr("the previous release"))
	u.keepStartDiagnostics("failed-start", release.Name, reason)
	failed, _ := u.Machine.ReadFile(u.Layout.ComposeFile())
	_ = u.Machine.WriteFile(filepath.Join(u.work, "compose.failed.yaml"), failed, 0o644)
	// The previous release refuses a database a newer one migrated: the
	// database goes back to the save taken before the migrations, before the
	// previous release starts. The new release's services are stopped first,
	// with its compose file still in place (it names them all), so none of
	// them uses the database while it is replaced.
	if u.databaseDump != "" {
		if err := u.Stack.StopStack(ctx); err != nil {
			return u.databaseNotPutBack(release, fmt.Errorf("the services of %s could not be stopped first: %w", release.Name, err), reason)
		}
	}
	// The release before keeps its data in the install directory: it goes
	// back there, with the new release's services stopped, which use it.
	if err := u.moveDataBack(ctx, true); err != nil {
		return u.stop(PhaseFailed, CauseUnexpected, fmt.Sprintf(
			"%s did not become healthy, and its data could not be moved back to %s for %s (%v). Run onprem-ai-ctl install on this machine; your data is kept. %s said: %v",
			release.Name, u.Layout.Directory, u.previousOr("the previous release"), err, release.Name, reason))
	}
	// The release before runs with its own generated files, as it wrote them:
	// a newer release's file may lack a line it reads.
	if err := u.putBackGeneratedFiles(); err != nil {
		return u.stop(PhaseFailed, CauseUnexpected, fmt.Sprintf(
			"%s did not become healthy, and the generated files of %s could not be put back (%v). Run onprem-ai-ctl install on this machine; your data is kept. %s said: %v",
			release.Name, u.previousOr("the previous release"), err, release.Name, reason))
	}
	if err := u.Machine.ReturnToPreviousRelease(u.Layout); err != nil {
		return u.stop(PhaseFailed, CauseUnexpected, fmt.Sprintf(
			"%s did not become healthy, and putting the previous control plane back failed (%v). Run onprem-ai-ctl install on this machine; your data is kept. %s said: %v",
			release.Name, err, release.Name, reason))
	}
	if u.databaseDump != "" {
		if err := putBackDatabase(ctx, u.Machine, u.Stack, u.databaseDump); err != nil {
			return u.databaseNotPutBack(release, err, reason)
		}
		u.log("Put the database back to how it was before the update (%s).", u.databaseDump)
	}
	if err := u.Stack.StartAndWaitHealthy(ctx, installed, nil, UpdateHealthTimeout, u.logWriter()); err != nil {
		u.keepStartDiagnostics("failed-start-of-the-previous-release", u.previousOr("the previous release"), err)
		return u.stop(PhaseFailed, CauseUnexpected, fmt.Sprintf(
			"%s did not become healthy, and going back to %s did not become healthy either. Run onprem-ai-ctl install on this machine to reinstall the control plane; your data is kept. The update said: %v. Going back said: %v",
			release.Name, u.previousOr("the previous release"), reason, err))
	}
	return u.stop(PhaseRolledBack, CauseUnexpected, fmt.Sprintf(
		"%s did not become healthy, so the control plane went back to %s, which is serving again with the database as it was before the update. %s said: %v",
		release.Name, u.previousOr("the previous release"), release.Name, reason))
}

// keepStartDiagnostics keeps what every service said when a start of this
// update did not become healthy, in the update's own directory beside its
// other files, before going back stops and replaces the containers and takes
// their logs with them. The update's log names the directory.
func (u *Updater) keepStartDiagnostics(name, release string, startErr error) {
	diagnostics := startDiagnostics(startErr)
	if len(diagnostics) == 0 {
		u.log("The services' logs of %s were not read: the engine did not say which service is not healthy (%v).", release, startErr)
		return
	}
	directory := filepath.Join(u.work, name)
	if err := u.Machine.Directory(directory, 0o700); err != nil {
		u.log("The services' logs of %s could not be kept in %s: %v", release, directory, err)
		return
	}
	kept := 0
	for _, file := range diagnostics {
		text := errorreports.CropStart(errorreports.RedactText(file.Text, math.MaxInt), errorreports.FileLimit)
		if err := u.Machine.WriteFile(filepath.Join(directory, file.Name), []byte(text), 0o600); err != nil {
			u.log("%s of %s could not be kept in %s: %v", file.Name, release, directory, err)
			continue
		}
		kept++
	}
	u.log("Kept what each service of %s said when it did not become healthy: %d files in %s (services.txt lists the services; service-<name>.log is one service's log).",
		release, kept, directory)
	u.removeOlderStartDiagnostics()
}

// KeptFailedStarts is how many failed-start folders the updates keep, the
// newest ones, so that failing updates do not fill the disk.
const KeptFailedStarts = 5

// removeOlderStartDiagnostics removes every failed-start folder of the
// updates but the newest KeptFailedStarts, and logs each one it removes.
func (u *Updater) removeOlderStartDiagnostics() {
	pattern := filepath.Join(u.Machine.Path(u.Layout.UpdatesDirectory()), "*", "failed-start*")
	folders, err := filepath.Glob(pattern)
	if err != nil {
		u.log("The older failed-start folders could not be found in %s: %v", u.Layout.UpdatesDirectory(), err)
		return
	}
	type folder struct {
		path     string
		modified time.Time
	}
	var found []folder
	for _, path := range folders {
		information, err := os.Stat(path)
		if err != nil {
			u.log("The failed-start folder %s could not be read: %v", path, err)
			continue
		}
		if information.IsDir() {
			found = append(found, folder{path: path, modified: information.ModTime()})
		}
	}
	slices.SortFunc(found, func(a, b folder) int { return b.modified.Compare(a.modified) })
	for _, old := range found[min(len(found), KeptFailedStarts):] {
		if err := os.RemoveAll(old.path); err != nil {
			u.log("The older failed-start folder %s could not be removed: %v", old.path, err)
			continue
		}
		u.log("Removed the older failed-start folder %s: the updates keep the newest %d.", old.path, KeptFailedStarts)
	}
}

// databaseNotPutBack stops a rollback whose database could not be put back:
// the previous release is not started on a database it refuses.
func (u *Updater) databaseNotPutBack(release Release, err, reason error) error {
	return u.stop(PhaseFailed, CauseUnexpected, fmt.Sprintf(
		"%s did not become healthy, and the database could not be put back to how it was before the update (%v). The save is %s; restore it as the guide Backing up and restoring says, then run sudo onprem-ai-ctl start. %s said: %v",
		release.Name, errorreportsCrop(err.Error(), 300), u.Machine.displayPath(u.databaseDump), release.Name, errorreportsCrop(reason.Error(), 300)))
}

// switchRelease makes the release the installed one: its compose file and
// its record in one step (Machine.SwitchRelease).
func (u *Updater) switchRelease(composeFile []byte, release Release) error {
	return u.Machine.SwitchRelease(u.Layout, composeFile, ReleaseRecord{
		Release: release.Name, ManifestSHA256: release.ManifestSHA256, ProgramTarget: u.target(),
		OnDemandImages: release.Manifest.OnDemandImages(),
	})
}

// stopBefore stops an update before the switch: nothing was changed.
func (u *Updater) stopBefore(err error) error {
	_ = os.Remove(u.Machine.path(u.Layout.NextComposeFile()))
	cause := CauseUnexpected
	var failure *Failure
	if errors.As(err, &failure) {
		if failure.IsExpected {
			cause = CauseExpected
		}
		u.detail = failure.Detail
	}
	return u.stop(PhaseFailed, cause, err.Error())
}

func (u *Updater) stop(phase, cause, message string) error {
	u.status(phase, cause, message)
	return &UpdateFailure{Phase: phase, Cause: cause, Message: message}
}

// status writes the update's status and logs it; a status that could not be
// written is said in the log.
func (u *Updater) status(phase, cause, message string) {
	if err := u.writeStatus(phase, cause, message); err != nil {
		u.log("Could not write the update's status: %v", err)
	}
}

// writeStatus writes the update's status, logs it, and answers whether the
// file was written: a step that must not run unrecorded checks it.
func (u *Updater) writeStatus(phase, cause, message string) error {
	status := UpdateStatus{
		UpdateRequestID: u.request.UpdateRequestID, TargetRelease: u.request.Release, PreviousRelease: u.previous,
		Phase: phase, Cause: cause, Message: message, UpdatedAt: u.now().UTC().Format(time.RFC3339),
		ComposeSHA256: u.composeSHA256, DatabaseDump: u.databaseDump, Detail: u.detail,
	}
	content, err := json.MarshalIndent(status, "", "  ")
	if err == nil {
		err = u.Machine.WriteFile(u.Layout.UpdateStatusFile(), append(content, '\n'), 0o644)
	}
	u.log("[%s] %s", phase, message)
	return err
}

func (u *Updater) log(format string, arguments ...any) {
	line := strings.TrimRight(fmt.Sprintf(format, arguments...), "\n")
	if line == "" {
		return
	}
	stamped := u.now().UTC().Format(time.RFC3339) + " " + line + "\n"
	if u.logFile != nil {
		_, _ = io.WriteString(u.logFile, stamped)
	}
	if u.Log != nil {
		_, _ = io.WriteString(u.Log, stamped)
	}
}

func (u *Updater) now() time.Time {
	if u.Now != nil {
		return u.Now()
	}
	return time.Now()
}

func (u *Updater) previousOr(fallback string) string {
	if u.previous != "" {
		return u.previous
	}
	return fallback
}

// logWriter writes the engine's progress into the update's log, one stamped
// line at a time.
func (u *Updater) logWriter() io.Writer {
	return writerFunc(func(text []byte) (int, error) {
		for line := range strings.Lines(string(text)) {
			u.log("%s", line)
		}
		return len(text), nil
	})
}

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(text []byte) (int, error) { return w(text) }

// syncRegistryCertificates writes the machine's certificate authorities into
// the engine's certs.d before the release's images are pulled, as the
// install does. The update job's container mounts only the install
// directory: the folder and the engine's certs.d are not on its file system,
// so it writes nothing, and the files stay as the last run on the machine
// wrote them (a registry that only this release pulls from gets its file at
// the next sudo onprem-ai-ctl start, or now with sudo onprem-ai-ctl update).
func (u *Updater) syncRegistryCertificates(ctx context.Context, next engine.Release) error {
	if u.InJob {
		u.log("The certificate authorities for image downloads in the container engine's certs.d stay as the last run on the machine wrote them: the update job cannot reach them.")
		return nil
	}
	// The folder the next release mounts exists before it starts, as after
	// an install: a machine installed before the folder moved has none yet.
	installer := u.Installer
	installer.Say = u.log
	if err := installer.ensureTrustedCertificateAuthoritiesDirectory(); err != nil {
		return err
	}
	return u.registryCertificates("update", u.log).Sync(ctx, next)
}

// removeFinishedJobs removes the update jobs of earlier updates, which exited;
// their logs are in the state directory.
func (u *Updater) removeFinishedJobs(ctx context.Context) {
	if err := u.Stack.RemoveFinishedUpdateJobs(ctx); err != nil {
		u.log("Could not remove every finished update job (%v); they stay until the next update.", err)
	}
}

// removeUnusedImages removes the control plane's images neither the running
// release nor the previous one names, so updates do not fill the disk; the
// previous release's stay for a rollback. A failure here changes nothing about
// the update, which already succeeded.
func (u *Updater) removeUnusedImages(ctx context.Context) {
	var named []string
	for _, path := range []string{u.Layout.ComposeFile(), u.Layout.PreviousComposeFile(), filepath.Join(u.work, "manifest.json")} {
		if content, err := u.Machine.ReadFile(path); err == nil {
			named = append(named, imageDigestPattern.FindAllString(string(content), -1)...)
		}
	}
	if len(named) == 0 {
		u.log("Kept every image: the compose files name no image digest to keep.")
		return
	}
	images, err := u.Stack.ControlPlaneImages(ctx)
	if err != nil {
		u.log("Could not list the images (%v); they stay until the next update.", err)
		return
	}
	removed := 0
	for _, image := range images {
		_, imageDigest, _ := strings.Cut(image, "@")
		if slices.Contains(named, imageDigest) {
			continue
		}
		if err := u.Stack.RemoveImage(ctx, image); err != nil {
			u.log("Could not remove the unused image %s (%v); it stays until the next update.", image, err)
			continue
		}
		removed++
	}
	u.log("Removed %d image(s) of earlier releases that no release on this machine uses.", removed)
}

// openPublishedPorts opens the control plane's ports in firewalld on a Podman
// machine, as the install does, for a machine installed before the install
// opened them. The update itself has succeeded by then: a port that could not
// be opened is said in the log with its fix, never a failed update.
func (u *Updater) openPublishedPorts(ctx context.Context) {
	environment, err := u.Machine.ReadEnvironment(u.Layout.EnvironmentFile())
	if err != nil {
		u.log("The control plane's ports were not checked in firewalld: %v", err)
		return
	}
	ports := []int{DefaultInferencePort, DefaultControlPlanePort}
	if port, err := strconv.Atoi(environment["INFERENCE_PORT"]); err == nil {
		ports[0] = port
	}
	if port, err := strconv.Atoi(environment["CONTROL_PLANE_PORT"]); err == nil {
		ports[1] = port
	}
	say := u.Say
	u.Say = func(format string, arguments ...any) {
		u.log(format, arguments...)
		if say != nil {
			say(format, arguments...)
		}
	}
	defer func() { u.Say = say }()
	if err := u.OpenPublishedPorts(ctx, u.Firewall, ports); err != nil {
		u.log("%v", err)
	}
}

// putBackGeneratedFiles writes the generated files back as the update found
// them, once, into the folder they were saved from. Data this update moved and
// could not move back stays where the new release keeps it: its files are
// left there, never replaced with the release before's.
func (u *Updater) putBackGeneratedFiles() error {
	if u.generatedBefore == nil || u.generatedPutBack {
		return nil
	}
	if len(u.dataMove.Moved) > 0 && !u.dataMovedBack {
		return nil
	}
	if err := u.Machine.putBackGeneratedFiles(u.Layout, u.generatedBefore); err != nil {
		return err
	}
	u.generatedPutBack = true
	u.log("Put the generated files back as %s had them.", u.previousOr("the release before"))
	return nil
}

// moveDataBack moves what this update moved into the data folder back into
// the install directory, for the release before, which keeps it there; from
// then on the update works with that release's layout and stack. stopFirst
// stops the new release's services, which use the data folder. Nothing is
// done when nothing was moved.
func (u *Updater) moveDataBack(ctx context.Context, stopFirst bool) error {
	if len(u.dataMove.Moved) == 0 || u.dataMovedBack {
		return nil
	}
	if stopFirst {
		if err := u.Stack.StopStack(ctx); err != nil {
			return fmt.Errorf("the services of the new release could not be stopped first: %w", err)
		}
	}
	if err := u.Machine.MoveDataBack(u.Layout, u.dataMove); err != nil {
		return err
	}
	data := u.Layout.DataDirectory()
	back := u.Layout.theReleaseBefore()
	rebase := func(path string) string {
		if relative, err := filepath.Rel(data, path); err == nil && path != "" && !strings.HasPrefix(relative, "..") {
			return filepath.Join(back.DataDirectory(), relative)
		}
		return path
	}
	u.work, u.databaseDump = rebase(u.work), rebase(u.databaseDump)
	// The containers the new release started name the data folder: the
	// release before's starts recreate them all.
	u.Stack = u.installFolderStack().Recreating()
	u.Layout = back
	u.dataMovedBack = true
	if err := u.putBackGeneratedFiles(); err != nil {
		return fmt.Errorf("the data was moved back, but the generated files of the release before could not be put back: %w", err)
	}
	u.log("Moved %s back from %s to %s for %s.", strings.Join(u.dataMove.Moved, ", "), data, u.Layout.Directory, u.previousOr("the release before"))
	return nil
}
