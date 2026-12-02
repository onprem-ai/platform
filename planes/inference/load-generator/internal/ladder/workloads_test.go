package ladder

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

// pinnedDefinitions are the sha256 of every released workload's definition.
// A changed definition fails here: give it a new version (major when results
// no longer compare, minor when they still do), and add the new entry; a
// released entry is never edited or removed.
var pinnedDefinitions = map[string]string{
	"max-prefill/1.0.0": "09674dae3022493ef9239e343d31a4c70b4397297895c4e86046a1cb65eb2bf3",
	"max-decode/1.0.0":  "c48c014657294717cd1fc631adbd72e2fc92cf57fa51db34fc12bbf5d8caebb6",
	"mixed-load/1.0.0":  "1929c4af22ec089edf159e2ed12f0597ceb1ea9411df1fe3b4107cfda94dbde4",
	"max-decode/1.1.0":  "b86420fa356cdde821eb67413b99cc491c8435ef5f59c95bb2efa603fb0fe2c4",
	"mixed-load/1.1.0":  "8e70e36b30b113cb63731936d13733ee38d4c50d0e1a9bfdbcf3b2617beac40f",
	"max-decode/1.2.0":  "b5f5c54614ebfa7c3f7b68efef9d4d114d21b18289e944f9d1df2b2088edd91d",
	"mixed-load/1.2.0":  "21f9af5451fc16648277f7b4f5c473f5b88830ad6253def1dc990922d3b4bfe1",
	// The coding workloads pin their prompt set by digest inside the
	// definition: another prompt set is another definition.
	"coding-greedy/1.0.0":  "5e9f150ba2b7eaf37ed1b3986034cdecbe2b53997f2dbf5b9f08dd525ee90c3b",
	"coding-sampled/1.0.0": "742ab8a811774f155612f9be40542d49b3d2579c1d5f87b8c07731fd04c047cc",
}

// pinnedEmbeddingDefinitions are the same for the embeddings workloads.
var pinnedEmbeddingDefinitions = map[string]string{
	"embed-text-query/1.0.0":    "1c27e1b32d50f87ddd1ef42489553c4a26355654d325135a51bbf45e0f54cc44",
	"embed-text-indexing/1.0.0": "6bd3b42a6d231e7ed1a5b33cf2bc3c02a98a381551c8b58a4b12018fd32df4f2",
	"embed-text-indexing/1.1.0": "5cce863854e84cab8f8d42f6066c753dc23d0b088a08bbd29a2f97438b1f1685",
}

