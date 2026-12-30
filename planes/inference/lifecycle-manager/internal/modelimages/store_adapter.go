// The adapter that persists the model-image reconciler's rows in the
// inference-node database's model_images table.

package modelimages

import (
	"context"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// StoreAdapter adapts the inference-node database to the reconciler's
// stateStore seam.
type StoreAdapter struct {
	store *state.Store
	clock func() time.Time
}

// NewStoreAdapter wraps the inference-node database.
func NewStoreAdapter(store *state.Store) *StoreAdapter {
	return &StoreAdapter{store: store, clock: time.Now}
}

// UpsertModelImage writes one tracked image's row into the inference-node
// database, inserting it or updating the existing row for the same
// model_image_id, with the adapter's clock stamping the row's times.
func (a *StoreAdapter) UpsertModelImage(ctx context.Context, record StateRecord) error {
	now := a.clock().UTC()
	return a.store.UpsertModelImage(ctx, state.ModelImageRow{
		ModelImageID:         record.ModelImageID,
		ImageReference:       record.ImageReference,
		ExpectedDigest:       record.ExpectedDigest,
		ResolvedDigest:       record.ResolvedDigest,
		DesiredStateRevision: record.DesiredStateRevision,
		CreatedAt:            now,
		UpdatedAt:            now,
	})
}

// ListModelImages reads every model-image row the inference-node database
// holds, in the reconciler's StateRecord shape.
func (a *StoreAdapter) ListModelImages(ctx context.Context) ([]StateRecord, error) {
	rows, err := a.store.ListModelImages(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]StateRecord, 0, len(rows))
	for _, row := range rows {
		result = append(result, StateRecord{
			ModelImageID:         row.ModelImageID,
			ImageReference:       row.ImageReference,
			ExpectedDigest:       row.ExpectedDigest,
			ResolvedDigest:       row.ResolvedDigest,
			DesiredStateRevision: row.DesiredStateRevision,
			LastUsedAt:           row.LastUsedAt,
		})
	}
	return result, nil
}

// DeleteModelImage removes one model image's row from the inference-node
// database, by its model_image_id.
func (a *StoreAdapter) DeleteModelImage(ctx context.Context, modelImageID string) error {
	return a.store.DeleteModelImage(ctx, modelImageID)
}
