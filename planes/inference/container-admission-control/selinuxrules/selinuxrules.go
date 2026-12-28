// Package selinuxrules records the persistent SELinux file-context rules that
// let containers read a directory of the host, the one way every program of
// the platform gives a directory that label (inference-node-file-layout.md,
// L6). A rule, recorded with semanage, maps a directory and everything below
// it to the type containers read; restorecon applies it to what exists, files
// created later take their directory's type, and a relabel of the whole
// machine reads the rule again.
package selinuxrules

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// ContainerLabelType is the SELinux type a container may read.
const ContainerLabelType = "container_file_t"

// Spec is the file-context rule that maps a directory and everything below it
// to the container label, as semanage records it. The spec is a regular
// expression, so every metacharacter of the path is escaped: a path with "."
// or ".*" names that one directory, never a wider tree.
func Spec(directory string) string {
	return regexp.QuoteMeta(filepath.Clean(directory)) + "(/.*)?"
}

// Specs are the specs a rule for directory may be recorded under: the escaped
// one above, and the path as it is, which releases before the escaping
// recorded. Looking a rule up, or deleting it, tries both; a new rule is always
// the escaped one. A path without regular-expression characters has one spec.
func Specs(directory string) []string {
	escaped := Spec(directory)
	plain := filepath.Clean(directory) + "(/.*)?"
	if plain == escaped {
		return []string{escaped}
	}
	return []string{escaped, plain}
}

// ErrNoSemanage says the machine runs SELinux and has no semanage: the package
// policycoreutils-python-utils (python3-policycoreutils on Fedora) provides it.
var ErrNoSemanage = errors.New("this machine runs SELinux and has no semanage to record a label rule: " +
	"install the package policycoreutils-python-utils (python3-policycoreutils on Fedora)")

// ErrNotListed says semanage could not list the rules recorded on this
// machine, so nothing was added or removed.
var ErrNotListed = errors.New("the SELinux label rules recorded on this machine could not be listed")

// Rules runs semanage and restorecon on this machine.
type Rules struct {
	// Run runs a program and answers its combined output; nil runs it for
	// real. The tests replace it.
	Run func(ctx context.Context, program string, arguments ...string) (string, error)
	// Enabled says whether the machine runs SELinux; nil reads selinuxfs.
	Enabled func() bool
}

// selinuxEnforceFile exists while the kernel runs SELinux, enforcing or
// permissive.
const selinuxEnforceFile = "/sys/fs/selinux/enforce"

func (r Rules) enabled() bool {
	if r.Enabled != nil {
		return r.Enabled()
	}
	_, err := os.Stat(selinuxEnforceFile)
	return err == nil
}

func (r Rules) run(ctx context.Context, program string, arguments ...string) (string, error) {
	if r.Run != nil {
		return r.Run(ctx, program, arguments...)
	}
	path, err := exec.LookPath(program)
	if err != nil {
		return "", err
	}
	output, err := exec.CommandContext(ctx, path, arguments...).CombinedOutput() //nolint:gosec // semanage and restorecon with this package's own arguments
	return string(output), err
}

// Label records the rule for each directory and applies it to the directory
// and everything in it. restorecon runs with -F, so the whole context is the
// rule's, the shared level s0 included: a file a container labelled for itself
// alone (a private level such as s0:c124,c967) is readable to every container
// again. It never follows a link. A machine without SELinux is left as it is;
// a directory that does not exist yet gets the rule, and its label once it is
// made under a labelled parent or by the next Label.
func (r Rules) Label(ctx context.Context, directories ...string) error {
	if !r.enabled() {
		return nil
	}
	for _, directory := range directories {
		if _, err := r.Record(ctx, directory); err != nil {
			return err
		}
		if _, err := os.Lstat(directory); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if output, err := r.run(ctx, "restorecon", "-R", "-F", directory); err != nil {
			return fmt.Errorf("the SELinux label rule for %s was recorded, but restorecon could not apply it: %s", directory, reason(output, err))
		}
	}
	return nil
}

