// The container image store's storage inventory tests: DockerRootDir
// fetched ONCE and cached, real disk usage on that root, writable because
// the Docker daemon writes the store, and every failure reported as the
// zeroed inventory with the complete reason under
// model-images-storage-unavailable.
package modelimages

import (
	"context"
	"errors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"path/filepath"
	"strings"
	"testing"
)

// A measured inventory: the pinned kind and storage id, real
// byte counts from the filesystem, writable=true always (the daemon
// writes the store), and DockerRootDir fetched ONCE — the second
// observation answers from the reconciler's cache.
func TestTheStorageInventoryMeasuresTheRootOnceAndCachesIt(t *testing.T) {
	client := newFakeImageDockerClient()
	client.info = containers.DaemonFacts{DataRootDirectory: t.TempDir()}
	reconciler := NewReconciler(client, nil, nil)

	storage := observeStorage(t, reconciler)
	if storage.Error != nil {
		t.Fatalf("error = %+v, want a measured inventory", storage.Error)
	}
	if storage.Kind != storageKindModelRegistry {
		t.Fatalf("kind = %q, want STORAGE_KIND_MODEL_REGISTRY", storage.Kind)
	}
	if storage.StorageID != modelImagesStorageID {
		t.Fatalf("storage_id = %q, want the pinned container-images", storage.StorageID)
	}
	if storage.CapacityBytes <= 0 {
		t.Fatalf("capacity_bytes = %d, want a real measurement", storage.CapacityBytes)
	}
	if storage.UsedBytes < 0 || storage.AvailableBytes < 0 || storage.AvailableBytes > storage.CapacityBytes {
		t.Fatalf("bytes = %d/%d/%d, want a consistent measurement",
			storage.CapacityBytes, storage.UsedBytes, storage.AvailableBytes)
	}
	if !storage.Writable {
		t.Fatal("writable = false, want true: the Docker daemon writes the store, not this process")
	}

	// The second observation reuses the cached root: GET /info ran once.
	observeStorage(t, reconciler)
	if client.infoCallCount() != 1 {
		t.Fatalf("GET /info calls = %d, want DockerRootDir fetched once and cached", client.infoCallCount())
	}
}

// A GET /info failure yields the zeroed inventory, not writable, with the
// complete reason under model-images-storage-unavailable — retryable,
// because the container runtime answering again resolves it.
func TestTheStorageInventoryReportsAFailingInfoCall(t *testing.T) {
	client := newFakeImageDockerClient()
	client.infoError = errors.New("dial unix /var/run/docker.sock: connect: connection refused")
	reconciler := NewReconciler(client, nil, nil)

	storage := observeStorage(t, reconciler)
	if storage.Error == nil || storage.Error.Code != reasonImagesStorageUnavailable {
		t.Fatalf("error = %+v, want model-images-storage-unavailable", storage.Error)
	}
	if !storage.Error.Retryable {
		t.Fatal("the inventory failure is retryable: the container runtime answering again resolves it")
	}
	if !strings.Contains(storage.Error.Message, "connection refused") {
		t.Fatalf("message = %q, want the complete reason kept", storage.Error.Message)
	}
	if storage.CapacityBytes != 0 || storage.UsedBytes != 0 || storage.AvailableBytes != 0 {
		t.Fatalf("bytes = %d/%d/%d, want zeros for an unmeasured store",
			storage.CapacityBytes, storage.UsedBytes, storage.AvailableBytes)
	}
	if storage.Writable {
		t.Fatal("writable = true, want false for an unmeasured store")
	}
	if storage.Kind != storageKindModelRegistry || storage.StorageID != modelImagesStorageID {
		t.Fatalf("kind/storage_id = %q/%q, want the inventory's identity even when it fails", storage.Kind, storage.StorageID)
	}
}

// A daemon that does not report DockerRootDir is named with the value it
// received.
func TestTheStorageInventoryNamesAMissingDockerRootDir(t *testing.T) {
	client := newFakeImageDockerClient()
	client.info = containers.DaemonFacts{DataRootDirectoryAnswer: "<nil>"}
	reconciler := NewReconciler(client, nil, nil)

	storage := observeStorage(t, reconciler)
	if storage.Error == nil || storage.Error.Code != reasonImagesStorageUnavailable {
		t.Fatalf("error = %+v, want model-images-storage-unavailable", storage.Error)
	}
	if !strings.Contains(storage.Error.Message, "did not report DockerRootDir") ||
		!strings.Contains(storage.Error.Message, "received") {
		t.Fatalf("message = %q, want the received value named", storage.Error.Message)
	}

	// A non-string value renders its own form, never a silent coercion.
	client.info = containers.DaemonFacts{DataRootDirectoryAnswer: "123"}
	storage = observeStorage(t, reconciler)
	if !strings.Contains(storage.Error.Message, "123") {
		t.Fatalf("message = %q, want the received number rendered", storage.Error.Message)
	}
}

// A root directory that cannot be measured (the daemon names a path the
// filesystem refuses) yields the zeroed inventory with the root named in
// the message and carried in the error context.
func TestTheStorageInventoryReportsAnUnmeasurableRoot(t *testing.T) {
	client := newFakeImageDockerClient()
	root := filepath.Join(t.TempDir(), "no-such-dir")
	client.info = containers.DaemonFacts{DataRootDirectory: root}
	reconciler := NewReconciler(client, nil, nil)

	storage := observeStorage(t, reconciler)
	if storage.Error == nil || storage.Error.Code != reasonImagesStorageUnavailable {
		t.Fatalf("error = %+v, want model-images-storage-unavailable", storage.Error)
	}
	if !strings.Contains(storage.Error.Message, "at "+root) {
		t.Fatalf("message = %q, want the root directory named", storage.Error.Message)
	}
	if storage.Error.Context["docker_root_dir"] != root {
		t.Fatalf("context = %v, want the root directory carried", storage.Error.Context)
	}
	if storage.Writable || storage.CapacityBytes != 0 {
		t.Fatalf("inventory = %+v, want zeros and not writable", storage)
	}
}

// observeStorage runs one observation and returns its storage inventory.
func observeStorage(t *testing.T, reconciler *Reconciler) *StorageObservation {
	t.Helper()
	observation := reconciler.ObserveDetailed(context.Background())
	if observation.Storage == nil {
		t.Fatal("storage = nil, want the container node's inventory")
	}
	return observation.Storage
}
