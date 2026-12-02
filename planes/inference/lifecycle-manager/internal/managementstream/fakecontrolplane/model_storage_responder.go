package fakecontrolplane

import (
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// WithModelStorage attaches a fake model-storage origin the fake answers
// ModelStorageRequest messages from. Without it, model-storage requests get
// the refusal a control plane answers when it cannot reach the license
// server, which the tests can also use.
func WithModelStorage(origin *FakeModelStorage) Option {
	return func(c *configuration) { c.modelStorage = origin }
}

// respondModelStorage answers one ModelStorageRequest from the node, using
// the attached origin. The control plane asks the license server for file
// listings and signed URLs; this fake just serves them.
func (s *service) respondModelStorage(
	request *platformv1.ModelStorageRequest,
) *platformv1.ModelStorageResponse {
	if s.configuration.modelStorage == nil {
		return &platformv1.ModelStorageResponse{
			RequestId: request.GetRequestId(),
			Error: &platformv1.ErrorDetail{
				Code:      "license-server-unavailable",
				Message:   "Cannot reach the license server (ConnectError): ___probe___ no origin is attached to the fake control plane",
				Retryable: false,
			},
		}
	}
	origin := s.configuration.modelStorage
	switch branch := request.GetRequest().(type) {
	case *platformv1.ModelStorageRequest_ListFiles:
		dirName := branch.ListFiles.GetDirectoryName()
		prefix := branch.ListFiles.GetPrefix()
		objects, _, err := origin.FileList(dirName, prefix)
		if err != nil {
			return &platformv1.ModelStorageResponse{
				RequestId: request.GetRequestId(),
				Error: &platformv1.ErrorDetail{
					Code:      "model-storage-error",
					Message:   err.Error(),
					Retryable: false,
				},
			}
		}
		fileList := &platformv1.ModelStorageFileList{
			DirectoryName: dirName,
			Prefix:        prefix,
		}
		for _, object := range objects {
			fileList.Objects = append(fileList.Objects, &platformv1.ModelStorageFile{
				RelativePath: object["relative_path"].(string),
				SizeBytes:    uint64(object["size_bytes"].(int64)), //nolint:gosec // a file-content length the fake itself widened from len(); non-negative by construction
			})
		}
		return &platformv1.ModelStorageResponse{
			RequestId: request.GetRequestId(),
			Response:  &platformv1.ModelStorageResponse_FileList{FileList: fileList},
		}
	case *platformv1.ModelStorageRequest_Access:
		dirName := branch.Access.GetDirectoryName()
		relativePath := branch.Access.GetRelativePath()
		content, err := origin.ReadFile(dirName, relativePath)
		if err != nil {
			return &platformv1.ModelStorageResponse{
				RequestId: request.GetRequestId(),
				Error: &platformv1.ErrorDetail{
					Code:      "model-storage-error",
					Message:   err.Error(),
					Retryable: false,
				},
			}
		}
		digest := sha256sum(content)
		return &platformv1.ModelStorageResponse{
			RequestId: request.GetRequestId(),
			Response: &platformv1.ModelStorageResponse_Access{Access: &platformv1.ModelStorageAccess{
				RelativePath: relativePath,
				Url:          origin.AccessURL(dirName, relativePath),
				SizeBytes:    uint64(len(content)),
				// The contract's complete access-grant shape: the provider
				// client's validation refuses a grant with
				// no source id or expiry, so the fake answers with both.
				SourceId:  "fake-model-storage-source",
				ExpiresAt: timestamppb.New(time.Now().Add(5 * time.Minute)),
				Checksums: map[string]string{"sha256": digest},
				Etag:      `"fake-etag-"` + digest[:16],
				VersionId: "fake-version-id",
			}},
		}
	default:
		return &platformv1.ModelStorageResponse{
			RequestId: request.GetRequestId(),
			Error: &platformv1.ErrorDetail{
				Code:      "model-storage-error",
				Message:   "the fake control plane received a model-storage request with no branch",
				Retryable: false,
			},
		}
	}
}

func sha256sum(content []byte) string {
	digest := newSHA256()
	digest.Write(content)
	return hexEncode(digest.Sum(nil))
}
