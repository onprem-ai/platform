package ladder

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	mathrand "math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// CodingPromptsV1SHA256SumsDigest is the sha256 of the SHA256SUMS file of the
// prompt set the coding workloads read: the 10,000 prompts
// planes/inference/load-generator/coding-prompts/build.py selects from
// CommitPackFT and WildChat-4.8M at their pinned revisions, published as the
// OnPrem AI model storage repository onprem-ai--coding-prompts--v1. That
// SHA256SUMS, written and signed by the license server, also lists the set's
// ATTRIBUTION.txt and .provenance.json; the loader reads only its
// prompts.jsonl line.
const CodingPromptsV1SHA256SumsDigest = "820d91eeaf92bd1570908176b27a78ee04466c1787e31fb7816dc67854d3ade1"

// promptsFile is the prompt set's prompts, one JSON object per line.
const promptsFile = "prompts.jsonl"

// setPrompt is one prompt of a prompt set as a request sends it.
type setPrompt struct {
	ID string `json:"id"`
	// Kind is what the prompt asks for: edit-file, write-code or discuss-code.
	Kind string `json:"kind"`
	// Prompt is the user message.
	Prompt string `json:"prompt"`
}

// promptSet is every prompt of a set, in the order a run sends them.
type promptSet struct {
	prompts []setPrompt
	// kinds is how many prompts of each kind the set holds.
	kinds map[string]int
}

// loadPromptSet reads a prompt set from a directory: its SHA256SUMS must have
// the digest the workload pins and list prompts.jsonl with its sha256, and
// prompts.jsonl must hold exactly `count` prompts. The prompts are read once,
// into memory, and shuffled with the workload's seed.
func loadPromptSet(directory, pinnedDigest string, count int, seed int64) (promptSet, error) {
	sums, err := os.ReadFile(filepath.Join(directory, sha256SumsFile))
	if err != nil {
		return promptSet{}, fmt.Errorf("could not read the prompt set's %s in %s: %w", sha256SumsFile, directory, err)
	}
	digest := sha256.Sum256(sums)
	if got := hex.EncodeToString(digest[:]); got != pinnedDigest {
		return promptSet{}, fmt.Errorf("the prompt set in %s has %s with sha256 %s, and this workload reads the set with sha256 %s: "+
			"the prompts differ from the ones the workload measures", directory, sha256SumsFile, got, pinnedDigest)
	}
	listed := ""
	scanner := bufio.NewScanner(bytes.NewReader(sums))
	for scanner.Scan() {
		sum, relative, found := strings.Cut(strings.TrimSpace(scanner.Text()), "  ")
		if found && strings.TrimPrefix(relative, "*") == promptsFile {
			listed = sum
		}
	}
	if listed == "" {
		return promptSet{}, fmt.Errorf("the prompt set's %s does not list %s", sha256SumsFile, promptsFile)
	}
	content, err := os.ReadFile(filepath.Join(directory, promptsFile))
	if err != nil {
		return promptSet{}, fmt.Errorf("could not read the prompt set's %s: %w", promptsFile, err)
	}
	if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != listed {
		return promptSet{}, fmt.Errorf("the prompt set's %s does not have the sha256 %s lists for it: the prompt set is damaged", promptsFile, sha256SumsFile)
	}
	set := promptSet{kinds: map[string]int{}}
	lines := bufio.NewScanner(bytes.NewReader(content))
	lines.Buffer(make([]byte, 64*1024), 1<<20)
	for lines.Scan() {
		var prompt setPrompt
		if err := json.Unmarshal(lines.Bytes(), &prompt); err != nil {
			return promptSet{}, fmt.Errorf("line %d of the prompt set's %s is not a prompt: %w", len(set.prompts)+1, promptsFile, err)
		}
		if prompt.ID == "" || prompt.Kind == "" || prompt.Prompt == "" {
			return promptSet{}, fmt.Errorf("line %d of the prompt set's %s lacks its id, kind or prompt", len(set.prompts)+1, promptsFile)
		}
		set.prompts = append(set.prompts, prompt)
		set.kinds[prompt.Kind]++
	}
	if err := lines.Err(); err != nil {
		return promptSet{}, fmt.Errorf("could not read the prompt set's %s: %w", promptsFile, err)
	}
	if len(set.prompts) != count {
		return promptSet{}, fmt.Errorf("the prompt set's %s holds %d prompts, and this workload reads %d", promptsFile, len(set.prompts), count)
	}
	// One order for every run: the set's order shuffled with the seed.
	shuffle := mathrand.New(mathrand.NewPCG(uint64(seed), 0)) //nolint:gosec // a fixed, documented prompt order, never a secret
	shuffle.Shuffle(len(set.prompts), func(i, j int) { set.prompts[i], set.prompts[j] = set.prompts[j], set.prompts[i] })
	return set, nil
}

// kindNames are the set's prompt kinds, sorted.
func (set promptSet) kindNames() []string {
	names := make([]string, 0, len(set.kinds))
	for name := range set.kinds {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// promptCursor hands out a run's prompts in the set's order, each once; after
// the last it starts again, and those prompts count as reused. A drafter that
// remembers earlier answers (n-gram or suffix speculation across requests)
// would predict a reused prompt's answer, so a level reports how many it sent.
type promptCursor struct {
	mu      sync.Mutex
	prompts []setPrompt
	sent    int
}

// take answers the next prompt, its sequence number in the run, and whether
// the run sent it before.
func (cursor *promptCursor) take() (setPrompt, int, bool) {
	cursor.mu.Lock()
	defer cursor.mu.Unlock()
	sequence := cursor.sent
	cursor.sent++
	return cursor.prompts[sequence%len(cursor.prompts)], sequence, sequence >= len(cursor.prompts)
}

// The parts of the line every prompt starts with.
var (
	ticketPeople = []string{"Mira", "Jonas", "Aiko", "Lena", "Omar", "Priya", "Tomas", "Sofia", "Kwame", "Elena", "Ravi", "Noah", "Ines", "Yuki", "Felix", "Amara"}
	ticketTeams  = []string{"billing", "platform", "mobile", "data", "search", "payments", "identity", "support tools", "analytics", "infrastructure", "checkout", "reporting"}
	ticketDays   = []string{"Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"}
)

// ticketLine is the sentence a prompt set request starts with: unique to
// its sequence number in the run, so no prefix cache holds the start of any
// prompt, and natural language, so the model treats it as context and does
// not answer it. The same sequence number gives the same line in every run,
// so two runs send the same text.
func ticketLine(sequence int) string {
	return fmt.Sprintf("Ticket DEV-%d, opened by %s from the %s team on %s.",
		10001+sequence,
		ticketPeople[sequence%len(ticketPeople)],
		ticketTeams[(sequence/len(ticketPeople))%len(ticketTeams)],
		ticketDays[sequence%len(ticketDays)])
}

// newCacheSalt is a random cache_salt for one request: vLLM and SGLang reuse
// no cached prefix across salts, also in a later run of the same prompts.
func newCacheSalt() (string, error) {
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("could not make a cache salt: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(salt), nil
}
