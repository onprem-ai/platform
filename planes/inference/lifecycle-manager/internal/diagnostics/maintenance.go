// The node's maintenance on its local socket: onprem-ai-node maintenance
// start, end and status reach the running node through these endpoints, the
// same controller the control plane's MaintenanceRequest reaches. The socket
// is the service account's and root's alone, so the endpoints need no other
// authentication.

package diagnostics

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// MaintenanceNotReadyCode is the answer while the node is still starting:
// its maintenance controller is not wired yet. The command waits and tries
// again; nothing is broken.
const MaintenanceNotReadyCode = "maintenance-not-ready"

// MaintenanceRequestPath is the endpoint the CLI posts a command to, and
// MaintenanceStatusPath the one it reads the maintenance from.
const (
	MaintenanceRequestPath = "/maintenance/request"
	MaintenanceStatusPath  = "/maintenance/status"
)

// MaintenanceCommand is the body of a POST to MaintenanceRequestPath.
type MaintenanceCommand struct {
	// Command is "start" or "end".
	Command string `json:"command"`
	Note    string `json:"note,omitempty"`
	// GracePeriodSeconds nil is the node's default.
	GracePeriodSeconds *float64 `json:"grace_period_seconds,omitempty"`
	// User is who ran the command on the machine.
	User string `json:"user"`
}

// MaintenanceAnswer is the answer to a command or a status read: the
// maintenance as the contract reports it (protojson), and the refusal.
type MaintenanceAnswer struct {
	Maintenance json.RawMessage `json:"maintenance"`
	Error       *Refusal        `json:"error,omitempty"`
}

// Refusal is a refused command's code and message.
type Refusal struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// MaintenanceEndpoints are what the endpoints act on.
type MaintenanceEndpoints struct {
	Start func(ctx context.Context, user, note string, gracePeriod *time.Duration) (*platformv1.NodeMaintenance, *platformv1.ErrorDetail)
	// End names the local user the command ran as.
	End     func(ctx context.Context, user string) (*platformv1.NodeMaintenance, *platformv1.ErrorDetail)
	Current func(ctx context.Context) (*platformv1.NodeMaintenance, error)
}

// maintenanceSlot holds the endpoints once the node attached them.
type maintenanceSlot struct {
	mu        sync.Mutex
	endpoints *MaintenanceEndpoints
}

// SetMaintenance attaches the node's maintenance controller to the socket.
func (s *Server) SetMaintenance(endpoints MaintenanceEndpoints) {
	s.maintenance.mu.Lock()
	defer s.maintenance.mu.Unlock()
	s.maintenance.endpoints = &endpoints
}

func (s *Server) maintenanceEndpoints() *MaintenanceEndpoints {
	s.maintenance.mu.Lock()
	defer s.maintenance.mu.Unlock()
	return s.maintenance.endpoints
}

func (s *Server) handleMaintenanceStatus(writer http.ResponseWriter, request *http.Request) {
	endpoints := s.maintenanceEndpoints()
	if endpoints == nil {
		writeMaintenance(writer, http.StatusServiceUnavailable, nil, &platformv1.ErrorDetail{
			Code: MaintenanceNotReadyCode, Message: "The inference node is still starting; try again in a moment."})
		return
	}
	current, err := endpoints.Current(request.Context())
	if err != nil {
		writeMaintenance(writer, http.StatusInternalServerError, nil, &platformv1.ErrorDetail{
			Code: "maintenance-not-persisted", Message: err.Error()})
		return
	}
	writeMaintenance(writer, http.StatusOK, current, nil)
}

func (s *Server) handleMaintenanceRequest(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writeMaintenance(writer, http.StatusMethodNotAllowed, nil, &platformv1.ErrorDetail{
			Code: "maintenance-invalid-request", Message: "Use POST."})
		return
	}
	endpoints := s.maintenanceEndpoints()
	if endpoints == nil {
		writeMaintenance(writer, http.StatusServiceUnavailable, nil, &platformv1.ErrorDetail{
			Code: MaintenanceNotReadyCode, Message: "The inference node is still starting; try again in a moment."})
		return
	}
	var command MaintenanceCommand
	if err := json.NewDecoder(http.MaxBytesReader(writer, request.Body, 64*1024)).Decode(&command); err != nil {
		writeMaintenance(writer, http.StatusBadRequest, nil, &platformv1.ErrorDetail{
			Code: "maintenance-invalid-request", Message: "The maintenance command is not readable: " + err.Error()})
		return
	}
	var (
		maintenance *platformv1.NodeMaintenance
		refusal     *platformv1.ErrorDetail
	)
	switch command.Command {
	case "start":
		var grace *time.Duration
		if command.GracePeriodSeconds != nil {
			value := time.Duration(*command.GracePeriodSeconds * float64(time.Second))
			grace = &value
		}
		maintenance, refusal = endpoints.Start(request.Context(), command.User, command.Note, grace)
	case "end":
		maintenance, refusal = endpoints.End(request.Context(), command.User)
	default:
		refusal = &platformv1.ErrorDetail{Code: "maintenance-invalid-request",
			Message: "The maintenance command is " + command.Command + "; it is start or end."}
	}
	status := http.StatusOK
	if refusal != nil {
		status = http.StatusConflict
	}
	writeMaintenance(writer, status, maintenance, refusal)
}

func writeMaintenance(writer http.ResponseWriter, status int, maintenance *platformv1.NodeMaintenance, refusal *platformv1.ErrorDetail) {
	answer := MaintenanceAnswer{}
	if maintenance != nil {
		encoded, err := protojson.Marshal(maintenance)
		if err == nil {
			answer.Maintenance = encoded
		}
	}
	if refusal != nil {
		answer.Error = &Refusal{Code: refusal.GetCode(), Message: refusal.GetMessage()}
	}
	writeJSON(writer, status, answer)
}
