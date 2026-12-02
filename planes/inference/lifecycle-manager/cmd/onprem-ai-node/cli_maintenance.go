// The operator-facing `onprem-ai-node maintenance` command: start, end or
// show this inference node's maintenance on the machine itself. It reaches the
// running node through its health and status socket, so it runs the same
// controller the control plane's Start/End maintenance does, and the control
// plane sees and can end a maintenance started here.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/user"
	"strings"
	"syscall"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/diagnostics"
)

const maintenanceUsage = "Usage: onprem-ai-node maintenance start [--note TEXT] [--grace-period 3m]\n" +
	"       onprem-ai-node maintenance end\n" +
	"       onprem-ai-node maintenance status\n" +
	"  'start' stops this inference node taking work: it pauses its model downloads now, starts no new model or\n" +
	"  job, and lets running models serve and running jobs (benchmarks) finish until the grace period ends\n" +
	"  (default 3m); then it stops them. The models stay deployed. Maintenance stays across restarts.\n" +
	"  'end' makes it take work again: it starts its deployed models and continues the paused downloads.\n" +
	"  A job stopped by maintenance is not run again.\n" +
	"  'status' shows the phase, the reason, the note, who asked and since when.\n" +
	"  The control plane shows the same maintenance (Servers) and can end it too. Needs the running service."

// maintenanceRequestTimeout bounds one command: an end waits until the
// models' starts are under way.
const maintenanceRequestTimeout = 2 * time.Minute

func runMaintenanceCommand(settings config.Settings, args []string) int {
	return runMaintenanceCommandWith(settings, args, os.Stdout, currentUserName)
}

func runMaintenanceCommandWith(settings config.Settings, args []string, output io.Writer, userName func() string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, maintenanceUsage)
		return 2
	}
	switch args[0] {
	case "help", "--help", "-h":
		_, _ = fmt.Fprintln(output, maintenanceUsage)
		return 0
	case "status":
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, maintenanceUsage)
			return 2
		}
		return runCLICommand("onprem-ai-node maintenance status", func() (int, error) {
			return maintenanceStatus(settings, output)
		})
	case "end":
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, maintenanceUsage)
			return 2
		}
		return runCLICommand("onprem-ai-node maintenance end", func() (int, error) {
			return maintenanceCommand(settings, output, diagnostics.MaintenanceCommand{Command: "end", User: userName()})
		})
	case "start":
		flags := flag.NewFlagSet("onprem-ai-node maintenance start", flag.ContinueOnError)
		flags.SetOutput(os.Stderr)
		note := flags.String("note", "", "why the node is in maintenance, shown on the control plane (cropped at 500 characters)")
		grace := flags.Duration("grace-period", 0,
			"how long running models serve and running jobs run before they are stopped (default 3m)")
		if err := flags.Parse(args[1:]); err != nil {
			return 2
		}
		if flags.NArg() != 0 {
			fmt.Fprintln(os.Stderr, maintenanceUsage)
			return 2
		}
		// Not given: the node's own default applies, the one the control plane's
		// start uses too.
		var graceSeconds *float64
		flags.Visit(func(given *flag.Flag) {
			if given.Name == "grace-period" {
				seconds := grace.Seconds()
				graceSeconds = &seconds
			}
		})
		return runCLICommand("onprem-ai-node maintenance start", func() (int, error) {
			return maintenanceCommand(settings, output, diagnostics.MaintenanceCommand{
				Command: "start", Note: *note, GracePeriodSeconds: graceSeconds, User: userName(),
			})
		})
	}
	fmt.Fprintln(os.Stderr, maintenanceUsage)
	return 2
}

// currentUserName is who ran the command: the user behind sudo when run with
// it, as the system reports it.
func currentUserName() string {
	if sudoUser := os.Getenv("SUDO_USER"); sudoUser != "" {
		return sudoUser
	}
	if current, err := user.Current(); err == nil {
		return current.Username
	}
	return ""
}

// errServiceNotAnswering is the expected failure of a command while the
// node's service does not run or is still starting: the operator starts it,
// or waits; nothing is broken.
type errServiceNotAnswering struct{ message string }

func (e *errServiceNotAnswering) Error() string { return e.message }

// maintenanceFailureExit prints an expected failure as the operator's next
// step and writes no error report; any other failure goes to the caller's
// report path.
func maintenanceFailureExit(err error) (int, error) {
	var notAnswering *errServiceNotAnswering
	if errors.As(err, &notAnswering) {
		fmt.Fprintln(os.Stderr, "Error: "+notAnswering.message)
		return 1, nil
	}
	return 1, err
}

func maintenanceStatus(settings config.Settings, output io.Writer) (int, error) {
	answer, status, err := callMaintenance(settings, http.MethodGet, diagnostics.MaintenanceStatusPath, nil)
	if err != nil {
		return maintenanceFailureExit(err)
	}
	if answer.Error != nil {
		if answer.Error.Code == diagnostics.MaintenanceNotReadyCode {
			return maintenanceFailureExit(&errServiceNotAnswering{message: answer.Error.Message})
		}
		return 1, fmt.Errorf("the inference node did not answer its maintenance (HTTP %d, %s): %s",
			status, answer.Error.Code, answer.Error.Message)
	}
	return 0, printMaintenance(output, answer.Maintenance)
}

