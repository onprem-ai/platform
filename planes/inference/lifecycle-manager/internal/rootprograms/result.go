package rootprograms

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/updater"
)

// The three answers a request can get, and the answer itself, are the contract
// the inference node's updater reads (docs/architecture/inference-node-root-program-updates.md):
// they are defined once, beside the reader, so the writer here cannot drift from it.
// installed is for a release whose programs that run as root are now in place,
// refused for a request root would not act on, and failed for one root acted on and
// could not finish. Each one is an answer written to the result file, because an
// update waiting on the answer stops on any of them; a run that wrote none of them is
// the only case where it has to time out.
const (
	outcomeInstalled = updater.RootProgramsOutcomeInstalled
	outcomeRefused   = updater.RootProgramsOutcomeRefused
	outcomeFailed    = updater.RootProgramsOutcomeFailed
)

// result is the answer the root updater leaves for the inference node's updater to
// read (updater.RootProgramsResult holds the field rules): the two fields that echo
// the request are left out entirely when a refusal could not read them, because no
// value is written as an empty one.
type result = updater.RootProgramsResult

// writeResult writes one answer into the runtime directory, atomically: the body
// goes to a temporary name in that same directory and is renamed into place
// (docs/architecture/inference-node-file-layout.md, L5), so the inference node
// reads either the previous answer or this one, never half of either. Ownership and
// mode are set on the staged file before the rename, so an answer is never briefly
// readable by an account that must not read it: the file is root's, mode 0640, and
// the service account's group may read it, which is the arrangement the runtime
// directory itself already has.
//
// An answer has to carry the moment it completed, because the update reading it
// compares that moment with the moment it asked. An answer whose completion time is
// still zero is a caller that lost its clock, so it is refused rather than written
// out with a date no update ever happened on.
func writeResult(deps Dependencies, answer result) error {
	deps = deps.withDefaults()
	if answer.CompletedAt.IsZero() {
		return fmt.Errorf("the answer to request %s carries no completion time, so it was not written; "+
			"this is a defect in the program that installs an inference node's root-run programs, not something to fix on this machine",
			answer.RequestID)
	}
	path := deps.path(deps.Layout.RootProgramsResultFile)
	body, err := json.MarshalIndent(answer, "", "  ")
	if err != nil {
		return fmt.Errorf("could not render the answer to request %s: %w", answer.RequestID, err)
	}
	body = append(body, '\n')

	directory := filepath.Dir(path)
	staged, err := os.CreateTemp(directory, "."+filepath.Base(path)+".incoming*")
	if err != nil {
		return fmt.Errorf("could not start writing the answer to request %s in %s: %w; "+
			"that directory is created at every boot, so when it is missing, apply its rule with 'sudo systemd-tmpfiles --create %s' and let the update run again",
			answer.RequestID, deps.Layout.RuntimeDirectory, err, deps.Layout.TmpfilesFile)
	}
	name := staged.Name()
	defer func() { _ = os.Remove(name) }()

	if _, err := staged.Write(body); err != nil {
		_ = staged.Close()
		return fmt.Errorf("could not write the answer to request %s to %s: %w", answer.RequestID, name, err)
	}
	if err := staged.Chmod(0o640); err != nil {
		_ = staged.Close()
		return fmt.Errorf("could not set the mode of the staged answer at %s to 0640: %w", name, err)
	}
	if err := staged.Close(); err != nil {
		return fmt.Errorf("could not finish writing the staged answer at %s: %w", name, err)
	}
	if err := deps.handToServiceGroup(name); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("could not put the answer to request %s at %s in place: %w",
			answer.RequestID, deps.Layout.RootProgramsResultFile, err)
	}
	return nil
}

// handToServiceGroup gives one staged file to root, with the service account's group
// able to read it. A group the machine does not have is refused with its name and
// the reason: leaving the answer root-only would mean the inference node waits for a
// reply that exists and cannot see, which is worse than a run that says outright it
// could not deliver an answer.
func (d Dependencies) handToServiceGroup(path string) error {
	groupID, err := d.GroupID(d.Layout.ServiceGroup)
	if err != nil {
		return fmt.Errorf("could not hand the staged file %s to the group %q, so the inference node could not read the answer: %w",
			path, d.Layout.ServiceGroup, err)
	}
	if err := d.Chown(path, 0, groupID); err != nil {
		return fmt.Errorf("could not hand the staged file %s to root and the group %q: %w",
			path, d.Layout.ServiceGroup, err)
	}
	return nil
}
