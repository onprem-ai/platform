package providers

import (
	"fmt"
	"regexp"
	"strings"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// HuggingFace is the provider directory name of the Hugging Face hub.
const HuggingFace = "huggingface"

var (
	huggingFaceRepositoryPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?/[A-Za-z0-9._-]+$`)
	huggingFaceRevisionPattern   = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// huggingFace is the Hugging Face hub: a repository "<org>/<repo>" at a
// pinned 40-character commit, public, gated or private (a gated or private
// one is read with the Hugging Face access token the control plane sends). A
// commit never changes, so a new commit is a different model weight with a
// directory of its own.
//
// Key: <org>--<repo>--commit-<7 hex>[--sel-<7 hex>].
type huggingFace struct{}

func (huggingFace) Name() string { return HuggingFace }

func (huggingFace) sourceFromProtobuf(source *platformv1.CachedFileSetSource) (Source, error) {
	hub := source.GetHuggingface()
	repository, revision := hub.GetRepository(), hub.GetRevision()
	if repository == "" {
		return Source{}, fmt.Errorf("huggingface.repository must not be empty")
	}
	if !huggingFaceRepositoryPattern.MatchString(repository) {
		return Source{}, fmt.Errorf("huggingface.repository %q must be '<organization>/<repository>' "+
			"using letters, digits, '.', '_', and '-'", repository)
	}
	if strings.Contains(repository, idSeparator) {
		return Source{}, fmt.Errorf("huggingface.repository %q contains '--', which separates the parts of a "+
			"model weights cache key; such a repository cannot be named unambiguously", repository)
	}
	if revision == "" {
		return Source{}, fmt.Errorf("huggingface.revision must not be empty")
	}
	if !huggingFaceRevisionPattern.MatchString(revision) {
		return Source{}, fmt.Errorf("huggingface.revision %q must be a full 40-character lowercase "+
			"hexadecimal commit hash; branch names and tags are not accepted", revision)
	}
	selection, err := selectionFromProtobuf(hub.GetSelection(), "huggingface.selection.files")
	if err != nil {
		return Source{}, err
	}
	return Source{Provider: HuggingFace, Repository: repository, Revision: revision, Selection: selection}, nil
}

func (huggingFace) modelWeightsCacheKey(source Source) (string, error) {
	organization, name, _ := strings.Cut(source.Repository, "/")
	return checkDirectoryName(organization + idSeparator + name +
		idSeparator + "commit-" + source.Revision[:shortHashLength] + selectionPart(source.Selection))
}
