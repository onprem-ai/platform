package managementstream

import (
	"context"
	"fmt"

	"google.golang.org/protobuf/proto"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// Version compatibility between this inference node and the control plane is
// decided by major version (docs/architecture/inference-mesh-connectivity.md,
// Version compatibility). The control plane judges it from this node's hello
// and acts on it: a node of an older major is admitted in the update_required
// state and receives nothing but the pin-only desired state; a node of a newer
// major is refused with CONTROL_PLANE_UPDATE_REQUIRED. This node only reports
// what it sees, in its log, with both versions: it neither refuses nor
// accepts on its own, because only the control plane can act on the verdict.

// updateRequiredLogMessage is the node's line when its major version is older
// than the control plane's. The control plane's pages carry the next step;
// this line says the same so an operator reading the node's log finds it.
const updateRequiredLogMessage = "this inference node's software is too old for the control plane " +
	"it connected to (update required): its models keep running and serving, and the control " +
	"plane changes nothing on it until it is updated. Update it from the control plane under " +
	"Servers: open the node's menu and choose Software update"

// controlPlaneUpdateRequiredLogMessage is the node's line when the control
// plane refused it because this node's major version is newer.
const controlPlaneUpdateRequiredLogMessage = "the control plane refused this inference node's " +
	"connection because its software is older than this node's: update the control plane under " +
	"Updates. The node keeps trying and connects on its own once the control plane is updated; " +
	"its models keep running meanwhile"

// majorOf is the major version a reported version names: a release version
// parsed through the release vocabulary, or the release a development build
// stamp (X.Y.Z-dirty, X.Y.Z-<commit>) was built from. ok is false for a
// version that names neither.
func majorOf(reported string) (uint64, bool) {
	release, err := version.ParseReleaseVersion(reported)
	if err != nil {
		base, _, found := cutDevelopmentStamp(reported)
		if !found {
			return 0, false
		}
		if release, err = version.ParseReleaseVersion(base); err != nil {
			return 0, false
		}
	}
	return release.Major(), true
}

// cutDevelopmentStamp splits a development build stamp into the release it
// was built from and its suffix: the shape dev/build-version.sh writes.
func cutDevelopmentStamp(reported string) (string, string, bool) {
	for index := 0; index < len(reported); index++ {
		if reported[index] != '-' {
			continue
		}
		suffix := reported[index+1:]
		if suffix == "dirty" || isCommitAbbreviation(suffix) {
			return reported[:index], suffix, true
		}
		return "", "", false
	}
	return "", "", false
}

func isCommitAbbreviation(value string) bool {
	if len(value) < 7 || len(value) > 40 {
		return false
	}
	for _, character := range value {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

// olderMajor says whether this node's major version is older than the
// control plane's. A version either side cannot name answers false: nothing
// is claimed about a comparison that could not be made.
func olderMajor(inferenceNodeVersion, controlPlaneVersion string) bool {
	nodeMajor, nodeOK := majorOf(inferenceNodeVersion)
	controlPlaneMajor, controlPlaneOK := majorOf(controlPlaneVersion)
	return nodeOK && controlPlaneOK && nodeMajor < controlPlaneMajor
}

// logVersionRefusal logs the control plane's refusal of a node of a newer
// major version, with both versions, once per distinct refusal message; the
// connection loop keeps its normal backoff. It reports whether err was that
// refusal.
func (c *Client) logVersionRefusal(ctx context.Context, address string, err error) bool {
	refusal, ok := nodeidentity.RefusalOf(err)
	if !ok || refusal.Reason != nodeidentity.ReasonControlPlaneUpdateRequired {
		return false
	}
	c.log.ErrorContext(ctx, controlPlaneUpdateRequiredLogMessage,
		"address", address,
		"error_code", "control-plane-update-required",
		"inference_node_version", c.settings.Version,
		"control_plane_version", refusal.Metadata["control_plane_version"])
	return true
}

// handleSoftwareUpdatePinOnly applies the pin-only desired state
// (DesiredState.lifecycle_manager_release_only): the control plane changes
// only this node's software update pin and nothing else. The accepted desired
// state is neither replaced nor stored again, so every model keeps running
// and a restart replays exactly what ran before; no DesiredStateResult is
// sent, because no revision was accepted. The pin travels to the observer on
// a copy of the accepted state with its own release pin replaced, so the
// observer resolves the update as it would from any desired state while
// every reconciler sees the resources it already runs.
func (c *Client) handleSoftwareUpdatePinOnly(ctx context.Context, pinOnly *platformv1.DesiredState) {
	pin := pinOnly.GetLifecycleManagerRelease()
	c.log.InfoContext(ctx, "the control plane sent a software update pin alone; everything else on this node stays as it is",
		"desired_state_revision", pinOnly.GetDesiredStateRevision(),
		"pinned_version", pin.GetVersion())
	accepted, err := c.store.LoadDesiredState(ctx)
	if err != nil {
		c.log.ErrorContext(ctx, "could not read the accepted desired state to apply the software update pin; the pin is not applied",
			"error", err.Error())
		return
	}
	merged := &platformv1.DesiredState{}
	if accepted != nil {
		merged = cloneDesiredState(accepted)
	} else {
		merged.InferenceNodeId = pinOnly.GetInferenceNodeId()
	}
	merged.LifecycleManagerRelease = pin
	c.mu.Lock()
	observer := c.desiredStateObserver
	c.mu.Unlock()
	if observer == nil {
		c.log.WarnContext(ctx, "no desired-state observer is attached; the software update pin is not applied",
			"pinned_version", pin.GetVersion())
		return
	}
	if applyErr := observer(ctx, merged); applyErr != nil {
		c.log.ErrorContext(ctx, fmt.Sprintf("applying the software update pin %s reported a failure", pin.GetVersion()),
			"error_code", applyErr.Code, "error", applyErr.Message)
	}
}

// cloneDesiredState is a deep copy, so the accepted state the store holds is
// never changed through the pin-only merge.
func cloneDesiredState(desiredState *platformv1.DesiredState) *platformv1.DesiredState {
	cloned, ok := proto.Clone(desiredState).(*platformv1.DesiredState)
	if !ok {
		return &platformv1.DesiredState{}
	}
	return cloned
}
