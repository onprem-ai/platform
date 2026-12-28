package rootprograms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
)

// Run answers the one request the inference node wrote; this is what a run with no
// arguments does: fetch the release the request names, verify it, put the programs
// that run as root into root's own directory, record the release, write and apply the
// service units of the services that run as root, and answer.
//
// Every way a request ends is an answer in the result file, and the run ends well.
// Refusing is an answer, and so is an install that could not be finished: a caller
// has to be able to tell a reply apart from no reply at all, and the exit status is
// that line, because the version kept beside this one is started for a run that never
// answered. Starting it again over a request this version already read and answered
// would run the install a second time on the strength of a decision already made
// (docs/architecture/inference-node-root-program-updates.md).
//
// So what comes back to the caller as an error is only what this program could not
// answer at all: no request to read, an operating system with no programs that run as
// root, and an answer that could not be written.
//
// The context bounds what the run does outside this process: the release fetched and
// the new version started to check itself. systemd gives the run its own deadline, and
// a run cut short by it leaves no answer, which is the one case the kept previous
// version is started for.
func Run(ctx context.Context, deps Dependencies) error {
	deps = deps.withDefaults()
	if deps.Layout.RootProgramsRequestFile == "" || deps.Layout.RootProgramsResultFile == "" {
		return fmt.Errorf(
			"this inference node runs %s, where no program runs as root, so it has no root-run program to update and no request to answer",
			deps.Layout.OS)
	}
	received, err := readRequest(deps)
	if err != nil {
		var refused *refusal
		if !errors.As(err, &refused) {
			// Nothing was received, so there is nothing to answer: a result naming
			// no request would be an answer to some other update, and the inference
			// node would read a fact about a request it never made.
			return err
		}
		return refuse(deps, received, refused.reason)
	}
	// The inference node writes a request without an answer a second time. When the
	// answer came in the same moment, installing again would replace the kept
	// previous version of the root updater with the current one.
	if answered(deps, received) {
		deps.say("the request to install the root-run programs from release %s has its answer already; nothing was installed", received.release.Exact())
		return nil
	}
	// The record of what is installed is read before anything is fetched, so a
	// release this machine has already moved past costs no download to say no to.
	recorded, err := readRecord(deps)
	if err != nil {
		return fail(deps, received, err)
	}
	if refused := downgradeRefusal(recorded, received.release); refused != nil {
		return refuse(deps, received, refused.reason)
	}
	// A release this machine updates to renames the model weights directory
	// to the cached file set directory at its first start; the files keep
	// their labels through the rename, but the machine's persistent rule
	// names the old directory only, and a later relabel of the whole machine
	// would strip the label containers read. The install of a fresh node
	// records the rule; an update records it here, before anything else
	// changes.
	if err := recordCachedFileSetDirectoryRule(ctx, deps); err != nil {
		return fail(deps, received, err)
	}
	installed, set, err := installRootPrograms(ctx, deps, received.release)
	if err != nil {
		return fail(deps, received, err)
	}
	// The record goes down before the answer says installed, so there is no moment
	// where the answer is on this machine and the fact that makes the next downgrade
	// refuseable is not. It keeps what was installed before beside the release's
	// set until the earlier names are removed, so a run interrupted between the two
	// still knows what to remove when it runs again.
	if err := writeRecord(deps, received.release, unionRootSets(recorded.installedSet(), set)); err != nil {
		return fail(deps, received, err)
	}
	// The units, the restart and the removal of what the release no longer has
	// come after the record: a service restarted onto a release this run cannot
	// name in its own record would be a service running bytes no one on the
	// machine can say the origin of.
	if err := finishUpdate(ctx, deps, received.release, recorded.installedSet(), set); err != nil {
		return fail(deps, received, err)
	}
	if err := writeRecord(deps, received.release, set); err != nil {
		return fail(deps, received, err)
	}
	return accepted(deps, received, installed)
}

// answered reports whether the answer on the machine is the one to this request. An
// answer that cannot be read is none: the run then writes a new one.
func answered(deps Dependencies, received request) bool {
	body, err := os.ReadFile(deps.path(deps.Layout.RootProgramsResultFile))
	if err != nil {
		return false
	}
	var answer result
	return json.Unmarshal(body, &answer) == nil &&
		answer.RequestID == received.requestID && answer.Release == received.release
}

