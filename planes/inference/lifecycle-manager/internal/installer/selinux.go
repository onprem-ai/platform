// The model weights label an enforcing container runtime needs, the rule
// that makes it persistent and the removal of that rule:
// docs/architecture/inference-node-file-layout.md, L6. Only root may record
// an SELinux rule or relabel files, so the installer (root) sets the rule up
// and the uninstall takes it down; the control-plane operation that moves the
// weights directory runs as the service account and cannot, which L6 leaves
// to the doctor to name.

package installer

import (
	"context"
	"errors"
	directorypreparation "github.com/onprem-ai/platform/planes/inference/directory-preparation"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/dcgm"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"os/exec"
	"strings"
)

// ContainerReadDirectories are the node's own directories its containers
// mount, each of which a container runtime that enforces SELinux on
// containers must be allowed to read: the model weights, the deployment plans
// (a plan's container files are mounted from there), and the GPU health
// monitoring exporter's counters file. The install labels them, so does every
// removal of the node's data, and the container directories unit makes them
// the service account's with that label before every start of the node.
func ContainerReadDirectories(dataDirectory string) []string {
	return []string{
		modelweights.DefaultDirectory(dataDirectory),
		deploymentplans.NewStore(dataDirectory).Directory(),
		dcgm.CountersDirectory(dataDirectory),
	}
}

const (
	// containerFileLabel is the SELinux label an engine container may read
	// when the runtime enforces SELinux on containers.
	containerFileLabel = "container_file_t"
	// selinuxSecurityOption is how an enforcing container runtime announces
	// itself in its info's security options: Docker lists it only when it was
	// started with --selinux-enabled (the default of Fedora's moby-engine);
	// Podman's compatibility socket reports the same option on any SELinux
	// machine, because Podman enforces it there always.
	selinuxSecurityOption = "name=selinux"
)

// containerFileContextSpec is the file-context rule that maps a directory
// and everything below it to the container label. It is written to the
// machine's SELinux policy with semanage and survives every later relabel.
// directory-preparation records the rule for a moved directory, so both use
// its one definition, the path escaped: the uninstall finds either rule.
func containerFileContextSpec(directory string) string {
	return directorypreparation.ContainerFileContextSpec(directory)
}

// containerRuntimeEnforcesSELinux says whether the container runtime on this
// machine confines the containers it starts. Docker does only when its daemon
// was started with --selinux-enabled and says so in its security options; a
// machine without Docker that has Podman runs every container through it, and
// Podman confines containers on any machine with SELinux. A machine with
// neither confines nothing.
//
// A Docker that is installed but does not answer is not an answer: on Fedora
// and RHEL the daemon is often installed and not yet started, and that is the
// enforcing machine the label exists for. Skipping it would leave every model
// start failing later with what looks like a permission problem, so the
// install stops here with Docker's own words and the next step.
func (i *Installer) containerRuntimeEnforcesSELinux(ctx context.Context) (bool, error) {
	// Podman confines containers on any machine with SELinux: a node that
	// runs on it needs the label, whatever any docker command answers.
	if engine, err := i.ContainerEngine(); err == nil && engine == config.EnginePodman {
		return true, nil
	}
	output, err := i.run(ctx, "docker", "info", "--format", "{{ json .SecurityOptions }}")
	if err == nil {
		return strings.Contains(output, selinuxSecurityOption), nil
	}
	// Podman confines containers on any machine with SELinux, so a machine
	// that has it needs the label whatever Docker answers: often the docker
	// command there is Podman's own compatibility wrapper.
	if _, podmanErr := i.run(ctx, "podman", "version"); podmanErr == nil {
		return true, nil
	}
	if !errors.Is(err, exec.ErrNotFound) {
		return false, expected("container-runtime-not-answering",
			"this machine runs SELinux, so the install must ask Docker whether it confines containers before it "+
				"labels the model weights, and Docker did not answer: %s. Start Docker (sudo systemctl enable --now docker), "+
				"then run the install again.", commandReason(output, err))
	}
	return false, nil
}

// fileContextRule is one persistent file-context rule this machine's
// administrator recorded, as `semanage fcontext -l -C -n` lists it.
type fileContextRule struct {
	// labelType is the type of the label the rule gives, container_file_t
	// for the one this installer records.
	labelType string
}

