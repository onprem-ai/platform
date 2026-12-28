// The commands that act on this machine's control plane, as root: install,
// update, uninstall, doctor and join-token (internal/controlplane does the
// work). An expected failure prints its reason and next step, in the
// project's message layout; one whose reason keeps an error report for
// support names the report's id as its message's Report line, and an
// unexpected one is a defect or a broken promise and writes an error report,
// whose id the error line names.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/container-admission-control/selinuxrules"
	"io"
	"os"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/errorreports"
)

// machineEnvironment is what the machine commands need beyond the sign-in's.
type machineEnvironment struct {
	layout  controlplane.Layout
	machine controlplane.Machine
	// engine is the container engine this machine records, or the one a
	// first install chooses.
	engine controlplane.ContainerEngine
	// stack is the control plane's stack on that engine; nil builds the
	// engine's adapter. The tests set a fake.
	stack engine.Stack
	// unit is the keeper's systemd unit; nil is the real one under /etc.
	unit controlplane.KeeperUnit
	// labels records the SELinux label rules; nil is the machine's policy.
	labels       controlplane.ContainerLabels
	isRoot       func() bool
	target       string
	addresses    func() []string
	distribution string
	// dial is the install's check that the published ports answer; nil
	// connects for real.
	dial func(ctx context.Context, address string) error
}

func defaultMachineEnvironment() machineEnvironment {
	layout, _ := controlplane.DefaultLayout()
	// A control plane installed before the data folder keeps its data in the
	// install directory until an install or update moves it.
	layout = controlplane.Machine{}.WhereTheDataIs(layout)
	return machineEnvironment{
		layout:       layout,
		engine:       machineContainerEngine(layout),
		isRoot:       func() bool { return os.Geteuid() == 0 },
		target:       controlplane.BuildTarget(),
		distribution: controlplane.DefaultSoftwareReleaseURL,
	}
}

// requireMachine refuses a machine command where it cannot run: an operating
// system the control plane is not installed on, or a user who is not root.
func requireMachine(environment controlPlaneEnvironmentValues, command string, stderr io.Writer) bool {
	if environment.machine.layout.Directory == "" {
		_, layoutErr := controlplane.DefaultLayout()
		_, _ = fmt.Fprintf(stderr, "\nError: %v; onprem-ai-ctl %s runs on the control plane's machine.\n", layoutErr, command)
		return false
	}
	if !environment.machine.isRoot() {
		_, _ = fmt.Fprintf(stderr, "\nError: onprem-ai-ctl %s writes %s and drives the container engine, so it must run as root: sudo onprem-ai-ctl %s\n",
			command, environment.machine.layout.Directory, command)
		return false
	}
	return true
}

// machineResult prints a machine command's failure in its class and answers
// the exit code: an expected failure its message, and the error report too
// when its reason keeps one for support (controlplane.ExpectedAndReported) --
// a failure whose message is the project's layout carries the report's id as
// its Report line, with the report's whereabouts and the command that writes
// it into a file as the lines under it, instead of a line after the message;
// an unexpected one its message and the error report it wrote.
func machineResult(err error, operation string, environment controlPlaneEnvironmentValues, stderr io.Writer) int {
	if err == nil {
		return 0
	}
	var failure *controlplane.Failure
	if errors.As(err, &failure) && failure.IsExpected {
		if failure.AlsoReported {
			// The report is written first, so the message can carry its id.
			answer := recordAndSubmit(environment, reportedFailure(operation, err, failure))
			if message := failure.Layout(); message != nil && answer.id != "" {
				reported := *message
				reported.Report = answer.reportBlock()
				_, _ = fmt.Fprintf(stderr, "\nError: %s\n", reported.Render())
				return 1
			}
			_, _ = fmt.Fprintf(stderr, "\nError: %s\n", failure.Message)
			_, _ = fmt.Fprintln(stderr, answer.line)
			return 1
		}
		_, _ = fmt.Fprintf(stderr, "\nError: %s\n", failure.Message)
		return 1
	}
	_, _ = fmt.Fprintf(stderr, "\nError: %s\n", errorreports.RedactText(err.Error(), 1000))
	_, _ = fmt.Fprintln(stderr, recordAndSubmit(environment, reportedFailure(operation, err, failure)).line)
	return 1
}