// Record records the rule for directory and applies nothing, answering whether
// it added or changed one. It asks the machine's policy first and acts only on a missing rule or one
// with another label: semanage answers an existing rule differently from one
// release to the next (an add refused with "already defined" until 3.6, an add
// that modifies the rule from 3.7 on), and its list reads the same in all.
func (r Rules) Record(ctx context.Context, directory string) (bool, error) {
	spec := Spec(directory)
	action := "-a"
	for _, candidate := range Specs(directory) {
		labelType, recorded, err := r.lookup(ctx, candidate)
		if err != nil {
			return false, err
		}
		if recorded && labelType == ContainerLabelType {
			return false, nil
		}
		if recorded && candidate == spec {
			action = "-m"
		}
	}
	if output, err := r.run(ctx, "semanage", "fcontext", action, "-t", ContainerLabelType, spec); err != nil {
		return false, fmt.Errorf("could not record the SELinux label rule for %s (semanage fcontext %s -t %s '%s'): %s",
			directory, action, ContainerLabelType, spec, reason(output, err))
	}
	return true, nil
}

// fileContextNotDefined is how semanage words the deletion of a rule that is
// not recorded ("ValueError: File context for <spec> is not defined"), in every
// release from 2.9 on.
const fileContextNotDefined = "is not defined"

// Remove deletes the rules Label recorded for each directory (RemoveRule). Labels
// on files are left as they are. Without semanage no rule can be there, because
// Label refuses to run without it.
func (r Rules) Remove(ctx context.Context, directories ...string) error {
	if !r.enabled() {
		return nil
	}
	for _, directory := range directories {
		if _, err := r.RemoveRule(ctx, directory); err != nil && !errors.Is(err, ErrNoSemanage) {
			return err
		}
	}
	return nil
}

// RemoveRule deletes the rule for directory under either spec, and only one the
// machine has: no rule is the state it wants. It answers whether it deleted one.
func (r Rules) RemoveRule(ctx context.Context, directory string) (bool, error) {
	removed := false
	for _, spec := range Specs(directory) {
		_, recorded, err := r.lookup(ctx, spec)
		if err != nil {
			return removed, err
		}
		if !recorded {
			continue
		}
		output, err := r.run(ctx, "semanage", "fcontext", "-d", spec)
		if err != nil && !strings.Contains(output, fileContextNotDefined) {
			return removed, &RemoveError{Directory: directory, Spec: spec, Reason: reason(output, err)}
		}
		removed = removed || err == nil
	}
	return removed, nil
}

// RemoveError is a rule semanage did not delete: Spec is the rule as the
// machine recorded it, which the command to delete it by hand names.
type RemoveError struct {
	Directory string
	Spec      string
	Reason    string
}

func (e *RemoveError) Error() string {
	return fmt.Sprintf("could not remove the SELinux label rule for %s (semanage fcontext -d '%s'): %s", e.Directory, e.Spec, e.Reason)
}

// lookup finds the persistent rule recorded for spec in `semanage fcontext -l
// -C -n`: one rule per line, the spec, the file type, and the label
// ("<spec>  all files  system_u:object_r:<type>:s0").
func (r Rules) lookup(ctx context.Context, spec string) (string, bool, error) {
	output, err := r.run(ctx, "semanage", "fcontext", "-l", "-C", "-n")
	if errors.Is(err, exec.ErrNotFound) {
		return "", false, ErrNoSemanage
	}
	if err != nil {
		return "", false, fmt.Errorf("%w (semanage fcontext -l -C): %s", ErrNotListed, reason(output, err))
	}
	for _, line := range strings.Split(output, "\n") {
		if !strings.HasPrefix(line, spec+" ") {
			continue
		}
		fields := strings.Fields(line)
		label := strings.Split(fields[len(fields)-1], ":")
		if len(label) >= 3 {
			return label[2], true, nil
		}
		return "", true, nil
	}
	return "", false, nil
}

// reason is a command's own words with its exit status, or its error when it
// said nothing.
func reason(output string, err error) string {
	if text := strings.TrimSpace(output); text != "" {
		return text + " (" + err.Error() + ")"
	}
	return err.Error()
}
