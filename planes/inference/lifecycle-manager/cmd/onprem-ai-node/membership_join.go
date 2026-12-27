// The join step `onprem-ai-node install` and `onprem-ai-node connect` share: trading a join
// token for an inference node certificate on the control plane the command
// names, and making the id the certificate names this node's identity.
// docs/architecture/certificate-management.md, "Joining" and "Runtime".
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/grpctransport"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// enrollmentTimeout bounds one join: a mistyped address or a closed port
// fails in seconds, well inside the join token's 15 minutes.
const enrollmentTimeout = 30 * time.Second

// joinFlags are the join command's credentials: the join token and the
// root certificate fingerprint, given as two flags or as one file the
// bootstrap writes (so the token never appears in the process list).
type joinFlags struct {
	joinToken     *string
	caSHA256      *string
	joinTokenFile *string
}

func registerJoinFlags(flags *flag.FlagSet) joinFlags {
	return joinFlags{
		joinToken: flags.String("join-token", "", "the join token from Servers, Add Inference Node in the control plane"),
		caSHA256: flags.String("control-plane-root-certificate-sha256", "",
			"the SHA-256 fingerprint of the control plane's root certificate, from the same command: "+
				"64 hexadecimal digits, colons optional. This machine checks that the control plane presents "+
				"this certificate before it sends the join token"),
		joinTokenFile: flags.String("join-token-file", "", joinTokenFileUsage),
	}
}

// joinTokenFileUsage is the --join-token-file help text, the same on every
// command that takes it.
const joinTokenFileUsage = "a file holding the lines join_token=TOKEN and ca_sha256=HEX, instead of " +
	"--join-token and --control-plane-root-certificate-sha256. The file is deleted when it is read, " +
	"before the join, so a failed join needs a new command from the control plane " +
	"(Servers, Add Inference Node)"

// joinCredentials is a parsed join: the token and the pinned fingerprint.
type joinCredentials struct {
	joinToken             string
	pinnedRootFingerprint string
}

// errJoinUsage marks a usage error: the flags contradict each other.
var errJoinUsage = errors.New("usage")

// credentials resolves the flags: nil when the command carries no join at
// all, errJoinUsage when they contradict, an expected failure when a value
// is malformed.
func (f joinFlags) credentials() (*joinCredentials, error) {
	token, fingerprint := strings.TrimSpace(*f.joinToken), strings.TrimSpace(*f.caSHA256)
	if *f.joinTokenFile != "" {
		if token != "" || fingerprint != "" {
			return nil, errJoinUsage
		}
		values, err := readJoinTokenFile(*f.joinTokenFile)
		if err != nil {
			return nil, err
		}
		token, fingerprint = values["join_token"], values["ca_sha256"]
		if token == "" || fingerprint == "" {
			return nil, &installer.Failure{Code: "join-token-file-incomplete", Expected: true, Message: fmt.Sprintf(
				"the join token file %s must hold a join_token= line and a ca_sha256= line. "+
					"Copy a fresh install command from Servers, Add Inference Node.", *f.joinTokenFile)}
		}
	}
	if token == "" && fingerprint == "" {
		return nil, nil
	}
	if token == "" || fingerprint == "" {
		return nil, &installer.Failure{Code: "join-incomplete", Expected: true, Message: "" +
			"--join-token and --control-plane-root-certificate-sha256 go together: the fingerprint is how this machine checks it talks to " +
			"the right control plane before it sends the token. Copy the complete command from Servers, Add Inference Node."}
	}
	normalized, err := nodeidentity.NormalizeFingerprint(fingerprint)
	if err != nil {
		return nil, &installer.Failure{Code: "ca-sha256-invalid", Expected: true, Message: err.Error() + "."}
	}
	return &joinCredentials{joinToken: token, pinnedRootFingerprint: normalized}, nil
}

