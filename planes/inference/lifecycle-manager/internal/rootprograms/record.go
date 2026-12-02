package rootprograms

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// maxRecordFileBytes bounds what the record file may hold. One release version
// is a few dozen bytes, so a longer file is not a record, and reading an
// unbounded file into memory is not something to do just because the path is
// root's own.
const maxRecordFileBytes = 64 * 1024

// record is root's own record of the release the programs it runs as root were
// last installed from. It holds one fact, in one file, in the state directory
// root owns, and this program is the only reader and writer of it: the
// inference node learns which release its root-run programs are on from the
// answer it was written beside, not from this file.
//
// The fact exists so a downgrade is refuseable
// (docs/architecture/inference-node-root-program-updates.md, step 2). The
// control plane can point an inference node at any release it has published,
// including an older one, and nothing else on the machine records that the
// programs in root's directory already came from a newer release.
type record struct {
	// Release is the release those programs were installed from.
	Release version.ReleaseVersion `json:"release"`
	// Installed is what that install put on this machine as root: the programs
	// and the units of their services. The next install removes what this
	// names and its own release no longer does. A record written by a 4.x
	// release has none; installedSet answers for it.
	Installed *installer.RootSet `json:"installed,omitempty"`
}

// fourXRootSet is what every 4.x release installed as root, the set a record
// without its own reads as. A 5.x release never writes a record without it.
var fourXRootSet = installer.RootSet{
	Programs: []string{"docker-admission-control", "update-root-programs"},
	Units: []string{
		"onprem-ai-docker-admission-control.service",
		"onprem-ai-machine-identity.service",
		"onprem-ai-root-programs-previous.service",
		"onprem-ai-root-programs.path",
		"onprem-ai-root-programs.service",
	},
}

// installedSet is what the record says is installed as root: its own set, or
// the 4.x set for a record a 4.x release wrote, or nothing for a machine with
// no record (whose root programs the install command put there).
func (r record) installedSet() installer.RootSet {
	if r.Installed != nil {
		return *r.Installed
	}
	if r.Release.IsZero() {
		return installer.RootSet{}
	}
	return fourXRootSet
}

// readRecord reads that record.
//
// A machine with no record has never had its root-run programs installed by
// this updater: the install command put them there and writes no record, so
// this is the ordinary case until a node's first update through the control
// plane. Any release the control plane asks for is then acceptable, and the
// design says so. A file that is there and cannot be read, or that holds no
// release, is a failure and not a missing record: answering "nothing is
// installed yet" to a record that says otherwise is how the downgrade this file
// exists to stop would get through.
//
// Unknown fields are tolerated on purpose. The writer is this program, and a
// release that later adds a field to its own record must not have its nodes
// refuse to downgrade-check the record it wrote.
func readRecord(deps Dependencies) (record, error) {
	path := deps.path(deps.Layout.RootProgramsRecordFile)
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return record{}, nil
		}
		return record{}, fmt.Errorf("could not read the record of which release this inference node's programs that run as root "+
			"were installed from, at %s: %w; nothing was installed, because a release being asked for now could not be compared "+
			"with the one already installed", deps.Layout.RootProgramsRecordFile, err)
	}
	if !info.Mode().IsRegular() {
		return record{}, fmt.Errorf("the record of which release this inference node's programs that run as root were installed "+
			"from is not a plain file at %s, so it was not read and nothing was installed; "+
			"reinstall the inference node: on this machine, run the install command from Servers, Add Inference Node with --if-installed reinstall to put those programs into a known state, then let the control plane update the node again",
			deps.Layout.RootProgramsRecordFile)
	}
	if info.Size() > maxRecordFileBytes {
		return record{}, fmt.Errorf("the record of which release this inference node's programs that run as root were installed "+
			"from is %d bytes at %s, longer than one release version can be, so it was not read and nothing was installed; "+
			"reinstall the inference node: on this machine, run the install command from Servers, Add Inference Node with --if-installed reinstall to write it again, then let the control plane update the node again",
			info.Size(), deps.Layout.RootProgramsRecordFile)
	}
	file, err := os.Open(path) //nolint:gosec // the path is the layout's own, and the entry was just checked to be a plain file
	if err != nil {
		return record{}, fmt.Errorf("could not open the record of which release this inference node's programs that run as root "+
			"were installed from, at %s: %w", deps.Layout.RootProgramsRecordFile, err)
	}
	defer func() { _ = file.Close() }()
	body, err := io.ReadAll(io.LimitReader(file, maxRecordFileBytes))
	if err != nil {
		return record{}, fmt.Errorf("could not read the record of which release this inference node's programs that run as root "+
			"were installed from, at %s: %w", deps.Layout.RootProgramsRecordFile, err)
	}
	var written record
	if err := json.Unmarshal(body, &written); err != nil {
		return record{}, fmt.Errorf("the record of which release this inference node's programs that run as root were installed "+
			"from at %s is not readable (%v), so nothing was installed; "+
			"reinstall the inference node: on this machine, run the install command from Servers, Add Inference Node with --if-installed reinstall to write it again, then let the control plane update the node again",
			deps.Layout.RootProgramsRecordFile, err)
	}
	if written.Release.IsZero() {
		return record{}, fmt.Errorf("the record of which release this inference node's programs that run as root were installed "+
			"from at %s names no release, so nothing was installed rather than guessing which one is on this machine; "+
			"reinstall the inference node: on this machine, run the install command from Servers, Add Inference Node with --if-installed reinstall to write it again, then let the control plane update the node again",
			deps.Layout.RootProgramsRecordFile)
	}
	return written, nil
}

