package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/diagnostics"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
)

// doctorMembershipRow is the node's membership in a control plane: what
// its stored certificate says, and what the running service reports about
// its connection (absent when the service does not answer).
type doctorMembershipRow struct {
	Joined                   bool    `json:"joined"`
	InferenceNodeID          *string `json:"inference_node_id"`
	CertificateNotValidAfter *string `json:"certificate_not_valid_after"`
	// PinnedRootCertificateSHA256 is the root certificate the join command
	// named, the one the node verified the control plane against.
	PinnedRootCertificateSHA256 *string `json:"pinned_root_certificate_sha256"`
	// CertificateError is why the stored certificate could not be read.
	CertificateError *string `json:"certificate_error"`
	// ServiceMembership is the running service's membership stop.
	ServiceMembership *diagnostics.Membership `json:"service_membership"`
	// ConnectionRefusal is the running service's last coded refusal.
	ConnectionRefusal *string `json:"connection_refusal"`
	// ManagementConnected and ControlPlaneAddress are the running service's
	// connection to the control plane: whether it is up, and the address it
	// runs through (the last one after a disconnect); RecoveryFallback says
	// why, when that address is one this node used before rather than one
	// the control plane announces.
	ManagementConnected bool                          `json:"management_connected"`
	ControlPlaneAddress *string                       `json:"control_plane_address"`
	RecoveryFallback    *diagnostics.RecoveryFallback `json:"recovery_fallback"`
	// ServiceReadinessError is why the running service's readiness could
	// not be read (the service is stopped, for example).
	ServiceReadinessError *string `json:"service_readiness_error"`
	// Problem is the membership condition that makes the node not work
	// as configured, with its next step; nil when there is none.
	Problem *diagnostics.Membership `json:"problem"`
}

// doctorMembershipOf reads the stored certificate and asks the running
// service's readiness endpoint.
func doctorMembershipOf(ctx context.Context, settings config.Settings) doctorMembershipRow {
	var row doctorMembershipRow
	directory := nodeidentity.In(settings.InferenceNodeDataDirectory)
	if pinned, err := directory.PinnedRootFingerprint(); err == nil && pinned != "" {
		row.PinnedRootCertificateSHA256 = &pinned
	}
	material, err := directory.Load()
	switch {
	case errors.Is(err, nodeidentity.ErrNoCertificate):
		row.Problem = &diagnostics.Membership{Code: "inference-node-not-joined", Message: nodeidentity.NotJoinedMessage}
	case err != nil:
		reason := err.Error()
		row.CertificateError = &reason
		row.Problem = &diagnostics.Membership{Code: "inference-node-certificate-unreadable", Message: fmt.Sprintf(
			"This inference node's certificate could not be read (%s), so it cannot connect to the control plane. "+
				"Join it again: Servers, Add Inference Node, then sudo onprem-ai-node connect with the command's join token.", reason)}
	default:
		row.Joined = true
		inferenceNodeID := material.InferenceNodeID
		notValidAfter := material.Leaf().NotAfter.UTC().Format(time.RFC3339)
		row.InferenceNodeID, row.CertificateNotValidAfter = &inferenceNodeID, &notValidAfter
		row.Problem = expiredCertificate(material)
	}
	readiness, err := readServiceReadiness(ctx, settings)
	if err != nil {
		reason := err.Error()
		row.ServiceReadinessError = &reason
		return row
	}
	row.ServiceMembership, row.ConnectionRefusal = readiness.Membership, readiness.ConnectionRefusal
	row.ManagementConnected, row.ControlPlaneAddress = readiness.ManagementConnected, readiness.ControlPlaneAddress
	row.RecoveryFallback = readiness.RecoveryFallback
	if readiness.Membership != nil {
		row.Problem = readiness.Membership
	}
	return row
}

type doctorReadiness struct {
	Membership          *diagnostics.Membership       `json:"membership"`
	ConnectionRefusal   *string                       `json:"connection_refusal"`
	ManagementConnected bool                          `json:"management_connected"`
	ControlPlaneAddress *string                       `json:"control_plane_address"`
	RecoveryFallback    *diagnostics.RecoveryFallback `json:"recovery_fallback"`
}

