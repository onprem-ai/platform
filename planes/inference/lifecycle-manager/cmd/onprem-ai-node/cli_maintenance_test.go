package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/diagnostics"
)

func TestTheMaintenanceStatusSaysEveryFactInOperatorWords(t *testing.T) {
	changed := time.Date(2026, 11, 14, 10, 2, 31, 0, time.UTC)
	lines := strings.Join(maintenanceLines(&platformv1.NodeMaintenance{
		Phase:  platformv1.MaintenancePhase_MAINTENANCE_PHASE_ENTERING_MAINTENANCE,
		Reason: platformv1.MaintenanceReason_MAINTENANCE_REASON_OPERATOR_REQUESTED,
		Note:   "___probe___ replacing GPU 2",
		Requester: &platformv1.MaintenanceRequester{Requester: &platformv1.MaintenanceRequester_NodeCommandUser{
			NodeCommandUser: "___probe___-user"}},
		ChangedAt:         timestamppb.New(changed),
		GracePeriodEndsAt: timestamppb.New(changed.Add(time.Minute)),
	}), "\n")
	for _, want := range []string{
		"Phase:      entering maintenance", "Reason:     requested by an operator",
		"Requested:  on the node, by ___probe___-user", "Note:       ___probe___ replacing GPU 2",
		"Since:      2026-11-14 10:02:31 UTC", "Stops work: 2026-11-14 10:03:31 UTC",
	} {
		if !strings.Contains(lines, want) {
			t.Fatalf("status lacks %q:\n%s", want, lines)
		}
	}
	if got := maintenanceLines(&platformv1.NodeMaintenance{Phase: platformv1.MaintenancePhase_MAINTENANCE_PHASE_ACCEPTING_WORK}); len(got) != 1 || got[0] != "Phase:      accepting work" {
		t.Fatalf("accepting work = %v", got)
	}
	viaControlPlane := maintenanceRequesterWords(&platformv1.MaintenanceRequester{Requester: &platformv1.MaintenanceRequester_ControlPlaneRequest{
		ControlPlaneRequest: &platformv1.ControlPlaneMaintenanceRequest{RequestId: "___probe___-request"}}})
	if viaControlPlane != "through the control plane (request ___probe___-request)" {
		t.Fatalf("control plane requester = %q", viaControlPlane)
	}
}

func TestTheMaintenanceCommandRefusesAWrongShapeBeforeReachingTheNode(t *testing.T) {
	var output strings.Builder
	for _, args := range [][]string{{}, {"status", "extra"}, {"start", "extra"}, {"___probe___"}} {
		if code := runMaintenanceCommandWith(config.Settings{InferenceNodeDataDirectory: t.TempDir()}, args, &output, func() string { return "" }); code != 2 {
			t.Fatalf("maintenance %v exited %d, want 2", args, code)
		}
	}
	if code := runMaintenanceCommandWith(config.Settings{InferenceNodeDataDirectory: t.TempDir()}, []string{"--help"}, &output, func() string { return "" }); code != 0 ||
		!strings.Contains(output.String(), "onprem-ai-node maintenance start") {
		t.Fatalf("help exited %d: %s", code, output.String())
	}
}

// serveMaintenance answers the CLI's maintenance calls on the node's socket in
// dataDirectory and records each command's body.
func serveMaintenance(t *testing.T, dataDirectory string) *[]diagnostics.MaintenanceCommand {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", diagnostics.SocketPath(dataDirectory))
	if err != nil {
		t.Fatal(err)
	}
	received := &[]diagnostics.MaintenanceCommand{}
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var command diagnostics.MaintenanceCommand
		_ = json.NewDecoder(request.Body).Decode(&command)
		*received = append(*received, command)
		_, _ = writer.Write([]byte(`{"maintenance":{"phase":"MAINTENANCE_PHASE_ENTERING_MAINTENANCE"}}`))
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return received
}

// shortDataDirectory is a data directory whose socket path fits the operating
// system's limit, whatever TMPDIR is.
func shortDataDirectory(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("/tmp", "mt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	return directory
}

func TestAStartWithoutAGracePeriodLeavesTheNodesDefault(t *testing.T) {
	directory := shortDataDirectory(t)
	received := serveMaintenance(t, directory)
	settings := config.Settings{InferenceNodeDataDirectory: directory}
	var output strings.Builder
	if code := runMaintenanceCommandWith(settings, []string{"start", "--note", "___probe___"}, &output, func() string { return "___probe___-user" }); code != 0 {
		t.Fatalf("start exited %d: %s", code, output.String())
	}
	if code := runMaintenanceCommandWith(settings, []string{"start", "--grace-period", "90s"}, &output, func() string { return "" }); code != 0 {
		t.Fatalf("start with a grace period exited %d: %s", code, output.String())
	}
	if len(*received) != 2 || (*received)[0].GracePeriodSeconds != nil ||
		(*received)[1].GracePeriodSeconds == nil || *(*received)[1].GracePeriodSeconds != 90 {
		t.Fatalf("sent %+v", *received)
	}
}

func TestAServiceThatDoesNotRunIsAnExpectedFailureWithTheNextStep(t *testing.T) {
	code, err := maintenanceStatus(config.Settings{InferenceNodeDataDirectory: shortDataDirectory(t)}, &strings.Builder{})
	if code != 1 || err != nil {
		t.Fatalf("status of a stopped service = %d, %v; want exit 1 and no defect", code, err)
	}
	_, _, callErr := callMaintenance(config.Settings{InferenceNodeDataDirectory: shortDataDirectory(t)}, http.MethodGet, diagnostics.MaintenanceStatusPath, nil)
	if callErr == nil || !strings.Contains(callErr.Error(), "Start it with sudo onprem-ai-node start") ||
		strings.Contains(callErr.Error(), "service account") {
		t.Fatalf("message = %v", callErr)
	}
}

func TestAPermissionFailureSaysSudoAndATimeoutIsReported(t *testing.T) {
	denied := maintenanceCallFailure("/___probe___/diagnostics.sock", &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.EACCES)})
	var expected *errServiceNotAnswering
	if !errors.As(denied, &expected) || !strings.Contains(denied.Error(), "Run the command with sudo") {
		t.Fatalf("permission denied = %v", denied)
	}
	timedOut := maintenanceCallFailure("/___probe___/diagnostics.sock", context.DeadlineExceeded)
	if errors.As(timedOut, &expected) {
		t.Fatalf("a timeout was read as an operator's state: %v", timedOut)
	}
}
