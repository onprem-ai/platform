package modelweights

import (
	"strings"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/providers"
)

func onpremSpec(modelWeightsCacheKey, repository string) *platformv1.ModelWeightSpec {
	return &platformv1.ModelWeightSpec{
		ModelWeightsCacheKey: modelWeightsCacheKey,
		Source: &platformv1.CachedFileSetSource{Provider: &platformv1.CachedFileSetSource_OnpremAi{
			OnpremAi: &platformv1.OnpremAiModelSource{Repository: repository},
		}},
	}
}

func TestSpecFromProtobufOnpremAi(t *testing.T) {
	spec, err := SpecFromProtobuf(onpremSpec("___probe___org--repo", "___probe___org--repo"))
	if err != nil {
		t.Fatalf("SpecFromProtobuf() error = %v, want nil", err)
	}
	if spec.Provider() != onpremAiProvider {
		t.Fatalf("provider = %q, want onprem-ai", spec.Provider())
	}
	if spec.RelativeDestination() != "onprem-ai/___probe___org--repo" {
		t.Fatalf("destination = %q, want onprem-ai/___probe___org--repo", spec.RelativeDestination())
	}
	if spec.repository() != "___probe___org--repo" {
		t.Fatalf("repository = %q, want ___probe___org--repo", spec.repository())
	}
	if files, selected := spec.jobSource().SelectedFiles(); selected {
		t.Fatalf("selection = %v, want none: the whole repository", files)
	}
}

func TestSpecFromProtobufRefusesAMismatchedRepository(t *testing.T) {
	_, err := SpecFromProtobuf(onpremSpec("___probe___org--repo", "___probe___different-name"))
	want := `model_weights_cache_key "___probe___org--repo" must be "___probe___different-name" for the onprem-ai repository "___probe___different-name"`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want the identity-rule refusal containing %q", err, want)
	}
}

const selectionRepository = "___probe___org--repo--model"

func onpremSelectionSpec(modelWeightsCacheKey string, files ...string) *platformv1.ModelWeightSpec {
	return &platformv1.ModelWeightSpec{
		ModelWeightsCacheKey: modelWeightsCacheKey,
		Source:               onpremSelectionSource(files...),
	}
}

func onpremSelectionSource(files ...string) *platformv1.CachedFileSetSource {
	return &platformv1.CachedFileSetSource{Provider: &platformv1.CachedFileSetSource_OnpremAi{
		OnpremAi: &platformv1.OnpremAiModelSource{
			Repository: selectionRepository, Selection: &platformv1.FileSelection{Files: files},
		},
	}}
}

// selectionModelWeightsCacheKey is the id of the repository with
// "config.json\nmodel.safetensors" selected: the repository, then the
// selection digest.
func selectionModelWeightsCacheKey(t *testing.T) string {
	t.Helper()
	_, id, err := providers.FromProtobuf(onpremSelectionSource("model.safetensors", "config.json"))
	if err != nil {
		t.Fatalf("providers.FromProtobuf() error = %v", err)
	}
	if !strings.HasPrefix(id, selectionRepository+"--sel-") || len(id) != len(selectionRepository)+len("--sel-")+7 {
		t.Fatalf("id = %q, want %s--sel-<7 hex>", id, selectionRepository)
	}
	return id
}

func TestSpecFromProtobufOnpremAiFileSelection(t *testing.T) {
	modelWeightsCacheKey := selectionModelWeightsCacheKey(t)
	spec, err := SpecFromProtobuf(onpremSelectionSpec(modelWeightsCacheKey, "model.safetensors", "config.json"))
	if err != nil {
		t.Fatalf("SpecFromProtobuf() error = %v, want nil", err)
	}
	if spec.RelativeDestination() != "onprem-ai/"+modelWeightsCacheKey {
		t.Fatalf("destination = %q, want onprem-ai/%s", spec.RelativeDestination(), modelWeightsCacheKey)
	}
	if spec.repository() != selectionRepository {
		t.Fatalf("repository = %q, want the published %s", spec.repository(), selectionRepository)
	}
	files, selected := spec.jobSource().SelectedFiles()
	if got := strings.Join(files, ","); !selected || got != "model.safetensors,config.json" {
		t.Fatalf("job files = %q (selected %v), want the selection as sent", got, selected)
	}
}

