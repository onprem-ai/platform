package filetransfers

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// planComposeFile is the one plan file the download tests fetch: long enough
// that a drop after a few bytes leaves most of it to resume.
var planComposeFile = []byte("services:\n  engine:\n    image: registry.example/engine@sha256:0000\n")

func hexSHA256(content []byte) string {
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:])
}

// planOf is a one-file plan's reference and the digest it is stored under.
func planOf(t *testing.T, content []byte) deploymentplans.Reference {
	t.Helper()
	files := []deploymentplans.File{{
		RelativePath: "compose.yaml",
		SizeBytes:    uint64(len(content)),
		SHA256:       hexSHA256(content),
	}}
	return deploymentplans.Reference{
		Digest:        deploymentplans.TreeDigest(files),
		FormatVersion: deploymentplans.FormatVersion,
		Files:         files,
	}
}

func planFileResourceName(inferenceNodeIDText, digest, relativePath string) string {
	return fmt.Sprintf("inference-nodes/%s/deployment-plans/%s/%s", inferenceNodeIDText, digest, relativePath)
}

// planFileTransferRequest is the request the control plane sends for one plan file.
func planFileTransferRequest(resourceName string, content []byte) *platformv1.FileTransferRequest {
	return &platformv1.FileTransferRequest{
		FileTransferId:    uuid.NewString(),
		Direction:         platformv1.FileTransferDirection_FILE_TRANSFER_DIRECTION_CONTROL_PLANE_TO_INFERENCE_NODE,
		ResourceName:      resourceName,
		ExpectedSizeBytes: uint64(len(content)),
		ExpectedSha256:    hexSHA256(content),
	}
}

func TestAPlanFileIsFetchedVerifiedAndHeld(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true, withDeploymentPlans: true})
	reference := planOf(t, planComposeFile)
	resourceName := planFileResourceName(inferenceNodeID.String(), reference.Digest, "compose.yaml")
	h.server.serve(resourceName, planComposeFile)

	h.handle(t, planFileTransferRequest(resourceName, planComposeFile))

	completed := h.completion(t)
	if completed.GetError() != nil {
		t.Fatalf("the fetch failed: %v", completed.GetError())
	}
	if completed.GetByteSize() != uint64(len(planComposeFile)) || completed.GetSha256() != hexSHA256(planComposeFile) {
		t.Fatalf("completion = %d bytes, %s", completed.GetByteSize(), completed.GetSha256())
	}
	readiness, err := deploymentplans.NewStore(h.dataDirectory).Promote(reference)
	if err != nil || !readiness.Held {
		t.Fatalf("Promote = %+v, %v", readiness, err)
	}
}

func TestADroppedReadResumesAtTheBytesAlreadyHeld(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true, withDeploymentPlans: true})
	h.server.dropReadAfterBytes = 8
	reference := planOf(t, planComposeFile)
	resourceName := planFileResourceName(inferenceNodeID.String(), reference.Digest, "compose.yaml")
	h.server.serve(resourceName, planComposeFile)

	h.handle(t, planFileTransferRequest(resourceName, planComposeFile))

	if errDetail := h.completion(t).GetError(); errDetail != nil {
		t.Fatalf("the fetch failed: %v", errDetail)
	}
	if offsets := h.server.reads(); !slices.Equal(offsets, []int64{0, 8}) {
		t.Fatalf("read offsets = %v, want [0 8]", offsets)
	}
}

func TestBytesThatAreNotTheAnnouncedFileAreRefusedAndNotKept(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true, withDeploymentPlans: true})
	reference := planOf(t, planComposeFile)
	resourceName := planFileResourceName(inferenceNodeID.String(), reference.Digest, "compose.yaml")
	tampered := slices.Clone(planComposeFile)
	tampered[0] = 'X'
	h.server.serve(resourceName, tampered)

	h.handle(t, planFileTransferRequest(resourceName, planComposeFile))

	errDetail := h.completion(t).GetError()
	if errDetail == nil || errDetail.GetCode() != codePlanFileMismatch {
		t.Fatalf("error = %v, want %q", errDetail, codePlanFileMismatch)
	}
	if !errDetail.GetRetryable() || !strings.Contains(errDetail.GetMessage(), "so the bytes were deleted") {
		t.Fatalf("error = %v", errDetail)
	}
	held, err := deploymentplans.NewStore(h.dataDirectory).HeldFile(
		reference.Digest, "compose.yaml", uint64(len(planComposeFile)), hexSHA256(planComposeFile))
	if err != nil || held {
		t.Fatalf("HeldFile = %v, %v", held, err)
	}
}

func TestMoreBytesThanAnnouncedAreRefused(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true, withDeploymentPlans: true})
	reference := planOf(t, planComposeFile)
	resourceName := planFileResourceName(inferenceNodeID.String(), reference.Digest, "compose.yaml")
	h.server.serve(resourceName, append(slices.Clone(planComposeFile), "extra"...))

	h.handle(t, planFileTransferRequest(resourceName, planComposeFile))

	errDetail := h.completion(t).GetError()
	if errDetail == nil || errDetail.GetCode() != codePlanFileMismatch ||
		!strings.Contains(errDetail.GetMessage(), "deleted what it had") {
		t.Fatalf("error = %v", errDetail)
	}
}

