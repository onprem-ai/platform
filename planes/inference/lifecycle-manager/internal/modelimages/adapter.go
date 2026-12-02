// The adapter that gives the model-image reconciler the real Docker Engine
// API client. The reconciler's DockerClient seam stays package-local (its
// tests fake it); this file is the only place the two meet.

package modelimages

import (
	"context"
	"errors"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
)

// engineClientAdapter adapts the real Docker Engine API client to the
// reconciler's seam. Image-not-found is classified as the seam's
// errImageNotPresent — an inspect's 404 reads as absent — so every other
// Docker failure reaches the reconciler as the failure it is, never
// misread as "the daemon does not hold this image".
type engineClientAdapter struct {
	client *containers.EngineClient
}

// NewEngineClientAdapter wraps a real Docker Engine API client.
func NewEngineClientAdapter(client *containers.EngineClient) DockerClient {
	return engineClientAdapter{client: client}
}

// PullImageEvents streams the /images/create events to onEvent as they
// arrive — the containers client's streaming pull, whose idle watchdog
// bounds silence between events, never the total.
func (a engineClientAdapter) PullImageEvents(
	ctx context.Context, reference string, onEvent func(pullEvent) error,
) error {
	return a.client.PullImageEventsStream(ctx, reference, func(event containers.ImagePullEvent) error {
		return onEvent(pullEvent{
			Status:  event.Status,
			LayerID: event.LayerID,
			Current: event.Current,
			Total:   event.Total,
		})
	})
}

func (a engineClientAdapter) InspectImage(ctx context.Context, reference string) (*containers.ImageRecord, error) {
	inspect, err := a.client.InspectImage(ctx, reference)
	if err != nil {
		var notFound *containers.DockerNotFoundError
		if errors.As(err, &notFound) {
			return nil, errImageNotPresent
		}
		return nil, err
	}
	return &inspect, nil
}

func (a engineClientAdapter) RemoveImage(ctx context.Context, reference string) error {
	return a.client.RemoveImage(ctx, reference)
}

func (a engineClientAdapter) DaemonFacts(ctx context.Context) (containers.DaemonFacts, error) {
	return a.client.DaemonFacts(ctx)
}