func TestSpecFromProtobufOnpremAiEmptySelectionSelectsNothing(t *testing.T) {
	_, modelWeightsCacheKey, err := providers.FromProtobuf(onpremSelectionSource())
	if err != nil {
		t.Fatalf("providers.FromProtobuf() error = %v", err)
	}
	if modelWeightsCacheKey == selectionRepository {
		t.Fatalf("id = %q, want the empty selection to carry its own digest", modelWeightsCacheKey)
	}
	spec, err := SpecFromProtobuf(onpremSelectionSpec(modelWeightsCacheKey))
	if err != nil {
		t.Fatalf("SpecFromProtobuf() error = %v, want nil", err)
	}
	files, selected := spec.jobSource().SelectedFiles()
	if !selected || len(files) != 0 {
		t.Fatalf("selection = %v (selected %v), want an empty selection", files, selected)
	}
}

func TestSpecFromProtobufRefusesABadOnpremAiFileSelection(t *testing.T) {
	modelWeightsCacheKey := selectionModelWeightsCacheKey(t)
	cases := map[string]struct {
		spec *platformv1.ModelWeightSpec
		want string
	}{
		"id without digest": {onpremSelectionSpec(selectionRepository, "config.json", "model.safetensors"),
			`must be "` + modelWeightsCacheKey + `"`},
		"escaping path": {onpremSelectionSpec(modelWeightsCacheKey, "../etc/passwd"),
			"onprem_ai.selection.files entry"},
		"duplicate": {onpremSelectionSpec(modelWeightsCacheKey, "config.json", "config.json"),
			`names "config.json" twice`},
	}
	for name, testCase := range cases {
		if _, err := SpecFromProtobuf(testCase.spec); err == nil || !strings.Contains(err.Error(), testCase.want) {
			t.Fatalf("%s: error = %v, want a refusal containing %q", name, err, testCase.want)
		}
	}
}

func TestSpecFromProtobufHuggingFace(t *testing.T) {
	const revision = "0123456789abcdef0123456789abcdef01234567"
	source := &platformv1.CachedFileSetSource{Provider: &platformv1.CachedFileSetSource_Huggingface{
		Huggingface: &platformv1.HuggingFaceModelSource{
			Repository: "org/___probe___repo",
			Revision:   revision,
			Selection:  &platformv1.FileSelection{Files: []string{"config.json"}},
		},
	}}
	spec, err := SpecFromProtobuf(&platformv1.ModelWeightSpec{
		ModelWeightsCacheKey: "org--___probe___repo--commit-0123456--sel-" + selectionDigest(t, source),
		Source:               source,
	})
	if err != nil {
		t.Fatalf("SpecFromProtobuf() error = %v, want nil", err)
	}
	if spec.Provider() != huggingFaceProvider {
		t.Fatalf("provider = %q, want huggingface", spec.Provider())
	}
	job := spec.jobSource()
	if !job.IsHuggingFace() || job.Repository != "org/___probe___repo" || job.Revision != revision {
		t.Fatalf("job source = %+v, want the pinned Hugging Face repository", job)
	}
	if files, selected := job.SelectedFiles(); !selected || strings.Join(files, ",") != "config.json" {
		t.Fatalf("selection = %v (selected %v), want config.json", files, selected)
	}
}

// selectionDigest is the 7 hex characters of a source's selection, read
// from the id the provider derives.
func selectionDigest(t *testing.T, source *platformv1.CachedFileSetSource) string {
	t.Helper()
	_, id, err := providers.FromProtobuf(source)
	if err != nil {
		t.Fatalf("providers.FromProtobuf() error = %v", err)
	}
	_, digest, found := strings.Cut(id, "--sel-")
	if !found {
		t.Fatalf("id = %q, want a selection digest", id)
	}
	return digest
}

func TestSpecFromProtobufRefusesAHuggingFaceIDWithoutTheCommit(t *testing.T) {
	_, err := SpecFromProtobuf(&platformv1.ModelWeightSpec{
		ModelWeightsCacheKey: "___probe___org--repo",
		Source: &platformv1.CachedFileSetSource{Provider: &platformv1.CachedFileSetSource_Huggingface{
			Huggingface: &platformv1.HuggingFaceModelSource{
				Repository: "org/___probe___repo", Revision: "0123456789abcdef0123456789abcdef01234567",
			},
		}},
	})
	want := `must be "org--___probe___repo--commit-0123456" for the huggingface repository "org/___probe___repo"`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want the identity-rule refusal containing %q", err, want)
	}
}