// expiredCertificate is the problem of a node whose certificate the control plane
// no longer takes because of its age; nil for a valid one.
func expiredCertificate(material *nodeidentity.Material) *diagnostics.Membership {
	notAfter := material.Leaf().NotAfter
	if !time.Now().After(notAfter) {
		return nil
	}
	return &diagnostics.Membership{Code: "inference-node-certificate-expired", Message: fmt.Sprintf(
		"This inference node's certificate expired at %s (the node renews it on its own while it is connected, "+
			"so it was disconnected too long). If Servers still lists the node, remove it there first (the node's menu, Remove). "+
			"Then choose List removed nodes in the page menu, Add back..., and run the onprem-ai-node connect command it shows here. "+
			"The node keeps its data.", notAfter.UTC().Format(time.RFC3339))}
}

// readServiceReadiness asks the running service's readiness endpoint on its
// health and status socket; a not-ready node answers 503 with the same body.
func readServiceReadiness(ctx context.Context, settings config.Settings) (doctorReadiness, error) {
	socketPath := diagnostics.SocketPath(settings.InferenceNodeDataDirectory)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, diagnostics.URL("/readyz"), nil)
	if err != nil {
		return doctorReadiness{}, err
	}
	response, err := diagnostics.Client(socketPath, 2*time.Second).Do(request)
	if err != nil {
		return doctorReadiness{}, fmt.Errorf("the inference node service did not answer on %s: %w", socketPath, err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64*1024))
	if err != nil {
		return doctorReadiness{}, fmt.Errorf("could not read the readiness answer from %s: %w", socketPath, err)
	}
	var readiness doctorReadiness
	if err := json.Unmarshal(body, &readiness); err != nil {
		return doctorReadiness{}, fmt.Errorf("the readiness answer from %s is not JSON: %w", socketPath, err)
	}
	return readiness, nil
}

// doctorMembershipLines render the membership for the operator.
func doctorMembershipLines(row doctorMembershipRow) []string {
	var lines []string
	switch {
	case row.Joined:
		lines = append(lines, fmt.Sprintf("Control plane membership: inference node %s, certificate valid until %s.",
			*row.InferenceNodeID, *row.CertificateNotValidAfter))
	default:
		lines = append(lines, "Control plane membership: this inference node has not joined a control plane.")
	}
	if row.ConnectionRefusal != nil {
		lines = append(lines, "  The control plane refuses the connection: "+*row.ConnectionRefusal)
	}
	return append(lines, doctorControlPlaneAddressLine(row))
}

// doctorControlPlaneAddressLine names the address the running service's
// connection to the control plane uses, and why: an address the control
// plane announces, or one this node used before because no announced one
// could be reached.
func doctorControlPlaneAddressLine(row doctorMembershipRow) string {
	switch {
	case row.ServiceReadinessError != nil:
		return "Control plane address in use: unknown, the inference node service did not answer (" +
			*row.ServiceReadinessError + ")."
	case row.ControlPlaneAddress == nil:
		return "Control plane address in use: none, the inference node has not connected to the control plane since it started."
	case !row.ManagementConnected:
		return fmt.Sprintf("Control plane address in use: none, the connection is down; it last ran through %s.",
			*row.ControlPlaneAddress)
	case row.RecoveryFallback != nil:
		return fmt.Sprintf(
			"Control plane address in use: %s, an address this node used before, because the announced "+
				"control-plane address %s has not been reachable since %s. The node keeps trying it and switches "+
				"back on its own once it is reachable. Check the control-plane address for inference nodes under "+
				"Configuration.",
			*row.ControlPlaneAddress, strings.Join(row.RecoveryFallback.UnreachableAnnouncedAddresses, ", "),
			row.RecoveryFallback.UnreachableSince)
	default:
		return fmt.Sprintf("Control plane address in use: %s, an address the control plane announces.",
			*row.ControlPlaneAddress)
	}
}
