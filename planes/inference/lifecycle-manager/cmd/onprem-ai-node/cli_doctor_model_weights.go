// The cached file set directory's SELinux label in the doctor report. L6 of
// docs/architecture/inference-node-file-layout.md gives the install the
// persistent container label rule and leaves this command the missing label:
// the operation that moves the cached file set directory through the control
// plane runs as the inference node's service account, which cannot record a
// rule or relabel, so the doctor names the label the directory is missing
// and the two commands that fix it from a root shell.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// containerFileLabel is the label an engine container may read when the
// container runtime enforces SELinux on containers — the literal the
// install's persistent rule (internal/installer) names.
const containerFileLabel = "container_file_t"

// The states of the model weights label row.
const (
	// doctorLabelNotApplicable: no Linux, no SELinux — the label is not a
	// thing this machine knows.
	doctorLabelNotApplicable = "not-applicable"
	// doctorLabelNotEnforced: SELinux is on, but the container runtime does
	// not confine containers, so no label is needed (Docker CE's default).
	doctorLabelNotEnforced = "not-enforced"
	// doctorLabelUndetermined: the machine or its runtime could not be read,
	// with the reason; the doctor states facts it holds, never guesses.
	doctorLabelUndetermined = "undetermined"
	// doctorLabelLabelled: the directory carries container_file_t.
	doctorLabelLabelled = "labelled"
	// doctorLabelMissing: the runtime confines containers and the directory
	// carries another label — no model can start from weights here.
	doctorLabelMissing = "missing"
)

// doctorCachedFileSetDirectoryLabelRow is the model weights label's row in the report.
type doctorCachedFileSetDirectoryLabelRow struct {
	Directory string `json:"directory"`
	State     string `json:"state"`
	// Label is the SELinux context found on the directory (present whenever
	// a label was read).
	Label string `json:"label,omitempty"`
	// Reason is the complete reason a determination could not be made.
	Reason string `json:"reason,omitempty"`
}

// doctorCachedFileSetDirectoryLabel checks the cached file set directory in effect
// against what this machine's SELinux and its container runtime demand.
// Only a machine with SELinux that confines containers needs the label;
// everything unreadable is undetermined with its reason, never a guess.
func doctorCachedFileSetDirectoryLabel(
	ctx context.Context, store *state.Store, settings config.Settings, dockerProbeTimeout time.Duration,
) doctorCachedFileSetDirectoryLabelRow {
	directory, err := resolveCachedFileSetDirectory(ctx, store, settings)
	if err != nil {
		return doctorCachedFileSetDirectoryLabelRow{State: doctorLabelUndetermined, Reason: err.Error()}
	}
	if runtime.GOOS != "linux" || !machineHasSELinux() {
		return doctorCachedFileSetDirectoryLabelRow{Directory: directory, State: doctorLabelNotApplicable}
	}
	enforces, reason := doctorRuntimeEnforcesSELinux(ctx, settings.Getenv, dockerProbeTimeout)
	if reason != "" {
		return doctorCachedFileSetDirectoryLabelRow{Directory: directory, State: doctorLabelUndetermined, Reason: reason}
	}
	if !enforces {
		return doctorCachedFileSetDirectoryLabelRow{Directory: directory, State: doctorLabelNotEnforced}
	}
	label, err := machineFileSELinuxLabel(directory)
	if err != nil {
		return doctorCachedFileSetDirectoryLabelRow{Directory: directory, State: doctorLabelUndetermined,
			Reason: fmt.Sprintf("could not read the label of %s: %v", directory, err)}
	}
	if selinuxLabelType(label) == containerFileLabel {
		return doctorCachedFileSetDirectoryLabelRow{Directory: directory, State: doctorLabelLabelled, Label: label}
	}
	return doctorCachedFileSetDirectoryLabelRow{Directory: directory, State: doctorLabelMissing, Label: label}
}

// machineHasSELinux is the machine fact the install asks the same way: the
// SELinux filesystem is mounted, whatever the mode.
func machineHasSELinux() bool {
	_, err := os.Stat("/sys/fs/selinux/enforce")
	return err == nil
}

// doctorRuntimeEnforcesSELinux asks the container runtime over the socket the
// node itself would use: a Docker started with --selinux-enabled (Fedora's
// moby-engine default) and a Podman socket on an SELinux machine both list
// the selinux security option in their info. An unreachable runtime answers
// the question with its complete reason, which is why this is not the
// installer's predicate probe: the doctor must say it does not know rather
// than call a label missing it cannot prove.
func doctorRuntimeEnforcesSELinux(ctx context.Context, getenv func(string) string, timeout time.Duration) (bool, string) {
	socket := containers.ResolveSocket(getenv)
	if socket == "" {
		return false, "no Docker socket is configured on this node, so its container runtime cannot be asked"
	}
	client, err := containers.Dial(socket, timeout)
	if err != nil {
		return false, fmt.Sprintf("the container runtime at %s is not reachable: %v", socket, err)
	}
	defer client.Close()
	facts, err := client.DaemonFacts(ctx)
	if err != nil {
		return false, fmt.Sprintf("the container runtime at %s refused to report its security options: %v", socket, err)
	}
	return runtimeEnforcesSELinux(facts), ""
}

// runtimeEnforcesSELinux reads the runtime's security options for the
// selinux entry: Docker lists it only when its daemon runs with
// --selinux-enabled; Podman lists it on any machine where SELinux is on.
func runtimeEnforcesSELinux(facts containers.DaemonFacts) bool {
	for _, option := range facts.SecurityOptions {
		if strings.Contains(option, "name=selinux") {
			return true
		}
	}
	return false
}

// machineFileSELinuxLabel reads a file's SELinux context straight from the
// filesystem (the security.selinux extended attribute): what the container
// is refused or allowed depends on that label, not on the rule the policy
// would apply at the next relabel.
func machineFileSELinuxLabel(path string) (string, error) {
	buffer := make([]byte, 1024)
	size, err := unix.Getxattr(path, "security.selinux", buffer)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(buffer[:size]), "\x00"), nil
}

// selinuxLabelType is the type field of a security context
// (user:role:type[:range]), the part the read decision turns on; a context
// that does not carry one is returned as read.
func selinuxLabelType(label string) string {
	fields := strings.Split(label, ":")
	if len(fields) >= 3 {
		return fields[2]
	}
	return label
}

// doctorCachedFileSetDirectoryLabelLines is the degraded outcome's cause for a missing
// label: what the directory carries, what containers may read here, why that
// ends every model start from these weights, and the two root commands —
// the rule and the relabel — that fix it permanently. The move through the
// control plane cannot run them: it runs as the inference node's service
// account, which may not relabel.
func doctorCachedFileSetDirectoryLabelLines(label doctorCachedFileSetDirectoryLabelRow) []string {
	if label.State != doctorLabelMissing {
		return nil
	}
	found := label.Label
	if found == "" {
		found = "no label"
	}
	return []string{fmt.Sprintf(
		"  - the cached file set directory %s carries the label %s, but the container runtime here lets containers read "+
			"only files labelled %s, so no model can start from these weights. Record a persistent rule and apply it from a "+
			"root shell:\n"+
			"      sudo semanage fcontext -a -t %s '%s'\n"+
			"      sudo restorecon -R %s",
		label.Directory, found, containerFileLabel, containerFileLabel,
		filepath.Clean(label.Directory)+"(/.*)?", label.Directory)}
}
