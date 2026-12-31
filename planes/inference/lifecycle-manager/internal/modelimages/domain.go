// The model-image domain: validation, the pinned reference, the layer
// progress folding, and the digest verification.

package modelimages

import (
	"fmt"
	"regexp"
	"strings"
)

// The digest pattern: sha256: + 64 lowercase hex.
var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Pull stages.
const (
	stageQueued          = "queued"
	stagePulling         = "pulling"
	stageVerifyingDigest = "verifying-digest"
	StageCompleted       = "completed"
	stageFailed          = "failed"
)

// The layer statuses on the /images/create stream (Docker's own words);
// other statuses describe the pull as a whole and are not layers.
var layerStatuses = map[string]bool{
	"Pulling fs layer":   true,
	"Waiting":            true,
	"Downloading":        true,
	"Verifying Checksum": true,
	"Download complete":  true,
	"Extracting":         true,
	"Pull complete":      true,
	"Already exists":     true,
}

// specInvalidError carries the stable code and the complete reason.
type specInvalidError struct {
	Message string
}

func (e *specInvalidError) Error() string { return e.Message }

// validateImageReference refuses a digest, whitespace, or control
// characters.
func validateImageReference(value, fieldName string) error {
	if value == "" {
		return &specInvalidError{fmt.Sprintf("%s must not be empty", fieldName)}
	}
	if value != strings.TrimSpace(value) {
		return &specInvalidError{fmt.Sprintf("%s %q must not start or end with whitespace", fieldName, value)}
	}
	for _, character := range value {
		if character == ' ' || character == '\t' || character == '\n' || character == '\r' {
			return &specInvalidError{fmt.Sprintf("%s %q must not contain whitespace", fieldName, value)}
		}
	}
	for _, character := range value {
		if character < 32 || character == 127 {
			return &specInvalidError{fmt.Sprintf("%s %q must not contain control characters or NUL", fieldName, value)}
		}
	}
	if strings.Contains(value, "@") {
		return &specInvalidError{fmt.Sprintf("%s %q must not contain '@'; the digest belongs in expected_digest, not in the reference", fieldName, value)}
	}
	return nil
}

func validateImageDigest(value, fieldName string) error {
	if value == "" {
		return &specInvalidError{fmt.Sprintf("%s must not be empty", fieldName)}
	}
	if !digestPattern.MatchString(value) {
		return &specInvalidError{fmt.Sprintf("%s %q must be 'sha256:' followed by 64 lowercase hexadecimal characters", fieldName, value)}
	}
	return nil
}

// imageRepositoryName returns the image reference without its tag: a ':'
// after the last '/' starts the tag; a ':' before it is the registry port.
func imageRepositoryName(imageReference string) string {
	lastSlash := strings.LastIndex(imageReference, "/")
	lastColon := strings.LastIndex(imageReference, ":")
	if lastColon > lastSlash {
		return imageReference[:lastColon]
	}
	return imageReference
}

// normalizedRepositoryName compares repositories the way Docker names
// them: Docker records docker.io/library/busybox as busybox and
// docker.io/vllm/x as vllm/x in RepoDigests.
func normalizedRepositoryName(repositoryName string) string {
	name := strings.TrimPrefix(repositoryName, "docker.io/")
	withoutLibrary := strings.TrimPrefix(name, "library/")
	if !strings.Contains(withoutLibrary, "/") {
		name = withoutLibrary
	}
	return name
}

// pinnedImageReference is <reference>@<digest>.
func pinnedImageReference(imageReference, digest string) string {
	return imageReference + "@" + digest
}

// HeldReferences are the Docker references one tracked model image holds
// on this node: the pinned digest, and the plain tag the same pull created
// beside it (a tag+digest pull applies both, and removing only the digest
// leaves the image bytes on disk). The reconciler's removal and the node's
// uninstall remove exactly these, in this order.
func HeldReferences(imageReference, digest string) []string {
	pinned := pinnedImageReference(imageReference, digest)
	if imageReference == "" || imageReference == pinned {
		return []string{pinned}
	}
	return []string{pinned, imageReference}
}

// Spec is a validated ModelImageSpec.
type Spec struct {
	ModelImageID   string
	ImageReference string
	ExpectedDigest string
	Retention      string
	// Paused: an operator paused the image's pull; it does not run until
	// this is false again.
	Paused bool
}

// TagOnly reports whether the control plane names the image by its tag
// only (no expected digest): the node resolves the tag at its first pull.
func (s Spec) TagOnly() bool {
	return s.ExpectedDigest == ""
}

// PinnedReference returns the pinned reference of a pinned image. A
// tag-only image has none until it is resolved; its references are the
// tracked record's (StateRecord.PinnedReference).
func (s Spec) PinnedReference() string {
	return pinnedImageReference(s.ImageReference, s.ExpectedDigest)
}

// PullReference is what a pull of the spec asks the registry for: the
// pinned reference, or the tag of a tag-only image.
func (s Spec) PullReference() string {
	if s.TagOnly() {
		return s.ImageReference
	}
	return s.PinnedReference()
}