func definitionDigest(t *testing.T, workload Workload) string {
	t.Helper()
	encoded, err := json.Marshal(workload)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func TestEveryWorkloadDefinitionIsPinned(t *testing.T) {
	for id, workload := range Workloads {
		if workload.ID != id {
			t.Errorf("workload %q is registered under %q", workload.ID, id)
		}
		pinned, ok := pinnedDefinitions[id]
		if !ok {
			t.Errorf("workload %s has no pinned definition: add %q", id, definitionDigest(t, workload))
			continue
		}
		if got := definitionDigest(t, workload); got != pinned {
			t.Errorf("workload %s changed (digest %s, pinned %s): a definition never changes without its version", id, got, pinned)
		}
	}
	for id := range pinnedDefinitions {
		if _, ok := Workloads[id]; !ok {
			t.Errorf("released workload %s was removed: a released workload stays measurable", id)
		}
	}
}

func TestEveryEmbeddingWorkloadDefinitionIsPinned(t *testing.T) {
	for id, workload := range EmbeddingWorkloads {
		if workload.ID != id {
			t.Errorf("workload %q is registered under %q", workload.ID, id)
		}
		if _, clash := Workloads[id]; clash {
			t.Errorf("workload id %s names both a chat completions and an embeddings workload", id)
		}
		encoded, err := json.Marshal(workload)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(encoded)
		got := hex.EncodeToString(sum[:])
		pinned, ok := pinnedEmbeddingDefinitions[id]
		if !ok {
			t.Errorf("workload %s has no pinned definition: add %q", id, got)
			continue
		}
		if got != pinned {
			t.Errorf("workload %s changed (digest %s, pinned %s): a definition never changes without its version", id, got, pinned)
		}
	}
	for id := range pinnedEmbeddingDefinitions {
		if _, ok := EmbeddingWorkloads[id]; !ok {
			t.Errorf("released workload %s was removed: a released workload stays measurable", id)
		}
	}
}

func TestAWorkloadIDIsANameAndASemanticVersion(t *testing.T) {
	for _, id := range AllWorkloadIDs() {
		name, version, found := strings.Cut(id, "/")
		if !found || name == "" || len(strings.Split(version, ".")) != 3 {
			t.Errorf("workload id %q is not name/major.minor.patch", id)
		}
	}
}

func TestConfigForSetsEverythingFromTheWorkloadAndFitsTheContext(t *testing.T) {
	config, err := ConfigFor("mixed-load/1.0.0", 4096, "", 600e9, "test")
	if err != nil {
		t.Fatal(err)
	}
	if config.Workload != "mixed-load/1.0.0" || config.MinRequests != 20 || config.Seed != 1 || !config.IgnoreEOS {
		t.Fatalf("config %+v", config)
	}
	if config.PromptTokens != 128 || config.PromptTokensMax != 4096-1024-256 || config.AnswerTokensMin != 64 || config.AnswerTokens != 1024 {
		t.Fatalf("lengths %+v", config)
	}
	if got := config.Ladder(); len(got) != 16 || got[15] != 128 {
		t.Fatalf("ladder %v", got)
	}
	if _, err := ConfigFor("mixed/1.0.0", 0, "", 600e9, "test"); err == nil || !strings.Contains(err.Error(), "max-decode/1.0.0") {
		t.Fatalf("an unknown workload answered %v", err)
	}
}

func TestTheMinorVersionsOnlyContinueTheLadder(t *testing.T) {
	// A minor version compares with its 1.0.0 at the levels both have: everything
	// but the ladder is the same, and the ladder starts with the 1.0.0 one.
	for _, name := range []string{"max-decode", "mixed-load"} {
		earlier, later := Workloads[name+"/1.0.0"], Workloads[name+"/1.1.0"]
		if len(later.Levels) <= len(earlier.Levels) {
			t.Fatalf("%s/1.1.0 does not climb past %d", name, earlier.Levels[len(earlier.Levels)-1])
		}
		for index, level := range earlier.Levels {
			if later.Levels[index] != level {
				t.Fatalf("%s/1.1.0 level %d is %d, 1.0.0 has %d", name, index, later.Levels[index], level)
			}
		}
		if got := later.Levels[len(later.Levels)-1]; got != 1024 {
			t.Fatalf("%s/1.1.0 ends at %d", name, got)
		}
		earlier.ID, earlier.Levels = later.ID, later.Levels
		if definitionDigest(t, earlier) != definitionDigest(t, later) {
			t.Fatalf("%s/1.1.0 changes more than the ladder", name)
		}
	}
}

func TestTheVersion12LaddersContinueTheVersion11LaddersTo4096(t *testing.T) {
	// 1.2.0 compares with 1.1.0 at the levels both have: everything but the
	// ladder is the same, the ladder starts with the 1.1.0 one and adds only
	// levels above 1024. The sample rule is part of the definition and stays.
	for _, name := range []string{"max-decode", "mixed-load"} {
		earlier, later := Workloads[name+"/1.1.0"], Workloads[name+"/1.2.0"]
		if len(later.Levels) <= len(earlier.Levels) {
			t.Fatalf("%s/1.2.0 does not climb past %d", name, earlier.Levels[len(earlier.Levels)-1])
		}
		for index, level := range earlier.Levels {
			if later.Levels[index] != level {
				t.Fatalf("%s/1.2.0 level %d is %d, 1.1.0 has %d", name, index, later.Levels[index], level)
			}
		}
		added := later.Levels[len(earlier.Levels):]
		if want := []int{1536, 2048, 3072, 4096}; !sameLevels(added, want) {
			t.Fatalf("%s/1.2.0 adds %v, want %v", name, added, want)
		}
		earlier.ID, earlier.Levels = later.ID, later.Levels
		if definitionDigest(t, earlier) != definitionDigest(t, later) {
			t.Fatalf("%s/1.2.0 changes more than the ladder", name)
		}
	}
	if HighestConcurrency() != MaxChosenConcurrency {
		t.Fatalf("highest concurrency %d, want %d", HighestConcurrency(), MaxChosenConcurrency)
	}
}

func TestEmbedTextIndexingMinorVersionOnlyShortensTheChunks(t *testing.T) {
	// 1.1.0 compares with 1.0.0: everything but the chunk length is the same,
	// and its chunks fit a 512-token context with room for the calibration's
	// error.
	earlier := EmbeddingWorkloads["embed-text-indexing/1.0.0"]
	later := EmbeddingWorkloads["embed-text-indexing/1.1.0"]
	if later.InputTokens != 500 || earlier.InputTokens != 512 {
		t.Fatalf("chunks of %d and %d tokens", earlier.InputTokens, later.InputTokens)
	}
	earlier.ID, earlier.Represents, earlier.InputTokens = later.ID, later.Represents, later.InputTokens
	before, err := json.Marshal(earlier)
	if err != nil {
		t.Fatal(err)
	}
	after, err := json.Marshal(later)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("embed-text-indexing/1.1.0 changes more than the chunk length:\n%s\n%s", before, after)
	}
}

