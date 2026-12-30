package containers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// EngineDiskUsage is what the container engine's stores hold on disk, as
// GET /system/df answers it: totals per type with the part nothing uses now,
// and every image with its size.
type EngineDiskUsage struct {
	Images     []EngineImageUsage
	ImageStore EngineStoreUsage
	Containers EngineStoreUsage
	Volumes    EngineStoreUsage
	BuildCache EngineStoreUsage
}

// EngineStoreUsage is one type's bytes, and the part of them nothing uses
// now: stopped containers, images no container uses, volumes no container
// mounts, build cache not in use.
type EngineStoreUsage struct {
	SizeBytes        int64
	ReclaimableBytes int64
}

// EngineImageUsage is one image of the engine's store.
type EngineImageUsage struct {
	ImageID     string
	RepoTags    []string
	RepoDigests []string
	// SizeBytes counts the layers it shares with other images.
	SizeBytes int64
	// UniqueSizeBytes is what removing it alone frees: SizeBytes without the
	// shared layers.
	UniqueSizeBytes int64
	// Containers is how many containers, running or stopped, use it.
	Containers int64
}

// systemDiskUsage is the part of GET /system/df the node reads. Docker
// answers -1 for a size it did not compute; such a size counts as 0.
type systemDiskUsage struct {
	LayersSize int64 `json:"LayersSize"`
	Images     []struct {
		ID          string   `json:"Id"`
		RepoTags    []string `json:"RepoTags"`
		RepoDigests []string `json:"RepoDigests"`
		Size        int64    `json:"Size"`
		SharedSize  int64    `json:"SharedSize"`
		Containers  int64    `json:"Containers"`
	} `json:"Images"`
	Containers []struct {
		SizeRw int64  `json:"SizeRw"`
		State  string `json:"State"`
	} `json:"Containers"`
	Volumes []struct {
		UsageData *struct {
			Size     int64 `json:"Size"`
			RefCount int64 `json:"RefCount"`
		} `json:"UsageData"`
	} `json:"Volumes"`
	BuildCache []struct {
		Size   int64 `json:"Size"`
		InUse  bool  `json:"InUse"`
		Shared bool  `json:"Shared"`
	} `json:"BuildCache"`
}

// DiskUsage is GET /system/df. The engine computes every size on the call,
// which takes long on a large store: the caller bounds it and calls it
// rarely.
func (c *EngineClient) DiskUsage(ctx context.Context) (EngineDiskUsage, error) {
	_, payload, err := c.do(ctx, http.MethodGet, "/system/df", nil, nil)
	if err != nil {
		return EngineDiskUsage{}, err
	}
	return decodeDiskUsage(payload)
}

func decodeDiskUsage(payload []byte) (EngineDiskUsage, error) {
	var answer systemDiskUsage
	if err := json.Unmarshal(payload, &answer); err != nil {
		return EngineDiskUsage{}, &dockerAPIError{
			Method: http.MethodGet,
			Path:   "/system/df",
			// The answer of a large store is megabytes: its start shows what
			// broke, and the error travels in every snapshot until it passes.
			Detail: fmt.Sprintf("malformed JSON: %s; response=%s", err.Error(),
				redaction.RedactSensitiveText(strings.TrimSpace(string(payload)), diskUsageAnswerLimit)),
		}
	}
	var usage EngineDiskUsage
	var imagesSize int64
	seen := map[string]bool{}
	for _, image := range answer.Images {
		// Podman lists an image once per tag: one image counts once.
		if image.ID != "" && seen[image.ID] {
			continue
		}
		seen[image.ID] = true
		size := measured(image.Size)
		unique := size - measured(image.SharedSize)
		if unique < 0 {
			unique = 0
		}
		usage.Images = append(usage.Images, EngineImageUsage{
			ImageID:         image.ID,
			RepoTags:        withoutNone(image.RepoTags),
			RepoDigests:     withoutNone(image.RepoDigests),
			SizeBytes:       size,
			UniqueSizeBytes: unique,
			Containers:      image.Containers,
		})
		imagesSize += size
		if image.Containers == 0 {
			usage.ImageStore.ReclaimableBytes += unique
		}
	}
	// LayersSize counts every layer once. An engine that does not answer it
	// is summed from the images' own sizes, a shared layer then counted once
	// per image that has it: more than the store holds, never less.
	usage.ImageStore.SizeBytes = measured(answer.LayersSize)
	if usage.ImageStore.SizeBytes == 0 {
		usage.ImageStore.SizeBytes = imagesSize
	}
	for _, container := range answer.Containers {
		size := measured(container.SizeRw)
		usage.Containers.SizeBytes += size
		if reclaimableContainerStates[container.State] {
			usage.Containers.ReclaimableBytes += size
		}
	}
	for _, volume := range answer.Volumes {
		if volume.UsageData == nil {
			continue
		}
		size := measured(volume.UsageData.Size)
		usage.Volumes.SizeBytes += size
		if volume.UsageData.RefCount == 0 {
			usage.Volumes.ReclaimableBytes += size
		}
	}
	for _, record := range answer.BuildCache {
		size := measured(record.Size)
		usage.BuildCache.SizeBytes += size
		if !record.InUse && !record.Shared {
			usage.BuildCache.ReclaimableBytes += size
		}
	}
	return usage, nil
}

// diskUsageAnswerLimit bounds the part of a malformed answer an error keeps.
const diskUsageAnswerLimit = 2000

// reclaimableContainerStates are the states of a container nothing runs in:
// a paused or restarting one is still in use.
var reclaimableContainerStates = map[string]bool{"created": true, "exited": true, "dead": true}

// measured is a size the engine computed; -1 (not computed) counts as 0.
func measured(size int64) int64 {
	if size < 0 {
		return 0
	}
	return size
}

// withoutNone drops the "<none>:<none>" and "<none>@<none>" placeholders the
// engine lists for an untagged image.
func withoutNone(values []string) []string {
	var kept []string
	for _, value := range values {
		if !strings.HasPrefix(value, "<none>") {
			kept = append(kept, value)
		}
	}
	return kept
}
