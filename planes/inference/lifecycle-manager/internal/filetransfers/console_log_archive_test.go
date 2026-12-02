// The console log archive: a finished console log stream's log file,
// uploaded as it is on the control plane's request, and a file this node no
// longer holds answered with a stable code and the operator's reason.
package filetransfers

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// consoleLogArchiveRequest asks this node for one console log stream's file.
func consoleLogArchiveRequest(nodeID, consoleLogStreamID string) *platformv1.FileTransferRequest {
	return &platformv1.FileTransferRequest{
		FileTransferId: uuid.NewString(),
		Direction:      platformv1.FileTransferDirection_FILE_TRANSFER_DIRECTION_INFERENCE_NODE_TO_CONTROL_PLANE,
		ResourceName: fmt.Sprintf(
			"inference-nodes/%s/console-log-archives/%s/console.log", nodeID, consoleLogStreamID),
	}
}

// writeConsoleLogFile writes one deployment run's log file the way the
// deployment console log names it: <replica id>-<stream id>.log.
func (h *nodeTransfer) writeConsoleLogFile(t *testing.T, replicaID, consoleLogStreamID string, content []byte) {
	t.Helper()
	path := filepath.Join(h.dataDirectory, "console-logs", replicaID+"-"+consoleLogStreamID+".log")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestConsoleLogArchiveResourceNameGrammar(t *testing.T) {
	node := inferenceNodeID.String()
	stream := "5d3f7c1e-2a4b-4c6d-8e9f-0a1b2c3d4e5f"
	match := consoleLogArchiveResourceNamePattern.FindStringSubmatch(
		"inference-nodes/" + node + "/console-log-archives/" + stream + "/console.log")
	if match == nil {
		t.Fatal("the contract's console log archive grammar did not match")
	}
	if match[1] != node || match[2] != stream {
		t.Fatalf("segments = %q, %q", match[1], match[2])
	}
	for _, wrong := range []string{
		"inference-nodes/" + node + "/console-log-archives/" + stream + "/console.log.zip",
		"inference-nodes/" + node + "/console-log-archives/" + stream + "/console.log/",
		"inference-nodes/" + node + "/console-log-archives/" + stream,
		"inference-nodes/" + node + "/console-log-archives/x/" + stream + "/console.log",
		"inference-nodes/" + node + "/console-logs/" + stream + "/console.log",
	} {
		if consoleLogArchiveResourceNamePattern.MatchString(wrong) {
			t.Fatalf("the resource name %q should not match the grammar", wrong)
		}
	}
}

func TestAConsoleLogIsUploadedAsItIs(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true})
	consoleLogStreamID := uuid.NewString()
	// Larger than one chunk, so the chunking is exercised on the raw file.
	content := []byte(strings.Repeat("[engine] loading weights 42%\n", 20000))
	h.writeConsoleLogFile(t, uuid.NewString(), consoleLogStreamID, content)
	// Another run's file beside it is not the one asked for.
	h.writeConsoleLogFile(t, uuid.NewString(), uuid.NewString(), []byte("another run\n"))
	request := consoleLogArchiveRequest(inferenceNodeID.String(), consoleLogStreamID)

	h.handle(t, request)

	completed := h.completion(t)
	if completed.GetError() != nil {
		t.Fatalf("the completion carries an error: %+v", completed.GetError())
	}
	received := h.server.uploadBytes(request.GetResourceName())
	if string(received) != string(content) {
		t.Fatalf("the uploaded bytes (%d) are not the log file (%d) as it is", len(received), len(content))
	}
	if completed.GetByteSize() != uint64(len(content)) {
		t.Fatalf("byte size = %d, want %d", completed.GetByteSize(), len(content))
	}
	sum := sha256.Sum256(content)
	if completed.GetSha256() != hex.EncodeToString(sum[:]) {
		t.Fatalf("sha256 = %q, want %q", completed.GetSha256(), hex.EncodeToString(sum[:]))
	}
	if chunks := h.server.chunks(); len(chunks) <= 1 {
		t.Fatalf("the log file was sent in %d chunk(s)", len(chunks))
	}
}

