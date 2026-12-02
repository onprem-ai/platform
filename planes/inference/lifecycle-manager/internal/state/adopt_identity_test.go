package state

import (
	"context"
	"testing"
)

// The re-adopt half of hardware fingerprint re-identification: the persisted
// identity is replaced under the guard of the current one, and every refusal
// names its complete reason.

func TestAdoptIdentityReplacesThePersistedIdentityUnderTheCurrentGuard(t *testing.T) {
	store := openTemporaryStore(t)
	mintedID, err := store.Initialize(context.Background(), "", []string{"control-plane:8451"})
	if err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	adoptedID := "487be2ba-ef1e-453b-9d6b-9f6b75732ff5"

	if err := store.AdoptIdentity(context.Background(), mintedID, adoptedID); err != nil {
		t.Fatalf("AdoptIdentity() error = %v", err)
	}
	// Initialize with no configured id answers the persisted identity: the
	// adopted one, on this database path.
	reread, err := store.Initialize(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("reread Initialize() error = %v", err)
	}
	if reread != adoptedID {
		t.Fatalf("persisted identity = %q, want the adopted %q", reread, adoptedID)
	}
}

func TestAdoptIdentityRefusesAStaleGuardAndAMalformedId(t *testing.T) {
	store := openTemporaryStore(t)
	mintedID, err := store.Initialize(context.Background(), "", []string{"control-plane:8451"})
	if err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}

	staleErr := store.AdoptIdentity(
		context.Background(), "11111111-2222-4333-8444-555555555555", "487be2ba-ef1e-453b-9d6b-9f6b75732ff5")
	if staleErr == nil {
		t.Fatal("AdoptIdentity() with a stale current identity = nil, want the complete refusal")
	}

	malformedErr := store.AdoptIdentity(context.Background(), mintedID, "not-a-uuid")
	if malformedErr == nil {
		t.Fatal("AdoptIdentity() with a malformed adopted identity = nil, want the complete refusal")
	}

	// Both refusals left the identity untouched.
	persisted, err := store.Initialize(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("reread Initialize() error = %v", err)
	}
	if persisted != mintedID {
		t.Fatalf("persisted identity = %q, want the minted %q untouched by the refusals", persisted, mintedID)
	}
}
