// The machines the install refuses before it changes anything: Docker
// installed as a snap, and image-based systems. Both are expected errors that
// name the reason and the operator's next step, and both are judged before
// the service account exists and before a byte is downloaded, so a refused
// machine is left exactly as it was found
// (docs/architecture/inference-node-file-layout.md, L6 and L8).

package installer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
)

const (
	// snapTree is the root of every snap's files. A docker command that
	// resolves under it is Docker installed as a snap: snapd confines it so
	// its containers may mount only directories under the user's home, and
	// the model weights under the data directory can never be mounted (L6).
	snapTree = "/snap/"
	// snapNoInstalledSnaps is how snapd words its own negative to
	// `snap list docker` ("error: no installed snaps matching ...", and the
	// older wording "error: no matching snaps installed"). snapd itself
	// answering that Docker is not one of its snaps is a genuine negative,
	// not a swallowed failure.
	snapNoInstalledSnaps   = "no installed snaps matching"
	snapNoMatchingSnapsOld = "no matching snaps installed"
	// ostreeBootMarker is what an ostree system creates below /run when it
	// boots from its deployment (L8).
	ostreeBootMarker = "/run/ostree-booted"
	// bootcNotBooted is how bootc words its own negative ("System not
	// booted via bootc"): the machine has the tool and is not an image
	// system. A genuine negative.
	bootcNotBooted = "System not booted via bootc"
)

// RefuseUnsupportedSystem stops the install on the machines this layout
// cannot work on: Docker installed as a snap (L6) and image-based systems
// (L8). Call it before anything is changed, so the refusal is a refusal and
// not a partial install to undo.
func (i *Installer) RefuseUnsupportedSystem(ctx context.Context) error {
	if i.layout.OS != "linux" {
		return nil
	}
	dockerIsSnap, err := i.dockerInstalledAsSnap(ctx)
	if err != nil {
		return err
	}
	if dockerIsSnap {
		return expected("docker-snap-not-supported",
			"Docker on this machine is installed as a snap, and the snap's sandbox lets containers mount only directories under the user's home: it cannot see /var/lib/onprem-ai, where the model weights live, and every model would fail to start. Remove the snap (sudo snap remove docker) and install Docker from your distribution's packages or from docker.com instead, then run the install again.")
	}
	imageBased, err := i.imageBasedSystem(ctx)
	if err != nil {
		return err
	}
	if imageBased {
		return expected("image-based-system-not-supported",
			"this machine boots its operating system from an image (ostree/bootc). The inference node writes under /opt and /etc, and changes there do not survive this system's own image updates, so image-based systems such as Fedora CoreOS, Silverblue and RHEL image mode are not supported yet. Run the install on a machine with a classic installation of a supported distribution (Ubuntu, Debian, Fedora, Rocky, RHEL, openSUSE).")
	}
	return nil
}

// WarnAboutMachineSettings says which settings of this machine cost the
// inference node something, with the cost and the fix. It refuses nothing
// and changes nothing: the settings are the machine administrator's
// (docs/architecture/inference-node-operations-requirements.md, O6). Today
// that is vm.panic_on_oom: set, a model that does not fit in RAM restarts
// the machine in a loop instead of failing one replica.
func (i *Installer) WarnAboutMachineSettings() {
	if i.layout.OS != "linux" {
		return
	}
	setting, err := hardware.ReadPanicOnOutOfMemory(i.path("/"))
	if err != nil {
		i.say("Warning: whether this machine restarts when it runs out of memory could not be checked: %v. "+
			"Check it with: sysctl vm.panic_on_oom", err)
		return
	}
	warning := setting.Warning()
	if warning == nil {
		return
	}
	warned := *warning
	warned.What = "Warning: " + warning.What
	i.say("%s", warned.String())
}