// dryRunSource names where a dry run's join token would come from, without
// reading a join token file (reading one deletes it): "" when the command
// carries no join, errJoinUsage when the flags contradict, an expected
// failure when the given values are malformed.
func (f joinFlags) dryRunSource() (string, error) {
	if *f.joinTokenFile == "" {
		credentials, err := f.credentials()
		if err != nil || credentials == nil {
			return "", err
		}
		return "the join token given", nil
	}
	if strings.TrimSpace(*f.joinToken) != "" || strings.TrimSpace(*f.caSHA256) != "" {
		return "", errJoinUsage
	}
	return fmt.Sprintf("the join token in %s (the run reads and deletes that file)", *f.joinTokenFile), nil
}

// readJoinTokenFile reads the join token file and deletes it: the token is
// a credential, and once it is in this process's memory no copy of it
// stays on disk (the bootstrap execs this binary, so its own cleanup never
// runs). A file that cannot be deleted is refused with the reason, before
// the token is used, so the operator never leaves one behind unknowingly.
func readJoinTokenFile(path string) (map[string]string, error) {
	content, err := os.ReadFile(path) //nolint:gosec // the operator's (or the bootstrap's) own join token file
	if err != nil {
		return nil, &installer.Failure{Code: "join-token-file-unreadable", Expected: true, Message: fmt.Sprintf(
			"could not read the join token file %s: %v", path, err)}
	}
	if err := os.Remove(path); err != nil {
		return nil, &installer.Failure{Code: "join-token-file-not-deleted", Expected: true, Message: fmt.Sprintf(
			"could not delete the join token file %s after reading it (%v), so the join token was not used. "+
				"Delete the file, then copy a fresh install command from Servers, Add Inference Node.", path, err)}
	}
	values := map[string]string{}
	for _, line := range strings.Split(string(content), "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), "=")
		if found {
			values[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	return values, nil
}

// notJoinedFailure is the refusal of an install or connect that has no join
// token on a machine without a certificate.
func notJoinedFailure(command string) *installer.Failure {
	return &installer.Failure{Code: "join-token-missing", Expected: true, Message: fmt.Sprintf(
		"this machine has not joined a control plane yet, and %s needs a join token to join one. "+
			"Open the control plane, go to Servers, Add Inference Node, and run the command it shows on this machine.",
		command)}
}

// joinRequest is one join of this machine.
type joinRequest struct {
	// controlPlaneAddress is the control-plane machine, host:port
	// (controlplaneaddress.ParseList): the join dials it, sending its host name
	// as the TLS server name, the way every later connection dials it.
	controlPlaneAddress string
	credentials         joinCredentials
	// dataDirectory and databasePath are where the node keeps its
	// membership and its identity, already rooted for the tests.
	dataDirectory string
	databasePath  string
	// asNewNode joins as a new inference node when the identity this
	// machine kept belongs to another control plane (connect --remove-data moving
	// the machine), instead of refusing; the database was wiped, so the new
	// id replaces the kept one.
	asNewNode bool
	// outboundProxy is the node's forward proxy the join dials through
	// (nil for none).
	outboundProxy *outboundproxy.Proxy
	stdout        io.Writer
}

// joinControlPlane enrolls this machine and persists the result: the key,
// the certificate, the trust bundle and the pinned fingerprint in the data
// directory, and the id the certificate names as the node's identity in its
// database.
//
// A node that holds an identity (a key and a certificate in node-identity)
// from the control plane the join token belongs to asks to come back as that
// inference node, and proves it: it sends its id, its certificate, and a
// signature by its key over the join token and the new key
// (nodeidentity.RejoinProof), so a removed node keeps its history and nobody
// else can take its id. A node without one joins as a new inference node.
func joinControlPlane(ctx context.Context, request joinRequest) (string, error) {
	if request.controlPlaneAddress == "" {
		return "", &installer.Failure{Code: "control-plane-address-missing", Expected: true, Message: "" +
			"joining a control plane needs its addresses: pass --control-plane-addresses HOST[:PORT][,HOST[:PORT]...] " +
			"as the command from Servers, Add Inference Node shows it."}
	}
	previous, err := previousIdentity(ctx, request)
	if err != nil {
		return "", err
	}
	if previous != nil {
		_, _ = fmt.Fprintf(request.stdout, "==> Joining the control plane at %s as inference node %s\n", request.controlPlaneAddress, previous.InferenceNodeID)
	} else {
		_, _ = fmt.Fprintf(request.stdout, "==> Joining the control plane at %s\n", request.controlPlaneAddress)
	}
	enrollContext, cancel := context.WithTimeout(ctx, enrollmentTimeout)
	defer cancel()
	enrollment := enrollRequest(request.controlPlaneAddress, request.credentials, request.outboundProxy)
	enrollment.Previous = previous
	result, err := nodeidentity.Enroll(enrollContext, enrollment)
	if err != nil {
		return "", asInstallFailure(err)
	}
	if err := nodeidentity.In(request.dataDirectory).StoreEnrollment(result.Enrollment); err != nil {
		return "", err
	}
	if request.asNewNode && previous == nil {
		// The wipe re-seeded the kept identity's id into the fresh database;
		// a join as a new inference node of another control plane replaces it.
		if err := forgetInferenceNodeID(ctx, request.databasePath); err != nil {
			return "", err
		}
	}
	if err := persistInferenceNodeID(ctx, request.databasePath, result.InferenceNodeID); err != nil {
		return "", err
	}
	_, _ = fmt.Fprintf(request.stdout, "==> Joined: this machine is inference node %s\n", result.InferenceNodeID)
	return result.InferenceNodeID, nil
}

// enrollRequest is a join as a new inference node through address.
func enrollRequest(address string, credentials joinCredentials, proxy *outboundproxy.Proxy) nodeidentity.EnrollRequest {
	return nodeidentity.EnrollRequest{
		ControlPlaneAddress:   address,
		JoinToken:             credentials.joinToken,
		PinnedRootFingerprint: credentials.pinnedRootFingerprint,
		Dial: func(verifyOuter func(tls.ConnectionState) error) []grpc.DialOption {
			dialer := grpctransport.EnrollmentDialer(credentials.pinnedRootFingerprint, proxy)
			dialer.VerifyOuter = verifyOuter
			return dialer.DialOptions()
		},
		Target:                    grpctransport.Target(address),
		ExplainCertificateRefusal: proxy.ExplainServerCertificateRefusal,
	}
}

// checkJoin asks the control plane whether it takes this join, and changes nothing.
func checkJoin(ctx context.Context, address string, credentials joinCredentials, proxy *outboundproxy.Proxy) error {
	ctx, cancel := context.WithTimeout(ctx, enrollmentTimeout)
	defer cancel()
	err := nodeidentity.CheckEnrollment(ctx, enrollRequest(address, credentials, proxy))
	var refusal *nodeidentity.Failure
	if errors.As(err, &refusal) {
		refusal.Message += " Nothing was changed."
	}
	return asInstallFailure(err)
}

// previousIdentity is the identity this join asks to come back as: the kept
// key and certificate when they belong to the control plane the join token
// pins, nil to join as a new inference node. Every case that would change a
// node's identity behind its database's back is refused before the join
// token is used.
func previousIdentity(ctx context.Context, request joinRequest) (*nodeidentity.Material, error) {
	persistedID, err := persistedInferenceNodeID(ctx, request.databasePath)
	if err != nil {
		return nil, err
	}
	material, err := nodeidentity.In(request.dataDirectory).Load()
	switch {
	case errors.Is(err, nodeidentity.ErrNoCertificate):
		if persistedID != "" && !request.asNewNode {
			return nil, &installer.Failure{Code: "inference-node-identity-missing", Expected: true, Message: fmt.Sprintf(
				"this machine's database in %s names inference node %s, but the machine no longer holds that node's key "+
					"and certificate, so it cannot prove it is that node; nothing was changed and the join token was not "+
					"used. To add it as a new inference node, remove what the old one left (sudo onprem-ai-node remove-data "+
					"--reset-identity --yes, or empty %s when the inference node software is not installed) and run the "+
					"command again; if the Servers page then shows that it matches inference node %s's hardware, confirm "+
					"the match there to bring back its history.",
				request.dataDirectory, persistedID, request.dataDirectory, persistedID)}
		}
		return nil, nil
	case err != nil:
		return nil, &installer.Failure{Code: "inference-node-identity-unreadable", Expected: true, Message: fmt.Sprintf(
			"could not read this inference node's identity, so it cannot come back as the same inference node, and "+
				"nothing was changed: %v. Fix the reason and run the command again, or run sudo onprem-ai-node connect "+
				"--remove-data --reset-identity to add this machine as a new inference node.", err)}
	}
	if request.asNewNode && !material.TrustsRoot(request.credentials.pinnedRootFingerprint) {
		// Moving to another control plane: the kept identity means nothing
		// there, and the new enrollment replaces it.
		return nil, nil
	}
	if persistedID != "" && persistedID != material.InferenceNodeID {
		return nil, &installer.Failure{Code: "inference-node-identity-mismatch", Expected: true, Message: fmt.Sprintf(
			"this machine's database names inference node %s, but its certificate names inference node %s, and "+
				"nothing was changed. Start the inference node service and let it connect once, so it renews its "+
				"certificate, then run the command again; or run sudo onprem-ai-node connect --remove-data --reset-identity "+
				"to add this machine as a new inference node.", persistedID, material.InferenceNodeID)}
	}
	return material, nil
}

// asInstallFailure carries a membership failure's classification into the
// installer's, so installFailureExit prints it the same way.
func asInstallFailure(err error) error {
	var membership *nodeidentity.Failure
	if errors.As(err, &membership) {
		return &installer.Failure{Code: membership.Code, Message: membership.Message, Expected: membership.Expected}
	}
	return err
}

// persistedInferenceNodeID reads the node's identity without creating
// anything: empty when there is no database or no identity yet.
func persistedInferenceNodeID(ctx context.Context, databasePath string) (string, error) {
	if err := refuseUnsafeDatabase(databasePath); err != nil {
		return "", err
	}
	if !errorReportDatabaseExists(databasePath) {
		return "", nil
	}
	store, err := state.Open(databasePath)
	if err != nil {
		return "", err
	}
	defer func() { _ = store.Close() }()
	return store.LoadInferenceNodeID(ctx)
}

// persistInferenceNodeID makes the enrolled id the node's identity: the
// database is created with it, or must already hold it.
func persistInferenceNodeID(ctx context.Context, databasePath, inferenceNodeID string) error {
	if err := os.MkdirAll(filepath.Dir(databasePath), 0o755); err != nil { //nolint:gosec // the operator-visible data directory mode
		return fmt.Errorf("could not create the data directory %s: %w", filepath.Dir(databasePath), err)
	}
	if err := refuseUnsafeDatabase(databasePath); err != nil {
		return err
	}
	store, err := state.Open(databasePath)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	if _, err := store.Initialize(ctx, inferenceNodeID, nil); err != nil {
		return fmt.Errorf("could not record inference node %s as this machine's identity: %w", inferenceNodeID, err)
	}
	return nil
}

// forgetInferenceNodeID removes the identity row from a database the wipe
// just re-created, so a join as a new inference node can record its own.
func forgetInferenceNodeID(ctx context.Context, databasePath string) error {
	if err := refuseUnsafeDatabase(databasePath); err != nil {
		return err
	}
	if !errorReportDatabaseExists(databasePath) {
		return nil
	}
	store, err := state.Open(databasePath)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	return store.ForgetInferenceNodeID(ctx)
}

// hasNodeCertificate says whether the data directory holds a certificate.
func hasNodeCertificate(dataDirectory string) (bool, error) {
	return nodeidentity.In(dataDirectory).HasCertificate()
}

// refuseIdentityOfAnotherControlPlane refuses an install whose join token pins
// a root the identity this machine kept does not trust: the identity belongs
// to another control plane (the machine joined one before, and its data
// directory was kept), so the token cannot be ignored as a re-run's would be.
// An identity that cannot be read is no refusal of this function's: the join
// path that reads it says why.
func refuseIdentityOfAnotherControlPlane(dataDirectory, pinnedRootFingerprint string) error {
	material, err := nodeidentity.In(dataDirectory).Load()
	if err != nil || material.TrustsRoot(pinnedRootFingerprint) {
		return nil //nolint:nilerr // an unreadable identity is reported by the join that reads it; here it is not this refusal
	}
	return &installer.Failure{Code: "inference-node-identity-of-another-control-plane", Expected: true, Message: fmt.Sprintf(
		"this machine already joined another control plane as inference node %s (its identity is kept in %s), and "+
			"the join token in this command is for a different control plane, so nothing was installed and the token "+
			"was not used. To move the machine to this control plane, run: sudo onprem-ai-node connect --remove-data "+
			"--reset-identity with the connect command from Servers, Add Inference Node; or remove what the old "+
			"inference node left (sudo onprem-ai-node uninstall --yes) and run this install command again.",
		material.InferenceNodeID, nodeidentity.In(dataDirectory).Path())}
}

// replaceControlPlaneAddresses makes the addresses the database's bootstrap
// endpoints: its only ones, or with keepKnown the ones dialled first, before the
// addresses the node connected through already.
func replaceControlPlaneAddresses(ctx context.Context, databasePath string, addresses []string, keepKnown bool) error {
	if err := refuseUnsafeDatabase(databasePath); err != nil {
		return err
	}
	store, err := state.Open(databasePath)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	if keepKnown {
		return store.PreferControlPlaneAddresses(ctx, addresses)
	}
	return store.ReplaceControlPlaneAddresses(ctx, addresses)
}

// joinAsServiceAccount runs the join as the service account: the identity
// files and the database it writes belong to that account from the start.
func joinAsServiceAccount(ctx context.Context, install *installer.Installer, input joinStepInput, stdout, stderr io.Writer) (string, error) {
	var result joinStepResult
	if err := runServiceAccountStep(ctx, install, stepJoin, input, &result, stdout, stderr); err != nil {
		return "", err
	}
	return result.InferenceNodeID, nil
}

// joinBeforeRunning joins the control plane from `onprem-ai-node run` when a join
// token file is given and the node holds no certificate yet; the node then
// starts as the inference node the join made it. A node that already holds a
// certificate ignores the file and leaves it in place, so a launcher may pass
// it on every start. Without a file, a node with no certificate starts anyway
// and reports in its readiness and `onprem-ai-node doctor` that it has not joined.
func joinBeforeRunning(settings config.Settings, joinTokenFile string) error {
	if joinTokenFile == "" {
		return nil
	}
	joined, err := hasNodeCertificate(settings.InferenceNodeDataDirectory)
	if err != nil {
		return err
	}
	if joined {
		return nil
	}
	if len(settings.ControlPlaneAddresses) == 0 {
		return &installer.Failure{Code: "control-plane-address-missing", Expected: true, Message: "" +
			"joining a control plane needs its address: set CONTROL_PLANE_ADDRESSES."}
	}
	empty := ""
	credentials, err := joinFlags{joinToken: &empty, caSHA256: &empty, joinTokenFile: &joinTokenFile}.credentials()
	if err != nil {
		return err
	}
	if credentials == nil {
		return &installer.Failure{Code: "join-token-file-incomplete", Expected: true, Message: fmt.Sprintf(
			"the join token file %s holds no join token.", joinTokenFile)}
	}
	if err := os.MkdirAll(settings.InferenceNodeDataDirectory, 0o700); err != nil {
		return fmt.Errorf("could not create the inference node's data directory %s: %w", settings.InferenceNodeDataDirectory, err)
	}
	_, err = joinControlPlane(context.Background(), joinRequest{
		controlPlaneAddress: settings.ControlPlaneAddresses[0],
		credentials:         *credentials,
		dataDirectory:       settings.InferenceNodeDataDirectory,
		databasePath:        settings.InferenceNodeDatabasePath,
		outboundProxy:       settings.OutboundProxy,
		stdout:              os.Stdout,
	})
	return err
}
