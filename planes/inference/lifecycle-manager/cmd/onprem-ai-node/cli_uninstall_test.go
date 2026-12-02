package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/processgroup"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// fakeUninstallDocker is a Docker daemon holding the node's containers,
// networks, and images; it records every removal.
type fakeUninstallDocker struct {
	mu                sync.Mutex
	containersByLabel map[string][]string
	networksByLabel   map[string][]string
	images            map[string]bool
	inUse             map[string]bool
	removed           []string
}

func (d *fakeUninstallDocker) ListContainers(_ context.Context, label string) ([]containers.ListedContainer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var listed []containers.ListedContainer
	for _, id := range d.containersByLabel[label] {
		listed = append(listed, containers.ListedContainer{ContainerID: id})
	}
	return listed, nil
}

func (d *fakeUninstallDocker) RemoveContainer(_ context.Context, id string, _ bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.removed = append(d.removed, "container "+id)
	for label, ids := range d.containersByLabel {
		kept := ids[:0]
		for _, existing := range ids {
			if existing != id {
				kept = append(kept, existing)
			}
		}
		d.containersByLabel[label] = kept
	}
	return nil
}

func (d *fakeUninstallDocker) ListNetworks(_ context.Context, label string) ([]containers.ListedNetwork, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var listed []containers.ListedNetwork
	for _, id := range d.networksByLabel[label] {
		listed = append(listed, containers.ListedNetwork{NetworkID: id})
	}
	return listed, nil
}

func (d *fakeUninstallDocker) RemoveNetwork(_ context.Context, id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.removed = append(d.removed, "network "+id)
	return nil
}

func (d *fakeUninstallDocker) RemoveImage(_ context.Context, reference string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.inUse[reference] {
		return errors.New("conflict: unable to remove repository reference (must force) - container abc is using its referenced image")
	}
	if !d.images[reference] {
		return &containers.DockerNotFoundError{What: "image " + reference}
	}
	delete(d.images, reference)
	d.removed = append(d.removed, "image "+reference)
	return nil
}

// uninstallFixture is an installed Linux node under a temporary root.
type uninstallFixture struct {
	root       string
	layout     installer.Layout
	runner     *scriptedRunner
	docker     *fakeUninstallDocker
	dockerDown bool
	terminated []int
	// processOwner answers who owns a recorded engine pid; nil reads /proc.
	processOwner func(int) (processgroup.Owner, error)
	// processIdentity answers a pid's start identity; nil reads /proc.
	processIdentity func(int) (int64, bool)
	leaves          int
	leaveAs         leaveOutcome
	stdout          bytes.Buffer
	stderr          bytes.Buffer
	nodeID          string
	dataDir         string
	// useRealLeave runs the real LeaveInferenceNode call instead of the
	// scripted outcome.
	useRealLeave bool
	// ownership models who owns every file the command writes in the
	// service-owned trees; ownershipRunner feeds it the installer's chowns.
	ownership       *ownershipLedger
	ownershipRunner *ownershipRunner
	// selinuxEnabled answers the machine's SELinux fact for the container
	// label rule's removal; nil asks the machine.
	selinuxEnabled func() bool
}

// rootedDataDirectory is the node's data directory under the fixture root.
func (f *uninstallFixture) rootedDataDirectory() string {
	return filepath.Join(f.root, f.dataDir)
}

// pointAt makes the address the node's only control-plane endpoint.
func (f *uninstallFixture) pointAt(t *testing.T, address string) {
	t.Helper()
	databasePath := filepath.Join(f.rootedDataDirectory(), "inference-node.sqlite")
	// The way an operator with sqlite3 would retire the old address.
	db, err := sql.Open("sqlite", "file:"+databasePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(),
		"UPDATE control_plane_endpoints SET enabled = 0 WHERE control_plane_address = 'cp.example.com:8451'"); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	store, err := state.Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if _, err := store.Initialize(context.Background(), "", []string{address}); err != nil {
		t.Fatal(err)
	}
}

