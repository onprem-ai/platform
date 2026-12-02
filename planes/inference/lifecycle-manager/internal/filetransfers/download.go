package filetransfers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	bytestream "github.com/onprem-ai/platform/contracts/gen/go/google/bytestream"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
)

// planFileRequest is one control-plane-to-node request, parsed: the plan
// file it names and what the control plane announced it to be.
type planFileRequest struct {
	resourceName   string
	digest         string
	relativePath   string
	expectedSize   uint64
	expectedSHA256 string
}

// readPlanFile fetches one deployment plan file into the store: nothing when
// the node already holds it, otherwise ByteStream.Read from the bytes an
// earlier attempt left, then the announced size and SHA-256 checked before
// the file is kept.
func (c *Client) readPlanFile(
	ctx context.Context,
	request *platformv1.FileTransferRequest,
) (int64, string, error) {
	planFile, err := c.parsePlanFileRequest(request)
	if err != nil {
		return 0, "", err
	}
	held, err := c.deploymentPlans.HeldFile(
		planFile.digest, planFile.relativePath, planFile.expectedSize, planFile.expectedSHA256)
	if err != nil {
		return 0, "", storeRefusal(planFile, err)
	}
	if held {
		return int64(planFile.expectedSize), planFile.expectedSHA256, nil //nolint:gosec // a held file's size was read from disk, so it fits.
	}
	deadline := deadlineOf(request)
	if remainingSeconds := time.Until(deadline).Seconds(); remainingSeconds <= 0 {
		return 0, "", refuse(codeDeadlineExceeded, fmt.Sprintf(
			"The control plane's deadline for this file transfer, %s, passed %.1f "+
				"seconds before this inference node started fetching %s, so it fetched "+
				"nothing. The control plane asks for it again.",
			isoformat(deadline), -remainingSeconds, planFile.resourceName), true)
	}
	err = c.withAttempts(ctx, planFile.resourceName,
		fmt.Sprintf("fetch the deployment plan file %s", planFile.resourceName), deadline,
		func(timeoutSeconds float64, _ int) (bool, string, error) {
			return c.readAttempt(ctx, planFile, timeoutSeconds)
		})
	if err != nil {
		// The replica waiting for this plan names why the file is not here,
		// not only that it is missing (deploymentplans.Store.Promote).
		var refused *fileTransferRefused
		if errors.As(err, &refused) && refused.detail != nil {
			c.deploymentPlans.RecordFetchFailure(
				planFile.digest, planFile.relativePath, refused.detail.GetMessage())
		}
		return 0, "", err
	}
	return int64(planFile.expectedSize), planFile.expectedSHA256, nil //nolint:gosec // the committed file's size was read from disk, so it fits.
}

// parsePlanFileRequest checks the resource name — the grammar, this node's
// own id, the plan digest and the relative path — and the announced SHA-256.
func (c *Client) parsePlanFileRequest(request *platformv1.FileTransferRequest) (planFileRequest, error) {
	resourceName := request.GetResourceName()
	match := planFileResourceNamePattern.FindStringSubmatch(resourceName)
	if match == nil {
		return planFileRequest{}, refuse(codeResourceUnknown, fmt.Sprintf(
			"This inference node does not recognize the resource %q. It fetches "+
				"deployment plan files named inference-nodes/<inference_node_id>/"+
				"deployment-plans/<deployment_plan_digest>/<relative_path>.",
			resourceName), false)
	}
	namedInferenceNodeID, err := parseIdentifier(match[1], "inference node id", resourceName)
	if err != nil {
		return planFileRequest{}, err
	}
	if !c.inferenceNodeIDValid || namedInferenceNodeID != c.inferenceNodeID {
		return planFileRequest{}, refuse(codeResourceUnknown, fmt.Sprintf(
			"The resource %q names inference node %s; this inference node is %s.",
			resourceName, namedInferenceNodeID.String(), c.inferenceNodeIDText), false)
	}
	digest, relativePath := match[2], match[3]
	if !deploymentplans.ValidDigest(digest) {
		return planFileRequest{}, refuse(codeResourceUnknown, fmt.Sprintf(
			"The resource %q names the deployment plan %q, which is not tree- followed "+
				"by a lowercase hex SHA-256.",
			resourceName, digest), false)
	}
	if err := deploymentplans.ValidateRelativePath(relativePath); err != nil {
		return planFileRequest{}, refuse(codeResourceUnknown, fmt.Sprintf(
			"The resource %q cannot be fetched: %v.", resourceName, err), false)
	}
	if !sha256HexPattern.MatchString(request.GetExpectedSha256()) {
		return planFileRequest{}, refuse(codeRequestInvalid, fmt.Sprintf(
			"The request to fetch %q announces the SHA-256 %q, which is not a lowercase "+
				"hex SHA-256, so the file could not be verified and was not fetched.",
			resourceName, request.GetExpectedSha256()), false)
	}
	return planFileRequest{
		resourceName:   resourceName,
		digest:         digest,
		relativePath:   relativePath,
		expectedSize:   request.GetExpectedSizeBytes(),
		expectedSHA256: request.GetExpectedSha256(),
	}, nil
}

