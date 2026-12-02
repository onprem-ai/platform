package modelweights

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/providers"
)

type snapshotFailureStore struct {
	fakePullStore
	err error
}

func (s *snapshotFailureStore) SaveSnapshot(string, string, SnapshotData) error { return s.err }

type unexpectedJobRequest struct{ t *testing.T }

func (r unexpectedJobRequest) RoundTrip(*http.Request) (*http.Response, error) {
	r.t.Error("a refused snapshot reached the HTTP transport")
	return nil, errors.New("unexpected request")
}

func TestJobTransferPreservesSnapshotBoundaryFailures(t *testing.T) {
	providerFailure := errors.New("snapshot provider denied the model inventory")
	storeFailure := errors.New("snapshot database is read-only")
	for _, scenario := range []struct {
		name     string
		fetch    func(context.Context, string, *providers.Selection) (*SnapshotData, error)
		storeErr error
		want     error
		message  string
	}{
		{"provider", func(context.Context, string, *providers.Selection) (*SnapshotData, error) {
			return nil, providerFailure
		}, nil, providerFailure, "fetching the download snapshot"},
		{"persistence", func(context.Context, string, *providers.Selection) (*SnapshotData, error) {
			return &SnapshotData{}, nil
		}, storeFailure, storeFailure, "persisting the download snapshot"},
		{"missing value", func(context.Context, string, *providers.Selection) (*SnapshotData, error) { return nil, nil }, nil, nil, "returned no snapshot"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			transfer := newTestJobTransfer(t, DefaultManagerConfig(), JobTransferDependencies{
				Store:      &snapshotFailureStore{err: scenario.storeErr},
				HTTPClient: &http.Client{Transport: unexpectedJobRequest{t}}, FetchSnapshot: scenario.fetch,
				FetchAccess: func(context.Context, string, string) (*AccessGrant, error) {
					t.Fatal("unexpected access request")
					return nil, nil
				},
			})
			err := transfer.Execute(t.Context(), Job{ID: "___probe___job"}, "___probe___claim", func() bool { return false })
			if err == nil || !strings.Contains(err.Error(), scenario.message) {
				t.Fatalf("error = %v, want %q", err, scenario.message)
			}
			if scenario.want != nil && !errors.Is(err, scenario.want) {
				t.Fatalf("boundary lost its cause: %v", err)
			}
		})
	}
}
