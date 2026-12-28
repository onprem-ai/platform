package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// The request file's two field names, the whole of what the inference node asks
// the root updater (docs/architecture/inference-node-root-program-updates.md):
// this package writes them and internal/rootprograms reads them, so both sides
// name them through these constants and the contract has one definition.
const (
	RootProgramsRequestFieldRequestID = "request_id"
	RootProgramsRequestFieldRelease   = "release"
)

// The three answers a request can get: installed for a release whose programs
// that run as root are now in place, refused for a request root would not act
// on, and failed for one root acted on and could not finish. Each is an answer
// written to the result file; a run that wrote none of them is the only case the
// waiting update has to time out on.
const (
	RootProgramsOutcomeInstalled = "installed"
	RootProgramsOutcomeRefused   = "refused"
	RootProgramsOutcomeFailed    = "failed"
)

// RootProgramsResult is the answer the root updater leaves for the inference
// node's updater to read: which request it answers, which release it was about,
// how it ended, the complete reason, and when it finished. The node reports these
// fields as one phase of its software update, so Message is operator wording end
// to end. The two fields that echo the request carry omitzero: a refusal that
// could not read them leaves them out of the answer entirely, because no value is
// written as an empty one.
type RootProgramsResult struct {
	// RequestID echoes the request's own name for the update, so the waiting
	// update recognizes the answer as its own and cannot mistake an earlier run's
	// answer for it. It stays absent when the request was refused before it could
	// name itself, never written as an empty placeholder.
	RequestID string `json:"request_id,omitzero"`
	// Release is the release the request named. It stays absent, never guessed,
	// when the request was refused before a release could be read out of it;
	// omitzero asks that json leave out a value in its IsZero form, and for a
	// release version that form is no release read at all.
	Release version.ReleaseVersion `json:"release,omitzero"`
	// Outcome is how the request ended: installed, refused, or failed.
	Outcome string `json:"outcome"`
	// Message is the complete reason in operator words: what was being done, why
	// it stopped, and what happens next.
	Message string `json:"message"`
	// CompletedAt is the moment the answer was written.
	CompletedAt time.Time `json:"completed_at"`
}

// rootUpdaterProgram is the root updater's own name in root's program directory:
// a machine without it has nothing that could answer a request.
const rootUpdaterProgram = "update-root-programs"

// rootProgramsAnswerTimeout bounds how long a software update waits for the root
// updater's answer before it stops with nothing switched
// (docs/architecture/timeouts-and-liveness.md, "The root programs' answer").
// The root updater fetches and verifies the build this node has just fetched
// itself, so the download service is reachable and the bytes are tens of
// megabytes; with the self-check and the restart of two services the run takes
// seconds. Two minutes covers a slow link several times over. Longer would hold
// the desired state the pin arrived with for nothing when the run never started
// at all (a machine whose watcher is stopped), because the revision is not
// reconciled until the update returns; shorter would stop an update whose root
// programs were still downloading and would have answered installed.
const rootProgramsAnswerTimeout = 2 * time.Minute

// rootProgramsAnswerPollInterval is how often the waiting update reads the answer
// file. The module has no file-notification dependency, so the wait is a poll
// through the update's clock seam. One second adds at most a second to an update
// that takes tens of seconds, and reading one small file once a second costs
// nothing; a longer interval only delays the switch.
const rootProgramsAnswerPollInterval = time.Second

// rootProgramsRequestRepeatAfter is when an unanswered request is written a second
// time. systemd does not see a file that changes while it reloads its units (every
// systemctl daemon-reload on the machine, a tenth of a second and more), and no run
// starts then. Ten seconds is longer than a usual run; a request written again while
// the run goes on is not noticed, and one that has its answer installs nothing.
const rootProgramsRequestRepeatAfter = 10 * time.Second

