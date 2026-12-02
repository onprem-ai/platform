package main

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/processgroup"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// openFixtureStore opens the uninstall fixture's node database.
func openFixtureStore(t *testing.T, f *uninstallFixture) *state.Store {
	t.Helper()
	store, err := state.Open(filepath.Join(f.rootedDataDirectory(), "inference-node.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// writeVictim is a file outside the node's directories that must survive.
func writeVictim(t *testing.T, f *uninstallFixture, path string) string {
	t.Helper()
	full := filepath.Join(f.root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("root:x:0:0"), 0o600); err != nil {
		t.Fatal(err)
	}
	return full
}

// TestUninstallRefusesAWeightsDirectoryTheDatabaseAimsAtASystemDirectory: a
// database row naming / as the weights directory and "etc" as a model
// weight never makes root remove /etc, and nothing at all is changed.
func TestUninstallRefusesAWeightsDirectoryTheDatabaseAimsAtASystemDirectory(t *testing.T) {
	fixture := newUninstallFixture(t)
	victim := writeVictim(t, fixture, "/etc/passwd")
	store := openFixtureStore(t, fixture)
	if err := store.SetCachedFileSetDirectory(context.Background(), "/", nil); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertModelWeightDirectory(context.Background(), "onprem-ai", "llama", "CONTENT_KIND_MODEL_WEIGHTS", nil, 1, nil); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
	if code := fixture.run(t, "--yes", "--remove-data"); code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, fixture.stdout.String())
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("root removed a system file: %v", err)
	}
	if !strings.Contains(fixture.stderr.String(), "system directory") || !strings.Contains(fixture.stderr.String(), "without --remove-data") {
		t.Fatalf("the refusal must say why and what to do:\n%s", fixture.stderr.String())
	}
	if fixture.runner.has("systemctl disable") {
		t.Fatal("the uninstall changed something before refusing")
	}
}

// TestUninstallRefusesATrackedWeightRowThatIsNotAModelWeightDirectory: a
// provider outside the closed set or a model weights cache key with a path escape
// is refused before anything changes.
func TestUninstallRefusesATrackedWeightRowThatIsNotAModelWeightDirectory(t *testing.T) {
	for _, row := range [][2]string{{"..", "etc"}, {"onprem-ai", ".."}} {
		fixture := newUninstallFixture(t)
		moved := "/data/models"
		if err := os.MkdirAll(filepath.Join(fixture.root, moved), 0o755); err != nil {
			t.Fatal(err)
		}
		victim := writeVictim(t, fixture, "/data/etc/shadow")
		store := openFixtureStore(t, fixture)
		if err := store.SetCachedFileSetDirectory(context.Background(), moved, nil); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertModelWeightDirectory(context.Background(), row[0], row[1], "CONTENT_KIND_MODEL_WEIGHTS", nil, 1, nil); err != nil {
			t.Fatal(err)
		}
		_ = store.Close()
		if code := fixture.run(t, "--yes", "--remove-data"); code != 1 {
			t.Fatalf("%v: exit %d, want 1\n%s", row, code, fixture.stdout.String())
		}
		if _, err := os.Stat(victim); err != nil {
			t.Fatalf("%v: root removed a file outside the weights directory: %v", row, err)
		}
		if !strings.Contains(fixture.stderr.String(), "not one the inference node creates") {
			t.Fatalf("%v: the refusal must name the reason:\n%s", row, fixture.stderr.String())
		}
	}
}

// TestUninstallDoesNotFollowALinkedModelWeightOutOfTheWeightsDirectory: a
// tracked model weight directory replaced by a link to a directory outside
// is refused, and its target survives.
func TestUninstallDoesNotFollowALinkedModelWeightOutOfTheWeightsDirectory(t *testing.T) {
	fixture := newUninstallFixture(t)
	moved := "/data/models"
	if err := os.MkdirAll(filepath.Join(fixture.root, moved, "onprem-ai"), 0o755); err != nil {
		t.Fatal(err)
	}
	victim := writeVictim(t, fixture, "/srv/precious/file")
	if err := os.Symlink(filepath.Dir(victim), filepath.Join(fixture.root, moved, "onprem-ai", "llama")); err != nil {
		t.Fatal(err)
	}
	store := openFixtureStore(t, fixture)
	if err := store.SetCachedFileSetDirectory(context.Background(), moved, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertModelWeightDirectory(context.Background(), "onprem-ai", "llama", "CONTENT_KIND_MODEL_WEIGHTS", nil, 1, nil); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
	if code := fixture.run(t, "--yes", "--remove-data"); code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, fixture.stdout.String())
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("the removal followed a link out of the weights directory: %v", err)
	}
	if !strings.Contains(fixture.stderr.String(), "outside the cached file set directory") {
		t.Fatalf("the refusal must name the link:\n%s", fixture.stderr.String())
	}
}

