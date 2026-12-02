package state_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// FixtureInferenceNodeID is the identity release 4.4.0 of the
// lifecycle manager created in tests/fixtures/identity-fixture.sql — the
// field-upgrade guarantee the fixture pins. Keep this constant in sync with
// the fixture's identity row.
const FixtureInferenceNodeID = "00000000-0000-4000-8000-0000000000f1"

func fixtureDump(t *testing.T) string {
	t.Helper()
	return fixtureDumpAtPath(t, "identity-fixture.sql")
}

func fixtureDumpAtPath(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join("..", "..", "tests", "fixtures", name)
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf(
			"could not read the fixture at %s: %v. "+
				"Restore the committed fixture from git history.",
			path, err,
		)
	}
	return string(content)
}

// materializeDump rebuilds the fixture database from its SQL dump, the way
// sqlite3's .dump output is meant to be replayed.
func materializeDump(t *testing.T, dump string) string {
	t.Helper()
	databasePath := filepath.Join(t.TempDir(), "inference-node.sqlite")
	db, err := sql.Open("sqlite", "file:"+databasePath)
	if err != nil {
		t.Fatalf("opening a fresh database for the fixture: %v", err)
	}
	// Nothing actionable remains: the fixture database is discarded with the test.
	defer func() { _ = db.Close() }()

	var statement strings.Builder
	executed := 0
	for _, line := range strings.Split(dump, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if statement.Len() > 0 {
			statement.WriteString("\n")
		}
		statement.WriteString(line)
		if strings.HasSuffix(strings.TrimSpace(line), ";") {
			if _, err := db.ExecContext(context.Background(), statement.String()); err != nil {
				t.Fatalf("replaying the fixture statement %q: %v", statement.String(), err)
			}
			executed++
			statement.Reset()
		}
	}
	if statement.Len() > 0 {
		t.Fatalf("the fixture dump ends with an incomplete statement: %q", statement.String())
	}
	if executed < 10 {
		t.Fatalf("the fixture dump replayed only %d statements; the schema alone is larger", executed)
	}
	return databasePath
}

func TestInitializePreservesAReleaseBaselineIdentity(t *testing.T) {
	dump := fixtureDump(t)
	if !strings.Contains(dump, FixtureInferenceNodeID) {
		t.Fatalf("the fixture dump no longer contains the fixture identity %s; restore the committed fixture from git history", FixtureInferenceNodeID)
	}
	databasePath := materializeDump(t, dump)

	store, err := state.Open(databasePath)
	if err != nil {
		t.Fatalf("Open() on the release 4.4.0 database: %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()
	preserved, err := store.Initialize(ctx, "", nil)
	if err != nil {
		t.Fatalf("Initialize() on the release 4.4.0 database: %v", err)
	}
	if preserved != FixtureInferenceNodeID {
		t.Fatalf("Initialize() = %q, want the release 4.4.0 identity %q preserved", preserved, FixtureInferenceNodeID)
	}

	withConfigured, err := store.Initialize(ctx, FixtureInferenceNodeID, nil)
	if err != nil || withConfigured != FixtureInferenceNodeID {
		t.Fatalf("Initialize() with the matching configured id = %q, %v; want %q, nil", withConfigured, err, FixtureInferenceNodeID)
	}

	_, err = store.Initialize(ctx, "f1ff3c16-cd5b-460d-8816-e3cb9a15a18b", nil)
	if err == nil || !strings.Contains(err.Error(), "Configured INFERENCE_NODE_ID does not match the identity persisted in") {
		t.Fatalf("mismatch error = %v, want the configured-identity refusal", err)
	}
}

func TestReleaseBaselineBootstrapEndpointsAreUsable(t *testing.T) {
	databasePath := materializeDump(t, fixtureDump(t))
	store, err := state.Open(databasePath)
	if err != nil {
		t.Fatalf("Open() on the release 4.4.0 database: %v", err)
	}
	defer func() { _ = store.Close() }()

	candidates, err := store.ControlPlaneConnectionCandidates(context.Background())
	if err != nil {
		t.Fatalf("ControlPlaneConnectionCandidates(): %v", err)
	}
	// No topology was ever accepted, so the bootstrap addresses are the
	// announced list.
	endpoints := candidates.Announced
	if len(candidates.Recovery) != 0 {
		t.Fatalf("recovery endpoints = %v, want none before any topology or connection", candidates.Recovery)
	}
	var addresses []string
	for _, endpoint := range endpoints {
		if endpoint.Source != "bootstrap" {
			t.Fatalf("endpoint %v has source %q in the fixture, want bootstrap", endpoint, endpoint.Source)
		}
		addresses = append(addresses, endpoint.ControlPlaneAddress)
	}
	got := strings.Join(addresses, ",")
	if got != "10.0.0.5:8451,127.0.0.1:8451" {
		t.Fatalf("usable addresses = %q, want the fixture's two bootstrap addresses, address-ordered", got)
	}
}