// RootProgramsUpdate is where this machine keeps the programs that run as root
// and the files the inference node asks the root updater through. The zero value
// is a machine whose software installs no program that runs as root (macOS): an
// update there has nothing to ask.
type RootProgramsUpdate struct {
	// ProgramDirectory is root's program directory (/opt/onprem-ai/libexec), the
	// installed root programs' home; the service account may read it and never
	// write it.
	ProgramDirectory string
	// PathUnitFile is the unit that starts the root updater when a request is
	// written. A machine without it has nothing watching the request.
	PathUnitFile string
	// RequestFile is where the inference node writes its request, in a directory
	// the service account owns.
	RequestFile string
	// ResultFile is where the root updater writes its answer, in root's runtime
	// directory the service account's group may read.
	ResultFile string
	// ServiceName is the root updater's service, as an operator types it into
	// journalctl.
	ServiceName string
	// Now and Sleep are the wait's clock: the poll reads Now against the bound and
	// sleeps between reads. Nil is the real clock; tests inject a virtual one.
	Now   func() time.Time
	Sleep func(context.Context, time.Duration) error
	// NewRequestID names one request. Nil is a random UUID; tests inject a probe
	// identifier.
	NewRequestID func() string
}

// applies answers whether this machine has programs that run as root at all.
func (r RootProgramsUpdate) applies() bool { return r.ProgramDirectory != "" }

func (r RootProgramsUpdate) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r RootProgramsUpdate) sleep(ctx context.Context, d time.Duration) error {
	if r.Sleep != nil {
		return r.Sleep(ctx, d)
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

func (r RootProgramsUpdate) newRequestID() string {
	if r.NewRequestID != nil {
		return r.NewRequestID()
	}
	return uuid.NewString()
}

// changedRootPrograms names the programs that run as root whose bytes in the
// release's verified build differ from the ones installed in root's program
// directory, in name order. A program the build does not carry is not compared:
// it is not this release's to replace. A program missing from the machine
// differs: the release brings one the machine does not have.
func (c *Consumer) changedRootPrograms(release *manifest) ([]string, error) {
	var changed []string
	for _, name := range slices.Sorted(maps.Keys(RootPrograms)) {
		body, carried, err := c.Executor.VerifiedFileFromRelease(release, "inference-node", name)
		if err != nil {
			return nil, err
		}
		if !carried {
			continue
		}
		installedPath := filepath.Join(c.RootPrograms.ProgramDirectory, name)
		installed, err := fileDigest(installedPath)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			changed = append(changed, name)
			continue
		case err != nil:
			return nil, expectedFailure("root-program-unreadable",
				"could not read %s, a program this inference node runs as root, to compare it with the one release %s carries, so nothing was switched (%v). "+
					"The install leaves it readable by every account (mode 0755); to put it back, reinstall the inference node: on this machine, run the install command from Servers, Add Inference Node with --if-installed reinstall, then retry the update",
				installedPath, release.Release.Exact(), err)
		}
		sum := sha256.Sum256(body)
		if installed != hex.EncodeToString(sum[:]) {
			changed = append(changed, name)
		}
	}
	return changed, nil
}

// rootUpdaterMissing names what the machine lacks to answer a request, or "" when
// both the watcher and the program that answers are in place.
func (r RootProgramsUpdate) rootUpdaterMissing() (string, error) {
	for _, path := range []string{r.PathUnitFile, filepath.Join(r.ProgramDirectory, rootUpdaterProgram)} {
		_, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return path, nil
		}
		if err != nil {
			return "", fmt.Errorf("could not tell whether %s is installed on this machine: %w", path, err)
		}
	}
	return "", nil
}

