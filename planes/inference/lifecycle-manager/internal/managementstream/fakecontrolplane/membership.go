package fakecontrolplane

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testedge"
)

var (
	sharedAuthorityOnce sync.Once
	sharedAuthority     *testpki.Authority
	sharedAuthorityErr  error
)

// TestAuthority is the root every fake serves from unless a test names
// another: one per test process, so a node identity a test writes with it
// verifies against every fake that test starts.
func TestAuthority() (*testpki.Authority, error) {
	sharedAuthorityOnce.Do(func() {
		sharedAuthority, sharedAuthorityErr = testpki.NewAuthority("onprem.ai control plane root ___probe___ fake")
	})
	return sharedAuthority, sharedAuthorityErr
}

// RecordedHandshake is one TLS handshake the fake completed: what the
// connection negotiated, read from the server's own side.
type RecordedHandshake struct {
	// ServerName is the TLS server name (SNI) the node sent, empty for none.
	ServerName                 string
	Version                    uint16
	CurveID                    tls.CurveID
	PresentedInferenceNodeID   string
	PresentedClientCertificate bool
}

// RecordedEnrollment is one EnrollInferenceNode call the fake received.
type RecordedEnrollment struct {
	JoinToken               string
	PreviousInferenceNodeID string
	// PreviousCertificatePEM and PreviousProof are the rejoin proof the
	// call carried; empty for a join as a new node.
	PreviousCertificatePEM string
	PreviousProof          []byte
	// Refusal is the refusal's reason; empty for a join that succeeded.
	Refusal string
}

// membership is the fake's join-token and node-certificate bookkeeping.
type membership struct {
	authority *testpki.Authority

	mu sync.Mutex
	// joinTokens maps a join token to the inference node id a join with it
	// becomes (empty means a new id); a token is removed when used.
	joinTokens  map[string]string
	usedTokens  map[string]bool
	removed     map[string]bool
	handshakes  []RecordedHandshake
	enrollments []RecordedEnrollment
	renewals    []*platformv1.InferenceNodeCertificateRenewal
	leaves      []string
	// certificateLifetime is how long the certificates this fake issues
	// stay valid; a renewal test shortens it.
	certificateLifetime time.Duration
	// renewalRefusal, when set, refuses every renewal with this error.
	renewalRefusal *platformv1.ErrorDetail
	// streamRefusal, when set, refuses every stream with it.
	scriptedStreamRefusal error
	streamRefusals        int
	// enrollmentDown answers every join as the edge does while the backend is down.
	enrollmentDown bool
	// signal latches one wake token when anything is recorded, so a test
	// waits on the fact instead of polling.
	signal chan struct{}
}

func newMembership(authority *testpki.Authority) *membership {
	return &membership{
		authority:           authority,
		joinTokens:          map[string]string{},
		usedTokens:          map[string]bool{},
		removed:             map[string]bool{},
		certificateLifetime: 30 * 24 * time.Hour,
		signal:              make(chan struct{}, 1),
	}
}

func (m *membership) wake() {
	select {
	case m.signal <- struct{}{}:
	default:
	}
}

// recordHandshake records one TLS handshake the edge completed, read from
// the edge's side.
func (m *membership) recordHandshake(handshake testedge.Handshake) {
	recorded := RecordedHandshake{Version: handshake.Version, CurveID: handshake.CurveID, ServerName: handshake.ServerName}
	if handshake.ClientCertificate != nil {
		recorded.PresentedClientCertificate = true
		recorded.PresentedInferenceNodeID, _ = nodeidentity.InferenceNodeIDOf(handshake.ClientCertificate)
	}
	m.mu.Lock()
	m.handshakes = append(m.handshakes, recorded)
	m.mu.Unlock()
	m.wake()
}

// presentedInferenceNodeID is the inference node the calling certificate
// names, read from the header the edge sets, the way the control plane
// reads it.
func presentedInferenceNodeID(ctx context.Context) (string, error) {
	certificate, err := testedge.PresentedCertificate(ctx)
	if err != nil {
		return "", nodeidentity.RefusalStatus(codes.Unauthenticated, nodeidentity.ReasonInferenceNodeCertificateMissing,
			fmt.Sprintf("The inference node presented no certificate: %v", err), nil)
	}
	inferenceNodeID, err := nodeidentity.InferenceNodeIDOf(certificate)
	if err != nil {
		return "", nodeidentity.RefusalStatus(codes.PermissionDenied, nodeidentity.ReasonInferenceNodeCertificateNotRecognized,
			fmt.Sprintf("The inference node's certificate was not recognized: %v", err), nil)
	}
	return inferenceNodeID, nil
}