// SpecFromValues validates the spec fields.
func SpecFromValues(modelImageID, imageReference, expectedDigest, retention string) (Spec, error) {
	if err := validateImageReference(modelImageID, "model_image_id"); err != nil {
		return Spec{}, err
	}
	if err := validateImageReference(imageReference, "image_reference"); err != nil {
		return Spec{}, err
	}
	// An empty expected_digest names the image by its tag only: the node
	// resolves the tag at its first pull and keeps the digest it got
	// (Spec.TagOnly, StateRecord.ResolvedDigest).
	if expectedDigest != "" {
		if err := validateImageDigest(expectedDigest, "expected_digest"); err != nil {
			return Spec{}, err
		}
	}
	// The image reference is the model image's identity.
	if imageReference != modelImageID {
		return Spec{}, &specInvalidError{
			fmt.Sprintf("image_reference %q must equal model_image_id %q; a model image is identified by its image reference without a digest",
				imageReference, modelImageID),
		}
	}
	// The retention policy is contract vocabulary: the proto is the source
	// of truth for wire concepts, and an unknown name once flowed through
	// undetected — the control plane could set remove-when-unused and the
	// node would never notice it had silently agreed to nothing.
	switch retention {
	case "", retentionUnspecified, retentionRetain, retentionRemoveWhenUnused:
	default:
		return Spec{}, &specInvalidError{
			fmt.Sprintf("retention %q is not a retention policy this node knows; the policies are %s and %s (empty means the contract's unspecified default). This is a defect in the control plane's configuration; fix the retention setting there",
				retention, retentionRetain, retentionRemoveWhenUnused),
		}
	}
	return Spec{
		ModelImageID:   modelImageID,
		ImageReference: imageReference,
		ExpectedDigest: expectedDigest,
		Retention:      retention,
	}, nil
}

// The retention policies, the contract's own names (RetentionPolicy in
// inference_management.proto): unspecified is the proto's zero value and
// arrives as the empty string through the stringified boundary.
const (
	retentionUnspecified      = "RETENTION_POLICY_UNSPECIFIED"
	retentionRetain           = "RETENTION_POLICY_RETAIN"
	retentionRemoveWhenUnused = "RETENTION_POLICY_REMOVE_WHEN_UNUSED"
)

// layerProgress is what the pull stream has said so far about one layer:
// current/total byte counts, a sticky done flag, and whether Docker is
// currently extracting it. total is 0 until Docker reports the layer's size.
type layerProgress struct {
	LayerID    string
	Current    int64
	Total      int64
	Done       bool
	Extracting bool
}

// PullProgress is the whole pull's progress.
type PullProgress struct {
	Stage           string
	CompletedBytes  int64
	TotalBytes      int64
	CompletedLayers int
	// Layers currently extracting (Docker's "Extracting" status, not yet
	// done): an extracting pull is VERIFYING, not DOWNLOADING.
	ExtractingLayers int
	TotalLayers      int
	// SizedLayers are the layers whose size Docker has reported: TotalBytes
	// covers these alone.
	SizedLayers   int
	StatusMessage string
}

// ProgressTracker folds the pull stream's layer events into a progress
// report: bytes are summed
// over layers, and A LAYER'S BYTES NEVER GO BACKWARDS — "Downloading"
// progress keeps the maximum, "Extracting" reads against the layer's known
// total, "Download complete" lifts current to total, and the done statuses
// ("Pull complete", "Already exists") set a sticky done while keeping the
// bytes. Events with a non-layer status or no layer id describe the pull as
// a whole and are not folded.
type ProgressTracker struct {
	layers map[string]*layerProgress
	order  []string
	stage  string
}

// NewProgressTracker creates the tracker.
func NewProgressTracker() *ProgressTracker {
	return &ProgressTracker{
		layers: map[string]*layerProgress{},
		stage:  stageQueued,
	}
}

// SetStage moves the pull's stage without touching the folded layers —
// the driver's stage transitions (begin, verifying-digest, settled).
func (t *ProgressTracker) SetStage(stage string) {
	t.stage = stage
}

// Observe folds one stream event. A current or total of 0 or less means
// Docker sent no progressDetail for it: the field is
// absent, not zero.
func (t *ProgressTracker) Observe(status string, layerID string, current, total int64) {
	if !layerStatuses[status] || layerID == "" {
		return // not a layer event
	}
	layer, known := t.layers[layerID]
	if !known {
		layer = &layerProgress{LayerID: layerID}
		t.layers[layerID] = layer
		t.order = append(t.order, layerID)
	}
	if total > 0 {
		layer.Total = total
	}
	hasCurrent := current > 0
	switch status {
	case "Downloading":
		if hasCurrent && current > layer.Current {
			layer.Current = current
		}
	case "Extracting":
		layer.Extracting = true
		// Extraction progress reads against the layer's known total.
		candidate := current
		if candidate < 0 {
			candidate = 0
		}
		if layer.Total > candidate {
			candidate = layer.Total
		}
		if candidate > layer.Current {
			layer.Current = candidate
		}
	case "Download complete":
		if layer.Total > layer.Current {
			layer.Current = layer.Total
		}
	case "Pull complete", "Already exists":
		layer.Done = true
		layer.Extracting = false
		if layer.Total > layer.Current {
			layer.Current = layer.Total
		}
	}
	// A folded layer event means the pull is in its pulling stage.
	t.stage = stagePulling
}