// TestUninstallSignalsAnEngineOnlyWhileItsRecordedStartHolds: a recorded
// start identity that the process holding the pid no longer has means the
// kernel handed the pid to another process: it is not signalled, even
// though the service account owns it. A row without a recorded identity
// (a platform without /proc) falls back to the ownership checks.
func TestUninstallSignalsAnEngineOnlyWhileItsRecordedStartHolds(t *testing.T) {
	fixture := newUninstallFixture(t)
	serviceAccount := uint32(os.Getuid()) //nolint:gosec // a test process uid fits
	fixture.processOwner = func(pid int) (processgroup.Owner, error) {
		return processgroup.Owner{UID: serviceAccount, ProcessGroupID: pid}, nil
	}
	fixture.processIdentity = func(pid int) (int64, bool) { return int64(pid) * 10, true }
	store := openFixtureStore(t, fixture)
	now := time.Now().UTC()
	for index, engine := range []struct {
		pid   int
		ticks int64
	}{{4242, 42420}, {4343, 11111}, {4444, 0}} {
		if err := store.UpsertInferenceServiceReplica(context.Background(), state.InferenceServiceReplicaRow{
			InferenceServiceReplicaID: "___probe___replica-" + string(rune('a'+index)), InferenceServiceID: "___probe___service",
			SpecFingerprint: "x", DesiredStateRevision: 1, Phase: "running", EnginePID: engine.pid, EngineStartTicks: engine.ticks,
			CreatedAt: now, UpdatedAt: now,
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	_ = store.Close()
	if code := fixture.run(t, "--yes"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	sort.Ints(fixture.terminated)
	if len(fixture.terminated) != 2 || fixture.terminated[0] != 4242 || fixture.terminated[1] != 4444 {
		t.Fatalf("signalled %v, want 4242 (its recorded start) and 4444 (none recorded)", fixture.terminated)
	}
	if !strings.Contains(fixture.stdout.String(), "the process 4343 started at another moment") {
		t.Fatalf("the summary must name the skipped process:\n%s", fixture.stdout.String())
	}
}

// TestUninstallSignalsOnlyEngineProcessesTheServiceAccountOwns: a recorded
// engine pid owned by another user, one that does not lead its group, and
// the kernel's own pids are never signalled; the service account's engine is.
func TestUninstallSignalsOnlyEngineProcessesTheServiceAccountOwns(t *testing.T) {
	fixture := newUninstallFixture(t)
	serviceAccount := uint32(os.Getuid()) //nolint:gosec // a test process uid fits
	owners := map[int]processgroup.Owner{
		4242: {UID: serviceAccount, ProcessGroupID: 4242},
		4343: {UID: serviceAccount + 1, ProcessGroupID: 4343},
		4444: {UID: serviceAccount, ProcessGroupID: 1},
	}
	fixture.processOwner = func(pid int) (processgroup.Owner, error) {
		owner, found := owners[pid]
		if !found {
			return processgroup.Owner{}, os.ErrNotExist
		}
		return owner, nil
	}
	store := openFixtureStore(t, fixture)
	now := time.Now().UTC()
	for index, pid := range []int{4242, 4343, 4444, 1, 5555} {
		if err := store.UpsertInferenceServiceReplica(context.Background(), state.InferenceServiceReplicaRow{
			InferenceServiceReplicaID: "___probe___replica-" + string(rune('a'+index)), InferenceServiceID: "___probe___service",
			SpecFingerprint: "x", DesiredStateRevision: 1, Phase: "running", EnginePID: pid, CreatedAt: now, UpdatedAt: now,
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	_ = store.Close()
	if code := fixture.run(t, "--yes"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if len(fixture.terminated) != 1 || fixture.terminated[0] != 4242 {
		t.Fatalf("signalled %v, want only the service account's engine 4242", fixture.terminated)
	}
	out := fixture.stdout.String()
	for _, want := range []string{"the process 4343 belongs to user id", "the process 4444 does not lead its own process group", "recorded process id 1 is not"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the summary must name the skipped process (%q):\n%s", want, out)
		}
	}
}

func TestEngineProcessRefusalRefusesTheKernelsPidsWithoutLookingThemUp(t *testing.T) {
	for _, pid := range []int{-1, 0, 1} {
		signal, err := engineProcessRefusal(pid, 0, func(int) (processgroup.Owner, error) {
			t.Fatalf("the owner of pid %d was looked up", pid)
			return processgroup.Owner{}, nil
		})
		if signal || err == nil {
			t.Fatalf("pid %d: signal=%v err=%v, want a refusal", pid, signal, err)
		}
	}
}

// TestJoinRefusesALinkedIdentityDirectory: a node-identity directory the
// service account replaced by a link is refused, and nothing is written
// where the link points.
func TestJoinRefusesALinkedIdentityDirectory(t *testing.T) {
	dataDirectory := t.TempDir()
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(dataDirectory, nodeidentity.DirectoryName)); err != nil {
		t.Fatal(err)
	}
	authority, err := testpki.NewAuthority("root")
	if err != nil {
		t.Fatal(err)
	}
	_, err = nodeidentity.In(dataDirectory).ReplaceTrustBundle([]string{authority.PEM})
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("ReplaceTrustBundle = %v, want the link refusal", err)
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatalf("root wrote through the link: %v", entries)
	}
}

// TestReadingTheInventoryRefusesALinkedDatabase: root does not open a
// database that is a link.
func TestReadingTheInventoryRefusesALinkedDatabase(t *testing.T) {
	fixture := newUninstallFixture(t)
	database := filepath.Join(fixture.rootedDataDirectory(), "inference-node.sqlite")
	victim := writeVictim(t, fixture, "/etc/shadow")
	_ = os.Remove(database)
	if err := os.Symlink(victim, database); err != nil {
		t.Fatal(err)
	}
	if code := fixture.run(t, "--yes"); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(fixture.stderr.String(), "symbolic link") {
		t.Fatalf("the refusal must name the link:\n%s", fixture.stderr.String())
	}
	if content, _ := os.ReadFile(victim); string(content) != "root:x:0:0" {
		t.Fatal("the linked file was changed")
	}
}