// readAttempt is one attempt: resume at the bytes already held, read the
// rest, and keep the file only when it is the announced one. An attempt
// that fell short keeps its bytes for the next one.
func (c *Client) readAttempt(
	ctx context.Context,
	planFile planFileRequest,
	timeoutSeconds float64,
) (bool, string, error) {
	download, err := c.deploymentPlans.BeginDownload(
		planFile.digest, planFile.relativePath, planFile.expectedSize, planFile.expectedSHA256)
	if err != nil {
		return false, "", storeRefusal(planFile, err)
	}
	//nolint:gosec // offsets are never negative.
	if uint64(download.Offset()) < planFile.expectedSize {
		shortfall, err := c.receive(ctx, planFile, download, timeoutSeconds)
		if err != nil || shortfall != "" {
			if closeErr := download.Close(); closeErr != nil {
				c.log.Error(fmt.Sprintf(
					"Could not close the partial deployment plan file %s (%T): %v",
					planFile.resourceName, closeErr, closeErr))
			}
			return false, shortfall, err
		}
	}
	if _, _, err := download.Commit(); err != nil {
		var mismatch *deploymentplans.FileMismatchError
		if errors.As(err, &mismatch) {
			return false, "", refuse(codePlanFileMismatch, fmt.Sprintf(
				"This inference node fetched %s, but %v. The control plane asks for it "+
					"again; if this repeats, the stored deployment plan on the control "+
					"plane is damaged and the inference service must be deployed again.",
				planFile.resourceName, mismatch), true)
		}
		return false, "", storeRefusal(planFile, err)
	}
	return true, "", nil
}

// receive dials the control plane and reads the file from the download's
// offset into it. A shortfall is the stream ending before the announced
// size; an error is a gRPC failure, or a refusal when the bytes cannot be
// the announced file.
func (c *Client) receive(
	ctx context.Context,
	planFile planFileRequest,
	download *deploymentplans.Download,
	timeoutSeconds float64,
) (string, error) {
	controlPlaneAddress, _ := c.attachedAddress()
	connection, err := c.dialer(controlPlaneAddress)
	if err != nil {
		return "", err
	}
	defer func() { _ = connection.Close() }()
	rpcContext, cancel := context.WithTimeout(
		ctx, time.Duration(timeoutSeconds*float64(time.Second)))
	defer cancel()
	stream, err := connection.Read(rpcContext, &bytestream.ReadRequest{
		ResourceName: planFile.resourceName,
		ReadOffset:   download.Offset(),
	})
	if err != nil {
		return "", err
	}
	for {
		response, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		if _, err := download.Write(response.GetData()); err != nil {
			if discardErr := download.Discard(); discardErr != nil {
				err = errors.Join(err, discardErr)
			}
			return "", refuse(codePlanFileMismatch, fmt.Sprintf(
				"This inference node stopped fetching %s and deleted what it had: %v. "+
					"The control plane asks for it again.",
				planFile.resourceName, err), true)
		}
	}
	//nolint:gosec // offsets are never negative.
	if uint64(download.Offset()) < planFile.expectedSize {
		return fmt.Sprintf("the control plane ending the read at %d of %d bytes",
			download.Offset(), planFile.expectedSize), nil
	}
	return "", nil
}

// storeRefusal is a failure of this node's own disk while keeping a plan
// file: an operator can act on it (a full or read-only data directory), so
// it is answered with its complete reason, not reported as a defect.
func storeRefusal(planFile planFileRequest, err error) *fileTransferRefused {
	return refuse(codeTransferFailed, fmt.Sprintf(
		"This inference node could not keep %s in its data directory: %v. Check that "+
			"the inference node's data directory has free space and is writable; the "+
			"control plane asks for the file again.",
		planFile.resourceName, err), true)
}
