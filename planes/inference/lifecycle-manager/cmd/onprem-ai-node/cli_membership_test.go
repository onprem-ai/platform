package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/dcgm"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy/connectproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// membershipFixture is an installed, joined node (the uninstall fixture's
// machine) beside a fake control plane it is a member of.
type membershipFixture struct {
	*uninstallFixture
	fake      *fakecontrolplane.Server
	readiness *httptest.Server
	connected bool
	// membership is the readiness answer's refusal of this node; null for none.
	membership string
}

func newMembershipFixture(t *testing.T) *membershipFixture {
	t.Helper()
	fake := startJoinFake(t)
	fixture := &membershipFixture{uninstallFixture: newUninstallFixture(t), fake: fake, membership: "null"}
	fixture.pointAt(t, fake.Address())
	authority, err := fakecontrolplane.TestAuthority()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authority.NodeIdentity(fixture.rootedDataDirectory(), fixture.nodeID); err != nil {
		t.Fatal(err)
	}
	// The node's own readiness endpoint, as the restarted service answers.
	fixture.readiness = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"management_connected":%v,"control_plane_address":%q,"membership":%s}`, fixture.connected, fake.Address(), fixture.membership)
	}))
	t.Cleanup(fixture.readiness.Close)
	envPath := filepath.Join(fixture.root, fixture.layout.EnvFile)
	if err := os.WriteFile(envPath, []byte("# kept by the operator\nCONTROL_PLANE_ADDRESSES="+fake.Address()+
		"\nINFERENCE_NODE_DATA_DIRECTORY="+fixture.layout.DataDirectory+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.useRealLeave = true
	// A machine without SELinux unless a test says otherwise, whatever the
	// machine running the tests is.
	fixture.selinuxEnabled = func() bool { return false }
	return fixture
}

func (f *membershipFixture) seams() uninstallSeams {
	f.ownership.adoptExisting()
	return uninstallSeams{
		layout:         &f.layout,
		fsRoot:         f.root,
		runner:         f.ownershipRunner,
		serviceAccount: f.ownership,
		sleep:          func(context.Context, time.Duration) error { return nil },
		isRoot:         func() bool { return true },
		stdout:         &f.stdout,
		stderr:         &f.stderr,
		interactive:    func() bool { return false },
		docker: func() (uninstallDocker, error) {
			if f.dockerDown {
				return nil, errors.New("dial unix /var/run/docker.sock: connect: no such file or directory")
			}
			return f.docker, nil
		},
		terminate:         func(_ context.Context, pid int, _ int64) error { f.terminated = append(f.terminated, pid); return nil },
		serviceAccountUID: func(string) (uint32, error) { return uint32(os.Getuid()), nil }, //nolint:gosec // a test process uid fits
		processOwner:      f.processOwner,
		http:              nodeEndpointsAt(f.readiness),
		selinuxEnabled:    f.selinuxEnabled,
	}
}

func (f *membershipFixture) settings() config.Settings {
	return config.Settings{
		InferenceNodeDataDirectory: f.dataDir,
		InferenceNodeDatabasePath:  filepath.Join(f.dataDir, "inference-node.sqlite"),
		ControlPlaneAddresses:      []string{f.fake.Address()},
	}
}

func (f *membershipFixture) runCommand(t *testing.T, run func(config.Settings, []string, uninstallSeams) int, args ...string) int {
	t.Helper()
	f.stdout.Reset()
	f.stderr.Reset()
	return run(f.settings(), args, f.seams())
}

func (f *membershipFixture) persistedID(t *testing.T) string {
	t.Helper()
	id, err := persistedInferenceNodeID(context.Background(), filepath.Join(f.rootedDataDirectory(), "inference-node.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// assertWiped checks the wipe: software, services, account and
// configuration kept; containers, images and weights gone; in the data
// directory nothing but the kept identity, and, when it was kept, a fresh
// database naming its inference node.
func (f *membershipFixture) assertWiped(t *testing.T, identityKept bool) {
	t.Helper()
	// First, before this test opens the database itself.
	f.ownership.assertOneOwnerPerTree(t, f.ownershipRunner, "the wipe")
	for _, kept := range []string{f.layout.ServiceFile, f.layout.AdmissionControlUnitFile, f.layout.EnvFile,
		filepath.Join(f.layout.InstallRoot, "3.1.0", "onprem-ai"), f.layout.CurrentLink(), f.layout.DataDirectory} {
		if !f.exists(kept) {
			t.Fatalf("the wipe removed %s", kept)
		}
	}
	entries, err := os.ReadDir(f.rootedDataDirectory())
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{}
	if identityKept {
		// The fresh database holding the kept id, and the snapshot
		// directory its first migration made.
		for _, name := range []string{nodeidentity.DirectoryName, "inference-node.sqlite", "inference-node.sqlite-wal",
			"inference-node.sqlite-shm", "state-backups"} {
			allowed[name] = true
		}
	}
	for _, entry := range entries {
		if !allowed[entry.Name()] {
			t.Fatalf("the wipe left %s in the data directory (identity kept: %v): %v", entry.Name(), identityKept, entries)
		}
	}
	material, err := nodeidentity.In(f.rootedDataDirectory()).Load()
	if identityKept {
		if err != nil || material.InferenceNodeID != f.nodeID {
			t.Fatalf("the kept identity: %v (%v)", material, err)
		}
		if id := f.persistedID(t); id != f.nodeID {
			t.Fatalf("the fresh database names inference node %q, want the kept certificate's %s", id, f.nodeID)
		}
		f.assertDatabaseFresh(t)
		if !f.ownership.ranStep(stepRecordInferenceNodeID) {
			t.Fatal("the fresh database was not written as the service account")
		}
	} else if !errors.Is(err, nodeidentity.ErrNoCertificate) || len(entries) != 0 {
		t.Fatalf("the identity survived --reset-identity: %v (%v)", entries, err)
	}
	if f.runner.has("userdel") || f.runner.has("groupdel") {
		t.Fatal("the wipe removed the service account")
	}
	if !f.runner.has("chown -h onprem-ai:onprem-ai " + f.rootedDataDirectory()) {
		t.Fatalf("the data directory itself was not kept the service account's: %v", f.runner.calls)
	}
	if entries, _ := os.ReadDir(filepath.Join(f.root, f.layout.CacheDirectory)); len(entries) != 0 {
		t.Fatalf("the wipe left the update cache: %v", entries)
	}
	removed := strings.Join(f.docker.removed, "\n") + "\n"
	for _, want := range []string{"container replica-container-1", "container dcgm-container", "network replica-network-1",
		"image registry.example/vllm:0.9@sha256:", "image registry.example/vllm:0.9\n"} {
		if !strings.Contains(removed, want) {
			t.Fatalf("Docker removals lack %q:\n%s", want, removed)
		}
	}
}

// assertDatabaseFresh checks the database holds nothing of before the wipe:
// the fixture recorded a model image there.
func (f *membershipFixture) assertDatabaseFresh(t *testing.T) {
	t.Helper()
	store, err := state.Open(filepath.Join(f.rootedDataDirectory(), "inference-node.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	images, err := store.ListModelImages(context.Background())
	if err != nil || len(images) != 0 {
		t.Fatalf("the database after the wipe still lists model images %v (%v)", images, err)
	}
}

// TestResetKeepsTheIdentityByDefault: everything else goes; the identity
// stays and its id is recorded in the fresh database, the summary says how
// the machine comes back, and a later connect proves it is the same node.
func TestResetKeepsTheIdentityByDefault(t *testing.T) {
	fixture := newMembershipFixture(t)
	if code := fixture.runCommand(t, runRemoveDataCommandWith, "--yes"); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	fixture.assertWiped(t, true)
	if !fixture.runner.has("systemctl disable --now onprem-ai-inference-node.service") || fixture.runner.has("systemctl enable") {
		t.Fatalf("reset must stop the service and leave it stopped: %v", fixture.runner.calls)
	}
	out := fixture.stdout.String()
	for _, want := range []string{
		"the node's identity (its key and certificate), so it can come back as the same inference node",
		"if it was not removed in the control plane, start the service (sudo " + fixture.layout.StartCommand + ")",
		"the control plane sends its configuration again",
		"if it was removed there", "Add back...", "onprem-ai-node connect",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("the summary lacks %q:\n%s", want, out)
		}
	}
	if len(fixture.fake.Leaves()) != 0 {
		t.Fatal("reset told the control plane; only disconnect and uninstall do")
	}

	// Removed meanwhile, the node comes back as itself with a proof.
	fixture.fake.RemoveInferenceNode(fixture.nodeID)
	fixture.fake.AddJoinToken("___probe___token")
	fixture.connected = true
	if code := fixture.runCommand(t, runConnectCommandWith, "--join-token", "___probe___token",
		"--control-plane-root-certificate-sha256", fixture.fake.Authority().Fingerprint()); code != 0 {
		t.Fatalf("connect after reset: exit %d\n%s", code, fixture.stderr.String())
	}
	enrollments := fixture.fake.Enrollments()
	if len(enrollments) != 1 || enrollments[0].PreviousInferenceNodeID != fixture.nodeID || enrollments[0].Refusal != "" ||
		len(enrollments[0].PreviousProof) == 0 || enrollments[0].PreviousCertificatePEM == "" {
		t.Fatalf("enrollments = %+v, want one as the same node with its proof", enrollments)
	}
	if fixture.persistedID(t) != fixture.nodeID {
		t.Fatal("connect after reset changed the node's identity")
	}
}

// TestResetLabelsTheDirectoriesContainersReadAgain: on a machine whose
// container runtime enforces SELinux on containers, the removal makes the
// directories the node's containers read again with the label containers may
// read, as the install makes them. Without it the restarted node makes them
// under the emptied data directory with its var_lib_t, and the GPU health
// monitoring exporter may not read its counters file (L6).
func TestResetLabelsTheDirectoriesContainersReadAgain(t *testing.T) {
	fixture := newMembershipFixture(t)
	fixture.selinuxEnabled = func() bool { return true }
	fixture.runner.dockerSecurityOptions = `["name=selinux"]`
	if code := fixture.runCommand(t, runRemoveDataCommandWith, "--yes"); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	for _, directory := range installer.ContainerReadDirectories(fixture.dataDir) {
		if info, err := os.Stat(filepath.Join(fixture.root, directory)); err != nil || !info.IsDir() {
			t.Fatalf("the removal did not make %s again: %v", directory, err)
		}
	}
	counters := filepath.Join(fixture.root, dcgm.CountersDirectory(fixture.dataDir))
	if !fixture.runner.has("restorecon -R " + counters) {
		t.Fatalf("the removal did not relabel the GPU health monitoring exporter's directory %s: %v", counters, fixture.runner.calls)
	}
}

// TestResetOnAMachineWithoutSELinuxLabelsNothing: elsewhere the removal
// records no rule and relabels nothing.
func TestResetOnAMachineWithoutSELinuxLabelsNothing(t *testing.T) {
	fixture := newMembershipFixture(t)
	if code := fixture.runCommand(t, runRemoveDataCommandWith, "--yes"); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	if fixture.runner.has("restorecon") || fixture.runner.has("semanage") {
		t.Fatalf("the removal labelled on a machine without SELinux: %v", fixture.runner.calls)
	}
}

// TestResetWithResetIdentityLeavesAFreshlyInstalledNode: the identity goes
// too, and the next connect joins as a new node without a proof.
func TestResetWithResetIdentityLeavesAFreshlyInstalledNode(t *testing.T) {
	fixture := newMembershipFixture(t)
	if code := fixture.runCommand(t, runRemoveDataCommandWith, "--reset-identity", "--yes"); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	fixture.assertWiped(t, false)
	out := fixture.stdout.String()
	for _, want := range []string{"has not joined a control plane", "Servers, Add Inference Node", "onprem-ai-node connect",
		"still lists inference node " + fixture.nodeID} {
		if !strings.Contains(out, want) {
			t.Fatalf("the summary lacks %q:\n%s", want, out)
		}
	}

	fixture.fake.AddJoinToken("___probe___token")
	fixture.connected = true
	if code := fixture.runCommand(t, runConnectCommandWith, "--join-token", "___probe___token",
		"--control-plane-root-certificate-sha256", fixture.fake.Authority().Fingerprint()); code != 0 {
		t.Fatalf("connect after reset: exit %d\n%s", code, fixture.stderr.String())
	}
	enrollments := fixture.fake.Enrollments()
	if len(enrollments) != 1 || enrollments[0].PreviousInferenceNodeID != "" || len(enrollments[0].PreviousProof) != 0 ||
		enrollments[0].PreviousCertificatePEM != "" {
		t.Fatalf("enrollments = %+v, want one as a new node without a proof", enrollments)
	}
	if id := fixture.persistedID(t); id == "" || id == fixture.nodeID {
		t.Fatalf("the identity after --reset-identity and a join = %q, want a new one", id)
	}
}

// TestResetRefusesASymlinkedIdentity: a node-identity that is a link is not
// kept (root would hand over what it points to), and nothing changes;
// --reset-identity removes the link itself, never its target.
func TestResetRefusesASymlinkedIdentity(t *testing.T) {
	fixture := newMembershipFixture(t)
	identity := filepath.Join(fixture.rootedDataDirectory(), nodeidentity.DirectoryName)
	elsewhere := filepath.Join(fixture.root, "elsewhere-identity")
	if err := os.Rename(identity, elsewhere); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, identity); err != nil {
		t.Fatal(err)
	}
	if code := fixture.runCommand(t, runRemoveDataCommandWith, "--yes"); code != 1 {
		t.Fatalf("exit %d, want 1\nstdout:\n%s", code, fixture.stdout.String())
	}
	if !strings.Contains(fixture.stderr.String(), "a symbolic link") || !strings.Contains(fixture.stderr.String(), "--reset-identity") {
		t.Fatalf("stderr:\n%s", fixture.stderr.String())
	}
	if fixture.runner.has("systemctl disable") || len(fixture.docker.removed) != 0 ||
		!fixture.exists(filepath.Join(fixture.layout.DataDirectory, "inference-node.sqlite")) {
		t.Fatal("a refused reset changed something")
	}
	if code := fixture.runCommand(t, runRemoveDataCommandWith, "--reset-identity", "--yes"); code != 0 {
		t.Fatalf("--reset-identity: exit %d\n%s", code, fixture.stderr.String())
	}
	if _, err := os.Lstat(identity); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the link survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "inference-node.pem")); err != nil {
		t.Fatalf("the link's target was removed: %v", err)
	}
	for _, call := range fixture.runner.calls {
		if strings.Contains(call, "elsewhere-identity") {
			t.Fatalf("root acted on the link's target: %s", call)
		}
	}
}

func TestResetDryRunChangesNothing(t *testing.T) {
	fixture := newMembershipFixture(t)
	if code := fixture.runCommand(t, runRemoveDataCommandWith, "--dry-run"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if !strings.Contains(fixture.stdout.String(), "the node's identity (its key and certificate), so it can come back as the same inference node (inference node "+fixture.nodeID) {
		t.Fatalf("the plan does not list the kept identity:\n%s", fixture.stdout.String())
	}
	if code := fixture.runCommand(t, runRemoveDataCommandWith, "--dry-run", "--reset-identity"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if !strings.Contains(fixture.stdout.String(), "the node's identity (its key and certificate) (--reset-identity)") ||
		strings.Contains(fixture.stdout.String(), "so it can come back as the same inference node") {
		t.Fatalf("the --reset-identity plan:\n%s", fixture.stdout.String())
	}
	if !strings.Contains(fixture.stdout.String(), "Dry run: nothing was changed") ||
		!fixture.exists(filepath.Join(fixture.layout.DataDirectory, "inference-node.sqlite")) ||
		len(fixture.docker.removed) != 0 || fixture.runner.has("systemctl disable") {
		t.Fatalf("a dry run changed something:\n%s", fixture.stdout.String())
	}
}

func TestResetRefusesWithoutAConfirmationItCannotAsk(t *testing.T) {
	fixture := newMembershipFixture(t)
	if code := fixture.runCommand(t, runRemoveDataCommandWith); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(fixture.stderr.String(), "pass --yes to remove the data") || fixture.runner.has("systemctl disable") {
		t.Fatalf("stderr:\n%s", fixture.stderr.String())
	}
}

// TestResetRunsAgainToCompletion: a reset that stopped part way (Docker
// down while the node recorded containers) removes nothing, and the re-run
// once Docker answers completes it.
func TestResetRunsAgainToCompletion(t *testing.T) {
	fixture := newMembershipFixture(t)
	fixture.dockerDown = true
	if code := fixture.runCommand(t, runRemoveDataCommandWith, "--yes"); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(fixture.stderr.String(), "Start Docker and run the remove-data again") ||
		!fixture.exists(filepath.Join(fixture.layout.DataDirectory, "inference-node.sqlite")) {
		t.Fatalf("the failed reset removed data or lacks its next step:\n%s", fixture.stderr.String())
	}
	fixture.dockerDown = false
	if code := fixture.runCommand(t, runRemoveDataCommandWith, "--yes"); code != 0 {
		t.Fatalf("re-run exit %d\n%s", code, fixture.stderr.String())
	}
	fixture.assertWiped(t, true)
	if code := fixture.runCommand(t, runRemoveDataCommandWith, "--yes"); code != 0 {
		t.Fatalf("a reset of an already reset node must succeed: exit %d\n%s", code, fixture.stderr.String())
	}
}

func TestResetInAMovedWeightsDirectoryKeepsForeignFiles(t *testing.T) {
	fixture := newMembershipFixture(t)
	moved := "/data/models"
	store, err := state.Open(filepath.Join(fixture.rootedDataDirectory(), "inference-node.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetCachedFileSetDirectory(context.Background(), moved, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertModelWeightDirectory(context.Background(), "onprem-ai", "llama", "CONTENT_KIND_MODEL_WEIGHTS", nil, 1, nil); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
	for _, path := range []string{moved + "/onprem-ai/llama/weights.bin", moved + "/someone-elses-file.txt"} {
		full := filepath.Join(fixture.root, path)
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		_ = os.WriteFile(full, []byte("x"), 0o644)
	}
	if code := fixture.runCommand(t, runRemoveDataCommandWith, "--yes"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if fixture.exists(moved+"/onprem-ai/llama") || !fixture.exists(moved+"/someone-elses-file.txt") {
		t.Fatal("the reset removed the wrong files in the moved weights directory")
	}
}

func TestDisconnectTellsTheControlPlaneThenStops(t *testing.T) {
	fixture := newMembershipFixture(t)
	if code := fixture.runCommand(t, runDisconnectCommandWith, "--yes"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if leaves := fixture.fake.Leaves(); len(leaves) != 1 || leaves[0] != fixture.nodeID {
		t.Fatalf("leaves = %v", leaves)
	}
	if !fixture.runner.has("systemctl disable --now onprem-ai-inference-node.service") {
		t.Fatal("disconnect did not stop the service")
	}
	if !fixture.exists(filepath.Join(fixture.layout.DataDirectory, "inference-node.sqlite")) || len(fixture.docker.removed) != 0 {
		t.Fatal("disconnect without --remove-data removed data")
	}
	if !strings.Contains(fixture.stdout.String(), "removed inference node "+fixture.nodeID) {
		t.Fatalf("summary:\n%s", fixture.stdout.String())
	}
}

func TestDisconnectWithWipeAlsoWipes(t *testing.T) {
	fixture := newMembershipFixture(t)
	if code := fixture.runCommand(t, runDisconnectCommandWith, "--remove-data", "--yes"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if len(fixture.fake.Leaves()) != 1 {
		t.Fatal("disconnect --remove-data did not tell the control plane")
	}
	fixture.assertWiped(t, true)
	if !strings.Contains(fixture.stdout.String(), "so it can come back as the same inference node") ||
		!strings.Contains(fixture.stdout.String(), "Add back...") {
		t.Fatalf("summary:\n%s", fixture.stdout.String())
	}
}

func TestDisconnectWithWipeAndResetIdentityRemovesTheIdentity(t *testing.T) {
	fixture := newMembershipFixture(t)
	if code := fixture.runCommand(t, runDisconnectCommandWith, "--remove-data", "--reset-identity", "--yes"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	// The leave ran before the wipe, with the certificate that proves it.
	if leaves := fixture.fake.Leaves(); len(leaves) != 1 || leaves[0] != fixture.nodeID {
		t.Fatalf("leaves = %v", leaves)
	}
	fixture.assertWiped(t, false)
	if code := fixture.runCommand(t, runDisconnectCommandWith, "--reset-identity", "--yes"); code != 2 {
		t.Fatalf("--reset-identity without --remove-data: exit %d, want 2", code)
	}
}

func TestDisconnectFromAnUnreachableControlPlaneNamesTheManualStep(t *testing.T) {
	fixture := newMembershipFixture(t)
	fixture.fake.Stop()
	if code := fixture.runCommand(t, runDisconnectCommandWith, "--yes"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if !strings.Contains(fixture.stdout.String(), "Servers, the node's menu, Remove") ||
		!strings.Contains(fixture.stdout.String(), fixture.fake.Address()) {
		t.Fatalf("summary:\n%s", fixture.stdout.String())
	}
}

// TestConnectBringsARemovedNodeBackUnderItsId: the removed node joins again
// with its existing id as previous_inference_node_id, its certificate and a
// signature by its key, writes the address, and starts the service.
func TestConnectBringsARemovedNodeBackUnderItsId(t *testing.T) {
	fixture := newMembershipFixture(t)
	fixture.fake.RemoveInferenceNode(fixture.nodeID)
	fixture.fake.AddJoinToken("___probe___token")
	fixture.connected = true
	if code := fixture.runCommand(t, runConnectCommandWith, "--join-token", "___probe___token",
		"--control-plane-root-certificate-sha256", fixture.fake.Authority().Fingerprint()); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	if enrollments := fixture.fake.Enrollments(); len(enrollments) != 1 || enrollments[0].PreviousInferenceNodeID != fixture.nodeID ||
		len(enrollments[0].PreviousProof) == 0 || enrollments[0].PreviousCertificatePEM == "" || enrollments[0].Refusal != "" {
		t.Fatalf("enrollments = %+v, want the existing id with its proof", enrollments)
	}
	if fixture.persistedID(t) != fixture.nodeID {
		t.Fatal("connect changed the node's identity")
	}
	material, err := nodeidentity.In(fixture.rootedDataDirectory()).Load()
	if err != nil || material.InferenceNodeID != fixture.nodeID {
		t.Fatalf("the new certificate: %v (%v)", material, err)
	}
	for _, step := range []string{"systemctl stop onprem-ai-inference-node.service", "systemctl enable --now onprem-ai-inference-node.service"} {
		if !fixture.runner.has(step) {
			t.Fatalf("connect skipped %q: %v", step, fixture.runner.calls)
		}
	}
	if fixture.runner.has("systemctl disable") {
		t.Fatalf("a restart of the machine during the join would leave the node off: %v", fixture.runner.calls)
	}
	if !strings.Contains(fixture.stdout.String(), "Connected: inference node "+fixture.nodeID) {
		t.Fatalf("summary:\n%s", fixture.stdout.String())
	}
}

// movedControlPlane is the fixture's control plane under another address: a fake
// with the same root certificate. The old one no longer answers.
func (f *membershipFixture) movedControlPlane(t *testing.T) *fakecontrolplane.Server {
	t.Helper()
	moved := startJoinFake(t)
	if moved.Authority().Fingerprint() != f.fake.Authority().Fingerprint() {
		t.Fatal("the fakes do not share their root certificate")
	}
	f.fake.Stop()
	f.connected = true
	return moved
}

func (f *membershipFixture) assertOnlyTheAddressChanged(t *testing.T, address string) {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(f.root, f.layout.EnvFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "CONTROL_PLANE_ADDRESSES="+address+"\n") {
		t.Fatalf("configuration:\n%s", content)
	}
	if f.persistedID(t) != f.nodeID {
		t.Fatal("the node's identity changed")
	}
	if !f.runner.has("systemctl enable --now onprem-ai-inference-node.service") {
		t.Fatalf("the node was not started again: %v", f.runner.calls)
	}
}

// TestConnectWithoutATokenChangesTheAddress: the control plane's machine got
// another address, and its nodes know only the old one.
func TestConnectWithoutATokenChangesTheAddress(t *testing.T) {
	fixture := newMembershipFixture(t)
	moved := fixture.movedControlPlane(t)
	if code := fixture.runCommand(t, runConnectCommandWith, "--control-plane-addresses", moved.Address()); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	fixture.assertOnlyTheAddressChanged(t, moved.Address())
	if enrollments := moved.Enrollments(); len(enrollments) != 0 {
		t.Fatalf("the node joined again: %+v", enrollments)
	}
}

// TestConnectWithATokenKeepsANodeThatIsStillAMember: the command of Add
// Inference Node, run on a node the control plane still lists.
func TestConnectWithATokenKeepsANodeThatIsStillAMember(t *testing.T) {
	fixture := newMembershipFixture(t)
	moved := fixture.movedControlPlane(t)
	moved.AddJoinToken("___probe___token")
	if code := fixture.runCommand(t, runConnectCommandWith, "--join-token", "___probe___token",
		"--control-plane-root-certificate-sha256", moved.Authority().Fingerprint(),
		"--control-plane-addresses", moved.Address()); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	fixture.assertOnlyTheAddressChanged(t, moved.Address())
	if !strings.Contains(fixture.stdout.String(), "the join token was not used") {
		t.Fatalf("stdout:\n%s", fixture.stdout.String())
	}
}

// TestConnectWithATokenNamesTheExpiredCertificateOfAMember: the control plane still
// lists the node, but takes no connection from it: no success.
func TestConnectWithATokenNamesTheExpiredCertificateOfAMember(t *testing.T) {
	fixture := newMembershipFixture(t)
	moved := fixture.movedControlPlane(t)
	moved.AddJoinToken("___probe___token")
	if _, err := moved.Authority().NodeIdentityValid(fixture.rootedDataDirectory(), fixture.nodeID,
		time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if code := fixture.runCommand(t, runConnectCommandWith, "--join-token", "___probe___token",
		"--control-plane-root-certificate-sha256", moved.Authority().Fingerprint(),
		"--control-plane-addresses", moved.Address()); code != 1 ||
		!strings.Contains(fixture.stderr.String(), "certificate expired at") || !strings.Contains(fixture.stderr.String(), "remove it there first") {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
}

// TestConnectToAnAddressThatDoesNotAnswerChangesNothing: without a join token
// the node is not even stopped.
func TestConnectToAnAddressThatDoesNotAnswerChangesNothing(t *testing.T) {
	fixture := newMembershipFixture(t)
	if code := fixture.runCommand(t, runConnectCommandWith, "--control-plane-addresses", "127.0.0.1:1"); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(fixture.stderr.String(), "Nothing was changed") || len(fixture.runner.calls) != 0 {
		t.Fatalf("stderr:\n%s\ncalls: %v", fixture.stderr.String(), fixture.runner.calls)
	}
}

// TestConnectWithoutATokenNeedsThisNodesOwnControlPlane: a server with a
// certificate the node trusts is not enough. A company's web server has one, and
// so has a port of the control plane that takes no inference nodes.
func TestConnectWithoutATokenNeedsThisNodesOwnControlPlane(t *testing.T) {
	fixture := newMembershipFixture(t)
	certificate, err := fixture.fake.Authority().ServerCertificate("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS13}
	server.StartTLS()
	t.Cleanup(server.Close)
	address := server.Listener.Addr().String()
	for _, arguments := range [][]string{
		{"--control-plane-addresses", address, "--dry-run"}, {"--control-plane-addresses", address},
	} {
		if code := fixture.runCommand(t, runConnectCommandWith, arguments...); code != 1 {
			t.Fatalf("%v: exit %d, want 1\n%s", arguments, code, fixture.stdout.String())
		}
		if !strings.Contains(fixture.stderr.String(), "Nothing was changed") || !strings.Contains(fixture.stderr.String(), address) ||
			len(fixture.runner.calls) != 0 {
			t.Fatalf("stderr:\n%s\ncalls: %v", fixture.stderr.String(), fixture.runner.calls)
		}
	}
}

// TestConnectWithoutATokenKeepsTheWayBack: the new address comes first, the
// ones the node connected through before stay behind it, and the service is
// never disabled, so a lost terminal or a reboot in between leaves a node that
// runs.
func TestConnectWithoutATokenKeepsTheWayBack(t *testing.T) {
	fixture := newMembershipFixture(t)
	database := filepath.Join(fixture.rootedDataDirectory(), "inference-node.sqlite")
	before := fixture.fake.Address()
	store, err := state.Open(database)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Initialize(context.Background(), fixture.nodeID, []string{before}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSuccessfulConnection(context.Background(), before); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	moved := fixture.movedControlPlane(t)
	if code := fixture.runCommand(t, runConnectCommandWith, "--control-plane-addresses", moved.Address()+",127.0.0.1:1"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if !strings.Contains(fixture.stderr.String(), "Warning: Could not check 127.0.0.1:1") {
		t.Errorf("the address that did not answer is not named:\n%s", fixture.stderr.String())
	}
	for _, call := range fixture.runner.calls {
		if strings.Contains(call, " disable ") || strings.Contains(call, " stop ") {
			t.Errorf("the service was stopped: %s", call)
		}
	}
	if store, err = state.Open(database); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	candidates, err := store.ControlPlaneConnectionCandidates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	announced := map[string]bool{}
	for _, endpoint := range candidates.Announced {
		announced[endpoint.ControlPlaneAddress] = true
	}
	if !announced[moved.Address()] || announced[before] || len(candidates.Recovery) != 1 || candidates.Recovery[0].ControlPlaneAddress != before {
		t.Fatalf("endpoints = %+v, want the new address first and %s to go back to", candidates, before)
	}
}

// TestConnectStartsTheNodeAgainWhenTheAddressIsNotWritten: with a join token
// the service is stopped for the join, so every failure after it starts it again.
func TestConnectStartsTheNodeAgainWhenTheAddressIsNotWritten(t *testing.T) {
	fixture := newMembershipFixture(t)
	moved := fixture.movedControlPlane(t)
	moved.AddJoinToken("___probe___token")
	// The new file is written beside the old one, and a folder is in its place.
	if err := os.Mkdir(filepath.Join(fixture.root, fixture.layout.EnvFile+".incoming"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code := fixture.runCommand(t, runConnectCommandWith, "--join-token", "___probe___token",
		"--control-plane-root-certificate-sha256", moved.Authority().Fingerprint(), "--control-plane-addresses", moved.Address()); code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, fixture.stdout.String())
	}
	if !fixture.runner.has("systemctl enable --now onprem-ai-inference-node.service") {
		t.Fatalf("the node stays stopped: %v", fixture.runner.calls)
	}
}

// TestConnectWithWipeNeedsAnAddressThatAnswers: nothing is removed for a control
// plane that this machine cannot reach.
func TestConnectWithWipeNeedsAnAddressThatAnswers(t *testing.T) {
	fixture := newMembershipFixture(t)
	if code := fixture.runCommand(t, runConnectCommandWith, "--remove-data", "--yes", "--join-token", "___probe___token",
		"--control-plane-root-certificate-sha256", fixture.fake.Authority().Fingerprint(), "--control-plane-addresses", "127.0.0.1:1"); code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, fixture.stdout.String())
	}
	if !strings.Contains(fixture.stderr.String(), "Nothing was changed") || !strings.Contains(fixture.stderr.String(), "127.0.0.1:1") ||
		len(fixture.runner.calls) != 0 || len(fixture.fake.Leaves()) != 0 {
		t.Fatalf("stderr:\n%s\ncalls: %v", fixture.stderr.String(), fixture.runner.calls)
	}
	if fixture.persistedID(t) != fixture.nodeID {
		t.Fatal("the node's data was removed")
	}
}

// TestConnectWithWipeRemovesNothingForAJoinThatWouldFail: the connection opens,
// and what is behind it, or the token, does not take the join.
func TestConnectWithWipeRemovesNothingForAJoinThatWouldFail(t *testing.T) {
	for name, scenario := range map[string]struct {
		prepare func(*fakecontrolplane.Server)
		want    string
	}{
		"the control plane's services do not run": {func(fake *fakecontrolplane.Server) {
			fake.AddJoinToken("___probe___token")
			fake.StopEnrollment()
		}, "Could not reach the control plane at"},
		"the token is not known": {func(*fakecontrolplane.Server) {}, "does not know this join token"},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newMembershipFixture(t)
			scenario.prepare(fixture.fake)
			if code := fixture.runCommand(t, runConnectCommandWith, "--remove-data", "--yes", "--join-token", "___probe___token",
				"--control-plane-root-certificate-sha256", fixture.fake.Authority().Fingerprint()); code != 1 {
				t.Fatalf("exit %d, want 1\n%s", code, fixture.stdout.String())
			}
			if stderr := fixture.stderr.String(); !strings.Contains(stderr, scenario.want) || !strings.Contains(stderr, "Nothing was changed.") ||
				strings.Contains(stderr, "___probe___token") || len(fixture.runner.calls) != 0 || len(fixture.fake.Leaves()) != 0 {
				t.Fatalf("stderr:\n%s\ncalls: %v", stderr, fixture.runner.calls)
			}
			if fixture.persistedID(t) != fixture.nodeID {
				t.Fatal("the node's data was removed")
			}
		})
	}
}

// TestConnectWithWipeOfANodeThatIsStillListedConnectsAsThatNode: its old address
// is gone, so the control plane was not told that it leaves.
func TestConnectWithWipeOfANodeThatIsStillListedConnectsAsThatNode(t *testing.T) {
	fixture := newMembershipFixture(t)
	moved := fixture.movedControlPlane(t)
	moved.AddJoinToken("___probe___token")
	if code := fixture.runCommand(t, runConnectCommandWith, "--remove-data", "--yes", "--join-token", "___probe___token",
		"--control-plane-root-certificate-sha256", moved.Authority().Fingerprint(), "--control-plane-addresses", moved.Address()); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	fixture.assertOnlyTheAddressChanged(t, moved.Address())
	fixture.assertDatabaseFresh(t)
	if !strings.Contains(fixture.stdout.String(), "it connects as that node, and the join token was not used") {
		t.Fatalf("stdout:\n%s", fixture.stdout.String())
	}
}

// TestConnectSaysThatTheControlPlaneRefusesTheNode: an address that takes the
// connection of a node it removed is no success.
func TestConnectSaysThatTheControlPlaneRefusesTheNode(t *testing.T) {
	fixture := newMembershipFixture(t)
	fixture.membership = `{"code":"inference-node-removed","message":"___probe___ removed"}`
	if code := fixture.runCommand(t, runConnectCommandWith, "--control-plane-addresses", fixture.fake.Address()); code != 1 ||
		!strings.Contains(fixture.stderr.String(), "___probe___ removed") || strings.Contains(fixture.stdout.String(), "Joined") {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
}

// TestConnectWithoutATokenRefusesAnExpiredCertificate: no address can help it.
func TestConnectWithoutATokenRefusesAnExpiredCertificate(t *testing.T) {
	fixture := newMembershipFixture(t)
	if _, err := fixture.fake.Authority().NodeIdentityValid(fixture.rootedDataDirectory(), fixture.nodeID,
		time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if code := fixture.runCommand(t, runConnectCommandWith, "--control-plane-addresses", fixture.fake.Address()); code != 1 ||
		!strings.Contains(fixture.stderr.String(), "certificate expired at") || !strings.Contains(fixture.stderr.String(), "Nothing was changed.") ||
		len(fixture.runner.calls) != 0 {
		t.Fatalf("exit %d\nstderr:\n%s\ncalls: %v", code, fixture.stderr.String(), fixture.runner.calls)
	}
}

// TestConnectMovesTheNodeToAnotherControlPlane: the address goes into the
// configuration file and the database; the operator's other lines stay.
// A node that does not connect within the wait still exits 0.
func TestConnectMovesTheNodeToAnotherControlPlane(t *testing.T) {
	fixture := newMembershipFixture(t)
	other := startJoinFake(t)
	other.AddJoinTokenFor("___probe___token", fixture.nodeID)
	// The other control plane holds this node as removed (it was there
	// before), so the existing id is accepted.
	other.RemoveInferenceNode(fixture.nodeID)
	if code := fixture.runCommand(t, runConnectCommandWith, "--join-token", "___probe___token",
		"--control-plane-root-certificate-sha256", other.Authority().Fingerprint(), "--control-plane-addresses", other.Address()); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	content, err := os.ReadFile(filepath.Join(fixture.root, fixture.layout.EnvFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "CONTROL_PLANE_ADDRESSES="+other.Address()+"\n") ||
		!strings.Contains(string(content), "# kept by the operator") {
		t.Fatalf("configuration:\n%s", content)
	}
	store, err := state.Open(filepath.Join(fixture.rootedDataDirectory(), "inference-node.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	candidates, err := store.ControlPlaneConnectionCandidates(context.Background())
	if err != nil || len(candidates.Announced) != 1 || candidates.Announced[0].ControlPlaneAddress != other.Address() || len(candidates.Recovery) != 0 {
		t.Fatalf("endpoints = %+v (%v), want only the new control plane", candidates, err)
	}
	if !strings.Contains(fixture.stdout.String(), "still connecting") {
		t.Fatalf("summary:\n%s", fixture.stdout.String())
	}
}

// TestConnectJoinsThroughTheConfiguredForwardProxy: a node whose
// configuration names a forward proxy reaches the control plane only through
// it, so connect's join, not only its check of the addresses, goes through
// the proxy. The address is spelled "localhost." so it is not the loopback
// address the proxy rules always exempt.
func TestConnectJoinsThroughTheConfiguredForwardProxy(t *testing.T) {
	fixture := newMembershipFixture(t)
	fixture.fake.RemoveInferenceNode(fixture.nodeID)
	fixture.fake.AddJoinToken("___probe___token")
	tunnel, err := connectproxy.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tunnel.Stop)
	proxy, err := outboundproxy.New(outboundproxy.ConfigurationFile, tunnel.URL("", ""), "")
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(fixture.fake.Address())
	if err != nil {
		t.Fatal(err)
	}
	address := net.JoinHostPort("localhost.", port)
	settings := fixture.settings()
	settings.OutboundProxy = proxy
	settings.ControlPlaneAddresses = []string{address}
	fixture.stdout.Reset()
	fixture.stderr.Reset()
	if code := runConnectCommandWith(settings, []string{"--join-token", "___probe___token",
		"--control-plane-root-certificate-sha256", fixture.fake.Authority().Fingerprint()}, fixture.seams()); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	if enrollments := fixture.fake.Enrollments(); len(enrollments) != 1 || enrollments[0].Refusal != "" {
		t.Fatalf("enrollments = %+v, want one join", enrollments)
	}
	// One tunnel for the check of the address before the join, one for the
	// join itself.
	if tunnels := tunnel.Tunnels(); len(tunnels) != 2 {
		t.Fatalf("tunnels through the proxy = %v, want the check and the join", tunnels)
	}
}

// TestConnectWithWipeJoinsAnotherControlPlaneAsANewNode: the old control
// plane is told first, everything is removed, and the join to a control
// plane with another root carries no previous id: the new enrollment
// replaces the kept identity.
func TestConnectWithWipeJoinsAnotherControlPlaneAsANewNode(t *testing.T) {
	fixture := newMembershipFixture(t)
	otherRoot, err := testpki.NewAuthority("onprem.ai control plane root ___probe___ another")
	if err != nil {
		t.Fatal(err)
	}
	other := startJoinFake(t, fakecontrolplane.WithAuthority(otherRoot))
	other.AddJoinToken("___probe___token")
	fixture.connected = true
	if code := fixture.runCommand(t, runConnectCommandWith, "--remove-data", "--yes", "--join-token", "___probe___token",
		"--control-plane-root-certificate-sha256", other.Authority().Fingerprint(), "--control-plane-addresses", other.Address()); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	if leaves := fixture.fake.Leaves(); len(leaves) != 1 || leaves[0] != fixture.nodeID {
		t.Fatalf("the old control plane was not told: %v", leaves)
	}
	if enrollments := other.Enrollments(); len(enrollments) != 1 || enrollments[0].PreviousInferenceNodeID != "" ||
		len(enrollments[0].PreviousProof) != 0 {
		t.Fatalf("enrollments = %+v, want one as a new node", enrollments)
	}
	newID := fixture.persistedID(t)
	if newID == "" || newID == fixture.nodeID {
		t.Fatalf("the node's identity after the wipe = %q, want a new one", newID)
	}
	material, err := nodeidentity.In(fixture.rootedDataDirectory()).Load()
	if err != nil || material.InferenceNodeID != newID {
		t.Fatalf("the stored certificate after the move: %v (%v)", material, err)
	}
	if fixture.exists(filepath.Join(fixture.layout.DataDirectory, modelweights.DirectoryName)) {
		t.Fatal("the wipe left the model weights")
	}
	if len(fixture.docker.removed) == 0 {
		t.Fatal("the wipe left the containers")
	}
}

// TestConnectWithWipeComesBackToTheSameControlPlaneAsTheSameNode: the
// identity is kept, the leave removed the node, and the join proves it is
// that node.
func TestConnectWithWipeComesBackToTheSameControlPlaneAsTheSameNode(t *testing.T) {
	fixture := newMembershipFixture(t)
	fixture.fake.AddJoinToken("___probe___token")
	fixture.connected = true
	if code := fixture.runCommand(t, runConnectCommandWith, "--remove-data", "--yes", "--join-token", "___probe___token",
		"--control-plane-root-certificate-sha256", fixture.fake.Authority().Fingerprint()); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	enrollments := fixture.fake.Enrollments()
	if len(enrollments) != 1 || enrollments[0].PreviousInferenceNodeID != fixture.nodeID || enrollments[0].Refusal != "" ||
		len(enrollments[0].PreviousProof) == 0 {
		t.Fatalf("enrollments = %+v, want one as the same node with its proof", enrollments)
	}
	if fixture.persistedID(t) != fixture.nodeID {
		t.Fatal("connect --remove-data changed the node's identity")
	}
	fixture.assertDatabaseFresh(t)
}

// TestConnectWithWipeAndResetIdentityJoinsAsANewNode: the identity goes, and
// even the same control plane gets a join as a new node, without a proof.
func TestConnectWithWipeAndResetIdentityJoinsAsANewNode(t *testing.T) {
	fixture := newMembershipFixture(t)
	fixture.fake.AddJoinToken("___probe___token")
	fixture.connected = true
	if code := fixture.runCommand(t, runConnectCommandWith, "--remove-data", "--reset-identity", "--yes", "--join-token", "___probe___token",
		"--control-plane-root-certificate-sha256", fixture.fake.Authority().Fingerprint()); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	enrollments := fixture.fake.Enrollments()
	if len(enrollments) != 1 || enrollments[0].PreviousInferenceNodeID != "" || len(enrollments[0].PreviousProof) != 0 {
		t.Fatalf("enrollments = %+v, want one as a new node", enrollments)
	}
	if id := fixture.persistedID(t); id == "" || id == fixture.nodeID {
		t.Fatalf("the identity = %q, want a new one", id)
	}
}

// TestConnectWithARefusedTokenStartsTheNodeAgain: a refused join changes
// nothing, and the node runs as before.
func TestConnectWithARefusedTokenStartsTheNodeAgain(t *testing.T) {
	fixture := newMembershipFixture(t)
	if code := fixture.runCommand(t, runConnectCommandWith, "--join-token", "___probe___unknown",
		"--control-plane-root-certificate-sha256", fixture.fake.Authority().Fingerprint()); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(fixture.stderr.String(), "Servers, Add Inference Node") {
		t.Fatalf("stderr:\n%s", fixture.stderr.String())
	}
	if !fixture.runner.has("systemctl enable --now onprem-ai-inference-node.service") {
		t.Fatal("the node was left stopped after a refused join")
	}
	if fixture.persistedID(t) != fixture.nodeID {
		t.Fatal("a refused join changed the identity")
	}
}

func TestMembershipCommandsRequireRootAndRefuseConflictingFlags(t *testing.T) {
	fixture := newMembershipFixture(t)
	seams := fixture.seams()
	seams.isRoot = func() bool { return false }
	for name, run := range map[string]func(config.Settings, []string, uninstallSeams) int{
		"remove-data": runRemoveDataCommandWith, "disconnect": runDisconnectCommandWith,
	} {
		fixture.stderr.Reset()
		if code := run(fixture.settings(), []string{"--yes"}, seams); code != 1 || !strings.Contains(fixture.stderr.String(), "sudo onprem-ai-node "+name) {
			t.Fatalf("%s as non-root: exit %d\n%s", name, code, fixture.stderr.String())
		}
	}
	if code := fixture.runCommand(t, runConnectCommandWith, "--join-token", "a", "--join-token-file", "/x"); code != 2 {
		t.Fatalf("conflicting join flags: exit %d, want 2", code)
	}
	if code := fixture.runCommand(t, runConnectCommandWith); code != 1 || !strings.Contains(fixture.stderr.String(), "Add Inference Node") {
		t.Fatalf("connect without a token: exit %d\n%s", code, fixture.stderr.String())
	}
}