// localFileContextRule asks the machine's policy for the persistent rule
// recorded for spec, and says whether there is one. The installer asks before
// it adds and before it removes, rather than reading the answer of an add or
// a delete: semanage answers an existing rule differently from one release to
// the next (an add refused with "already defined" until 3.6, an add that
// modifies the rule and succeeds from 3.7 on), and the list of local rules
// reads the same in every release that ships the tool.
//
// The list prints one rule per line: the spec padded to a column, the file
// type, and the label ("<spec>  all files  system_u:object_r:<type>:s0").
func (i *Installer) localFileContextRule(ctx context.Context, spec string) (fileContextRule, bool, error) {
	output, err := i.run(ctx, "semanage", "fcontext", "-l", "-C", "-n")
	if err != nil {
		return fileContextRule{}, false, &semanageError{output: output, err: err}
	}
	for _, line := range strings.Split(output, "\n") {
		if !strings.HasPrefix(line, spec+" ") {
			continue
		}
		fields := strings.Fields(line)
		label := strings.Split(fields[len(fields)-1], ":")
		rule := fileContextRule{}
		if len(label) >= 3 {
			rule.labelType = label[2]
		}
		return rule, true, nil
	}
	return fileContextRule{}, false, nil
}

// semanageError is a semanage run that did not answer, with its own words.
type semanageError struct {
	output string
	err    error
}

func (e *semanageError) Error() string { return commandReason(e.output, e.err) }

func (e *semanageError) Unwrap() error { return e.err }

// LabelCachedFileSetDirectory gives the cached file set directory the label
// engine containers may read, and keeps it across relabels through a
// persistent file-context rule. A machine without SELinux, and a machine
// whose runtime does not confine containers, need no label and are left
// untouched (L6): Docker CE's default is that machine.
//
// The directory is created first, owned by the service account like every
// directory of its own, so the rule finds a directory that exists from here
// on: files created under a labelled directory inherit its label, and this
// install's restorecon afterwards has whatever an earlier run downloaded to
// work on. Without semanage the install stops here: a weights directory the
// containers cannot read would only fail later, per model, with the reason
// read as a permissions problem.
//
// The label is applied on every run, also when the rule is recorded already:
// a rule labels only what is created after it under a labelled parent, and a
// directory recreated by another path (a reset of the node's data, a copy)
// keeps the label of where it was made. relabelRecursively decides how far
// the run walks: the small directories completely, the model weights only at
// their top, where the files below inherit from it. rerun names the command
// the operator runs again once a missing semanage is installed ("the install",
// "the connect", ...).
func (i *Installer) LabelCachedFileSetDirectory(ctx context.Context, directory string, relabelRecursively bool, rerun string) error {
	matters, err := i.containerLabelMatters(ctx)
	if err != nil {
		return err
	}
	if !matters {
		return nil
	}
	i.say("Labelling %s as %s for containers", directory, containerFileLabel)
	if err := i.EnsureServiceOwnedDirectory(ctx, directory); err != nil {
		return err
	}
	ruleChanged, err := i.recordContainerLabelRule(ctx, directory, rerun)
	if err != nil {
		return err
	}
	// A rule alone labels nothing that already exists; restorecon applies it.
	// A new or changed rule relabels everything below; a rule recorded before
	// relabels as far as relabelRecursively says (re-walking terabytes of
	// weights whose labels are right takes hours, so their top is enough).
	arguments := []string{i.path(directory)}
	if ruleChanged || relabelRecursively {
		arguments = append([]string{"-R"}, arguments...)
	}
	if output, err := i.run(ctx, "restorecon", arguments...); err != nil {
		return defect("cached-file-set-directory-label-not-applied",
			"the label rule for %s was recorded, but the label could not be applied to what is already there: %s.",
			directory, commandReason(output, err))
	}
	return nil
}

// fileContextNotDefined is how semanage words the deletion of a rule that is
// not recorded ("ValueError: File context for <spec> is not defined", exit
// status 1), in every release from 2.9 on.
const fileContextNotDefined = "is not defined"

// EnsureCachedFileSetDirectoryRule records the persistent rule that maps the
// cached file set directory and everything below it to the label containers
// may read, and touches nothing else: no directory is created, no label is
// applied. It is the step an update runs as root, before the switch: the
// release it switches to renames the model weights directory to this name at
// its first start, and the files keep their labels through the rename, so on
// a node that updated instead of installing fresh only the rule a later
// relabel of the whole machine reads is missing. Nothing to do when this
// machine runs no SELinux, when its runtime confines no containers, or when
// the rule is recorded already.
func (i *Installer) EnsureCachedFileSetDirectoryRule(ctx context.Context, directory string) error {
	matters, err := i.containerLabelMatters(ctx)
	if err != nil {
		return err
	}
	if !matters {
		return nil
	}
	i.say("Recording the container label rule for %s", directory)
	_, err = i.recordContainerLabelRule(ctx, directory, "the update")
	return err
}