func (m *membership) streamRefusal(inferenceNodeID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.scriptedStreamRefusal != nil {
		m.streamRefusals++
		defer m.wake()
		return m.scriptedStreamRefusal
	}
	if m.removed[inferenceNodeID] {
		return nodeidentity.RefusalStatus(codes.PermissionDenied, nodeidentity.ReasonInferenceNodeRemoved,
			"This inference node ("+inferenceNodeID+") was removed from the control plane.",
			map[string]string{"inference_node_id": inferenceNodeID})
	}
	return nil
}

// renew answers one renewal: a certificate for the node the hello named,
// over the new key, from the fake's root.
func (m *membership) renew(renewal *platformv1.InferenceNodeCertificateRenewal, inferenceNodeID string) *platformv1.ControlPlaneMessage {
	m.mu.Lock()
	m.renewals = append(m.renewals, renewal)
	lifetime := m.certificateLifetime
	refusal := m.renewalRefusal
	m.mu.Unlock()
	m.wake()
	issued := &platformv1.InferenceNodeCertificateIssued{RequestId: renewal.GetRequestId()}
	if refusal != nil {
		issued.Error = refusal
	} else {
		certificatePEM, err := m.authority.IssueFromRequest(renewal.GetCertificateSigningRequestPem(), inferenceNodeID,
			time.Now().Add(-time.Minute), time.Now().Add(lifetime))
		if err != nil {
			issued.Error = &platformv1.ErrorDetail{Code: nodeidentity.CodeCertificateSigningRequestInvalid, Message: err.Error()}
		} else {
			issued.InferenceNodeCertificatePem = certificatePEM
		}
	}
	return &platformv1.ControlPlaneMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload:   &platformv1.ControlPlaneMessage_InferenceNodeCertificateIssued{InferenceNodeCertificateIssued: issued},
	}
}

// enrollmentService is joining (EnrollInferenceNode, routed by the edge
// without a client certificate) and leaving (LeaveInferenceNode, where the
// calling certificate is the proof).
type enrollmentService struct {
	platformv1.UnimplementedInferenceNodeEnrollmentServiceServer
	membership *membership
}

func (e *enrollmentService) EnrollInferenceNode(
	_ context.Context, request *platformv1.EnrollInferenceNodeRequest,
) (*platformv1.EnrollInferenceNodeResponse, error) {
	m := e.membership
	m.mu.Lock()
	refuseWith := func(code codes.Code, reason nodeidentity.Reason, message string, metadata map[string]string) (*platformv1.EnrollInferenceNodeResponse, error) {
		m.enrollments = append(m.enrollments, recordedEnrollment(request, string(reason)))
		m.mu.Unlock()
		m.wake()
		return nil, nodeidentity.RefusalStatus(code, reason, message, metadata)
	}
	refuse := func(code codes.Code, reason nodeidentity.Reason, message string) (*platformv1.EnrollInferenceNodeResponse, error) {
		return refuseWith(code, reason, message, nil)
	}
	if m.enrollmentDown {
		m.mu.Unlock()
		return nil, status.Error(codes.Unavailable, "___probe___ the control plane's services do not run")
	}
	inferenceNodeID, known := m.joinTokens[request.GetJoinToken()]
	switch {
	case m.usedTokens[request.GetJoinToken()]:
		return refuse(codes.FailedPrecondition, nodeidentity.ReasonJoinTokenUsed, "This join token was already used.")
	case !known:
		return refuse(codes.InvalidArgument, nodeidentity.ReasonJoinTokenUnknown, "The control plane does not know this join token.")
	}
	if request.GetCertificateSigningRequestPem() == "" {
		// The check before a join (nodeidentity.CheckEnrollment), which is no join.
		m.mu.Unlock()
		return nil, nodeidentity.RefusalStatus(codes.InvalidArgument, nodeidentity.ReasonCertificateSigningRequestInvalid, "no certificate request", nil)
	}
	if previous := request.GetPreviousInferenceNodeId(); previous != "" {
		if !m.removed[previous] {
			return refuseWith(codes.FailedPrecondition, nodeidentity.ReasonPreviousInferenceNodeNotRemoved,
				"Inference node "+previous+" is not removed.",
				map[string]string{"inference_node_id": previous, "administrative_state": "active"})
		}
		if err := m.verifyRejoinProof(request); err != nil {
			return refuse(codes.PermissionDenied, nodeidentity.ReasonPreviousInferenceNodeProofInvalid, err.Error())
		}
		inferenceNodeID = previous
		delete(m.removed, previous)
	}
	if inferenceNodeID == "" {
		inferenceNodeID = uuid.NewString()
	}
	lifetime := m.certificateLifetime
	certificatePEM, err := m.authority.IssueFromRequest(request.GetCertificateSigningRequestPem(), inferenceNodeID,
		time.Now().Add(-time.Minute), time.Now().Add(lifetime))
	if err != nil {
		return refuse(codes.InvalidArgument, nodeidentity.ReasonCertificateSigningRequestInvalid, err.Error())
	}
	delete(m.joinTokens, request.GetJoinToken())
	m.usedTokens[request.GetJoinToken()] = true
	m.enrollments = append(m.enrollments, recordedEnrollment(request, ""))
	m.mu.Unlock()
	m.wake()
	return &platformv1.EnrollInferenceNodeResponse{
		InferenceNodeId:             inferenceNodeID,
		InferenceNodeCertificatePem: certificatePEM,
		TrustBundlePem:              []string{m.authority.PEM},
	}, nil
}

