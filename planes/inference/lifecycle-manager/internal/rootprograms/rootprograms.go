// Package rootprograms is one inference node's root updater: the program that
// installs the programs which run as root (the container-admission-control, and this
// updater's own binary) into the directory only root may write. The inference
// node's own service cannot do this: a software update the control plane
// starts runs as the unprivileged service account, and a program that runs as
// root must never be stored where that account may write
// (docs/architecture/inference-node-file-layout.md, L1). So the service asks
// by writing a request file, this program answers by writing a result file,
// and systemd starts the run from the request
// (docs/architecture/inference-node-root-program-updates.md).
//
// The request is trusted as a request and as nothing else. It names one
// release, and that release is fetched, verified and installed by this program
// alone, from the address in the configuration file only root writes. Nothing
// the service account wrote is executed, and no path, digest or address it
// supplied is followed.
package rootprograms

import (
	"fmt"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
)

// Dependencies are the root updater's external effects: the layout its three
// files come from, the clock its answer carries, where the run's log is kept,
// the download service a release is fetched from, the commands it has to run,
// and the two calls only root can make, which a test running as an ordinary
// account cannot.
type Dependencies struct {
	// Layout names the request, the result and the record, the cache root's
	// own downloads go into, and the service account's group.
	Layout installer.Layout
	// FSRoot roots every path this program reads or writes under a prefix, so
	// the tests exercise the real writes inside a temporary directory. Empty
	// means "/".
	FSRoot string
	// Now is the clock the answer's completion time reads; tests inject one.
	Now func() time.Time
	// Say prints one line about this run where its log is kept: the answer a
	// refusal wrote, in the same words the inference node will read. Nil prints
	// nothing, so a caller that wants the journal line passes one.
	Say func(format string, args ...any)
	// GroupID resolves the service account's group name to its id. Tests
	// inject one: the machine the tests run on has no group named after a
	// service account that was never created on it.
	GroupID func(name string) (int, error)
	// Chown hands one path to an owner and a group. It is a seam because only
	// root may hand a file to root; the real one is os.Chown.
	Chown func(path string, uid, gid int) error
	// HTTP is the client the release is fetched with. Nil is the update
	// package's own, which is what a real run uses; a test points one at the
	// download service it is standing in for. The seam is the client and not a
	// hand-written double because the verification this run depends on is the
	// code under test: faking it away would prove nothing about a digest.
	HTTP *http.Client
	// Runner runs the two commands this program needs: the staged new version
	// of itself, started once to check itself before it is allowed to replace
	// the one running, and the installer's label restoring. Nil is the real
	// operating system command runner.
	Runner installer.Runner
	// SELinuxEnabled answers whether the machine runs SELinux, which is the
	// one fact that decides whether the programs just put in place need their
	// labels restoring. Nil asks the machine; a test answers for a machine that
	// has SELinux and for one that has none. The answer goes to the installer,
	// which owns that rule and nothing here repeats it.
	SELinuxEnabled func() bool
}

// withDefaults fills the dependencies a caller left blank with the real ones.
func (d Dependencies) withDefaults() Dependencies {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.GroupID == nil {
		d.GroupID = systemGroupID
	}
	if d.Chown == nil {
		d.Chown = os.Chown
	}
	if d.Runner == nil {
		d.Runner = installer.OSRunner{}
	}
	return d
}

// say prints one line about this run to the log the caller chose. A caller that
// chose none gets no line: the answer is the result file, and this is the copy a
// person reads in the log.
func (d Dependencies) say(format string, args ...any) {
	if d.Say != nil {
		d.Say(format, args...)
	}
}

// path roots one layout path under the filesystem root. Messages name the
// layout path, which is what an operator finds on the machine; this is only
// for the reads and writes themselves.
func (d Dependencies) path(layoutPath string) string {
	if d.FSRoot == "" {
		return layoutPath
	}
	return filepath.Join(d.FSRoot, layoutPath)
}

// systemGroupID resolves one group name through the machine's own group
// database.
func systemGroupID(name string) (int, error) {
	group, err := user.LookupGroup(name)
	if err != nil {
		return 0, fmt.Errorf("the machine has no group %q: %w", name, err)
	}
	id, err := strconv.Atoi(group.Gid)
	if err != nil {
		return 0, fmt.Errorf("the group %q's id %q is not a number: %w", name, group.Gid, err)
	}
	return id, nil
}
