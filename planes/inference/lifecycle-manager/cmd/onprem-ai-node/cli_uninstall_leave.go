package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	transport "github.com/onprem-ai/platform/contracts/transport/go"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/grpctransport"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
)

// leaveBudget is the whole time telling the control plane may take, across
// every known endpoint: a machine being taken out of service is not held
// back by a network path.
const leaveBudget = 15 * time.Second

// noCertificateLeaveReason is the summary's reason when the node has no
// certificate to prove it is the node being removed.
const noCertificateLeaveReason = "this inference node has no certificate to prove it is the node being removed"

// leaveControlPlane tells the control plane this inference node is leaving:
// LeaveInferenceNode over mutual TLS with the node's own certificate, which
// is the proof, so only the node itself can remove itself
// (docs/architecture/certificate-management.md, "Runtime"). The endpoints are
// tried in order within one budget; the first answer decides.
func leaveControlPlane(ctx context.Context, inventory uninstallInventory) leaveOutcome {
	return leaveControlPlaneWithin(ctx, inventory, leaveBudget)
}

func leaveControlPlaneWithin(ctx context.Context, inventory uninstallInventory, budget time.Duration) leaveOutcome {
	firstAddress := ""
	if len(inventory.controlPlaneAddresses) > 0 {
		firstAddress = inventory.controlPlaneAddresses[0]
	}
	material, err := nodeidentity.In(inventory.rootedDataDirectory).Load()
	if errors.Is(err, nodeidentity.ErrNoCertificate) {
		return leaveOutcome{controlPlaneAddress: firstAddress, reason: noCertificateLeaveReason}
	}
	if err != nil {
		return leaveOutcome{controlPlaneAddress: firstAddress, reason: fmt.Sprintf(
			"this inference node's certificate could not be read (%v)", err)}
	}
	if len(inventory.controlPlaneAddresses) == 0 {
		return leaveOutcome{reason: "this inference node has no control-plane address on record"}
	}
	budgetContext, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	deadline, _ := budgetContext.Deadline()
	credentials := grpctransport.FromMaterial(material, inventory.outboundProxy)
	reasons := make([]string, 0, len(inventory.controlPlaneAddresses))
	for index, address := range inventory.controlPlaneAddresses {
		// Each endpoint gets an equal share of what is left, so one
		// endpoint that never answers cannot use up the whole budget.
		share := time.Until(deadline) / time.Duration(len(inventory.controlPlaneAddresses)-index)
		connectionCredentials, err := credentials(address)
		if err != nil {
			reasons = append(reasons, fmt.Sprintf("%s: %v", address, err))
			continue
		}
		attemptContext, cancelAttempt := context.WithTimeout(budgetContext, share)
		// Leaving travels on the management connection, which carries the
		// node's certificate.
		result := nodeidentity.Leave(attemptContext, address, grpctransport.Target(address),
			connectionCredentials.Dialer(transport.ConnectionManagement).DialOptions()...)
		cancelAttempt()
		if result.Removed {
			return leaveOutcome{removed: true, controlPlaneAddress: address}
		}
		reasons = append(reasons, result.Reason)
	}
	return leaveOutcome{
		controlPlaneAddress: inventory.controlPlaneAddresses[len(inventory.controlPlaneAddresses)-1],
		reason:              "no control plane answered (" + strings.Join(reasons, "; ") + ")",
	}
}
