package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
)

// TestEveryRootCommandLeavesOneOwnerPerTree is the invariant of
// docs/architecture/inference-node-file-layout.md (L1, L2): after each
// command that runs as root, every path in every tree the service account
// owns (the install root, the data directory, the cache directory) belongs
// to the service account, no ownership was handed over afterwards, and no
// program that runs as root lives there. The list of allowed exceptions is
// empty. The ownership model is ownership_harness_test.go's: a file
// belongs to the service account only when a step run as the service
// account created it, or when the installer gave that one path to it.
func TestEveryRootCommandLeavesOneOwnerPerTree(t *testing.T) {
	t.Run("install with a join", func(t *testing.T) {
		fake := startJoinFake(t)
		fake.AddJoinToken("___probe___join-token")
		fixture := newInstallFixture(t, "3.2.0")
		fixture.node.set(true, true)
		if code := fixture.runWith(t, fixture.joinSettings(), "--control-plane-gateway-address", fake.Address(),
			"--join-token", "___probe___join-token", "--control-plane-root-certificate-sha256", fake.Authority().Fingerprint()); code != 0 {
			t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
		}
		fixture.ownership.assertOneOwnerPerTree(t, fixture.ownershipRunner, "onprem-ai-node install")
		fixture.ownership.assertServiceOwned(t, fixture.layout.RootProgramsRequestDirectory(),
			"the directory the inference node writes its request to replace a program that runs as root into is the install's to give, "+
				"and the account that writes it is the one it belongs to")
	})
	t.Run("install over an installed node, update", func(t *testing.T) {
		fixture := newJoinedInstallFixture(t, "3.2.0")
		previous := filepath.Join(fixture.root, fixture.layout.InstallRoot, "3.1.0")
		if err := os.MkdirAll(previous, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(previous, filepath.Join(fixture.root, fixture.layout.CurrentLink())); err != nil {
			t.Fatal(err)
		}
		fixture.node.set(true, true)
		fixture.runner.serviceActive = true
		if code := fixture.run(t, "--if-installed", "reinstall"); code != 0 {
			t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
		}
		fixture.ownership.assertOneOwnerPerTree(t, fixture.ownershipRunner, "onprem-ai-node install --if-installed reinstall")
		fixture.ownership.assertServiceOwned(t, fixture.layout.RootProgramsRequestDirectory(),
			"an install over an installed node gives the request directory to the account that owns the tree it sits in")
	})
	t.Run("connect", func(t *testing.T) {
		fixture := newMembershipFixture(t)
		fixture.fake.RemoveInferenceNode(fixture.nodeID)
		fixture.fake.AddJoinToken("___probe___token")
		fixture.connected = true
		if code := fixture.runCommand(t, runConnectCommandWith, "--join-token", "___probe___token",
			"--control-plane-root-certificate-sha256", fixture.fake.Authority().Fingerprint()); code != 0 {
			t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
		}
		fixture.ownership.assertOneOwnerPerTree(t, fixture.ownershipRunner, "onprem-ai-node connect")
	})
	t.Run("connect with wipe", func(t *testing.T) {
		fixture := newMembershipFixture(t)
		otherRoot, err := testpki.NewAuthority("onprem.ai control plane root ___probe___ another")
		if err != nil {
			t.Fatal(err)
		}
		other := startJoinFake(t, fakecontrolplane.WithAuthority(otherRoot))
		other.AddJoinToken("___probe___token")
		fixture.connected = true
		if code := fixture.runCommand(t, runConnectCommandWith, "--remove-data", "--yes", "--join-token", "___probe___token",
			"--control-plane-root-certificate-sha256", other.Authority().Fingerprint(), "--control-plane-gateway-address", other.Address()); code != 0 {
			t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
		}
		fixture.ownership.assertOneOwnerPerTree(t, fixture.ownershipRunner, "onprem-ai-node connect --remove-data")
	})
	t.Run("remove-data", func(t *testing.T) {
		fixture := newMembershipFixture(t)
		if code := fixture.runCommand(t, runRemoveDataCommandWith, "--yes"); code != 0 {
			t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
		}
		fixture.ownership.assertOneOwnerPerTree(t, fixture.ownershipRunner, "onprem-ai-node remove-data")
	})
}

// TestTheInvariantCatchesARootWriteInAServiceTree proves the model fails
// when it should: a file root writes into the data directory outside any
// step, a recursive ownership change, and a root-run program placed in the
// install root each break the invariant.
func TestTheInvariantCatchesARootWriteInAServiceTree(t *testing.T) {
	fixture := newUninstallFixture(t)
	fixture.ownership.adoptExisting()
	rootWritten := filepath.Join(fixture.root, fixture.layout.DataDirectory, "written-by-root")
	if err := os.WriteFile(rootWritten, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.root, fixture.layout.InstallRoot, "container-admission-control"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.ownershipRunner.Run(t.Context(), "chown", "-R", "-P", "-h", "onpremai:onpremai", filepath.Join(fixture.root, fixture.layout.DataDirectory)); err != nil {
		t.Fatal(err)
	}
	violations := fixture.ownership.violations(fixture.ownershipRunner)
	joined := strings.Join(violations, "\n")
	for _, want := range []string{"written-by-root is owned by root", "container-admission-control is a program that runs as root", "a recursive ownership change ran"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("the invariant missed %q; it found:\n%s", want, joined)
		}
	}
}