func TestAConsoleLogStreamIDIsMatchedInAnySpelling(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true})
	consoleLogStreamID := uuid.NewString()
	h.writeConsoleLogFile(t, uuid.NewString(), consoleLogStreamID, []byte("one line\n"))

	h.handle(t, consoleLogArchiveRequest(
		strings.ToUpper(inferenceNodeID.String()), strings.ToUpper(consoleLogStreamID)))

	if errDetail := h.completion(t).GetError(); errDetail != nil {
		t.Fatalf("the upper-case spelling of the ids was refused: %+v", errDetail)
	}
}

func TestAMissingConsoleLogIsAnsweredAsUnavailable(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		options transferHarnessOptions
	}{
		{name: "swept by retention", options: transferHarnessOptions{withServer: true}},
		{name: "no console log directory", options: transferHarnessOptions{withServer: true, withoutConsoleLogs: true}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			h := buildNodeTransfer(t, testCase.options)
			consoleLogStreamID := uuid.NewString()

			h.handle(t, consoleLogArchiveRequest(inferenceNodeID.String(), consoleLogStreamID))

			errDetail := h.completion(t).GetError()
			if errDetail == nil {
				t.Fatal("a missing console log was answered as uploaded")
			}
			if errDetail.GetCode() != codeConsoleLogArchiveUnavailable {
				t.Fatalf("code = %q, want %q", errDetail.GetCode(), codeConsoleLogArchiveUnavailable)
			}
			for _, want := range []string{consoleLogStreamID, "newest 20 deployments", "no longer holds the console log"} {
				if !strings.Contains(errDetail.GetMessage(), want) {
					t.Fatalf("message %q does not say %q", errDetail.GetMessage(), want)
				}
			}
			for _, internal := range []string{"lifecycle manager", "management stream", "reconcil"} {
				if strings.Contains(errDetail.GetMessage(), internal) {
					t.Fatalf("message %q names %q", errDetail.GetMessage(), internal)
				}
			}
			if errDetail.GetRetryable() {
				t.Fatal("a missing console log should not be retryable")
			}
			if uploads := h.server.uploadCount(); uploads != 0 {
				t.Fatalf("%d upload(s) were made for a missing console log", uploads)
			}
			if reports := h.capture.written(); len(reports) != 0 {
				t.Fatalf("a missing console log wrote an error report: %+v", reports)
			}
		})
	}
}

func TestAConsoleLogResourceNamingAnotherNodeOrABadStreamIDIsRefused(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		request  *platformv1.FileTransferRequest
		wantText string
	}{
		{
			name:     "another node",
			request:  consoleLogArchiveRequest(uuid.NewString(), uuid.NewString()),
			wantText: inferenceNodeID.String(),
		},
		{
			name:     "a stream id that is not a UUID",
			request:  consoleLogArchiveRequest(inferenceNodeID.String(), "*"),
			wantText: "console log stream id",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			h := buildNodeTransfer(t, transferHarnessOptions{withServer: true})

			h.handle(t, testCase.request)

			errDetail := h.completion(t).GetError()
			if errDetail == nil || errDetail.GetCode() != codeResourceUnknown {
				t.Fatalf("error = %+v, want code %q", errDetail, codeResourceUnknown)
			}
			if !strings.Contains(errDetail.GetMessage(), testCase.wantText) {
				t.Fatalf("message %q does not name %q", errDetail.GetMessage(), testCase.wantText)
			}
		})
	}
}

func TestTheConsoleLogTransferIsNamedAsTheConsoleLog(t *testing.T) {
	request := consoleLogArchiveRequest(inferenceNodeID.String(), uuid.NewString())
	if got := transferSubject(request); got != "the console log" {
		t.Fatalf("transferSubject = %q, want the console log", got)
	}
}
