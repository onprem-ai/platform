package modelstorage

import (
	"context"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// recordingSender captures requests and answers them through the channel,
// exactly as the management client would.
type recordingSender struct {
	mu        sync.Mutex
	requests  []*platformv1.ModelStorageRequest
	respond   func(request *platformv1.ModelStorageRequest) *platformv1.ModelStorageResponse
	sendError error
	channel   *Channel
}

func (s *recordingSender) Send(_ context.Context, request *platformv1.ModelStorageRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, request)
	if s.sendError != nil {
		return s.sendError
	}
	go func() {
		if response := s.respond(request); response != nil {
			s.channel.Dispatch(response)
		}
	}()
	return nil
}

func (s *recordingSender) requestCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func TestListFilesRoundTrip(t *testing.T) {
	sender := &recordingSender{respond: func(request *platformv1.ModelStorageRequest) *platformv1.ModelStorageResponse {
		return &platformv1.ModelStorageResponse{
			RequestId: request.GetRequestId(),
			Response: &platformv1.ModelStorageResponse_FileList{FileList: &platformv1.ModelStorageFileList{
				DirectoryName: "org--repo",
				Prefix:        "",
				Objects: []*platformv1.ModelStorageFile{
					{RelativePath: "model.safetensors", SizeBytes: 1024},
					{RelativePath: "config.json", SizeBytes: 32},
				},
			}},
		}
	}}
	channel := NewChannel(sender.Send, 0)
	sender.channel = channel

	fileList, err := channel.ListFiles(context.Background(), "org--repo", "")
	if err != nil {
		t.Fatalf("ListFiles() error = %v, want nil", err)
	}
	if len(fileList.GetObjects()) != 2 || fileList.GetObjects()[0].GetRelativePath() != "model.safetensors" {
		t.Fatalf("file list = %+v, want the two listed objects", fileList.GetObjects())
	}
	if sender.requestCount() != 1 {
		t.Fatalf("requests = %d, want 1", sender.requestCount())
	}
}

func TestAccessRoundTripCarriesTheGrant(t *testing.T) {
	sender := &recordingSender{respond: func(request *platformv1.ModelStorageRequest) *platformv1.ModelStorageResponse {
		return &platformv1.ModelStorageResponse{
			RequestId: request.GetRequestId(),
			Response: &platformv1.ModelStorageResponse_Access{Access: &platformv1.ModelStorageAccess{
				RelativePath: "model.safetensors",
				Url:          "https://storage.example.com/signed?token=SECRET",
				SizeBytes:    1024,
				Checksums:    map[string]string{"sha256": "abc123"},
			}},
		}
	}}
	channel := NewChannel(sender.Send, 0)
	sender.channel = channel

	access, err := channel.Access(context.Background(), "org--repo", "model.safetensors")
	if err != nil {
		t.Fatalf("Access() error = %v, want nil", err)
	}
	if access.GetUrl() != "https://storage.example.com/signed?token=SECRET" {
		t.Fatalf("url = %q, want the grant the fake issued", access.GetUrl())
	}
	if access.GetChecksums()["sha256"] != "abc123" {
		t.Fatalf("checksums = %v, want the sha256", access.GetChecksums())
	}
}

func TestRefusalsCarryTheControlPlanesReason(t *testing.T) {
	sender := &recordingSender{respond: func(request *platformv1.ModelStorageRequest) *platformv1.ModelStorageResponse {
		return &platformv1.ModelStorageResponse{
			RequestId: request.GetRequestId(),
			Error: &platformv1.ErrorDetail{
				Code:      "license-key-rejected",
				Message:   "The license server rejected the configured key",
				Retryable: true,
			},
		}
	}}
	channel := NewChannel(sender.Send, 0)
	sender.channel = channel

	_, err := channel.ListFiles(context.Background(), "org--repo", "")
	if err == nil || !strings.Contains(err.Error(), "license-key-rejected") ||
		!strings.Contains(err.Error(), "The license server rejected the configured key") {
		t.Fatalf("error = %v, want the control plane's complete refusal", err)
	}
}

func TestRequestsTimeOutWithTheRequestId(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sender := &recordingSender{respond: func(*platformv1.ModelStorageRequest) *platformv1.ModelStorageResponse {
			return nil // never answers
		}}
		channel := NewChannel(sender.Send, 50*time.Millisecond)

		_, err := channel.Access(context.Background(), "org--repo", "model.safetensors")
		if err == nil || !strings.Contains(err.Error(), "did not answer") ||
			!strings.Contains(err.Error(), "the download retries automatically") {
			t.Fatalf("error = %v, want the timeout with its automatic-retry next step", err)
		}
	})
}

func TestFailAllFailsEveryPendingRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sender := &recordingSender{respond: func(*platformv1.ModelStorageRequest) *platformv1.ModelStorageResponse {
			return nil // hold both requests pending
		}}
		channel := NewChannel(sender.Send, 0)

		results := make(chan error, 2)
		go func() { _, err := channel.ListFiles(context.Background(), "a", ""); results <- err }()
		go func() { _, err := channel.Access(context.Background(), "a", "f"); results <- err }()
		synctest.Wait()
		if got := sender.requestCount(); got != 2 {
			t.Fatalf("pending requests = %d, want two", got)
		}
		channel.FailAll("the node's connection to the control plane ended")

		for range 2 {
			err := <-results
			if err == nil || !strings.Contains(err.Error(), "the node's connection to the control plane ended") {
				t.Fatalf("error = %v, want the fail-all reason", err)
			}
		}
	})
}

func TestLateResponsesAreDroppedByName(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sender := &recordingSender{respond: func(*platformv1.ModelStorageRequest) *platformv1.ModelStorageResponse {
			return nil
		}}
		channel := NewChannel(sender.Send, 30*time.Millisecond)
		_, err := channel.Access(context.Background(), "a", "f")
		if err == nil {
			t.Fatal("the request should have timed out")
		}
		// The response arrives after the caller gave up; nothing may panic or block.
		channel.Dispatch(&platformv1.ModelStorageResponse{
			RequestId: "no-such-request",
			Response:  &platformv1.ModelStorageResponse_Access{Access: &platformv1.ModelStorageAccess{Url: "https://x"}},
		})
	})
}

func TestUnattachedChannelRefusesClearly(t *testing.T) {
	channel := NewChannel(nil, 0)
	_, err := channel.ListFiles(context.Background(), "a", "")
	if err == nil || !strings.Contains(err.Error(), "connection to the control plane is not open") ||
		!strings.Contains(err.Error(), "retries automatically once the connection returns") {
		t.Fatalf("error = %v, want the unattached refusal in operator words with its next step", err)
	}
}