func TestSpecFromProtobufHuggingFaceValidationMessages(t *testing.T) {
	cases := map[string]func() *platformv1.ModelWeightSpec{
		"must be '<organization>/<repository>'": func() *platformv1.ModelWeightSpec {
			return &platformv1.ModelWeightSpec{ModelWeightsCacheKey: "x", Source: &platformv1.CachedFileSetSource{
				Provider: &platformv1.CachedFileSetSource_Huggingface{Huggingface: &platformv1.HuggingFaceModelSource{
					Repository: "not-a-slash", Revision: "0123456789abcdef0123456789abcdef01234567",
				}}}}
		},
		"must be a full 40-character lowercase hexadecimal commit hash": func() *platformv1.ModelWeightSpec {
			return &platformv1.ModelWeightSpec{ModelWeightsCacheKey: "x", Source: &platformv1.CachedFileSetSource{
				Provider: &platformv1.CachedFileSetSource_Huggingface{Huggingface: &platformv1.HuggingFaceModelSource{
					Repository: "org/repo", Revision: "main",
				}}}}
		},
	}
	for wantFragment, build := range cases {
		_, err := SpecFromProtobuf(build())
		if err == nil || !strings.Contains(err.Error(), wantFragment) {
			t.Fatalf("error = %v, want a refusal containing %q", err, wantFragment)
		}
	}
}

func TestSpecFromProtobufRefusesNoProvider(t *testing.T) {
	_, err := SpecFromProtobuf(&platformv1.ModelWeightSpec{ModelWeightsCacheKey: "org--repo"})
	if err == nil || !strings.Contains(err.Error(), "none is set") {
		t.Fatalf("error = %v, want the no-provider refusal", err)
	}
}

func TestStoragePolicyIncompleteWhenSigningWithoutIdentity(t *testing.T) {
	// A revision without model_storage: verify with no identity, deliberately
	// incomplete so the operator sees it.
	policy := storagePolicyFromDesiredState(&platformv1.DesiredState{})
	if !policy.VerifySignatures || policy.isComplete() {
		t.Fatalf("policy = %+v, want verify-on-no-identity and incomplete", policy)
	}

	policy = storagePolicyFromDesiredState(&platformv1.DesiredState{ModelStorage: &platformv1.ModelStorageSpec{
		VerifySignatures: true,
		SigstoreIdentity: "signer@example.com",
		SigstoreIssuer:   "https://token.actions.example.com",
	}})
	if !policy.isComplete() {
		t.Fatal("a complete policy was reported incomplete")
	}

	// An identity without an issuer is complete: a certificate from our own
	// certificate authority carries no OIDC issuer.
	policy = storagePolicyFromDesiredState(&platformv1.DesiredState{ModelStorage: &platformv1.ModelStorageSpec{
		VerifySignatures: true,
		SigstoreIdentity: "https://onprem.ai/signing/model-weights",
	}})
	if !policy.isComplete() || policy.SigstoreIssuer != nil {
		t.Fatalf("policy = %+v, want an identity-only policy reported complete", policy)
	}

	// An issuer without an identity is still incomplete: the identity
	// decides who may sign.
	policy = storagePolicyFromDesiredState(&platformv1.DesiredState{ModelStorage: &platformv1.ModelStorageSpec{
		VerifySignatures: true,
		SigstoreIssuer:   "https://token.actions.example.com",
	}})
	if policy.isComplete() {
		t.Fatal("a policy without an identity was reported complete")
	}

	policy = storagePolicyFromDesiredState(&platformv1.DesiredState{ModelStorage: &platformv1.ModelStorageSpec{
		VerifySignatures: false,
	}})
	if !policy.isComplete() {
		t.Fatal("verification-off must be complete: nothing is missing")
	}
}

func TestJobStateVocabularyMatchesTheEngine(t *testing.T) {
	states := map[string]bool{
		JobStateQueued: false, JobStateSnapshotting: false, jobStateDownloading: false,
		JobStateRetryWait: false, JobStateVerifying: false, jobStateCompleted: true,
		jobStateFailed: true, jobStateCancelRequested: false, jobStateCancelled: true,
	}
	for state, wantTerminal := range states {
		if isTerminalJobState(state) != wantTerminal {
			t.Fatalf("isTerminalJobState(%q) = %v, want %v", state, !wantTerminal, wantTerminal)
		}
	}
}

func TestValidateTrackedDirectoryRefusesWhatIsNotAModelWeightDirectory(t *testing.T) {
	if err := ValidateTrackedDirectory("onprem-ai", "llama"); err != nil {
		t.Fatalf("a tracked directory was refused: %v", err)
	}
	for _, row := range [][2]string{
		{"etc", "passwd"}, {"", "llama"}, {"onprem-ai", ".."}, {"onprem-ai", "a/b"},
		{"huggingface", ""}, {"huggingface", ".hidden"}, {"../..", "etc"},
	} {
		if err := ValidateTrackedDirectory(row[0], row[1]); err == nil {
			t.Fatalf("ValidateTrackedDirectory(%q, %q) accepted it", row[0], row[1])
		}
	}
}
