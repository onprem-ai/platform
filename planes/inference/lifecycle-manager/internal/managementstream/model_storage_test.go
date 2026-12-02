package managementstream

import (
	"context"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelstorage"
)

func TestModelStorageRequestsRoundTripThroughTheClient(t *testing.T) {
	origin, err := fakecontrolplane.StartFakeModelStorage()
	if err != nil {
		t.Fatalf("StartFakeModelStorage() error = %v", err)
	}
	t.Cleanup(origin.Stop)
	if err := origin.AddModel(&fakecontrolplane.FakeModel{
		DirName: "org--repo--variant",
		Files:   map[string][]byte{"model.safetensors": make([]byte, 2048), "config.json": []byte(`{"a":1}`)},
	}); err != nil {
		t.Fatalf("AddModel() error = %v", err)
	}

	fake := startFake(t, fakecontrolplane.WithModelStorage(origin))
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	client, _, _ := startClient(t, store, testSettings(nodeID))
	channel := modelstorage.NewChannel(nil, 0)
	client.SetModelStorageChannel(channel)

	// The channel attaches when the connection establishes; wait for it.
	testwait.Eventually(t, func() bool { return client.Status().Connected }, "the client to connect")

	// The listing round trip: the request rides the management stream and the
	// fake answers from the origin. The listing carries the payload files
	// and the derived inventory metadata, exactly as the real control
	// plane's listing does.
	listCTX, listCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer listCancel()
	fileList, err := channel.ListFiles(listCTX, "org--repo--variant", "")
	if err != nil {
		t.Fatalf("ListFiles() error = %v, want nil (the fake origin has the model)", err)
	}
	if len(fileList.GetObjects()) != 3 {
		t.Fatalf("objects = %d, want the two payload files and SHA256SUMS", len(fileList.GetObjects()))
	}
	if fileList.GetObjects()[0].GetRelativePath() != "SHA256SUMS" {
		t.Fatalf("first object = %+v, want SHA256SUMS (sorted first)", fileList.GetObjects()[0])
	}
	if fileList.GetObjects()[1].GetRelativePath() != "config.json" ||
		fileList.GetObjects()[1].GetSizeBytes() != 7 {
		t.Fatalf("config.json object = %+v, want 7 bytes", fileList.GetObjects()[1])
	}

	// The access round trip: the URL is returned to the caller and never
	// appears in any log line the client produces.
	accessCTX, accessCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer accessCancel()
	access, err := channel.Access(accessCTX, "org--repo--variant", "model.safetensors")
	if err != nil {
		t.Fatalf("Access() error = %v, want nil", err)
	}
	if access.GetSizeBytes() != 2048 {
		t.Fatalf("size = %d, want 2048", access.GetSizeBytes())
	}
	if !strings.Contains(access.GetUrl(), "/objects/org--repo--variant/model.safetensors") {
		t.Fatalf("url = %q, want the fake origin's signed-URL-like path", access.GetUrl())
	}
	if access.GetChecksums()["sha256"] == "" {
		t.Fatal("the access grant carries no sha256, want the provider checksum")
	}
}

func TestModelStorageRequestsRefuseWhenNoConnectionIsLive(t *testing.T) {
	origin, err := fakecontrolplane.StartFakeModelStorage()
	if err != nil {
		t.Fatalf("StartFakeModelStorage() error = %v", err)
	}
	t.Cleanup(origin.Stop)

	// The fake closes the stream right after confirming: by the time the test
	// asks, the connection has ended and the channel is detached, so the
	// request refuses clearly instead of touching a dead connection.
	fake := startFake(t, fakecontrolplane.WithCloseAfterConfirmation(), fakecontrolplane.WithModelStorage(origin))
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	settings := testSettings(nodeID)
	client, cancel, stopped := startClient(t, store, settings)
	channel := modelstorage.NewChannel(nil, 0)
	client.SetModelStorageChannel(channel)

	// Join the client's shutdown after a handshake: it has detached the
	// channel and cannot reconnect between this assertion and the request.
	testwait.Eventually(t, func() bool { return client.Status().Handshakes > 0 }, "the closing connection to complete its handshake")
	cancel()
	select {
	case <-stopped:
	case <-time.After(testwait.DefaultTimeout):
		t.Fatal("the client did not finish detaching its model-storage channel")
	}
	requestCTX, requestCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer requestCancel()
	_, err = channel.ListFiles(requestCTX, "org--repo--variant", "")
	if err == nil || !strings.Contains(err.Error(), "connection to the control plane is not open") {
		t.Fatalf("error = %v, want the detached refusal in operator words", err)
	}
	cancel()
}

func TestModelStorageRequestsWithoutAnOriginAreRefused(t *testing.T) {
	fake := startFake(t) // no model storage attached
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	client, _, _ := startClient(t, store, testSettings(nodeID))
	channel := modelstorage.NewChannel(nil, 0)
	client.SetModelStorageChannel(channel)

	// Wait for the connection to attach the channel before requesting.
	testwait.Eventually(t, func() bool { return client.Status().Connected }, "the client to connect")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := channel.ListFiles(ctx, "any-model", "")
	if err == nil || !strings.Contains(err.Error(), "license-server-unavailable") {
		t.Fatalf("error = %v, want the license-server refusal carried through", err)
	}
}
