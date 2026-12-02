// The controllable Docker client for the model-image tests: the pull is a
// REAL stream whose events are handed to the reconciler one at a time —
// optionally gated into a trickling registry so a mid-flight observation
// is exactly deterministic — the inspect answers from a held-image map
// with "not present" classified the way the engine adapter classifies it,
// and GET /info answers the storage inventory's DockerRootDir. The pull
// task runs on its own goroutine, so the client's state is mutex-guarded.
package modelimages

import (
	"context"
	"os"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeImageDockerClient struct {
	mu         sync.Mutex
	images     map[string]*containers.ImageRecord // pinned reference → inspect
	pullEvents map[string][]pullEvent             // pinned reference → the stream
	pullSizes  map[string]float64                 // pinned reference → the inspect's Size
	pullError  map[string]error
	// pullErrorPulls limits a pullError to that many pulls of the
	// reference; later pulls stream normally. Absent: every pull fails.
	pullErrorPulls     map[string]int
	pullDigestOverride map[string]string
	// tagDigests is what a registry tag resolves to: a pull by the tag
	// (no "@") lands the image under that digest.
	tagDigests map[string]string
	// pullWithholdsImage makes the stream complete WITHOUT landing the
	// image — Docker finished the pull but holds nothing.
	pullWithholdsImage map[string]bool
	// containerdImageStore records RepoDigests the way Docker's containerd
	// image store does (the default of a fresh Docker Engine 29 install):
	// "<repository>:<tag>@<digest>", the tag kept in the name. The classic
	// store, the default here, records "<repository>@<digest>".
	containerdImageStore bool
	removeError          map[string]error
	// inspectError fails the inspect of one reference with a Docker call
	// failure (not absence).
	inspectError map[string]error
	// activity is the gate-the-fake signal: every fake action the tests
	// wait on — a stream entered, an event delivered, an inspect, a
	// removal — latches one token, so a waiting test wakes on the fact
	// that may have changed instead of on the clock. The token is
	// coalescing (capacity one, non-blocking send): a second action before
	// the waiter consumed the first leaves one latched, and the waiter
	// re-checks its predicate after every consume, so no wakeup is lost.
	activity chan struct{}
	// pullGate, when non-nil, turns the stream into a trickling registry:
	// before EVERY event the stream waits for the test's release, and
	// after every event it signals the gate — so the pull's task is
	// parked at a deterministic mid-flight point, and a pull that has not
	// been released even once has begun (its stage is pulling) but moved
	// no bytes.
	pullGate chan struct{}

	pulled         []string
	removed        []string
	removeAttempts []string
	inspectCalls   []string

	info      containers.DaemonFacts
	infoError error
	infoCalls int
}

func newFakeImageDockerClient() *fakeImageDockerClient {
	return &fakeImageDockerClient{
		activity:           make(chan struct{}, 1),
		images:             map[string]*containers.ImageRecord{},
		pullEvents:         map[string][]pullEvent{},
		pullSizes:          map[string]float64{},
		pullError:          map[string]error{},
		pullErrorPulls:     map[string]int{},
		pullDigestOverride: map[string]string{},
		tagDigests:         map[string]string{},
		pullWithholdsImage: map[string]bool{},
		removeError:        map[string]error{},
		inspectError:       map[string]error{},
		// The daemon answers GET /info with a root directory the inventory
		// can really measure; the default is a directory every platform
		// guarantees to exist.
		info: containers.DaemonFacts{DataRootDirectory: os.TempDir()},
	}
}

// ping latches one activity token: the gate-the-fake wake signal.
func (c *fakeImageDockerClient) ping() {
	select {
	case c.activity <- struct{}{}:
	default:
	}
}

// InspectImage answers from the held images; an image the daemon does not
// hold is errImageNotPresent — the engine adapter's classification of the
// 404 — so the reconciler reads it as absence, never as a failure.
func (c *fakeImageDockerClient) InspectImage(ctx context.Context, reference string) (*containers.ImageRecord, error) {
	c.mu.Lock()
	c.inspectCalls = append(c.inspectCalls, reference)
	if err, hasErr := c.inspectError[reference]; hasErr {
		c.mu.Unlock()
		return nil, err
	}
	inspect, ok := c.images[reference]
	c.mu.Unlock()
	if !ok {
		return nil, errImageNotPresent
	}
	return inspect, nil
}

// PullImageEvents is the /images/create stream: every event is handed to
// onEvent as it arrives — between the gated/sleeping gaps — and reading
// the complete stream is what completes the pull. An onEvent error (the
// task's cancellation) aborts the stream; a stream error surfaces before
// any event. The image lands only when the stream completes, carrying the
// digest the registry actually delivered.
func (c *fakeImageDockerClient) PullImageEvents(
	ctx context.Context, reference string, onEvent func(pullEvent) error,
) error {
	c.mu.Lock()
	c.pulled = append(c.pulled, reference)
	streamErr, hasErr := c.pullError[reference]
	if remaining, limited := c.pullErrorPulls[reference]; hasErr && limited {
		hasErr = remaining > 0
		c.pullErrorPulls[reference] = remaining - 1
	}
	events := append([]pullEvent(nil), c.pullEvents[reference]...)
	size := c.pullSizes[reference]
	digest := reference[strings.LastIndex(reference, "@")+1:]
	if !strings.Contains(reference, "@") {
		digest = c.tagDigests[reference]
	}
	if override, hasOverride := c.pullDigestOverride[reference]; hasOverride {
		digest = override
	}
	withholds := c.pullWithholdsImage[reference]
	c.mu.Unlock()
	if hasErr {
		return streamErr
	}
	c.ping() // the stream entered: a pull has begun
	for _, event := range events {
		if c.pullGate != nil {
			select {
			case <-c.pullGate:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err := onEvent(event); err != nil {
			return err
		}
		c.ping() // the event is applied: the stage it set is observable
		if c.pullGate != nil {
			select {
			case c.pullGate <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	if withholds {
		return nil
	}
	c.mu.Lock()
	repoDigests := []string{}
	if digest != "" {
		name := repositoryOf(reference)
		if c.containerdImageStore {
			// The reference as pulled, its tag kept, without the digest.
			name, _, _ = strings.Cut(reference, "@")
		}
		repoDigests = append(repoDigests, name+"@"+digest)
	}
	c.images[reference] = &containers.ImageRecord{
		RepoDigests: repoDigests,
		SizeBytes:   uint64(size),
	}
	// A pull by tag applies the pinned digest reference too.
	if !strings.Contains(reference, "@") && digest != "" {
		c.images[reference+"@"+digest] = c.images[reference]
	}
	// Docker's tag+digest pull applies BOTH references: the pinned digest
	// and the plain tag, and the tag holds the image bytes the same way —
	// the shape the removal's tag cleanup exists for.
	if at := strings.LastIndex(reference, "@"); at > 0 {
		c.images[reference[:at]] = c.images[reference]
	}
	c.mu.Unlock()
	return nil
}

func (c *fakeImageDockerClient) RemoveImage(ctx context.Context, reference string) error {
	c.mu.Lock()
	c.removeAttempts = append(c.removeAttempts, reference)
	c.mu.Unlock()
	c.ping() // a removal was attempted: the row's fate may have changed
	c.mu.Lock()
	if err, hasErr := c.removeError[reference]; hasErr {
		c.mu.Unlock()
		return err
	}
	// An image that is already gone counts as removed — the engine
	// client's own rule (DELETE /images/{name} accepts 404).
	if _, ok := c.images[reference]; !ok {
		c.mu.Unlock()
		return nil
	}
	delete(c.images, reference)
	c.removed = append(c.removed, reference)
	c.mu.Unlock()
	return nil
}

func (c *fakeImageDockerClient) DaemonFacts(ctx context.Context) (containers.DaemonFacts, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.infoCalls++
	if c.infoError != nil {
		return containers.DaemonFacts{}, c.infoError
	}
	return c.info, nil
}

// pulledCount snapshots how many pull streams started.
func (c *fakeImageDockerClient) pulledReferences() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.pulled...)
}

func (c *fakeImageDockerClient) pulledCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pulled)
}

// removedReferences snapshots the images Docker actually removed.
func (c *fakeImageDockerClient) removedReferences() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.removed...)
}