func recordedEnrollment(request *platformv1.EnrollInferenceNodeRequest, refusal string) RecordedEnrollment {
	return RecordedEnrollment{
		JoinToken:               request.GetJoinToken(),
		PreviousInferenceNodeID: request.GetPreviousInferenceNodeId(),
		PreviousCertificatePEM:  request.GetPreviousInferenceNodeCertificatePem(),
		PreviousProof:           append([]byte(nil), request.GetPreviousInferenceNodeProof()...),
		Refusal:                 refusal,
	}
}

// verifyRejoinProof checks a rejoin the way the control plane does: the
// certificate is from this fake's root and names the previous id, and the
// signature verifies with its key over the message bound to this join token
// and the new key.
func (m *membership) verifyRejoinProof(request *platformv1.EnrollInferenceNodeRequest) error {
	certificates, err := nodeidentity.ParseCertificates(request.GetPreviousInferenceNodeCertificatePem())
	if err != nil {
		return fmt.Errorf("the previous certificate does not parse: %w", err)
	}
	if len(certificates) == 0 {
		return errors.New("no previous certificate")
	}
	certificate := certificates[0]
	if !nodeidentity.SignedBy(certificate, m.authority.Certificate) {
		return errors.New("the certificate was not issued by this control plane")
	}
	named, err := nodeidentity.InferenceNodeIDOf(certificate)
	if err != nil {
		return fmt.Errorf("the certificate names no inference node: %w", err)
	}
	if named != request.GetPreviousInferenceNodeId() {
		return fmt.Errorf("the certificate names inference node %s", named)
	}
	block, _ := pem.Decode([]byte(request.GetCertificateSigningRequestPem()))
	if block == nil {
		return errors.New("the certificate signing request is not PEM")
	}
	signingRequest, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return err
	}
	newKey, ok := signingRequest.PublicKey.(*ecdsa.PublicKey)
	oldKey, okOld := certificate.PublicKey.(*ecdsa.PublicKey)
	if !ok || !okOld {
		return errors.New("a key is not ECDSA")
	}
	message, err := nodeidentity.RejoinProofMessage(request.GetJoinToken(), newKey)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(message)
	if !ecdsa.VerifyASN1(oldKey, digest[:], request.GetPreviousInferenceNodeProof()) {
		return errors.New("the signature does not verify")
	}
	return nil
}