// writeRecord records the release these programs were installed from, which is
// what lets a later run refuse to put an older release back over them. It goes
// where the layout says (root's state directory, not the service account's
// tree), under a temporary name in that directory and renamed there (L5), so a
// run interrupted halfway leaves the record it had rather than a half-written
// one. The mode is 0600: this is root's own fact about root's own files, and an
// inference node that wants to know the release it is on has the answer.
func writeRecord(deps Dependencies, release version.ReleaseVersion, installed installer.RootSet) error {
	path := deps.path(deps.Layout.RootProgramsRecordFile)
	written, err := json.Marshal(record{Release: release, Installed: &installed})
	if err != nil {
		return fmt.Errorf("could not render the record of release %s: %w", release.Exact(), err)
	}
	written = append(written, '\n')

	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o755); err != nil { //nolint:gosec // root's state directory is world-traversable; the file inside it is not
		return fmt.Errorf("could not create %s, the directory this inference node's record of its root-run programs is kept in: %w",
			deps.Layout.StateRoot, err)
	}
	staged, err := os.CreateTemp(directory, "."+filepath.Base(path)+".incoming*")
	if err != nil {
		return fmt.Errorf("could not start writing the record of release %s at %s: %w", release.Exact(), deps.Layout.RootProgramsRecordFile, err)
	}
	name := staged.Name()
	defer func() { _ = os.Remove(name) }()

	if _, err := staged.Write(written); err != nil {
		_ = staged.Close()
		return fmt.Errorf("could not write the record of release %s to %s: %w", release.Exact(), name, err)
	}
	if err := staged.Chmod(0o600); err != nil {
		_ = staged.Close()
		return fmt.Errorf("could not set the mode of the staged record at %s to 0600: %w", name, err)
	}
	if err := staged.Close(); err != nil {
		return fmt.Errorf("could not finish writing the staged record at %s: %w", name, err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("could not put the record of release %s at %s in place: %w", release.Exact(), deps.Layout.RootProgramsRecordFile, err)
	}
	return nil
}

// downgradeRefusal is the reason to refuse a request for a release older than the
// one this machine already has, and nil when there is no such reason: no record
// means no release is too old, and a release that is not older than the record is
// a reinstall of it or a move forward, both of which install.
//
// A rollback of the inference node's own software does not roll these programs
// back with it, and that is the point: the release an operator rolls back to may
// be the one carrying the defect they rolled back from, and the programs that run
// as root are the ones a defect in them could not be walked back on. Going back
// deliberately is a decision on the machine itself, which is what the reason says.
func downgradeRefusal(installed record, asked version.ReleaseVersion) *refusal {
	if installed.Release.IsZero() || !installed.Release.Newer(asked) {
		return nil
	}
	return &refusal{reason: fmt.Sprintf(
		"release %s is older than release %s, which the programs that run as root on this inference node were last installed from, "+
			"so they were left as they are and this inference node's software update stops with nothing switched. An update never "+
			"moves those programs to an older release: the release being rolled back to may be the one carrying the defect that "+
			"caused the rollback, and a program that runs as root cannot put itself back once it has been replaced. An update can "+
			"bring this machine a release at least as new as %s; an older release runs here only after the inference node is "+
			"uninstalled and installed again",
		asked.Exact(), installed.Release.Exact(), installed.Release.Exact())}
}
