// Package providers is the seam between the model weights and the parties
// they are downloaded from. Each provider owns two rules: how a desired
// source is validated, and how its model weights cache key (the directory name under
// <cached file set directory>/<provider>/) is derived. The key must be derived
// exactly as the control plane derives it; contracts/model-weights/
// cache-keys.yaml holds the cases both sides test against.
//
// A new provider is one file here implementing provider, plus one entry in
// the registry below. Nothing outside this package knows how a key is built.
package providers

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// Source is one desired model weight source after validation, provider
// independent: what to download, from where, and which files.
type Source struct {
	// Provider is the provider directory name ("onprem-ai", "huggingface").
	Provider string
	// Repository is the provider's name of what is downloaded: the published
	// repository name in OnPrem AI model storage, "<org>/<repo>" on Hugging
	// Face.
	Repository string
	// Revision is the pinned commit; empty for a provider without one.
	Revision string
	// Selection is the selected files; nil downloads every file, an empty
	// non-nil list downloads none.
	Selection *Selection
}

// Selection is an explicit list of files to download.
type Selection struct {
	Files []string
}

// provider is one party model weights are downloaded from.
type provider interface {
	// Name is the provider directory name and the value persisted with every
	// download job.
	Name() string
	// sourceFromProtobuf validates the provider's part of a desired source.
	sourceFromProtobuf(source *platformv1.CachedFileSetSource) (Source, error)
	// modelWeightsCacheKey derives the model weights cache key of a validated source.
	modelWeightsCacheKey(source Source) (string, error)
}

var registry = []provider{onpremAi{}, huggingFace{}}

// Names lists the provider directory names.
func Names() []string {
	names := make([]string, 0, len(registry))
	for _, provider := range registry {
		names = append(names, provider.Name())
	}
	return names
}

// Known reports whether a name is a provider directory name.
func Known(name string) bool {
	for _, registered := range registry {
		if registered.Name() == name {
			return true
		}
	}
	return false
}

// FromProtobuf validates a desired source with the provider it names and
// derives its model weights cache key.
func FromProtobuf(source *platformv1.CachedFileSetSource) (Source, string, error) {
	var chosen provider
	switch source.GetProvider().(type) {
	case *platformv1.CachedFileSetSource_OnpremAi:
		chosen = onpremAi{}
	case *platformv1.CachedFileSetSource_Huggingface:
		chosen = huggingFace{}
	default:
		return Source{}, "", fmt.Errorf("source must name exactly one provider (onprem_ai or huggingface); none is set")
	}
	validated, err := chosen.sourceFromProtobuf(source)
	if err != nil {
		return Source{}, "", err
	}
	key, err := chosen.modelWeightsCacheKey(validated)
	if err != nil {
		return Source{}, "", err
	}
	return validated, key, nil
}

// idSeparator joins the parts of a model weights cache key.
const idSeparator = "--"

// shortHashLength is the characters of a commit or a selection digest in an
// key: Git's short hash length.
const shortHashLength = 7

// maxDirectoryNameBytes is the longest directory name every supported
// filesystem accepts.
const maxDirectoryNameBytes = 255

// selectionPart is "--sel-<7 hex>" for a selection, "" without one: the start
// of the SHA-256 of the selected paths, sorted and joined with newlines, so
// the order of the list does not change the key. It covers the list of
// paths only, never their content: a corrected file keeps the key.
func selectionPart(selection *Selection) string {
	if selection == nil {
		return ""
	}
	sorted := slices.Clone(selection.Files)
	slices.Sort(sorted)
	digest := sha256.Sum256([]byte(strings.Join(sorted, "\n")))
	return idSeparator + "sel-" + hex.EncodeToString(digest[:])[:shortHashLength]
}

// checkDirectoryName refuses a key no filesystem can hold or that could
// escape the provider directory.
func checkDirectoryName(key string) (string, error) {
	if len(key) > maxDirectoryNameBytes {
		return "", fmt.Errorf("the model weights cache key %q has %d bytes, more than the %d a directory name may have; "+
			"use a shorter repository name", key, len(key), maxDirectoryNameBytes)
	}
	if err := ValidatePathComponent(key, "model_weights_cache_key"); err != nil {
		return "", err
	}
	return key, nil
}

// selectionFromProtobuf validates the selected paths: nil when the source
// sets no selection.
func selectionFromProtobuf(selection *platformv1.FileSelection, field string) (*Selection, error) {
	if selection == nil {
		return nil, nil
	}
	files := selection.GetFiles()
	seen := map[string]bool{}
	for _, entry := range files {
		if err := validateRelativePath(entry, field+" entry"); err != nil {
			return nil, err
		}
		if seen[entry] {
			return nil, fmt.Errorf("%s names %q twice", field, entry)
		}
		seen[entry] = true
	}
	return &Selection{Files: slices.Clone(files)}, nil
}

// ValidatePathComponent validates one component below a provider directory,
// refusing anything that could escape the root or hide the directory from
// the operator.
func ValidatePathComponent(value, fieldName string) error {
	if value == "" {
		return fmt.Errorf("%s must not be empty", fieldName)
	}
	if value != strings.TrimSpace(value) {
		return fmt.Errorf("%s %q must not start or end with whitespace", fieldName, value)
	}
	if strings.ContainsAny(value, "/\\") {
		return fmt.Errorf("%s %q must be a single path component and must not contain '/' or '\\'", fieldName, value)
	}
	if value == "." || value == ".." || strings.HasPrefix(value, ".") {
		return fmt.Errorf("%s %q must not be '.', '..', or start with '.'", fieldName, value)
	}
	for _, character := range value {
		if character < 32 || character == 127 {
			return fmt.Errorf("%s %q must not contain control characters or NUL", fieldName, value)
		}
	}
	return nil
}

// validateRelativePath validates a relative path inside a repository.
func validateRelativePath(value, fieldName string) error {
	if value == "" {
		return fmt.Errorf("%s must not be empty", fieldName)
	}
	if value != strings.TrimSpace(value) {
		return fmt.Errorf("%s %q must not start or end with whitespace", fieldName, value)
	}
	if strings.HasPrefix(value, "/") || strings.Contains(value, "\\") {
		return fmt.Errorf("%s %q must be a relative path using '/' separators", fieldName, value)
	}
	for _, character := range value {
		if character < 32 || character == 127 {
			return fmt.Errorf("%s %q must not contain control characters or NUL", fieldName, value)
		}
	}
	for _, component := range strings.Split(value, "/") {
		if component == "" || component == "." || component == ".." || strings.HasPrefix(component, ".") {
			return fmt.Errorf("%s %q must not contain empty, '.', '..', or hidden path components", fieldName, value)
		}
	}
	return nil
}
