package rootprograms

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeRunner is the machine this program runs commands on: the staged new version of
// itself, started once to check itself, the label restoring the installer does, and the
// service manager being told to read the unit files this run wrote and to restart the
// services that use the programs it installed. A run issues no other commands, and
// every answer here is ready before the run starts, so a test never waits on anything
// it has to time: what it asserts afterwards is which commands were asked for, with
// which arguments, and in what order.
type fakeRunner struct {
	t *testing.T
	// selfCheckRefusal is what the staged version of this program answers with when it
	// will not start, in its own words. Empty, which is the ordinary case, is a
	// version that starts and says so.
	selfCheckRefusal string
	// labelRestoreFailure is what the relabelling answers with on a machine that will
	// not do it.
	labelRestoreFailure string
	// restartRefusal is what the service manager answers with when it will not restart
	// a service, in its own words.
	restartRefusal string
	// writeUnits is what the installed version of this program does when it is
	// asked to write the service units (--write-units): it stands for the version a
	// release carries, writing that release's units. Nil is a version from before
	// the flag existed, which refuses it the way the program refuses any argument it
	// does not know.
	writeUnits func() error
	// droppedUnits are the units a test's release no longer has, which the run
	// may disable and stop.
	droppedUnits []string
	// dockerSecurityOptions is what the machine's container daemon answers for
	// its security options; a test that names selinux here makes the runtime
	// one that confines containers.
	dockerSecurityOptions string
	// fileContextRules are this machine's persistent local SELinux
	// file-context rules, spec to label type: what semanage lists, and what
	// recording a rule adds to.
	fileContextRules map[string]string
	commands         [][]string
}

func newFakeRunner(t *testing.T) *fakeRunner {
	t.Helper()
	return &fakeRunner{t: t}
}

// Run answers one command, recording it first. A command nobody named an answer for
// fails the test where it happens: seeing which commands a run did not issue is half
// of what these tests assert, and an unexpected one is never silently tolerated.
func (f *fakeRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	command := append([]string{name}, args...)
	f.commands = append(f.commands, command)

	switch {
	// The staged program is written under a temporary name that carries its own
	// name in it, which is how a test recognises the staged version of this program
	// among the files of a run.
	case strings.Contains(name, selfUpdateProgram) && len(args) == 1 && args[0] == writeUnitsFlag:
		if f.writeUnits == nil {
			return "flag provided but not defined: -write-units\n", fmt.Errorf("exit status 2")
		}
		if err := f.writeUnits(); err != nil {
			return "Error: " + err.Error() + "\n", fmt.Errorf("exit status 1")
		}
		return "", nil
	case strings.Contains(name, selfUpdateProgram):
		if f.selfCheckRefusal != "" {
			return f.selfCheckRefusal + "\n", fmt.Errorf("exit status 1")
		}
		return "the configuration reads; releases are installed from https://distribution.example\n", nil
	case name == "docker" && len(args) == 3 && args[0] == "info" && args[1] == "--format":
		return f.dockerSecurityOptions, nil
	case name == "semanage" && len(args) > 1 && args[0] == "fcontext":
		if len(args) == 4 && args[1] == "-l" {
			var lines []string
			for spec, labelType := range f.fileContextRules {
				lines = append(lines, fmt.Sprintf("%-50s %-18s system_u:object_r:%s:s0 ", spec, "all files", labelType))
			}
			return strings.Join(lines, "\n"), nil
		}
		if len(args) == 5 && (args[1] == "-a" || args[1] == "-m") && args[2] == "-t" {
			if f.fileContextRules == nil {
				f.fileContextRules = map[string]string{}
			}
			f.fileContextRules[args[4]] = args[3]
			return "", nil
		}
		return "unexpected semanage " + strings.Join(args, " "), fmt.Errorf("exit status 2")
	case filepath.Base(name) == "restorecon":
		if f.labelRestoreFailure != "" {
			return f.labelRestoreFailure + "\n", fmt.Errorf("exit status 255")
		}
		return "", nil
	// The service manager is asked to read the unit files this run wrote, to
	// restart the services that use the programs it installed, and to stop a
	// service whose unit the release no longer has (a renamed program's earlier
	// unit, which a test names in droppedUnits). Anything else is no part of an
	// update, and is not answered here.
	case name == "systemctl" && len(args) == 3 && args[0] == "disable" && args[1] == "--now" && slices.Contains(f.droppedUnits, args[2]):
		return "", nil
	// A release that brings a root program with a watcher of its own starts
	// that watcher: directory-preparation's, which answers the request to
	// prepare a model weights directory; and its unit that prepares the
	// directories the node's containers read before every start of the node;
	// and the unit that hands the newest kdump kernel log to the node.
	case name == "systemctl" && len(args) == 3 && args[0] == "enable" && args[1] == "--now" &&
		(args[2] == "onprem-ai-directory-preparation.path" || args[2] == "onprem-ai-container-directories.service" ||
			args[2] == "onprem-ai-crash-kernel-log.service"):
		return "", nil
	case name == "systemctl" && len(args) > 0 && (args[0] == "daemon-reload" || args[0] == "restart"):
		if args[0] == "restart" && f.restartRefusal != "" {
			return f.restartRefusal + "\n", fmt.Errorf("exit status 1")
		}
		return "", nil
	default:
		f.t.Errorf("the run asked the machine to run %q, which it has no business running", strings.Join(command, " "))
		return "", fmt.Errorf("unexpected command")
	}
}

// selfChecks is every command that started the staged version of this program, each
// with the arguments it was given.
func (f *fakeRunner) selfChecks() [][]string {
	var checks [][]string
	for _, command := range f.commands {
		if strings.Contains(command[0], selfUpdateProgram) && command[len(command)-1] == selfCheckFlag {
			checks = append(checks, command)
		}
	}
	return checks
}

// labelRestores is every command that restored the SELinux labels of root's program
// directory, with the arguments the machine was asked to run them with.
func (f *fakeRunner) labelRestores() [][]string {
	var restores [][]string
	for _, command := range f.commands {
		if filepath.Base(command[0]) == "restorecon" {
			restores = append(restores, command)
		}
	}
	return restores
}

// serviceManagerCommands is every command the run asked of the service manager, each
// with the arguments it was given, in the order it asked. The order is the thing a
// test asserts: a restart issued before the reload restarts what the units described
// before this run wrote them.
func (f *fakeRunner) serviceManagerCommands() [][]string {
	var asked [][]string
	for _, command := range f.commands {
		if command[0] == "systemctl" {
			asked = append(asked, command)
		}
	}
	return asked
}

// everyCommand is every command the run issued, as one line each, for a test that
// says something about all of them at once.
func (f *fakeRunner) everyCommand() []string {
	lines := make([]string, 0, len(f.commands))
	for _, command := range f.commands {
		lines = append(lines, strings.Join(command, " "))
	}
	return lines
}