// removeAttemptCount snapshots how many removals were attempted, refused
// or not, so a retry can be told from a first refusal.
func (c *fakeImageDockerClient) removeAttemptCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.removeAttempts)
}

// infoCallCount snapshots how many GET /info calls the inventory made.
func (c *fakeImageDockerClient) infoCallCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.infoCalls
}

// inspectCallCount snapshots how many inspects ran for one reference.
func (c *fakeImageDockerClient) inspectCallCount(reference string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 0
	for _, call := range c.inspectCalls {
		if call == reference {
			count++
		}
	}
	return count
}

func repositoryOf(reference string) string {
	// Docker records RepoDigests without the tag; a reference without a
	// digest is a tag pull.
	if at := strings.LastIndex(reference, "@"); at >= 0 {
		reference = reference[:at]
	}
	return imageRepositoryName(reference)
}

func validSpecProto(id string) ImageSpecProto {
	return ImageSpecProto{
		ModelImageID:   id,
		ImageReference: id,
		ExpectedDigest: "sha256:" + strings.Repeat("a", 64),
		Retention:      "RETENTION_POLICY_RETAIN",
	}
}

// waitSettled waits until every pull attempt for the ids has settled —
// completed or failed — or been dropped (a cancellation, a digest change,
// a removal): the background task's terminal state. The settle itself is
// asynchronous, so the test waits for it instead of assuming Reconcile
// returned after a finished pull.
func waitSettled(t *testing.T, reconciler *Reconciler, ids ...string) {
	t.Helper()
	// The join the pull machinery already owns: runPull closes pull.done
	// on every terminal path (success, failure, cancellation), so the wait
	// wakes on a pull actually ending — never on a clock tick that merely
	// hopes one did. A digest change can REPLACE a pull mid-wait, so the
	// set is re-snapshotted after every wake.
	deadline := time.After(15 * time.Second)
	for {
		reconciler.mu.Lock()
		settled := true
		var dones []<-chan struct{}
		for _, id := range ids {
			pull, hasPull := reconciler.pulls[id]
			if hasPull && !pull.settled() {
				settled = false
				dones = append(dones, pull.done)
			}
		}
		reconciler.mu.Unlock()
		if settled {
			return
		}
		select {
		case <-dones[0]:
		case <-deadline:
			t.Fatalf("the pull attempts for %v did not settle within the test's deadline", ids)
			return
		}
	}
}

