package controlplane

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/selinuxrules"
)

// ContainerLabels records the persistent SELinux rules that let containers
// read folders of this machine, and removes them (selinuxrules.Rules). A
// compose secret or a bind mount is the host's file, so on a machine with
// SELinux a container reads it only when the file carries the type
// containers read; the data folder's own type (var_lib_t) is refused. The
// type lets a container read only what is mounted into it, so the owner and
// mode of each file (the secrets: 0400, one reader each) still decide which
// service reads it.
type ContainerLabels interface {
	Label(ctx context.Context, directories ...string) error
	Remove(ctx context.Context, directories ...string) error
}

// dataFoldersContainersRead are the folders of the data folder that onprem-ai-ctl
// makes on this machine and a container reads through a compose secret or a
// bind mount (compose.template.yaml): the secrets, the state folder (the
// update sidecar reads the update's status and logs, the backend the
// installed release's record and the settings exchange), and the installer's
// certificate files. The folders directory-preparation makes label
// themselves. Only these get the rule: the rest of the data folder keeps the
// type no container reads.
func dataFoldersContainersRead(layout Layout) []string {
	return []string{layout.SecretsDirectory(), layout.StateDirectory(), layout.TLSDirectory()}
}

// labelForContainers records the rule for each folder containers read from
// this machine, the trusted-certificate-authorities folder included, and
// applies it to what is in them. A rule is the machine's policy: a relabel of
// the machine (restorecon, an autorelabel) applies it again instead of taking
// the label away, and a file written later takes its folder's type, so the
// install is the one step that needs it. The update job's container has no
// policy tools of the host. An engine that confines no container (Docker's
// default) needs no label, and a machine without SELinux none either.
func (i Installer) labelForContainers(ctx context.Context) error {
	if i.Labels == nil || i.InJob {
		return nil
	}
	confines, err := i.Stack.ConfinesContainers(ctx)
	if err != nil {
		return Expected("container-engine-not-answering", fmt.Sprintf("%v. Check the container engine and run the install again.", err))
	}
	if !confines {
		return nil
	}
	folders := append(dataFoldersContainersRead(i.Layout), i.Layout.TrustedCertificateAuthoritiesDirectory())
	for index, folder := range folders {
		folders[index] = i.Machine.path(folder)
	}
	err = i.Labels.Label(ctx, folders...)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, selinuxrules.ErrNoSemanage):
		return Expected("semanage-missing", fmt.Sprintf(
			"This machine runs SELinux, so the folders the control plane's containers read (%s) need a label rule, and semanage, "+
				"which records it, is not installed. Install the package policycoreutils-python-utils (dnf install policycoreutils-python-utils) and run the install again.",
			strings.Join(folders, ", ")))
	default:
		return Unexpected("container-labels-not-recorded", fmt.Sprintf(
			"The SELinux label rule for the folders the control plane's containers read could not be recorded (%v). Nothing was started; run the install again, and report this message if it fails the same way.", err))
	}
}

// removeContainerLabelRules removes the rules labelForContainers recorded for
// the data folder, which goes with them. The trusted-certificate-authorities
// folder stays, and so does its rule.
func (u Uninstaller) removeContainerLabelRules(ctx context.Context) error {
	if u.Labels == nil {
		return nil
	}
	folders := dataFoldersContainersRead(u.Layout)
	for index, folder := range folders {
		folders[index] = u.Machine.path(folder)
	}
	if err := u.Labels.Remove(ctx, folders...); err != nil {
		return Expected("container-label-rules-not-removed", fmt.Sprintf(
			"The control plane is removed, but the SELinux label rules for its folders could not be removed (%v). "+
				"List them with semanage fcontext -l -C and remove each for %s with semanage fcontext -d.", err, u.Layout.DataDirectory()))
	}
	return nil
}
