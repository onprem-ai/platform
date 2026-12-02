package providers

import (
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// OnpremAi is the provider directory name of OnPrem AI model storage.
const OnpremAi = "onprem-ai"

// onpremAi is OnPrem AI model storage: signed repositories, each named by
// its published repository name. A repository has no revision: the publisher
// may correct it in place, and the node updates its copy under the same
// model weights cache key.
//
// A repository is its published name, one safe path component
// (<org>--<model>[--<variant>]).
//
// Key: the repository's name[--sel-<7 hex>].
type onpremAi struct{}

func (onpremAi) Name() string { return OnpremAi }

// validateOnpremAiRepository accepts a repository's published name: one safe
// path component, for example onprem-ai--olmOCR-bench--pages-200dpi.
func validateOnpremAiRepository(value, fieldName string) error {
	return ValidatePathComponent(value, fieldName)
}

func (onpremAi) sourceFromProtobuf(source *platformv1.CachedFileSetSource) (Source, error) {
	onprem := source.GetOnpremAi()
	if err := validateOnpremAiRepository(onprem.GetRepository(), "onprem_ai.repository"); err != nil {
		return Source{}, err
	}
	selection, err := selectionFromProtobuf(onprem.GetSelection(), "onprem_ai.selection.files")
	if err != nil {
		return Source{}, err
	}
	return Source{Provider: OnpremAi, Repository: onprem.GetRepository(), Selection: selection}, nil
}

func (onpremAi) modelWeightsCacheKey(source Source) (string, error) {
	return checkDirectoryName(source.Repository + selectionPart(source.Selection))
}