func maintenanceCommand(settings config.Settings, output io.Writer, command diagnostics.MaintenanceCommand) (int, error) {
	body, err := json.Marshal(command)
	if err != nil {
		return 1, err
	}
	answer, _, err := callMaintenance(settings, http.MethodPost, diagnostics.MaintenanceRequestPath, body)
	if err != nil {
		return maintenanceFailureExit(err)
	}
	if answer.Error != nil {
		_, _ = fmt.Fprintf(output, "Refused (%s): %s\n", answer.Error.Code, answer.Error.Message)
		if len(answer.Maintenance) > 0 {
			_ = printMaintenance(output, answer.Maintenance)
		}
		return 1, nil
	}
	return 0, printMaintenance(output, answer.Maintenance)
}

// maintenanceCallFailure is why the node's socket did not answer, in the
// operator's next step: the service does not run (start it), or this user may
// not use it (sudo). Anything else (a timeout, a broken answer) is no state
// the operator caused, and goes to the error report with its cause.
func maintenanceCallFailure(socketPath string, err error) error {
	switch {
	case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ECONNREFUSED):
		return &errServiceNotAnswering{message: fmt.Sprintf(
			"the inference node service does not run on this machine (%s did not answer: %v). "+
				"Start it with sudo onprem-ai-node start, then run the command again.", socketPath, err)}
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return &errServiceNotAnswering{message: fmt.Sprintf(
			"this user may not reach the inference node service (%s: %v). Run the command with sudo.", socketPath, err)}
	}
	return fmt.Errorf("the inference node service did not answer the maintenance command on %s: %w", socketPath, err)
}

func callMaintenance(settings config.Settings, method, path string, body []byte) (diagnostics.MaintenanceAnswer, int, error) {
	socketPath := diagnostics.SocketPath(settings.InferenceNodeDataDirectory)
	ctx, cancel := context.WithTimeout(context.Background(), maintenanceRequestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, diagnostics.URL(path), bytes.NewReader(body))
	if err != nil {
		return diagnostics.MaintenanceAnswer{}, 0, err
	}
	response, err := diagnostics.Client(socketPath, maintenanceRequestTimeout).Do(request)
	if err != nil {
		return diagnostics.MaintenanceAnswer{}, 0, maintenanceCallFailure(socketPath, err)
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 256*1024))
	if err != nil {
		return diagnostics.MaintenanceAnswer{}, response.StatusCode, fmt.Errorf("could not read the maintenance answer from %s: %w", socketPath, err)
	}
	var answer diagnostics.MaintenanceAnswer
	if err := json.Unmarshal(raw, &answer); err != nil {
		return diagnostics.MaintenanceAnswer{}, response.StatusCode, fmt.Errorf(
			"the maintenance answer from %s (HTTP %d) is not readable: %w: %s", socketPath, response.StatusCode, err,
			strings.TrimSpace(string(raw)))
	}
	return answer, response.StatusCode, nil
}

func printMaintenance(output io.Writer, encoded json.RawMessage) error {
	if len(encoded) == 0 {
		return errors.New("the inference node answered without its maintenance")
	}
	maintenance := &platformv1.NodeMaintenance{}
	if err := protojson.Unmarshal(encoded, maintenance); err != nil {
		return fmt.Errorf("the maintenance the inference node answered is not readable: %w", err)
	}
	for _, line := range maintenanceLines(maintenance) {
		_, _ = fmt.Fprintln(output, line)
	}
	return nil
}

// maintenanceLines is the maintenance for the operator, one fact per line.
func maintenanceLines(maintenance *platformv1.NodeMaintenance) []string {
	switch maintenance.GetPhase() {
	case platformv1.MaintenancePhase_MAINTENANCE_PHASE_ACCEPTING_WORK, platformv1.MaintenancePhase_MAINTENANCE_PHASE_UNSPECIFIED:
		return []string{"Phase:      accepting work"}
	}
	phase := "in maintenance"
	if maintenance.GetPhase() == platformv1.MaintenancePhase_MAINTENANCE_PHASE_ENTERING_MAINTENANCE {
		phase = "entering maintenance"
	}
	lines := []string{
		"Phase:      " + phase,
		"Reason:     " + maintenanceReasonWords(maintenance.GetReason()),
		"Requested:  " + maintenanceRequesterWords(maintenance.GetRequester()),
	}
	note := maintenance.GetNote()
	if note == "" {
		note = "none"
	}
	lines = append(lines, "Note:       "+note)
	lines = append(lines, "Since:      "+maintenance.GetChangedAt().AsTime().UTC().Format("2006-01-02 15:04:05 UTC"))
	if maintenance.GetGracePeriodEndsAt() != nil {
		lines = append(lines, "Stops work: "+maintenance.GetGracePeriodEndsAt().AsTime().UTC().Format("2006-01-02 15:04:05 UTC"))
	}
	return lines
}

func maintenanceReasonWords(reason platformv1.MaintenanceReason) string {
	switch reason {
	case platformv1.MaintenanceReason_MAINTENANCE_REASON_OPERATOR_REQUESTED:
		return "requested by an operator"
	case platformv1.MaintenanceReason_MAINTENANCE_REASON_SOFTWARE_UPDATE:
		return "the node's software update"
	case platformv1.MaintenanceReason_MAINTENANCE_REASON_MACHINE_SHUTDOWN:
		return "the machine shuts down"
	}
	return "none"
}

func maintenanceRequesterWords(requester *platformv1.MaintenanceRequester) string {
	switch which := requester.GetRequester().(type) {
	case *platformv1.MaintenanceRequester_ControlPlaneRequest:
		return "through the control plane (request " + which.ControlPlaneRequest.GetRequestId() + ")"
	case *platformv1.MaintenanceRequester_NodeCommandUser:
		if which.NodeCommandUser == "" {
			return "on the node"
		}
		return "on the node, by " + which.NodeCommandUser
	case *platformv1.MaintenanceRequester_NodeAutomatic:
		return "by the inference node itself"
	}
	return "none"
}
