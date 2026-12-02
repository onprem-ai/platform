package managementstream

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// The re-adopt message: the one message that rewrites who a machine is, so
// every acceptance rule and every refusal reason is pinned here.

// stateStoreIdentity reads the persisted identity out of the test store, so
// the adoption tests assert what was written, not what the client remembers.
type stateStoreIdentity struct {
	store    *state.Store
	mintedID string
}

func (identity *stateStoreIdentity) current() string {
	persisted, err := identity.store.Initialize(context.Background(), "", nil)
	if err != nil {
		return "<error: " + err.Error() + ">"
	}
	return persisted
}

func newAdoptTestClient(t *testing.T, identityWasConfigured bool) (*Client, *stateStoreIdentity) {
	t.Helper()
	store, mintedID, _ := openStoreWithEndpoints(t, "control-plane:8451")
	outbox := nodeevents.New(store, mintedID, nil)
	client := New(Settings{
		InferenceNodeID:       mintedID,
		IdentityWasConfigured: identityWasConfigured,
	}, store, outbox, slog.New(slog.DiscardHandler))
	return client, &stateStoreIdentity{store: store, mintedID: mintedID}
}

func TestAMintedNodeAdoptsItsPreviousIdentityOnce(t *testing.T) {
	client, identity := newAdoptTestClient(t, false)
	previousID := "487be2ba-ef1e-453b-9d6b-9f6b75732ff5"

	err := client.handleAdoptIdentity(
		context.Background(), &platformv1.AdoptIdentity{InferenceNodeId: previousID})

	if !errors.Is(err, ErrIdentityAdopted) {
		t.Fatalf("handleAdoptIdentity() error = %v, want ErrIdentityAdopted", err)
	}
	if persisted := identity.current(); persisted != previousID {
		t.Fatalf("persisted identity = %q, want the adopted %q", persisted, previousID)
	}

	// A second message is a control-plane defect, refused loudly: the stream
	// that would carry the adopted identity no longer exists.
	err = client.handleAdoptIdentity(
		context.Background(), &platformv1.AdoptIdentity{InferenceNodeId: "11111111-2222-4333-8444-555555555555"})
	if err != nil {
		t.Fatalf("second handleAdoptIdentity() error = %v, want the loud refusal (nil)", err)
	}
	if persisted := identity.current(); persisted != previousID {
		t.Fatalf("persisted identity after the refusal = %q, want the adopted %q", persisted, previousID)
	}
}

func TestAConfiguredIdentityIsNeverOverridden(t *testing.T) {
	client, identity := newAdoptTestClient(t, true)

	err := client.handleAdoptIdentity(
		context.Background(),
		&platformv1.AdoptIdentity{InferenceNodeId: "487be2ba-ef1e-453b-9d6b-9f6b75732ff5"})

	if err != nil {
		t.Fatalf("handleAdoptIdentity() error = %v, want the refusal carried on the stream (nil)", err)
	}
	if persisted := identity.current(); persisted != identity.mintedID {
		t.Fatalf("persisted identity = %q, want the configured one kept (%q)", persisted, identity.mintedID)
	}
}

func TestAnAdoptionMessageNamingNoOtherIdentityIsRefused(t *testing.T) {
	client, identity := newAdoptTestClient(t, false)

	for _, adopted := range []string{"", identity.mintedID, "not-a-uuid"} {
		err := client.handleAdoptIdentity(
			context.Background(), &platformv1.AdoptIdentity{InferenceNodeId: adopted})
		if err != nil {
			t.Fatalf("handleAdoptIdentity(%q) error = %v, want the refusal carried on the stream (nil)", adopted, err)
		}
		if persisted := identity.current(); persisted != identity.mintedID {
			t.Fatalf("persisted identity after refusing %q = %q, want the minted one kept", adopted, persisted)
		}
	}
}

// TestAnAdoptionWritesNoErrorReport: the adoption ends the connection on
// purpose (the operator confirmed the hardware match), so the error-report
// capture around message handling never sees it as a failure, while the
// connection loop still receives the adoption signal that stops the node.
func TestAnAdoptionWritesNoErrorReport(t *testing.T) {
	client, identity := newAdoptTestClient(t, false)
	var captured []error
	client.SetUnexpectedExceptionCapture(func(
		ctx context.Context, operation string, work func(ctx context.Context) error,
	) error {
		err := work(ctx)
		if err != nil {
			captured = append(captured, err)
		}
		return err
	})
	previousID := "487be2ba-ef1e-453b-9d6b-9f6b75732ff5"
	message := &platformv1.ControlPlaneMessage{
		Payload: &platformv1.ControlPlaneMessage_AdoptIdentity{
			AdoptIdentity: &platformv1.AdoptIdentity{InferenceNodeId: previousID},
		},
	}
	err := client.captureMessageHandling(context.Background(), message, &connectionState{})
	if !errors.Is(err, ErrIdentityAdopted) {
		t.Fatalf("captureMessageHandling() = %v, want ErrIdentityAdopted", err)
	}
	if len(captured) != 0 {
		t.Fatalf("the error-report capture saw %v, want nothing: an adoption is not a failure", captured)
	}
	if got := identity.current(); got != previousID {
		t.Fatalf("persisted identity = %q, want the adopted %q", got, previousID)
	}
}