// dockerInstalledAsSnap answers whether this machine's Docker is the snap's,
// through two questions the machine itself answers: where its docker command
// resolves (under /snap it is the snap's), and what its snap's own list
// holds — root's PATH may not name /snap/bin at all, so the list is not a
// formality. A machine without the snap command has no snapd and no snap
// Docker, and a snapd that lists and finds no docker snap has answered no in
// its own words: both are genuine negatives. A snap command that is present
// but does not answer (snapd installed and not running, say) is not a
// negative: the install stops with snap's own words rather than guess, the
// same rule that makes an unanswered `docker info` stop the label in L6.
func (i *Installer) dockerInstalledAsSnap(ctx context.Context) (bool, error) {
	if dockerPath, lookErr := i.deps.LookPath("docker"); lookErr == nil && dockerPath != "" {
		if strings.HasPrefix(dockerPath, snapTree) {
			return true, nil
		}
		// The command can be a link into /snap from outside it. A readlink
		// that does not answer decides nothing on its own: the raw path was
		// already checked and snap's own list still answers below.
		if resolved, err := i.run(ctx, "readlink", "-f", dockerPath); err == nil &&
			strings.HasPrefix(strings.TrimSpace(resolved), snapTree) {
			return true, nil
		}
	}
	output, err := i.run(ctx, "snap", "list", "docker")
	if err == nil {
		return snapListNamesDocker(output), nil
	}
	if errors.Is(err, exec.ErrNotFound) {
		// No snap command: no snapd on this machine, and a snapd-less
		// machine holds no snaps. The genuine negative.
		return false, nil
	}
	if strings.Contains(output, snapNoInstalledSnaps) || strings.Contains(output, snapNoMatchingSnapsOld) {
		return false, nil
	}
	return false, expected("snap-not-answering",
		"the install asks snap whether this machine's Docker is installed as a snap, and snap did not answer: %s. It cannot tell whether this machine's Docker will see the model weights, so the install stopped before it changed anything. Start snapd (sudo systemctl start snapd), then run the install again.",
		commandReason(output, err))
}

// snapListNamesDocker reads the rows of `snap list docker` (a header line
// and one row per snap, the name first). The list answers as a pattern
// match, so the name has to be read, not just the exit code: a
// docker-compose row does not make Docker a snap.
func snapListNamesDocker(output string) bool {
	for _, line := range strings.Split(output, "\n") {
		if fields := strings.Fields(line); len(fields) > 0 && fields[0] == "docker" {
			return true
		}
	}
	return false
}

// imageBasedSystem says whether this machine boots its operating system from
// an image whose updates would undo the install (L8): an ostree system
// leaves /run/ostree-booted from its boot, and a bootc machine reports the
// image it booted from. The marker missing and the bootc command missing are
// genuine negatives — they describe a classic machine. A bootc that is
// present and does not answer is not a negative (its own broken-status
// failure is exactly what happens on some real image systems), so the
// install stops with bootc's own words.
func (i *Installer) imageBasedSystem(ctx context.Context) (bool, error) {
	if _, err := os.Stat(i.path(ostreeBootMarker)); err == nil {
		return true, nil
	} else if !os.IsNotExist(err) {
		return false, expected("system-boot-kind-unreadable",
			"the install could not read %s to learn whether this machine boots its operating system from an image: %s. The install stopped before it changed anything; fix what stopped the read, then run the install again.",
			ostreeBootMarker, err)
	}
	output, err := i.run(ctx, "bootc", "status", "--json")
	if err == nil {
		return bootcStatusBootedFromImage(output)
	}
	if errors.Is(err, exec.ErrNotFound) {
		// No bootc command: this is not a bootc system. The genuine negative.
		return false, nil
	}
	if strings.Contains(output, bootcNotBooted) {
		return false, nil
	}
	return false, expected("bootc-not-answering",
		"the install asks bootc whether this machine booted its operating system from an image, and bootc did not answer: %s. It cannot tell whether the install would survive this machine's image updates, so the install stopped before it changed anything. Run sudo bootc status to see why; if this machine is an image-based system, image-based systems are not supported yet and the install needs a machine with a classic installation of a supported distribution.",
		commandReason(output, err))
}

// bootcStatusBootedFromImage reads what the bootc manual names as the way to
// detect a system deployed via bootc: `bootc status --json` with a non-null
// status.booted. An answer the installer cannot read is not a negative
// either: it stops with bootc's own words, same as a failure would.
func bootcStatusBootedFromImage(output string) (bool, error) {
	var status struct {
		Status struct {
			Booted json.RawMessage `json:"booted"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(output)), &status); err != nil {
		first, _, _ := strings.Cut(strings.TrimSpace(output), "\n")
		return false, expected("bootc-not-answering",
			"the install asks bootc whether this machine booted its operating system from an image, and bootc answered with something the install cannot read: %s. Run sudo bootc status to see why; if this machine is an image-based system, image-based systems are not supported yet and the install needs a machine with a classic installation of a supported distribution.",
			orUnknown(first))
	}
	booted := strings.TrimSpace(string(status.Status.Booted))
	return booted != "" && booted != "null", nil
}