// reportedFailure is the error report of a machine command's failure: the
// message the operator saw, the refusal's code, and the line of record that
// carries the complete reason with its time.
func reportedFailure(operation string, err error, failure *controlplane.Failure) errorreports.Failure {
	code := ""
	var files []errorreports.File
	if failure != nil {
		code = failure.Code
		files = reportFiles(failure.Diagnostics)
	}
	return errorreports.Failure{
		Domain:             "control-plane-install",
		Operation:          operation,
		Message:            err.Error(),
		ExceptionClassName: code,
		StackTrace:         fmt.Sprintf("%s failed at %s: %v", operation, time.Now().UTC().Format(time.RFC3339), err),
		Files:              files,
	}
}

// reportFiles are a failed start's diagnostics as files of its error report.
func reportFiles(diagnostics []engine.DiagnosticFile) []errorreports.File {
	files := make([]errorreports.File, 0, len(diagnostics))
	for _, file := range diagnostics {
		files = append(files, errorreports.File(file))
	}
	return files
}

// parseFlags parses a machine command's flags, answering the exit code to
// return when it should stop (0 for --help, 2 for a usage error).
func parseFlags(flags *flag.FlagSet, args []string, usage string, stdout, stderr io.Writer) (int, bool) {
	flags.SetOutput(stderr)
	flags.Usage = func() { _, _ = fmt.Fprint(stdout, usage) }
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, false
		}
		_, _ = fmt.Fprint(stderr, usage)
		return 2, false
	}
	if flags.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "Unexpected arguments %v.\n\n%s", flags.Args(), usage)
		return 2, false
	}
	return 0, true
}

// stackOn is the control plane's stack in the environment's install
// directory on the environment's engine; inJob is true in the update job's
// container.
func (m machineEnvironment) stackOn(inJob bool) engine.Stack {
	if m.stack != nil {
		return m.stack
	}
	return m.engine.Stack(m.layout, inJob)
}

// stackFor is the stack of another layout of this machine (stackOn's, for
// layout): the one an install or update uses after it moved the data.
func (m machineEnvironment) stackFor(layout controlplane.Layout, inJob bool) engine.Stack {
	if m.stack != nil {
		return m.stack
	}
	return m.engine.Stack(layout, inJob)
}

// keeper is the unit that keeps the control plane running.
func (m machineEnvironment) keeper() controlplane.KeeperUnit {
	if m.unit != nil {
		return m.unit
	}
	return controlplane.SystemdKeeperUnit{}
}

// containerLabels records the SELinux label rules of the folders containers
// read.
func (m machineEnvironment) containerLabels() controlplane.ContainerLabels {
	if m.labels != nil {
		return m.labels
	}
	return selinuxrules.Rules{}
}

// machineContainerEngine is the container engine this machine's control plane
// runs on: the one its .env records, or, before the first install records one
// (and on a machine installed before the choice was recorded, which runs on
// Docker), the one the install would choose. An unreadable or unknown record
// is left to the command to refuse, with its reason: the docker command line
// then runs against Docker's default.
func machineContainerEngine(layout controlplane.Layout) controlplane.ContainerEngine {
	return containerEngineOf(layout, true)
}

// containerEngineOf is the engine layout's .env records; detect chooses one
// for a machine without a record (a first install), else Docker.
func containerEngineOf(layout controlplane.Layout, detect bool) controlplane.ContainerEngine {
	if layout.Directory == "" {
		return controlplane.ContainerEngine{}
	}
	recorded, err := controlplane.Machine{}.ReadEnvironment(layout.EnvironmentFile())
	if err == nil && len(recorded) > 0 {
		engine, _, engineErr := controlplane.RecordedContainerEngine(recorded)
		if engineErr == nil {
			return engine
		}
		return controlplane.ContainerEngine{}
	}
	if !detect {
		return controlplane.ContainerEngine{}
	}
	return controlplane.DetectContainerEngine(controlplane.SocketExists, controlplane.CommandExists)
}
