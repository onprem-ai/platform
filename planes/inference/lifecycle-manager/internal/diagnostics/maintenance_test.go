package diagnostics

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

func TestTheMaintenanceEndpointsReachTheController(t *testing.T) {
	server := New(func() Snapshot { return Snapshot{} }, nil, "test", nil)
	handler := server.Handler()

	notReady := httptest.NewRecorder()
	handler.ServeHTTP(notReady, httptest.NewRequestWithContext(context.Background(), http.MethodGet, MaintenanceStatusPath, nil))
	if notReady.Code != http.StatusServiceUnavailable {
		t.Fatalf("status before the controller is attached = %d", notReady.Code)
	}

	var startedBy, startedNote string
	var startedGrace *time.Duration
	server.SetMaintenance(MaintenanceEndpoints{
		Start: func(_ context.Context, user, note string, grace *time.Duration) (*platformv1.NodeMaintenance, *platformv1.ErrorDetail) {
			startedBy, startedNote, startedGrace = user, note, grace
			return &platformv1.NodeMaintenance{Phase: platformv1.MaintenancePhase_MAINTENANCE_PHASE_ENTERING_MAINTENANCE}, nil
		},
		End: func(context.Context, string) (*platformv1.NodeMaintenance, *platformv1.ErrorDetail) {
			return &platformv1.NodeMaintenance{Phase: platformv1.MaintenancePhase_MAINTENANCE_PHASE_IN_MAINTENANCE},
				&platformv1.ErrorDetail{Code: "maintenance-ended-by-software-update", Message: "___probe___ refused"}
		},
		Current: func(context.Context) (*platformv1.NodeMaintenance, error) {
			return &platformv1.NodeMaintenance{Phase: platformv1.MaintenancePhase_MAINTENANCE_PHASE_ACCEPTING_WORK}, nil
		},
	})

	started := httptest.NewRecorder()
	handler.ServeHTTP(started, httptest.NewRequestWithContext(context.Background(), http.MethodPost, MaintenanceRequestPath,
		strings.NewReader(`{"command":"start","note":"___probe___ note","grace_period_seconds":90,"user":"___probe___-user"}`)))
	var answer MaintenanceAnswer
	if err := json.Unmarshal(started.Body.Bytes(), &answer); err != nil || started.Code != http.StatusOK || answer.Error != nil {
		t.Fatalf("start = %d %s (%v)", started.Code, started.Body.String(), err)
	}
	if startedBy != "___probe___-user" || startedNote != "___probe___ note" || startedGrace == nil || *startedGrace != 90*time.Second {
		t.Fatalf("the controller got %q %q %v", startedBy, startedNote, startedGrace)
	}

	refused := httptest.NewRecorder()
	handler.ServeHTTP(refused, httptest.NewRequestWithContext(context.Background(), http.MethodPost, MaintenanceRequestPath, strings.NewReader(`{"command":"end"}`)))
	answer = MaintenanceAnswer{}
	_ = json.Unmarshal(refused.Body.Bytes(), &answer)
	if refused.Code != http.StatusConflict || answer.Error == nil || answer.Error.Code != "maintenance-ended-by-software-update" ||
		!strings.Contains(string(answer.Maintenance), "IN_MAINTENANCE") {
		t.Fatalf("refused end = %d %s", refused.Code, refused.Body.String())
	}

	unknown := httptest.NewRecorder()
	handler.ServeHTTP(unknown, httptest.NewRequestWithContext(context.Background(), http.MethodPost, MaintenanceRequestPath, strings.NewReader(`{"command":"___probe___"}`)))
	if unknown.Code != http.StatusConflict || !strings.Contains(unknown.Body.String(), "maintenance-invalid-request") {
		t.Fatalf("unknown command = %d %s", unknown.Code, unknown.Body.String())
	}
}