// updateRootPrograms is the step between installing a release and switching to
// it: when the release changes a program that runs as root, the inference node
// asks the machine's root updater to install it and waits for the answer, so a
// new node never runs against an old program root runs. It returns nil when the
// switch may go ahead, and the classified reason to stop otherwise; a failed
// answer is reported by the caller with an error report.
func (c *Consumer) updateRootPrograms(ctx context.Context, revision uint64, release *manifest) error {
	if !c.RootPrograms.applies() {
		return nil
	}
	changed, err := c.changedRootPrograms(release)
	if err != nil {
		return err
	}
	if len(changed) == 0 {
		return nil
	}
	programs := strings.Join(changed, ", ")
	missing, err := c.RootPrograms.rootUpdaterMissing()
	if err != nil {
		return err
	}
	if missing != "" {
		return expectedFailure("root-programs-updater-not-installed",
			"release %[1]s changes programs this inference node runs as root (%[2]s), and this machine does not have the service that installs them "+
				"during an update from the control plane (%[3]s is missing), so nothing was switched. Inference nodes installed before that service existed "+
				"get it with a reinstall: reinstall the inference node: on this machine, run the install command from Servers, Add Inference Node with --if-installed reinstall. That installs the service, and every "+
				"later update, the programs that run as root included, then comes from the control plane",
			release.Release.Exact(), programs, missing)
	}
	requestID := c.RootPrograms.newRequestID()
	if err := c.writeRootProgramsRequest(requestID, release.Release); err != nil {
		return err
	}
	minutes := int(rootProgramsAnswerTimeout / time.Minute)
	_ = c.notice(ctx, revision, noticePhaseInstalling, fmt.Sprintf(
		"Release %s changes programs this inference node runs as root (%s); the machine installs them before the node switches, waiting up to %d minutes for its answer",
		release.Release.Exact(), programs, minutes))
	answer, err := c.awaitRootProgramsAnswer(ctx, requestID, release.Release, programs)
	if err != nil {
		return err
	}
	message := redactForUpdate(answer.Message)
	switch answer.Outcome {
	case RootProgramsOutcomeInstalled:
		_ = c.notice(ctx, revision, noticePhaseInstalling, fmt.Sprintf(
			"The machine installed the programs this inference node runs as root from release %s: %s", release.Release.Exact(), message))
		return nil
	case RootProgramsOutcomeRefused:
		return expectedFailure("root-programs-refused",
			"the machine refused to install the programs this inference node runs as root (%s) from release %s, so nothing was switched: %s",
			programs, release.Release.Exact(), message)
	case RootProgramsOutcomeFailed:
		return unexpectedFailure(rootProgramsFailedCode,
			"the machine could not install the programs this inference node runs as root (%s) from release %s, so nothing was switched: %s",
			programs, release.Release.Exact(), message)
	default:
		return unexpectedFailure("root-programs-answer-unknown",
			"the machine answered the request to install the programs this inference node runs as root from release %s with %q, which is none of installed, refused or failed, so nothing was switched. "+
				"This is a defect; an error report has the detail; contact support with the error report id.",
			release.Release.Exact(), answer.Outcome)
	}
}

// rootProgramsFailedCode is a failed answer from the root updater: the machine
// acted on the request and could not finish, which no operator action on the node
// explains, so the update writes an error report and its notice names the report.
const rootProgramsFailedCode = "root-programs-failed"

// writeRootProgramsRequest writes the request the root updater's watcher starts it
// on: the two fields and nothing else, staged beside the request file and renamed
// into place so the root updater never reads half of one
// (docs/architecture/inference-node-file-layout.md, L5). The request directory
// comes with the request, created here and not only at install: it lives inside
// the data directory, whose wipe `onprem-ai-node remove-data` also takes, and an account creates
// the directories it writes inside its own tree (L2), so a node whose data
// directory was wiped since the install writes its request as if it never was.
func (c *Consumer) writeRootProgramsRequest(requestID string, release version.ReleaseVersion) error {
	body, err := json.Marshal(map[string]string{
		RootProgramsRequestFieldRequestID: requestID,
		RootProgramsRequestFieldRelease:   release.Exact(),
	})
	if err != nil {
		return fmt.Errorf("could not render the request to install the programs that run as root from release %s: %w", release.Exact(), err)
	}
	path := c.RootPrograms.RequestFile
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return directoryFailure(filepath.Dir(path), "request directory of the programs that run as root", err,
			fmt.Errorf("could not create the request directory of the programs that run as root at %s: %w", filepath.Dir(path), err))
	}
	if err := atomicWrite(path, append(body, '\n'), 0o640); err != nil {
		return directoryFailure(filepath.Dir(path), "request directory of the programs that run as root", err,
			fmt.Errorf("could not write the request to install the programs that run as root from release %s at %s: %w", release.Exact(), path, err))
	}
	return nil
}