func TestAHeldPlanFileIsNotFetchedAgain(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true, withDeploymentPlans: true})
	reference := planOf(t, planComposeFile)
	resourceName := planFileResourceName(inferenceNodeID.String(), reference.Digest, "compose.yaml")
	h.server.serve(resourceName, planComposeFile)
	h.handle(t, planFileTransferRequest(resourceName, planComposeFile))

	h.client.HandleFileTransferRequest(t.Context(), planFileTransferRequest(resourceName, planComposeFile))
	h.drain(t)

	completions := h.completions(t)
	if len(completions) != 2 || completions[1].GetError() != nil ||
		completions[1].GetSha256() != hexSHA256(planComposeFile) {
		t.Fatalf("completions = %v", completions)
	}
	if reads := h.server.reads(); len(reads) != 1 {
		t.Fatalf("the held file was read again: offsets %v", reads)
	}
}

func TestAPlanFileRequestThatCannotBeFetchedIsAnsweredWithItsReason(t *testing.T) {
	reference := planOf(t, planComposeFile)
	cases := map[string]struct {
		resourceName   string
		expectedSHA256 string
		wantCode       string
		wantMessage    string
	}{
		"another node": {
			resourceName: planFileResourceName(uuid.NewString(), reference.Digest, "compose.yaml"),
			wantCode:     codeResourceUnknown,
			wantMessage:  "this inference node is " + inferenceNodeID.String(),
		},
		"not a plan digest": {
			resourceName: planFileResourceName(inferenceNodeID.String(), "sha256-abc", "compose.yaml"),
			wantCode:     codeResourceUnknown,
			wantMessage:  "not tree- followed by a lowercase hex SHA-256",
		},
		"escaping path": {
			resourceName: planFileResourceName(inferenceNodeID.String(), reference.Digest, "container-files/../../x"),
			wantCode:     codeResourceUnknown,
			wantMessage:  "is not a plain relative path",
		},
		"no announced sha": {
			resourceName:   planFileResourceName(inferenceNodeID.String(), reference.Digest, "compose.yaml"),
			expectedSHA256: "none",
			wantCode:       codeRequestInvalid,
			wantMessage:    `announces the SHA-256 "none"`,
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			h := buildNodeTransfer(t, transferHarnessOptions{withServer: true, withDeploymentPlans: true})
			request := planFileTransferRequest(testCase.resourceName, planComposeFile)
			if testCase.expectedSHA256 != "" {
				request.ExpectedSha256 = testCase.expectedSHA256
			}

			h.handle(t, request)

			errDetail := h.completion(t).GetError()
			if errDetail == nil || errDetail.GetCode() != testCase.wantCode ||
				!strings.Contains(errDetail.GetMessage(), testCase.wantMessage) {
				t.Fatalf("error = %v, want %q containing %q", errDetail, testCase.wantCode, testCase.wantMessage)
			}
			if reads := h.server.reads(); len(reads) != 0 {
				t.Fatalf("a refused request was read: offsets %v", reads)
			}
		})
	}
}

// TestAPlanFileANewConnectionCannotFetchSaysWhyEverywhere is the node's half
// of a control plane whose certificate stopped naming the address the node
// dials: the management stream it already holds works, every new connection
// fails. The fetch ends with the complete reason (never "waiting for 2 of 2
// files" alone), the file transfers' connection status turns FAILED with it,
// and the replica waiting for the plan names it too.
func TestAPlanFileANewConnectionCannotFetchSaysWhyEverywhere(t *testing.T) {
	reason := "the TLS connection to the control plane at 192.0.2.10:443 did not complete: " +
		"the certificate presented by 192.0.2.10:443 does not name 192.0.2.10"
	h := buildNodeTransfer(t, transferHarnessOptions{
		withDeploymentPlans: true,
		dialer: func(string) (byteStreamConnection, error) {
			return nil, status.Error(codes.Unavailable, reason)
		},
	})
	reference := planOf(t, planComposeFile)
	h.client.Attach(h.sender.send, "192.0.2.10:443")

	h.handle(t, planFileTransferRequest(
		planFileResourceName(inferenceNodeID.String(), reference.Digest, "compose.yaml"), planComposeFile))

	errDetail := h.completion(t).GetError()
	if errDetail == nil || !strings.Contains(errDetail.GetMessage(), reason) {
		t.Fatalf("completion error = %v, want the connection's reason %q", errDetail, reason)
	}
	connection := h.client.ConnectionStatus()
	if connection.GetKind() != platformv1.ConnectionKind_CONNECTION_KIND_FILE_TRANSFERS ||
		connection.GetPhase() != platformv1.ConnectionPhase_CONNECTION_PHASE_FAILED ||
		connection.GetEndpoint() != "192.0.2.10:443" ||
		!strings.Contains(connection.GetError().GetMessage(), reason) {
		t.Fatalf("file transfers connection = %v, want FAILED at 192.0.2.10:443 naming the reason", connection)
	}
	readiness, err := h.client.deploymentPlans.Promote(reference)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readiness.Waiting, reason) {
		t.Fatalf("the replica waits with %q, which does not name why the file is missing", readiness.Waiting)
	}
}
