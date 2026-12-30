package main

import (
	"context"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// recordLastUsedIn records a released replica's use in the node's database:
// its cached filesets, named "<provider>/<cache key>" as the replica spec
// names them, and its model images. An empty id (a direct-process engine
// runs no image) names nothing.
func recordLastUsedIn(store *state.Store) func(ctx context.Context, cachedFilesets []string, modelImageIDs []string, usedAt time.Time) error {
	return func(ctx context.Context, cachedFilesets []string, modelImageIDs []string, usedAt time.Time) error {
		keys := make([]state.CachedFilesetKey, 0, len(cachedFilesets))
		for _, name := range cachedFilesets {
			provider, cacheKey, found := strings.Cut(name, "/")
			if !found || cacheKey == "" {
				continue
			}
			keys = append(keys, state.CachedFilesetKey{Provider: provider, ModelWeightsCacheKey: cacheKey})
		}
		images := make([]string, 0, len(modelImageIDs))
		for _, modelImageID := range modelImageIDs {
			if modelImageID != "" {
				images = append(images, modelImageID)
			}
		}
		return store.RecordLastUsed(ctx, keys, images, usedAt)
	}
}