func newUninstallFixture(t *testing.T) *uninstallFixture {
	t.Helper()
	root := t.TempDir()
	layout, err := installer.LayoutFor("linux")
	if err != nil {
		t.Fatal(err)
	}
	fixture := &uninstallFixture{root: root, layout: layout, runner: &scriptedRunner{groupExists: true, userExists: true}, dataDir: layout.DataDirectory}
	fixture.ownership = newOwnershipLedger(root, layout)
	fixture.ownershipRunner = &ownershipRunner{inner: fixture.runner, ledger: fixture.ownership}
	write := func(path, body string) {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(layout.ServiceFile, "[Unit]\n")
	write(layout.AdmissionControlUnitFile, "[Unit]\n")
	write(layout.IdentityUnitFile, "[Unit]\n")
	write(layout.RootProgramsPathUnitFile, "[Unit]\n")
	write(layout.RootProgramsUnitFile, "[Unit]\n")
	write(layout.RootProgramsPreviousUnitFile, "[Unit]\n")
	write(layout.IdentityHelper, "#!/bin/sh\n")
	write(layout.RootProgram("container-admission-control"), "#!/bin/sh\n")
	// The root updater and the version it replaced: the uninstall removes the
	// directory they live in, and a kept version left behind would outlive the
	// installation whose units named it.
	write(layout.RootProgram("update-root-programs"), "#!/bin/sh\n")
	write(layout.PreviousRootProgram("update-root-programs"), "#!/bin/sh\n")
	write(layout.RootProgramsRecordFile, `{"release":"3.1.0"}`+"\n")
	// What the root updater downloaded to install its own programs, root's tree
	// beside the inference node's cache.
	write(filepath.Join(layout.RootProgramsCacheDirectory, "releases", "3.1.0", "node.tar.gz"), "archive")
	// The request the inference node wrote for a program that runs as root.
	write(filepath.Join(layout.DataDirectory, "root-programs", "request.json"), `{"request_id":"1","release":"3.1.0"}`+"\n")
	write(layout.TmpfilesFile, "d /run/onprem-ai 0750 root onprem-ai -\n")
	write(filepath.Join(layout.CacheDirectory, "distribution-cache", strings.Repeat("a", 64)), "archive")
	write(layout.EnvFile, "INFERENCE_NODE_DATA_DIRECTORY="+layout.DataDirectory+"\n")
	write(filepath.Join(layout.InstallRoot, "3.1.0", "onprem-ai"), "binary")
	_ = os.Symlink(filepath.Join(layout.InstallRoot, "3.1.0"), filepath.Join(root, layout.CurrentLink()))
	write(filepath.Join(layout.DataDirectory, modelweights.DirectoryName, "onprem-ai", "llama", "weights.bin"), strings.Repeat("w", 2048))
	// The control plane's own install shares /opt/onprem-ai.
	write("/opt/onprem-ai/control-plane/compose.yaml", "services: {}\n")
	_ = os.MkdirAll(filepath.Join(root, "/usr/local/bin"), 0o755)
	_ = os.Symlink(filepath.Join(layout.CurrentLink(), "onprem-ai"), filepath.Join(root, installer.PathLink))

	store, err := state.Open(filepath.Join(root, layout.DataDirectory, "inference-node.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	id, err := store.Initialize(context.Background(), "", []string{"cp.example.com:8451"})
	if err != nil {
		t.Fatal(err)
	}
	fixture.nodeID = id
	if err := store.UpsertModelImage(context.Background(), state.ModelImageRow{
		ModelImageID: "img-1", ImageReference: "registry.example/vllm:0.9", ExpectedDigest: "sha256:" + strings.Repeat("c", 64), DesiredStateRevision: 1,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()

	nodeLabel := containers.LabelInferenceNodeID + "=" + id
	fixture.docker = &fakeUninstallDocker{
		containersByLabel: map[string][]string{nodeLabel: {"replica-container-1"}, "onprem-ai.inference-node/owned-by=dcgm-health-monitoring": {"dcgm-container"}},
		networksByLabel:   map[string][]string{nodeLabel: {"replica-network-1"}},
		images: map[string]bool{
			"registry.example/vllm:0.9@sha256:" + strings.Repeat("c", 64): true,
			"registry.example/vllm:0.9":                                   true,
		},
		inUse: map[string]bool{},
	}
	return fixture
}

func (f *uninstallFixture) run(t *testing.T, args ...string) int {
	t.Helper()
	f.stdout.Reset()
	f.stderr.Reset()
	settings := config.Settings{
		InferenceNodeDataDirectory: f.dataDir,
		InferenceNodeDatabasePath:  filepath.Join(f.dataDir, "inference-node.sqlite"),
	}
	leave := func(context.Context, uninstallInventory) leaveOutcome {
		f.leaves++
		return f.leaveAs
	}
	if f.useRealLeave {
		leave = nil
	}
	f.ownership.adoptExisting()
	return runUninstallCommandWith(settings, args, uninstallSeams{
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
		processIdentity:   f.processIdentity,
		leave:             leave,
		selinuxEnabled:    f.selinuxEnabled,
	})
}

func (f *uninstallFixture) exists(path string) bool {
	_, err := os.Lstat(filepath.Join(f.root, path))
	return err == nil
}

// L6: the install of a machine whose container runtime enforces SELinux on
// containers recorded a persistent label rule for the weights directory; the
// uninstall takes it down. The SELinux fact is a seam because these fixtures
// run on machines that do not have it, and the rule removal only speaks to
// machines that could have a rule.
func TestUninstallRemovesTheContainerLabelRule(t *testing.T) {
	fixture := newUninstallFixture(t)
	fixture.selinuxEnabled = func() bool { return true }
	spec := filepath.Clean(modelweights.DefaultDirectory(fixture.layout.DataDirectory)) + "(/.*)?"
	fixture.runner.fileContextRules = map[string]string{spec: "container_file_t"}
	if code := fixture.run(t, "--yes", "--remove-data"); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	if !fixture.runner.has("semanage fcontext -d " + spec) {
		t.Fatalf("the container label rule outlived the uninstall: %v", fixture.runner.calls)
	}
	if len(fixture.runner.fileContextRules) != 0 {
		t.Fatalf("the container label rule outlived the uninstall: %v", fixture.runner.fileContextRules)
	}
}

// An SELinux machine whose runtime confines nothing (Docker CE's default)
// got no rule from the install, and a moved weights directory never gets
// one: the uninstall there succeeds and deletes nothing, rather than stop
// and send the operator after a rule that does not exist.
func TestUninstallOnSELinuxWithoutTheRuleSucceeds(t *testing.T) {
	fixture := newUninstallFixture(t)
	fixture.selinuxEnabled = func() bool { return true }
	if code := fixture.run(t, "--yes"); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	if !fixture.runner.has("semanage fcontext -l -C -n") {
		t.Fatalf("the machine's rules were not asked: %v", fixture.runner.calls)
	}
	if fixture.runner.has("semanage fcontext -d") {
		t.Fatalf("a rule that is not recorded was asked to be deleted: %v", fixture.runner.calls)
	}
	if strings.Contains(fixture.stderr.String(), "Remove it by hand") {
		t.Fatalf("the operator was sent after a rule that does not exist: %s", fixture.stderr.String())
	}
}

func TestUninstallWithoutSELinuxRemovesNoLabelRule(t *testing.T) {
	fixture := newUninstallFixture(t)
	fixture.selinuxEnabled = func() bool { return false }
	if code := fixture.run(t, "--yes"); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	for _, call := range fixture.runner.calls {
		if strings.HasPrefix(call, "semanage") {
			t.Fatalf("a machine without SELinux never had a rule, and semanage was asked anyway: %s", call)
		}
	}
}

func TestUninstallRemovesEverythingTheInstallationCreated(t *testing.T) {
	fixture := newUninstallFixture(t)
	fixture.leaveAs = leaveOutcome{removed: true, controlPlaneAddress: "cp.example.com:8451"}
	if code := fixture.run(t, "--yes", "--remove-data"); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	for _, gone := range []string{
		fixture.layout.ServiceFile, fixture.layout.AdmissionControlUnitFile, fixture.layout.IdentityUnitFile, fixture.layout.IdentityHelper,
		fixture.layout.EnvFile, fixture.layout.InstallRoot, fixture.layout.DataDirectory, installer.PathLink,
		fixture.layout.CacheDirectory, filepath.Dir(fixture.layout.CacheDirectory), fixture.layout.LibexecDirectory,
		fixture.layout.TmpfilesFile, fixture.layout.RuntimeDirectory,
		// The root updater: its three units, the programs of this release and of
		// the one before it, the release it downloaded to install from, and the
		// record of which release those programs came from. Left behind, that
		// record would tell a later install that root already runs a release it
		// has no programs from.
		fixture.layout.RootProgramsPathUnitFile, fixture.layout.RootProgramsUnitFile, fixture.layout.RootProgramsPreviousUnitFile,
		fixture.layout.RootProgram("update-root-programs"), fixture.layout.PreviousRootProgram("update-root-programs"),
		fixture.layout.RootProgramsRecordFile, fixture.layout.RootProgramsCacheDirectory,
		fixture.layout.RootProgramsRequestDirectory(),
		"/etc/onprem-ai", "/var/lib/onprem-ai",
	} {
		if fixture.exists(gone) {
			t.Fatalf("%s survived the uninstall", gone)
		}
	}
	if !fixture.exists("/opt/onprem-ai/control-plane/compose.yaml") {
		t.Fatal("the uninstall touched the control plane's directory")
	}
	for _, step := range []string{
		"systemctl disable --now onprem-ai-inference-node.service", "systemctl disable --now onprem-ai-container-admission-control.service",
		// The watcher of the root programs' request goes with the services beside
		// it; the root updater's own two services are named by no call, because a
		// run in the middle of replacing a program that runs as root must not be
		// stopped by an uninstall, and they want nothing at boot to be taken away.
		"systemctl disable --now onprem-ai-root-programs.path",
		"systemctl daemon-reload", "userdel onprem-ai", "groupdel onprem-ai",
	} {
		if !fixture.runner.has(step) {
			t.Fatalf("the uninstall skipped %q: %v", step, fixture.runner.calls)
		}
	}
	for _, call := range fixture.runner.calls {
		for _, unit := range []string{filepath.Base(fixture.layout.RootProgramsUnitFile),
			filepath.Base(fixture.layout.RootProgramsPreviousUnitFile)} {
			if strings.Contains(call, unit) {
				t.Fatalf("the uninstall asked the service manager about %s, which would cut short a run that is in the middle of "+
					"replacing a program that runs as root: %s", unit, call)
			}
		}
	}
	removed := strings.Join(fixture.docker.removed, "\n")
	for _, want := range []string{"container replica-container-1", "container dcgm-container", "network replica-network-1",
		"image registry.example/vllm:0.9@sha256:", "image registry.example/vllm:0.9\n"} {
		if !strings.Contains(removed+"\n", want) {
			t.Fatalf("Docker removals lack %q:\n%s", want, removed)
		}
	}
	if fixture.leaves != 1 || !strings.Contains(fixture.stdout.String(), "The control plane at cp.example.com:8451 removed it") {
		t.Fatalf("the control plane step is wrong (%d calls):\n%s", fixture.leaves, fixture.stdout.String())
	}
}

func TestUninstallRunsAgainToCompletionAfterAnything(t *testing.T) {
	fixture := newUninstallFixture(t)
	if code := fixture.run(t, "--yes", "--remove-data"); code != 0 {
		t.Fatalf("first run exit %d\n%s", code, fixture.stderr.String())
	}
	fixture.runner.userExists = false
	if code := fixture.run(t, "--yes", "--remove-data"); code != 0 {
		t.Fatalf("a second run over an uninstalled machine must succeed: exit %d\n%s", code, fixture.stderr.String())
	}
}

// The uninstall keeps the node's data unless --remove-data asks it away, as
// enterprise software does: a later install comes back as the same inference
// node, and the control plane keeps the node's record.
func TestUninstallKeepsTheDataByDefaultAndTellsNoOne(t *testing.T) {
	fixture := newUninstallFixture(t)
	if code := fixture.run(t, "--yes"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if fixture.exists(fixture.layout.CacheDirectory) || fixture.exists(fixture.layout.LibexecDirectory) {
		t.Fatal("the uninstall kept the cache directory or root's programs; only the data directory is kept")
	}
	// Root's own half goes with the software: the record names a release whose
	// programs are no longer on this machine, and what the root updater
	// downloaded to install them is nothing an operator keeps.
	if fixture.exists(fixture.layout.RootProgramsRecordFile) || fixture.exists(fixture.layout.RootProgramsCacheDirectory) {
		t.Fatal("the uninstall kept what the programs that run as root downloaded and recorded about themselves")
	}
	if !fixture.exists(filepath.Join(fixture.layout.DataDirectory, "root-programs", "request.json")) {
		t.Fatal("the uninstall removed what the inference node wrote in its own tree")
	}
	if !fixture.exists(filepath.Join(fixture.layout.DataDirectory, "inference-node.sqlite")) {
		t.Fatal("the uninstall removed the node's database")
	}
	if !fixture.exists(filepath.Join(fixture.layout.DataDirectory, modelweights.DirectoryName, "onprem-ai", "llama", "weights.bin")) {
		t.Fatal("the uninstall removed the weights inside the data directory")
	}
	if fixture.leaves != 0 {
		t.Fatal("the uninstall must not remove the node from the control plane")
	}
	if fixture.runner.has("userdel") {
		t.Fatal("the uninstall must keep the account that owns the data")
	}
	if fixture.exists(fixture.layout.InstallRoot) || fixture.exists(fixture.layout.ServiceFile) {
		t.Fatal("the uninstall still removes the software and the services")
	}
	for _, removal := range fixture.docker.removed {
		if strings.HasPrefix(removal, "image ") {
			t.Fatalf("the uninstall removed a model image: %s", removal)
		}
	}
	out := fixture.stdout.String()
	for _, want := range []string{"comes back as the same inference node", "shown as not connected", "sudo onprem-ai-node uninstall --remove-data"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the summary must say %q:\n%s", want, out)
		}
	}
}

func TestUninstallInAMovedWeightsDirectoryRemovesOnlyWhatTheNodeTracked(t *testing.T) {
	fixture := newUninstallFixture(t)
	moved := "/data/models"
	store, err := state.Open(filepath.Join(fixture.root, fixture.layout.DataDirectory, "inference-node.sqlite"))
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
	if code := fixture.run(t, "--yes", "--remove-data"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if fixture.exists(moved + "/onprem-ai/llama") {
		t.Fatal("the tracked weights in the moved directory survived")
	}
	if !fixture.exists(moved + "/someone-elses-file.txt") {
		t.Fatal("the uninstall removed a file the node did not download")
	}
	if !strings.Contains(fixture.stdout.String(), "someone-elses-file.txt") {
		t.Fatalf("the summary must name what was left and why:\n%s", fixture.stdout.String())
	}
}

func TestUninstallWithDockerDownStopsBeforeRemovingAnything(t *testing.T) {
	fixture := newUninstallFixture(t)
	fixture.dockerDown = true
	if code := fixture.run(t, "--yes"); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(fixture.stderr.String(), "Start Docker and run the uninstall again") {
		t.Fatalf("the message must name the next step:\n%s", fixture.stderr.String())
	}
	if !fixture.exists(fixture.layout.InstallRoot) || !fixture.exists(fixture.layout.DataDirectory) {
		t.Fatal("files were removed although the containers could not be")
	}
}

func TestUninstallRefusesWithoutAConfirmationItCannotAsk(t *testing.T) {
	fixture := newUninstallFixture(t)
	if code := fixture.run(t); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(fixture.stderr.String(), "--yes") || !fixture.exists(fixture.layout.InstallRoot) {
		t.Fatalf("a non-interactive run without --yes must change nothing and name --yes:\n%s", fixture.stderr.String())
	}
}

func TestUninstallDryRunChangesNothingAndCountsTheWeights(t *testing.T) {
	fixture := newUninstallFixture(t)
	if code := fixture.run(t, "--dry-run", "--remove-data"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	out := fixture.stdout.String()
	if !strings.Contains(out, "2.0 kB of model weights") || !strings.Contains(out, "Dry run: nothing was changed") {
		t.Fatalf("the plan is incomplete:\n%s", out)
	}
	if !fixture.exists(fixture.layout.InstallRoot) || len(fixture.docker.removed) != 0 || fixture.runner.has("systemctl disable") {
		t.Fatal("a dry run changed something")
	}
}

func TestUninstallKeepsAnImageAnotherContainerUses(t *testing.T) {
	fixture := newUninstallFixture(t)
	fixture.docker.inUse["registry.example/vllm:0.9"] = true
	if code := fixture.run(t, "--yes", "--remove-data"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if !strings.Contains(fixture.stdout.String(), "kept:    the image registry.example/vllm:0.9: conflict") {
		t.Fatalf("the kept image and Docker's reason must be in the summary:\n%s", fixture.stdout.String())
	}
}

func TestUninstallThatCannotTellTheControlPlaneNamesTheManualStep(t *testing.T) {
	fixture := newUninstallFixture(t)
	fixture.leaveAs = leaveOutcome{controlPlaneAddress: "cp.example.com:8451", reason: "cp.example.com:8451: connection refused"}
	if code := fixture.run(t, "--yes", "--remove-data"); code != 0 {
		t.Fatalf("exit %d, want 0: the machine is uninstalled", code)
	}
	if !strings.Contains(fixture.stdout.String(), "Servers, the node's menu, Remove") || !strings.Contains(fixture.stdout.String(), "connection refused") {
		t.Fatalf("the summary must name the reason and the manual step:\n%s", fixture.stdout.String())
	}
}

func TestUninstallRefusesTheRetiredKeepFlags(t *testing.T) {
	for _, flag := range []string{"--keep-data", "--keep-model-weights", "--keep-model-images"} {
		fixture := newUninstallFixture(t)
		if code := fixture.run(t, "--yes", flag); code != 2 {
			t.Fatalf("%s: exit %d, want the usage error 2", flag, code)
		}
		if !strings.Contains(fixture.stderr.String(), "--remove-data") || !fixture.exists(fixture.layout.InstallRoot) {
			t.Fatalf("%s must change nothing and show the usage naming --remove-data:\n%s", flag, fixture.stderr.String())
		}
	}
}

func TestUninstallLeavesACommandLinkThatIsNotOurs(t *testing.T) {
	fixture := newUninstallFixture(t)
	link := filepath.Join(fixture.root, installer.PathLink)
	_ = os.Remove(link)
	_ = os.Symlink("/opt/somebody-else/onprem-ai", link)
	if code := fixture.run(t, "--yes"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if !fixture.exists(installer.PathLink) {
		t.Fatal("the uninstall removed a command link it did not place")
	}
}

func TestUninstallRequiresRoot(t *testing.T) {
	var stderr bytes.Buffer
	code := runUninstallCommandWith(config.Settings{}, []string{"--yes"}, uninstallSeams{isRoot: func() bool { return false }, stderr: &stderr, stdout: &bytes.Buffer{}})
	if code != 1 || !strings.Contains(stderr.String(), "sudo onprem-ai-node uninstall") {
		t.Fatalf("exit %d, stderr %s", code, stderr.String())
	}
}

// TestADefectAfterTheDataDirectoryIsGoneDoesNotRecreateIt pins why the
// uninstall reports elsewhere: the CLI wrapper builds its error-report
// writer by opening the node's database, which would create the data
// directory the uninstall just removed.
func TestADefectAfterTheDataDirectoryIsGoneDoesNotRecreateIt(t *testing.T) {
	removed := filepath.Join(t.TempDir(), "inference-node")
	var stderr bytes.Buffer
	settings, err := uninstallReportSettings(config.Settings{
		InferenceNodeDataDirectory: removed,
		InferenceNodeDatabasePath:  filepath.Join(removed, "inference-node.sqlite"),
	}, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(settings.InferenceNodeDataDirectory) })
	if settings.InferenceNodeDataDirectory == removed {
		t.Fatal("the report would be written into the removed data directory")
	}
	if _, err := os.Stat(removed); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the removed data directory was re-created (%v)", err)
	}
	if !strings.Contains(stderr.String(), settings.InferenceNodeDataDirectory) {
		t.Fatalf("the report's directory must be printed: %q", stderr.String())
	}

	present := t.TempDir()
	kept, err := uninstallReportSettings(config.Settings{InferenceNodeDataDirectory: present}, &stderr)
	if err != nil || kept.InferenceNodeDataDirectory != present {
		t.Fatalf("while the data directory exists the report goes there: %q (%v)", kept.InferenceNodeDataDirectory, err)
	}
}
