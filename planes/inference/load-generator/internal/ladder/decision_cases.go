package ladder

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
)

// The sha256 of the two case files the decision workloads read: the cases
// planes/inference/load-generator/decision-cases/build.py builds from JevBench
// (the Hugging Face dataset Leanmcp/jevbench at revision
// ed50fe0381714d1c0273cbe03cece755b25d586b), published as the OnPrem AI model
// storage repository onprem-ai--decision-cases--v1. The build gives the same
// bytes every time, so the files are pinned by their own sha256.
const (
	DecisionTextCasesV1SHA256  = "ecaab2944b5179e40f96f5810ac736054c4131db6b2c33ec1b78c7ccfe1105e7"
	DecisionImageCasesV1SHA256 = "2d8bb06ef5f8398d82a6f3878400fee98aefd05650fbc8e54661abe080c815b5"
)

// The question types a case asks, as the Decisions API names them.
const (
	decisionQuestionPredicate = "predicate"
	decisionQuestionChoice    = "choice"
)

// decisionCase is one case of a case set as a request sends it: the input,
// one question about it, and the gold answer the request never carries.
type decisionCase struct {
	ID string
	// Group is the source the case comes from, such as aegis2: the
	// accuracy of a full pass is reported per group.
	Group string
	Input string
	// Image is the input's image as a data URL; empty for a text case.
	Image string
	// Question is the question object of the Decisions API, sent as it is.
	Question json.RawMessage
	// QuestionType is predicate or choice.
	QuestionType string
	// GoldTrue is a predicate's gold answer; GoldValue is a choice's.
	GoldTrue  bool
	GoldValue string
}

// decisionCaseSet is every case of a set, in the order a run sends them.
type decisionCaseSet struct {
	cases []decisionCase
	// groups are the set's groups, sorted.
	groups []string
}

// loadDecisionCases reads a case file from the directory the job mounts: the
// file must have the sha256 the workload pins and hold exactly `count`
// cases. The cases are read once, into memory, and shuffled with the
// workload's seed. imageInput says whether every case must carry an image
// (true) or none may (false).
func loadDecisionCases(directory, file, pinnedSHA256 string, count int, imageInput bool, seed int64) (decisionCaseSet, error) {
	content, err := os.ReadFile(filepath.Join(directory, file))
	if err != nil {
		return decisionCaseSet{}, fmt.Errorf("could not read the case set's %s in %s: %w", file, directory, err)
	}
	sum := sha256.Sum256(content)
	if got := hex.EncodeToString(sum[:]); got != pinnedSHA256 {
		return decisionCaseSet{}, fmt.Errorf("the case set in %s has %s with sha256 %s, and this workload reads the file with sha256 %s: "+
			"the cases differ from the ones the workload measures", directory, file, got, pinnedSHA256)
	}
	set := decisionCaseSet{}
	seen := map[string]bool{}
	for index, line := range bytes.Split(content, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		parsed, err := parseDecisionCase(line)
		if err != nil {
			return decisionCaseSet{}, fmt.Errorf("line %d of the case set's %s is not a case: %w", index+1, file, err)
		}
		if (parsed.Image != "") != imageInput {
			if imageInput {
				return decisionCaseSet{}, fmt.Errorf("case %s of the case set's %s carries no image, and this workload sends one with every case", parsed.ID, file)
			}
			return decisionCaseSet{}, fmt.Errorf("case %s of the case set's %s carries an image, and this workload sends text only", parsed.ID, file)
		}
		if !seen[parsed.Group] {
			seen[parsed.Group] = true
			set.groups = append(set.groups, parsed.Group)
		}
		set.cases = append(set.cases, parsed)
	}
	if len(set.cases) != count {
		return decisionCaseSet{}, fmt.Errorf("the case set's %s holds %d cases, and this workload reads %d", file, len(set.cases), count)
	}
	sort.Strings(set.groups)
	// One order for every run: the file's order shuffled with the seed.
	shuffle := rand.New(rand.NewPCG(uint64(seed), 0)) //nolint:gosec // a fixed, documented case order, never a secret
	shuffle.Shuffle(len(set.cases), func(i, j int) { set.cases[i], set.cases[j] = set.cases[j], set.cases[i] })
	return set, nil
}

// parseDecisionCase reads one line of a case file.
func parseDecisionCase(line []byte) (decisionCase, error) {
	var row struct {
		ID       string          `json:"id"`
		Group    string          `json:"group"`
		Input    string          `json:"input"`
		Image    string          `json:"image"`
		Question json.RawMessage `json:"question"`
		Gold     json.RawMessage `json:"gold"`
	}
	if err := json.Unmarshal(line, &row); err != nil {
		return decisionCase{}, err
	}
	if row.ID == "" || row.Group == "" || row.Input == "" || len(row.Question) == 0 || len(row.Gold) == 0 {
		return decisionCase{}, fmt.Errorf("it lacks its id, group, input, question or gold answer")
	}
	var question struct {
		Type    string `json:"type"`
		Choices []struct {
			Value string `json:"value"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(row.Question, &question); err != nil {
		return decisionCase{}, fmt.Errorf("case %s: its question is not a question object: %w", row.ID, err)
	}
	parsed := decisionCase{ID: row.ID, Group: row.Group, Input: row.Input, Image: row.Image, Question: row.Question, QuestionType: question.Type}
	switch question.Type {
	case decisionQuestionPredicate:
		if err := json.Unmarshal(row.Gold, &parsed.GoldTrue); err != nil {
			return decisionCase{}, fmt.Errorf("case %s: the gold answer of a predicate is not true or false", row.ID)
		}
	case decisionQuestionChoice:
		if err := json.Unmarshal(row.Gold, &parsed.GoldValue); err != nil {
			return decisionCase{}, fmt.Errorf("case %s: the gold answer of a choice is not a string", row.ID)
		}
		offered := false
		for _, choice := range question.Choices {
			offered = offered || choice.Value == parsed.GoldValue
		}
		if !offered {
			return decisionCase{}, fmt.Errorf("case %s: its gold answer %q is not one of its choices", row.ID, parsed.GoldValue)
		}
	default:
		return decisionCase{}, fmt.Errorf("case %s: its question type %q is neither predicate nor choice", row.ID, question.Type)
	}
	return parsed, nil
}