// Progress returns the current progress report: the aggregates — bytes
// summed over layers' current/total, done and extracting layer counts.
func (t *ProgressTracker) Progress() PullProgress {
	var completedBytes, totalBytes int64
	completedLayers := 0
	extractingLayers := 0
	sizedLayers := 0
	for _, layerID := range t.order {
		layer := t.layers[layerID]
		totalBytes += layer.Total
		if layer.Total > 0 {
			sizedLayers++
		}
		completedBytes += layer.Current
		if layer.Done {
			completedLayers++
		} else if layer.Extracting {
			extractingLayers++
		}
	}
	stageMessage, err := PullStageStatusMessage(t.stage, len(t.order), completedLayers, extractingLayers)
	if err != nil {
		// The tracker only produces stages the message table knows.
		stageMessage = ""
	}
	return PullProgress{
		Stage:            t.stage,
		CompletedBytes:   completedBytes,
		TotalBytes:       totalBytes,
		CompletedLayers:  completedLayers,
		ExtractingLayers: extractingLayers,
		TotalLayers:      len(t.order),
		SizedLayers:      sizedLayers,
		StatusMessage:    stageMessage,
	}
}

// recordedDigest is one RepoDigests entry Docker recorded for an image,
// split into its repository and its digest.
type recordedDigest struct {
	repository string // normalized, without a tag
	digest     string
}

// parseRepoDigest splits one RepoDigests entry. The two Docker image stores
// write it in two forms: the classic store "<repository>@<digest>", the
// containerd image store (the default of a fresh Docker Engine 29 install)
// "<repository>:<tag>@<digest>", the tag kept in the name. Both read the
// same way here: the digest after the last '@', the tag (if any) stripped
// from the name by the rule imageRepositoryName applies to every reference.
// An entry without '@' is not a digest record (ok is false).
//
// github.com/distribution/reference (ParseNormalizedNamed) was considered:
// its grammar is stricter than the reference validation a spec passes here
// (validateImageReference), so it would turn a reference Docker recorded
// into a new parse failure on the node; this split reads exactly what
// Docker wrote, in both forms, and nothing more.
func parseRepoDigest(entry string) (recordedDigest, bool) {
	at := strings.LastIndex(entry, "@")
	if at < 0 {
		return recordedDigest{}, false
	}
	return recordedDigest{
		repository: normalizedRepositoryName(imageRepositoryName(entry[:at])),
		digest:     entry[at+1:],
	}, true
}

// parseRepoDigests reads every digest record of a RepoDigests list.
func parseRepoDigests(repoDigests []string) []recordedDigest {
	records := make([]recordedDigest, 0, len(repoDigests))
	for _, entry := range repoDigests {
		if record, ok := parseRepoDigest(entry); ok {
			records = append(records, record)
		}
	}
	return records
}

// describeRecordedDigests names what Docker recorded the way this node read
// it, so a refusal shows both the raw entries and the parsed repository and
// digest of each: a parse defect never reads as a registry that lied.
func describeRecordedDigests(repoDigests []string) string {
	if len(repoDigests) == 0 {
		return "Docker recorded no digests for the image"
	}
	parts := make([]string, 0, len(repoDigests))
	for _, entry := range repoDigests {
		record, ok := parseRepoDigest(entry)
		if !ok {
			parts = append(parts, fmt.Sprintf("%q (no digest in it)", entry))
			continue
		}
		parts = append(parts, fmt.Sprintf("%q (repository %s, digest %s)", entry, record.repository, record.digest))
	}
	return "Docker recorded " + strings.Join(parts, ", ")
}

// recordedDigestFor is the digest Docker recorded for the image's
// repository (from its RepoDigests), or "" when it recorded none: what a
// tag resolved to.
func recordedDigestFor(imageReference string, repoDigests []string) string {
	normalizedRepo := normalizedRepositoryName(imageRepositoryName(imageReference))
	for _, record := range parseRepoDigests(repoDigests) {
		if record.repository == normalizedRepo && digestPattern.MatchString(record.digest) {
			return record.digest
		}
	}
	return ""
}

// verifyDigest verifies that the Docker-recorded digest matches the
// expected one, with the repository normalization.
func verifyDigest(expectedDigest, imageReference string, repoDigests []string) error {
	normalizedRepo := normalizedRepositoryName(imageRepositoryName(imageReference))
	for _, record := range parseRepoDigests(repoDigests) {
		if record.repository == normalizedRepo && record.digest == expectedDigest {
			return nil
		}
	}
	return &specInvalidError{
		fmt.Sprintf("Docker recorded no digest %s for repository %s (%s)",
			expectedDigest, normalizedRepo, describeRecordedDigests(repoDigests)),
	}
}