func (l *enrollmentService) LeaveInferenceNode(
	ctx context.Context, _ *platformv1.LeaveInferenceNodeRequest,
) (*platformv1.LeaveInferenceNodeResponse, error) {
	m := l.membership
	inferenceNodeID, err := presentedInferenceNodeID(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.removed[inferenceNodeID] = true
	m.leaves = append(m.leaves, inferenceNodeID)
	m.mu.Unlock()
	m.wake()
	return &platformv1.LeaveInferenceNodeResponse{}, nil
}

// AddJoinToken makes a join token valid for one join, which becomes a new
// inference node.
func (s *Server) AddJoinToken(joinToken string) {
	s.AddJoinTokenFor(joinToken, "")
}

// StopEnrollment answers every later join as the edge does while the backend
// behind it does not run: the TLS connection still opens.
func (s *Server) StopEnrollment() {
	s.membership.mu.Lock()
	defer s.membership.mu.Unlock()
	s.membership.enrollmentDown = true
}

// AddJoinTokenFor makes a join token valid for one join that becomes the
// given inference node id.
func (s *Server) AddJoinTokenFor(joinToken, inferenceNodeID string) {
	s.membership.mu.Lock()
	defer s.membership.mu.Unlock()
	s.membership.joinTokens[joinToken] = inferenceNodeID
}

// RemoveInferenceNode removes a node the way the Remove action does: its next
// stream is refused with inference-node-removed.
func (s *Server) RemoveInferenceNode(inferenceNodeID string) {
	s.membership.mu.Lock()
	defer s.membership.mu.Unlock()
	s.membership.removed[inferenceNodeID] = true
}

// RefuseStreamsWith refuses every later stream with this gRPC code, reason
// and operator message, as the control plane refuses one.
func (s *Server) RefuseStreamsWith(code codes.Code, reason nodeidentity.Reason, message string) {
	s.membership.mu.Lock()
	defer s.membership.mu.Unlock()
	s.membership.scriptedStreamRefusal = nodeidentity.RefusalStatus(code, reason, message, nil)
}

// RefuseStreamsWithMetadata refuses every later stream as RefuseStreamsWith
// does, with the values the operator message names in the refusal's
// metadata, as the control plane sends them.
func (s *Server) RefuseStreamsWithMetadata(code codes.Code, reason nodeidentity.Reason, message string, metadata map[string]string) {
	s.membership.mu.Lock()
	defer s.membership.mu.Unlock()
	s.membership.scriptedStreamRefusal = nodeidentity.RefusalStatus(code, reason, message, metadata)
}

// RefuseStreamsWithoutReason refuses every later stream with a plain status:
// this code and message, and no ErrorInfo. A control plane answers that only
// for a defect; the node must not read a reason out of the message.
func (s *Server) RefuseStreamsWithoutReason(code codes.Code, message string) {
	s.membership.mu.Lock()
	defer s.membership.mu.Unlock()
	s.membership.scriptedStreamRefusal = status.Error(code, message)
}

// StreamRefusals is how many streams the scripted refusal refused.
func (s *Server) StreamRefusals() int {
	s.membership.mu.Lock()
	defer s.membership.mu.Unlock()
	return s.membership.streamRefusals
}

// IsRemoved says whether the fake holds the node as removed.
func (s *Server) IsRemoved(inferenceNodeID string) bool {
	s.membership.mu.Lock()
	defer s.membership.mu.Unlock()
	return s.membership.removed[inferenceNodeID]
}

// SetCertificateLifetime sets how long the certificates the fake issues
// from now on stay valid.
func (s *Server) SetCertificateLifetime(lifetime time.Duration) {
	s.membership.mu.Lock()
	defer s.membership.mu.Unlock()
	s.membership.certificateLifetime = lifetime
}

// RefuseRenewalsWith answers every later renewal with this error.
func (s *Server) RefuseRenewalsWith(refusal *platformv1.ErrorDetail) {
	s.membership.mu.Lock()
	defer s.membership.mu.Unlock()
	s.membership.renewalRefusal = refusal
}

// Handshakes returns every TLS handshake the fake's edge completed.
func (s *Server) Handshakes() []RecordedHandshake {
	s.membership.mu.Lock()
	defer s.membership.mu.Unlock()
	return append([]RecordedHandshake(nil), s.membership.handshakes...)
}

// Enrollments returns every EnrollInferenceNode call, in order.
func (s *Server) Enrollments() []RecordedEnrollment {
	s.membership.mu.Lock()
	defer s.membership.mu.Unlock()
	return append([]RecordedEnrollment(nil), s.membership.enrollments...)
}

// Renewals returns every certificate renewal the fake answered, in order.
func (s *Server) Renewals() []*platformv1.InferenceNodeCertificateRenewal {
	s.membership.mu.Lock()
	defer s.membership.mu.Unlock()
	return append([]*platformv1.InferenceNodeCertificateRenewal(nil), s.membership.renewals...)
}

// Leaves returns the inference nodes that left, in order.
func (s *Server) Leaves() []string {
	s.membership.mu.Lock()
	defer s.membership.mu.Unlock()
	return append([]string(nil), s.membership.leaves...)
}

// MembershipChanged is the wake token latched whenever a handshake, a join,
// a renewal, or a leave is recorded: a waiter receives it and re-checks.
func (s *Server) MembershipChanged() <-chan struct{} { return s.membership.signal }

// WaitForMembership waits until the condition holds, re-checking after every
// recorded membership fact, bounded by the context.
func (s *Server) WaitForMembership(ctx context.Context, condition func() bool) error {
	for !condition() {
		select {
		case <-s.membership.signal:
		case <-ctx.Done():
			return fmt.Errorf("the fake control plane never recorded the awaited membership fact: %w", ctx.Err())
		}
	}
	return nil
}