// recordCachedFileSetDirectoryRule records the persistent container label rule
// for the default cached file set directory: the step an update runs as root
// for the directory the release it switches to renames the model weights
// directory to. It creates and relabels nothing, and is nothing at all on a
// machine without SELinux or whose runtime confines no containers.
func recordCachedFileSetDirectoryRule(ctx context.Context, deps Dependencies) error {
	install, err := rootInstaller(deps)
	if err != nil {
		return err
	}
	return install.EnsureCachedFileSetDirectoryRule(ctx, modelweights.DefaultDirectory(deps.Layout.DataDirectory))
}

// refuse writes the refused answer to a request root would not act on, and says the
// same thing where the run's log is kept. The reason is the complete one an operator
// reads as the reason the inference node's update stopped; the identifiers come from
// the refused file itself where it managed to name them, so the update waiting on the
// answer recognizes it as its own rather than timing out on a reply it cannot match.
func refuse(deps Dependencies, received request, reason string) error {
	answer := result{
		RequestID:   received.requestID,
		Release:     received.release,
		Outcome:     outcomeRefused,
		Message:     reason,
		CompletedAt: deps.Now().UTC(),
	}
	if err := writeResult(deps, answer); err != nil {
		return fmt.Errorf("the request to update this inference node's root-run programs was refused, because %s, and the refusal could not be written either: %w",
			reason, err)
	}
	source := "a release it could not read"
	if !received.release.IsZero() {
		source = "release " + received.release.Exact()
	}
	deps.say("refused the request to install the root-run programs from %s: %s", source, reason)
	return nil
}

// fail writes the answer to a request root did act on and could not carry out, and
// says the same thing where the run's log is kept. The reason goes in whole, from the
// first word of whatever stopped the run to the last: the inference node reports these
// words as its software update's failure, and an error report is written for them, so
// nothing here may summarize a fetch failure into "the update failed" or drop the one
// sentence in it that says what to do next.
//
// Like a refusal this is an answer, and the run ends well: the failure is in the file
// the inference node is reading, and re-running this version over a request it already
// answered would install nothing new. What comes back to the caller is only the
// inability to write the answer at all.
func fail(deps Dependencies, received request, cause error) error {
	answer := result{
		RequestID:   received.requestID,
		Release:     received.release,
		Outcome:     outcomeFailed,
		Message:     cause.Error(),
		CompletedAt: deps.Now().UTC(),
	}
	if err := writeResult(deps, answer); err != nil {
		return fmt.Errorf("installing this inference node's programs that run as root from release %s failed, because %v, "+
			"and that failure could not be written as an answer either: %w", received.release.Exact(), cause, err)
	}
	deps.say("installing the programs that run as root from release %s failed: %v", received.release.Exact(), cause)
	return nil
}

// accepted writes the answer of a run that put every program of the release in place,
// restarted the services that use them, and wrote the units those services were
// restarted from: the release they came from, which programs they are, and which
// services are now running them, so an operator reading the update sees what changed
// on the machine rather than that something happened.
//
// It names no other service. The inference node's own service was left alone by this
// run — restarting it is the inference node's decision, and its models keep running
// until it makes it — so an answer that mentioned it would be a fact about a process
// this run never touched.
func accepted(deps Dependencies, received request, programs []string) error {
	answer := result{
		RequestID: received.requestID,
		Release:   received.release,
		Outcome:   outcomeInstalled,
		Message: fmt.Sprintf("the programs that run as root on this inference node are now the ones release %s carries (%s), and the "+
			"services that use them (%s) were restarted onto them; the inference node's own software can switch to release %s",
			received.release.Exact(), strings.Join(programs, ", "), strings.Join(restartedRootServices(deps.Layout), ", "), received.release.Exact()),
		CompletedAt: deps.Now().UTC(),
	}
	if err := writeResult(deps, answer); err != nil {
		return fmt.Errorf("release %s was installed as this inference node's programs that run as root, and the answer saying so "+
			"could not be written: %w", received.release.Exact(), err)
	}
	deps.say("installed release %s as this inference node's programs that run as root (%s)",
		received.release.Exact(), strings.Join(programs, ", "))
	return nil
}

// unionRootSets is every program and unit either set names, each once.
func unionRootSets(a, b installer.RootSet) installer.RootSet {
	union := installer.RootSet{
		Programs: slices.Clone(a.Programs),
		Units:    slices.Clone(a.Units),
	}
	for _, program := range b.Programs {
		if !slices.Contains(union.Programs, program) {
			union.Programs = append(union.Programs, program)
		}
	}
	for _, unit := range b.Units {
		if !slices.Contains(union.Units, unit) {
			union.Units = append(union.Units, unit)
		}
	}
	slices.Sort(union.Programs)
	slices.Sort(union.Units)
	return union
}
