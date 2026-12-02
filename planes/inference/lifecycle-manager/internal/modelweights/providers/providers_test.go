package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// directoryNamesCorpusPath is the cases the control plane's derivation runs
// too: the two must agree byte for byte.
var directoryNamesCorpusPath = filepath.Join("..", "..", "..", "..", "..", "..",
	"contracts", "model-weights", "cache-keys.yaml")

type corpusSource struct {
	Provider   string    `yaml:"provider"`
	Repository string    `yaml:"repository"`
	Revision   string    `yaml:"revision"`
	Files      *[]string `yaml:"files"`
}

type directoryNamesCorpus struct {
	Accepted []struct {
		Name                 string       `yaml:"name"`
		Source               corpusSource `yaml:"source"`
		ModelWeightsCacheKey string       `yaml:"model_weights_cache_key"`
	} `yaml:"accepted"`
	Refused []struct {
		Name   string       `yaml:"name"`
		Source corpusSource `yaml:"source"`
		Names  []string     `yaml:"names"`
	} `yaml:"refused"`
}

// toProtobuf is the desired source a corpus case describes: a case with no
// files key has no selection, `files: []` has an empty one.
func (s corpusSource) toProtobuf() *platformv1.CachedFileSetSource {
	var selection *platformv1.FileSelection
	if s.Files != nil {
		selection = &platformv1.FileSelection{Files: *s.Files}
	}
	if s.Provider == HuggingFace {
		return &platformv1.CachedFileSetSource{Provider: &platformv1.CachedFileSetSource_Huggingface{
			Huggingface: &platformv1.HuggingFaceModelSource{Repository: s.Repository, Revision: s.Revision, Selection: selection},
		}}
	}
	return &platformv1.CachedFileSetSource{Provider: &platformv1.CachedFileSetSource_OnpremAi{
		OnpremAi: &platformv1.OnpremAiModelSource{Repository: s.Repository, Selection: selection},
	}}
}

func loadCorpus(t *testing.T) directoryNamesCorpus {
	t.Helper()
	content, err := os.ReadFile(directoryNamesCorpusPath)
	if err != nil {
		t.Fatalf("could not read the shared model weights cache key cases: %v", err)
	}
	var corpus directoryNamesCorpus
	if err := yaml.Unmarshal(content, &corpus); err != nil {
		t.Fatal(err)
	}
	if len(corpus.Accepted) == 0 || len(corpus.Refused) == 0 {
		t.Fatal("the shared model weights cache key cases are empty")
	}
	return corpus
}

// TestModelWeightIDsMatchTheSharedCases derives every accepted case's id and
// refuses every refused case with the names an operator acts on.
func TestModelWeightIDsMatchTheSharedCases(t *testing.T) {
	corpus := loadCorpus(t)
	for _, accepted := range corpus.Accepted {
		t.Run(accepted.Name, func(t *testing.T) {
			_, id, err := FromProtobuf(accepted.Source.toProtobuf())
			if err != nil {
				t.Fatalf("FromProtobuf() error = %v", err)
			}
			if id != accepted.ModelWeightsCacheKey {
				t.Fatalf("id = %q, want %q", id, accepted.ModelWeightsCacheKey)
			}
		})
	}
	for _, refused := range corpus.Refused {
		t.Run(refused.Name, func(t *testing.T) {
			_, id, err := FromProtobuf(refused.Source.toProtobuf())
			if err == nil {
				t.Fatalf("accepted with id %q, want a refusal", id)
			}
			for _, name := range refused.Names {
				if !strings.Contains(err.Error(), name) {
					t.Fatalf("refusal %q does not name %q", err, name)
				}
			}
		})
	}
}

// TestEveryProviderIsRegistered keeps the registry and the provider
// directory names in step.
func TestEveryProviderIsRegistered(t *testing.T) {
	for _, name := range []string{OnpremAi, HuggingFace} {
		if !Known(name) {
			t.Fatalf("provider %q is not registered", name)
		}
	}
	if len(Names()) != 2 {
		t.Fatalf("Names() = %v", Names())
	}
}