// containerLabelMatters says whether this machine's policy and container
// runtime make the container label something to record at all.
func (i *Installer) containerLabelMatters(ctx context.Context) (bool, error) {
	if i.layout.OS != "linux" || !i.selinuxEnabled() {
		return false, nil
	}
	enforces, err := i.containerRuntimeEnforcesSELinux(ctx)
	if err != nil {
		return false, err
	}
	return enforces, nil
}

// recordContainerLabelRule records the persistent rule for one directory,
// answering whether it changed one. rerun names the command the operator
// runs again once a missing semanage is installed.
func (i *Installer) recordContainerLabelRule(ctx context.Context, directory, rerun string) (bool, error) {
	spec := containerFileContextSpec(directory)
	// A rule an earlier release recorded without escaping the path is the
	// directory's rule too: it is kept, never doubled by a second one.
	for _, earlier := range directorypreparation.ContainerFileContextSpecs(directory)[1:] {
		if rule, recorded, err := i.localFileContextRule(ctx, earlier); err == nil && recorded && rule.labelType == containerFileLabel {
			return false, nil
		}
	}
	rule, recorded, err := i.localFileContextRule(ctx, spec)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return false, expected("semanage-missing",
				"the container runtime on this machine enforces SELinux on containers, so the model weights need the "+
					"label containers are allowed to read, and this distribution has no semanage to record that rule. "+
					"Install the package policycoreutils-python-utils (python3-policycoreutils on Fedora), then run %s again.", rerun)
		}
		return false, defect("cached-file-set-directory-label-rules-not-listed",
			"the label rules recorded on this machine could not be listed to look for the one for %s: %s.", directory, err)
	}
	if recorded && rule.labelType == containerFileLabel {
		return false, nil
	}
	action := "-a"
	if recorded {
		// A rule for this directory with another label: change it.
		action = "-m"
	}
	if output, err := i.run(ctx, "semanage", "fcontext", action, "-t", containerFileLabel, spec); err != nil {
		return false, defect("cached-file-set-directory-label-rule-not-added",
			"the label rule for %s could not be recorded: %s.", directory, commandReason(output, err))
	}
	return true, nil
}

// RemoveCachedFileSetFileContext removes the persistent label rule
// LabelCachedFileSetDirectory added, for every directory named: the default
// weights directory of each data directory this node could have used, and
// the directory in effect when the operator had moved it. No rule is the
// state this step wants: a machine without SELinux or without enforcement
// never got one, a moved directory never gets one, and a partial uninstall
// runs again to completion. So the removal asks the machine for the rule
// first and deletes only the one it finds.
func (i *Installer) RemoveCachedFileSetFileContext(ctx context.Context, directories []string) error {
	if i.layout.OS != "linux" || !i.selinuxEnabled() {
		return nil
	}
	seen := map[string]bool{}
	for _, directory := range directories {
		if directory == "" || seen[directory] {
			continue
		}
		seen[directory] = true
		for _, spec := range directorypreparation.ContainerFileContextSpecs(directory) {
			if err := i.removeFileContextRule(ctx, directory, spec); err != nil {
				return err
			}
		}
	}
	return nil
}

// removeFileContextRule deletes one spec's rule for directory, when the machine
// has it recorded: the escaped spec, or the one an earlier release recorded
// without escaping the path.
func (i *Installer) removeFileContextRule(ctx context.Context, directory, spec string) error {
	_, recorded, err := i.localFileContextRule(ctx, spec)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			// No semanage: no rule of ours can be here, because the
			// install on a machine that needs one stops until the tool
			// is installed.
			i.say("semanage is not installed, so no container label rule for %s can need removing", directory)
			return nil
		}
		return expected("cached-file-set-directory-label-rules-not-listed",
			"the label rules recorded on this machine could not be listed to look for the one for %s: %s. "+
				"List them by hand (sudo semanage fcontext -l -C), remove the rule for '%s' if it is there "+
				"(sudo semanage fcontext -d '%s'), then run the command again.",
			directory, err, spec, spec)
	}
	if !recorded {
		return nil
	}
	output, err := i.run(ctx, "semanage", "fcontext", "-d", spec)
	if err != nil {
		if strings.Contains(output, fileContextNotDefined) {
			// Gone between the list and the delete: the nothing this
			// removal wants.
			return nil
		}
		return expected("cached-file-set-directory-label-rule-not-removed",
			"the container label rule for %s could not be removed: %s. Remove it by hand "+
				"(sudo semanage fcontext -d '%s'), then run the command again.",
			directory, commandReason(output, err), spec)
	}
	i.say("Removed the container label rule for %s", directory)
	return nil
}