// pinnedOCRDefinitions are the released OCR workloads' definition digests.
var pinnedOCRDefinitions = map[string]string{
	"ocr-pages/1.0.0": "3185e7abd70997b4644f6ea86a94c5ba73121e1607c08e9c10a5d116d20e704f",
	"ocr-pages/1.1.0": "29c0354d3a6619064f214a31bd45c2d140a81e19afb14bfb50a6dccaf2f6503e",
}

func TestEveryOCRWorkloadDefinitionIsPinned(t *testing.T) {
	for id, workload := range OCRWorkloads {
		if workload.ID != id {
			t.Errorf("workload %q is registered under %q", workload.ID, id)
		}
		if _, clash := Workloads[id]; clash {
			t.Errorf("workload id %s names both a chat completions and an OCR workload", id)
		}
		if _, clash := EmbeddingWorkloads[id]; clash {
			t.Errorf("workload id %s names both an embeddings and an OCR workload", id)
		}
		encoded, err := json.Marshal(workload)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(encoded)
		got := hex.EncodeToString(sum[:])
		if pinned := pinnedOCRDefinitions[id]; got != pinned {
			t.Errorf("workload %s changed (digest %s, pinned %s): a definition never changes without its version", id, got, pinned)
		}
	}
	for id := range pinnedOCRDefinitions {
		if _, ok := OCRWorkloads[id]; !ok {
			t.Errorf("released workload %s was removed: a released workload stays measurable", id)
		}
	}
}

var pinnedDecisionDefinitions = map[string]string{
	"decide-text/1.0.1":  "8424bf6a168897c624fa378297bb3a3ac3f40f500660060cc0912e1d7cf4cbaf",
	"decide-image/1.0.1": "147603e3f089f5396af95260709abf549678e718050fa7986bc66e51bf0bcfed",
}

// We do not use these ids, because release 5.10.0 shipped them pinned to case
// files that were never published: nothing can run them, and an id never means
// two definitions. Their successors are the 1.0.1 workloads, which send the
// same requests.
var decisionWorkloadIDsNeverUsedAgain = []string{"decide-text/1.0.0", "decide-image/1.0.0"}

func TestADecisionWorkloadIDThatWasReleasedWithAnotherDefinitionIsNeverUsedAgain(t *testing.T) {
	for _, id := range decisionWorkloadIDsNeverUsedAgain {
		if _, ok := DecisionWorkloads[id]; ok {
			t.Errorf("workload id %s is registered: a release shipped it with another definition, so it must stay unused", id)
		}
	}
}

func TestEveryDecisionWorkloadDefinitionIsPinned(t *testing.T) {
	for id, workload := range DecisionWorkloads {
		if workload.ID != id {
			t.Errorf("workload %q is registered under %q", workload.ID, id)
		}
		if _, clash := Workloads[id]; clash {
			t.Errorf("workload id %s names both a chat completions and a decision workload", id)
		}
		if _, clash := EmbeddingWorkloads[id]; clash {
			t.Errorf("workload id %s names both an embeddings and a decision workload", id)
		}
		if _, clash := OCRWorkloads[id]; clash {
			t.Errorf("workload id %s names both an OCR and a decision workload", id)
		}
		encoded, err := json.Marshal(workload)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(encoded)
		got := hex.EncodeToString(sum[:])
		if pinned := pinnedDecisionDefinitions[id]; got != pinned {
			t.Errorf("workload %s changed (digest %s, pinned %s): a definition never changes without its version", id, got, pinned)
		}
	}
	for id := range pinnedDecisionDefinitions {
		if _, ok := DecisionWorkloads[id]; !ok {
			t.Errorf("released workload %s was removed: a released workload stays measurable", id)
		}
	}
}
