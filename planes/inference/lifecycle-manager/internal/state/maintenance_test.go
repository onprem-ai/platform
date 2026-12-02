package state_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

func TestMaintenanceIsKeptAcrossAReopenAndClearedOnEnd(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "inference-node.sqlite")
	store, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Initialize(ctx, "", nil); err != nil {
		t.Fatal(err)
	}
	if record, err := store.Maintenance(ctx); err != nil || record != nil {
		t.Fatalf("a new node's maintenance = %+v, %v; want none: it accepts work", record, err)
	}
	ends := time.Date(2026, 11, 14, 10, 1, 0, 0, time.UTC)
	want := state.MaintenanceRecord{
		Phase: state.MaintenancePhaseEntering, Reason: state.MaintenanceReasonOperatorRequested,
		Note: "___probe___ replacing GPU 2", RequesterKind: state.MaintenanceRequesterNodeCommandUser,
		RequesterValue: "___probe___-user", GracePeriodEndsAt: &ends,
		ChangedAt: time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC),
	}
	if err := store.SetMaintenance(ctx, want, nil); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()

	reopened, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	got, err := reopened.Maintenance(ctx)
	if err != nil || got == nil {
		t.Fatalf("maintenance after a reopen = %+v, %v", got, err)
	}
	if got.Phase != want.Phase || got.Reason != want.Reason || got.Note != want.Note ||
		got.RequesterKind != want.RequesterKind || got.RequesterValue != want.RequesterValue ||
		got.GracePeriodEndsAt == nil || !got.GracePeriodEndsAt.Equal(ends) || !got.ChangedAt.Equal(want.ChangedAt) {
		t.Fatalf("maintenance after a reopen = %+v, want %+v", got, want)
	}
	if err := reopened.ClearMaintenance(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if record, err := reopened.Maintenance(ctx); err != nil || record != nil {
		t.Fatalf("maintenance after the end = %+v, %v; want none", record, err)
	}
}

func TestAnUnknownPhaseIsRefusedByTheDatabase(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if _, err := store.Initialize(context.Background(), "", nil); err != nil {
		t.Fatal(err)
	}
	err = store.SetMaintenance(context.Background(), state.MaintenanceRecord{
		Phase: "___probe___", Reason: state.MaintenanceReasonOperatorRequested,
		RequesterKind: state.MaintenanceRequesterNodeAutomatic, ChangedAt: time.Now(),
	}, nil)
	if err == nil {
		t.Fatal("an unknown phase was stored")
	}
}