// waitForPullStage waits until the pull attempt for one id reports the
// wanted stage, for observations taken while a pull is still mid-flight.
// The wake is the fake's own activity latch — every event the stream
// delivers is applied to the tracker before the latch token lands, so each
// wake observes a settled fact; the deadline is the loud failure bound,
// never the rhythm of the wait.
func waitForPullStage(t *testing.T, client *fakeImageDockerClient, reconciler *Reconciler, id, want string) {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		reconciler.mu.Lock()
		pull, hasPull := reconciler.pulls[id]
		stage := ""
		if hasPull {
			stage = pull.tracker.stage
		}
		reconciler.mu.Unlock()
		if stage == want {
			return
		}
		select {
		case <-client.activity:
		case <-deadline:
			t.Fatalf("the pull attempt for %q never reached stage %q", id, want)
			return
		}
	}
}

// waitForAnyPullStage waits until ANY of the ids' pull attempts reports
// the wanted stage — for tests where which task runs first is the
// scheduler's choice (the pull semaphore hands the slot to one of them).
func waitForAnyPullStage(t *testing.T, client *fakeImageDockerClient, reconciler *Reconciler, want string, ids ...string) {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		reconciler.mu.Lock()
		reached := false
		for _, id := range ids {
			if pull, hasPull := reconciler.pulls[id]; hasPull && pull.tracker.stage == want {
				reached = true
				break
			}
		}
		reconciler.mu.Unlock()
		if reached {
			return
		}
		select {
		case <-client.activity:
		case <-deadline:
			t.Fatalf("none of the pull attempts for %v reached stage %q", ids, want)
			return
		}
	}
}