// awaitRootProgramsAnswer polls the answer file until it names this request, bounded
// by rootProgramsAnswerTimeout, and writes the request a second time when no answer
// came (rootProgramsRequestRepeatAfter). An answer naming another request is an
// earlier run's and is waited past.
func (c *Consumer) awaitRootProgramsAnswer(ctx context.Context, requestID string, release version.ReleaseVersion, programs string) (RootProgramsResult, error) {
	started, repeated := c.RootPrograms.now(), false
	deadline := started.Add(rootProgramsAnswerTimeout)
	for {
		answer, found, err := c.readRootProgramsAnswer()
		if err != nil {
			return RootProgramsResult{}, err
		}
		if found && answer.RequestID == requestID {
			return answer, nil
		}
		if !c.RootPrograms.now().Before(deadline) {
			return RootProgramsResult{}, expectedFailure("root-programs-no-answer",
				"this inference node asked the machine to install the programs it runs as root (%s) from release %s and got no answer within %d minutes, so nothing was switched. "+
					"The machine's service %s installs them: run 'sudo journalctl -u %s' on the machine to see why it did not answer, then retry the update from the control plane",
				programs, release.Exact(), int(rootProgramsAnswerTimeout/time.Minute), c.RootPrograms.ServiceName, c.RootPrograms.ServiceName)
		}
		if !repeated && c.RootPrograms.now().Sub(started) >= rootProgramsRequestRepeatAfter {
			repeated = true
			if err := c.writeRootProgramsRequest(requestID, release); err != nil {
				return RootProgramsResult{}, err
			}
		}
		if err := c.RootPrograms.sleep(ctx, rootProgramsAnswerPollInterval); err != nil {
			return RootProgramsResult{}, expectedFailure("root-programs-wait-interrupted",
				"this inference node stopped while it waited for the machine to install the programs it runs as root from release %s, so nothing was switched (%v). "+
					"The update is tried again when the node runs again",
				release.Exact(), err)
		}
	}
}

// readRootProgramsAnswer reads the answer file. found is false while there is
// none: the machine may not have answered anything yet. The root updater writes it
// by renaming a complete file into place, so a file that is there and cannot be
// read or decoded is a defect, never a half-written answer to wait out.
func (c *Consumer) readRootProgramsAnswer() (RootProgramsResult, bool, error) {
	path := c.RootPrograms.ResultFile
	body, err := os.ReadFile(path) //nolint:gosec // the layout's own answer file, written by root
	if errors.Is(err, fs.ErrNotExist) {
		return RootProgramsResult{}, false, nil
	}
	if err != nil {
		return RootProgramsResult{}, false, unexpectedFailure("root-programs-answer-unreadable",
			"could not read the machine's answer to the request to install the programs this inference node runs as root at %s, so nothing was switched (%v). "+
				"This is a defect; an error report has the detail; contact support with the error report id.",
			path, err)
	}
	var answer RootProgramsResult
	if err := json.Unmarshal(body, &answer); err != nil {
		return RootProgramsResult{}, false, unexpectedFailure("root-programs-answer-unreadable",
			"the machine's answer at %s to the request to install the programs this inference node runs as root is not readable (%v), so nothing was switched. "+
				"This is a defect; an error report has the detail; contact support with the error report id.",
			path, err)
	}
	return answer, true, nil
}
