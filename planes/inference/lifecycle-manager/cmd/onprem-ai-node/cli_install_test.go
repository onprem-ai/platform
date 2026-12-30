package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/updater"
)

// installFixture is one first install against fakes: a distribution
// serving a release, a runner replaying the platform commands, a node whose
// health the test scripts, and a temporary root for every path.
type installFixture struct {
	root         string
	layout       installer.Layout
	runner       *scriptedRunner
	node         *scriptedNode
	distribution *httptest.Server
	release      string
	manifestSHA  string
	stdout       bytes.Buffer
	stderr       bytes.Buffer
	// downloads counts the distribution requests: the join must come first.
	downloads atomic.Int32
	// terminal says whether the run has a terminal to ask on; answers is
	// what the operator types there, one line per question.
	terminal bool
	answers  string
	// resetDocker is the Docker daemon a reset over an installed node sees.
	resetDocker *fakeUninstallDocker
	// ownership models who owns every file the command writes in the
	// service-owned trees; ownershipRunner feeds it the installer's chowns.
	ownership       *ownershipLedger
	ownershipRunner *ownershipRunner
	// lookPath is the machine's PATH: where its docker command resolves.
	// The fixture default is a machine with the plain package install at
	// /usr/bin/docker; the refusal tests aim it at /snap.
	lookPath func(string) (string, error)
	// shell is the operator's shell; the fixture's default sets nothing.
	shell func(string) string
	// engineFacts is what the machine's container engine says about itself;
	// the fixture's default has none that answers.
	engineFacts func(context.Context, string) (containers.DaemonFacts, error)
}

type scriptedRunner struct {
	mu            sync.Mutex
	calls         []string
	kickstarts    int
	serviceActive bool
	groupExists   bool
	userExists    bool
	// mainPID is the service's process as systemd names it; empty is none.
	mainPID string
	// serviceDisabled is a service onprem-ai-node stop stopped.
	serviceDisabled bool
	// fileContextRules are the machine's persistent local SELinux
	// file-context rules, spec to label type, which semanage lists, records
	// and deletes in its own words.
	fileContextRules map[string]string
	// dockerSecurityOptions is what the machine's container daemon answers
	// for its security options; a test that names selinux here makes the
	// runtime one that confines containers.
	dockerSecurityOptions string
}

func (r *scriptedRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	switch name {
	case "getent":
		if r.groupExists {
			return "onprem-ai:x:998:", nil
		}
		return "", errors.New("exit status 2")
	case "id":
		if r.userExists {
			return "998", nil
		}
		return "id: no such user", errors.New("exit status 1")
	case "groupadd":
		if len(args) == 1 && args[0] == "--help" {
			return "Usage: groupadd", nil
		}
		r.groupExists = true
		return "", nil
	case "useradd":
		if len(args) == 1 && args[0] == "--help" {
			return "Usage: useradd", nil
		}
		r.userExists = true
		return "", nil
	case "userdel":
		r.userExists = false
		return "", nil
	case "groupdel":
		r.groupExists = false
		return "", nil
	case "docker":
		if len(args) == 3 && args[0] == "info" && args[1] == "--format" {
			return r.dockerSecurityOptions, nil
		}
		return "", nil
	case "semanage":
		return r.semanage(args)
	case "readlink":
		// A plain machine resolves its paths to themselves; a snap machine
		// is a refusal test's to script.
		return args[len(args)-1], nil
	case "snap":
		// A plain machine has no snap command: the genuine negative of the
		// snap check.
		return "", &exec.Error{Name: "snap", Err: exec.ErrNotFound}
	case "bootc":
		// A plain machine has no bootc either.
		return "", &exec.Error{Name: "bootc", Err: exec.ErrNotFound}
	case "systemctl":
		if len(args) == 1 && args[0] == "--version" {
			return "systemd 252", nil
		}
		if args[0] == "show" {
			return r.mainPID, nil
		}
		if args[0] == "is-enabled" && r.serviceDisabled {
			return "", errors.New("exit status 1")
		}
		if args[0] == "is-active" && !r.serviceActive {
			return "", errors.New("exit status 3")
		}
		if args[0] == "restart" {
			r.kickstarts++
		}
		return "", nil
	}
	return "", nil
}

// semanage replays the file-context rules in the tool's own words: the local
// list prints one rule per line (the spec padded to a column, the file type,
// the label), and a delete of a rule that is not recorded fails with
// "ValueError: File context for <spec> is not defined".
func (r *scriptedRunner) semanage(args []string) (string, error) {
	if len(args) == 4 && args[0] == "fcontext" && args[1] == "-l" {
		var lines []string
		for spec, labelType := range r.fileContextRules {
			lines = append(lines, fmt.Sprintf("%-50s %-18s system_u:object_r:%s:s0 ", spec, "all files", labelType))
		}
		return strings.Join(lines, "\n"), nil
	}
	if len(args) == 3 && args[0] == "fcontext" && args[1] == "-d" {
		if _, recorded := r.fileContextRules[args[2]]; !recorded {
			return "ValueError: File context for " + args[2] + " is not defined", errors.New("exit status 1")
		}
		delete(r.fileContextRules, args[2])
		return "", nil
	}
	if len(args) == 5 && args[0] == "fcontext" && (args[1] == "-a" || args[1] == "-m") && args[2] == "-t" {
		if r.fileContextRules == nil {
			r.fileContextRules = map[string]string{}
		}
		r.fileContextRules[args[4]] = args[3]
		return "", nil
	}
	return "scripted runner: unsupported semanage " + strings.Join(args, " "), errors.New("exit status 2")
}

func (r *scriptedRunner) has(prefix string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, call := range r.calls {
		if strings.HasPrefix(call, prefix) {
			return true
		}
	}
	return false
}

type scriptedNode struct {
	mu        sync.Mutex
	healthy   bool
	connected bool
}

func (n *scriptedNode) set(healthy, connected bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.healthy, n.connected = healthy, connected
}

func tarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	return archive.Bytes()
}

func sha(body []byte) string { sum := sha256.Sum256(body); return hex.EncodeToString(sum[:]) }

func newInstallFixture(t *testing.T, release string) *installFixture {
	t.Helper()
	root := t.TempDir()
	layout, err := installer.LayoutFor("linux")
	if err != nil {
		t.Fatal(err)
	}
	fixture := &installFixture{root: root, layout: layout, runner: &scriptedRunner{}, node: &scriptedNode{}, release: release}
	fixture.ownership = newOwnershipLedger(root, layout)
	fixture.ownershipRunner = &ownershipRunner{inner: fixture.runner, ledger: fixture.ownership}
	target := updater.RuntimeTarget()
	nodeTar := tarGz(t, map[string]string{
		"onprem-ai": "#!/bin/sh\necho node\n", "container-admission-control": "#!/bin/sh\necho proxy\n",
		"directory-preparation": "#!/bin/sh\necho directory-preparation\n", "update-root-programs": "#!/bin/sh\necho updater\n",
	})
	vmagentTar := tarGz(t, map[string]string{"vmagent": "#!/bin/sh\necho vmagent\n"})
	manifest := map[string]any{
		"release": release, "version": release, "tag": "v" + release, "revision": "test",
		"files": []map[string]any{
			{"component": "inference-node", "target": target, "file": "node.tar.gz", "sha256": sha(nodeTar), "size": len(nodeTar)},
			{"component": "vmagent", "target": target, "file": "vmagent.tar.gz", "sha256": sha(vmagentTar), "size": len(vmagentTar)},
		},
	}
	manifestBody, _ := json.Marshal(manifest)
	fixture.manifestSHA = sha(manifestBody)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/downloads/") {
			fixture.downloads.Add(1)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/manifest.json"):
			_, _ = w.Write(manifestBody)
		case strings.HasSuffix(r.URL.Path, "/manifest.json.sha256"):
			_, _ = fmt.Fprintf(w, "%s  manifest.json\n", fixture.manifestSHA)
		case strings.HasSuffix(r.URL.Path, "/node.tar.gz"):
			_, _ = w.Write(nodeTar)
		case strings.HasSuffix(r.URL.Path, "/vmagent.tar.gz"):
			_, _ = w.Write(vmagentTar)
		case r.URL.Path == "/healthz":
			fixture.node.mu.Lock()
			defer fixture.node.mu.Unlock()
			if !fixture.node.healthy {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case r.URL.Path == "/readyz":
			fixture.node.mu.Lock()
			defer fixture.node.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"management_connected":%v,"control_plane_address":"cp.example.com:8451"}`, fixture.node.connected)
		default:
			http.NotFound(w, r)
		}
	})
	fixture.distribution = httptest.NewServer(mux)
	t.Cleanup(fixture.distribution.Close)
	return fixture
}

// newJoinedInstallFixture is an install on a machine that already joined a
// control plane: its data directory holds a certificate, so the install
// needs no join token. The join itself has its own tests.
func newJoinedInstallFixture(t *testing.T, release string) *installFixture {
	t.Helper()
	fixture := newInstallFixture(t, release)
	authority, err := fakecontrolplane.TestAuthority()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authority.NodeIdentity(filepath.Join(fixture.root, fixture.layout.DataDirectory),
		"00000000-0000-4000-8000-00000000a001"); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func (f *installFixture) run(t *testing.T, args ...string) int {
	t.Helper()
	return f.runWith(t, config.Settings{SoftwareReleaseURL: f.distribution.URL, Version: "0.0.0-test"}, args...)
}

// program is the release of the program under test: the fixture's release,
// as its stable name or, for a candidate, its candidate name.
func (f *installFixture) program() programRelease {
	if stable, _, isCandidate := strings.Cut(f.release, "-rc."); isCandidate {
		return programRelease{stable: stable, candidate: f.release}
	}
	return programRelease{stable: f.release}
}

func (f *installFixture) runWith(t *testing.T, settings config.Settings, args ...string) int {
	t.Helper()
	// The node's health endpoint is the fake distribution server itself: the
	// injected client dials it in place of the node's socket.
	docker := f.resetDocker
	if docker == nil {
		docker = &fakeUninstallDocker{containersByLabel: map[string][]string{}, networksByLabel: map[string][]string{}, images: map[string]bool{}, inUse: map[string]bool{}}
	}
	f.ownership.adoptExisting()
	lookPath := f.lookPath
	if lookPath == nil {
		// docker resolves and podman does not: the engine never depends on
		// the machine the tests run on.
		lookPath = func(name string) (string, error) {
			if name == "podman" {
				return "", exec.ErrNotFound
			}
			return "/usr/bin/docker", nil
		}
	}
	shell := f.shell
	if shell == nil {
		shell = func(string) string { return "" }
	}
	engineFacts := f.engineFacts
	if engineFacts == nil {
		engineFacts = func(context.Context, string) (containers.DaemonFacts, error) {
			return containers.DaemonFacts{}, errors.New("no container engine on this machine")
		}
	}
	return runInstallCommandWith(settings, args, installSeams{
		getenv:         shell,
		engineFacts:    engineFacts,
		layout:         &f.layout,
		fsRoot:         f.root,
		runner:         f.ownershipRunner,
		serviceAccount: f.ownership,
		lookPath:       lookPath,
		http:           nodeEndpointsAt(f.distribution),
		sleep:          func(context.Context, time.Duration) error { return nil },
		isRoot:         func() bool { return true },
		stdout:         &f.stdout,
		stderr:         &f.stderr,
		interactive:    func() bool { return f.terminal },
		stdin:          strings.NewReader(f.answers),
		resetDocker:    func() (uninstallDocker, error) { return docker, nil },
		program:        f.program(),
		hostname:       func() string { return "___probe___-gpu-host" },
	})
}

func TestInstallLaysDownTheReleaseAndReportsSuccess(t *testing.T) {
	fixture := newJoinedInstallFixture(t, "3.2.0")
	fixture.node.set(true, true)
	if code := fixture.run(t, "--control-plane-addresses", "cp.example.com:8451"); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	out := fixture.stdout.String()
	for _, want := range []string{"onprem.ai inference-node installer", "Installing version 3.2.0", "SUCCESS: the onprem.ai inference node 3.2.0", "connection to cp.example.com:8451 as established"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout lacks %q:\n%s", want, out)
		}
	}
	versionDir := filepath.Join(fixture.root, fixture.layout.InstallRoot, "3.2.0")
	if _, err := os.Stat(filepath.Join(versionDir, "onprem-ai")); err != nil {
		t.Fatalf("the binary was not unpacked: %v", err)
	}
	for _, program := range []struct{ name, body string }{
		{"container-admission-control", "echo proxy"},
		{"directory-preparation", "echo directory-preparation"},
		// The program that answers a request to replace one of them is one of
		// them: installing the release's root programs means installing it too,
		// because it updates itself and keeps the version it replaced.
		{"update-root-programs", "echo updater"},
	} {
		path := fixture.layout.RootProgram(program.name)
		if body, err := os.ReadFile(filepath.Join(fixture.root, path)); err != nil || !strings.Contains(string(body), program.body) {
			t.Fatalf("%s was not installed in root's program directory: %q (%v)", program.name, body, err)
		}
		for _, unwanted := range []string{filepath.Join(versionDir, program.name), filepath.Join(fixture.root, fixture.layout.InstallRoot, program.name)} {
			if _, err := os.Stat(unwanted); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s, which runs as root, is in the service account's tree at %s", program.name, unwanted)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(fixture.root, fixture.layout.RootProgramsRequestDirectory())); err != nil {
		t.Fatalf("the directory the inference node writes its root program request into was not created: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fixture.root, filepath.Dir(fixture.layout.RootProgramsRecordFile))); err != nil {
		t.Fatalf("the directory root keeps its record of its installed programs in was not created: %v", err)
	}
	// Root's record names the installed release and what it put on the machine
	// as root, so the next update removes what a later release no longer has.
	record, err := os.ReadFile(filepath.Join(fixture.root, fixture.layout.RootProgramsRecordFile))
	if err != nil || !strings.Contains(string(record), `"release":"3.2.0"`) ||
		!strings.Contains(string(record), `"container-admission-control"`) ||
		!strings.Contains(string(record), `"onprem-ai-container-admission-control.service"`) {
		t.Fatalf("root's record = %s (%v), want the release with its programs and units", record, err)
	}
	if entries, _ := os.ReadDir(filepath.Join(fixture.root, fixture.layout.CacheDirectory, "distribution-cache")); len(entries) == 0 {
		t.Fatal("the release was not downloaded into the cache directory")
	}
	for _, step := range []string{stepInstallRelease, stepSwitchRelease} {
		if !fixture.ownership.ranStep(step) {
			t.Fatalf("the %s step did not run as the service account", step)
		}
	}
	fixture.ownership.assertOneOwnerPerTree(t, fixture.ownershipRunner, "the install")
	if _, err := os.Stat(filepath.Join(fixture.root, fixture.layout.InstallRoot, "vmagent")); err != nil {
		t.Fatalf("vmagent was not placed at the install root: %v", err)
	}
	link, err := os.Readlink(filepath.Join(fixture.root, fixture.layout.CurrentLink()))
	if err != nil || filepath.Base(link) != "3.2.0" {
		t.Fatalf("current -> %q (%v), want 3.2.0", link, err)
	}
	for _, step := range []string{"groupadd --system onprem-ai", "useradd --system", "chown -h onprem-ai:onprem-ai " + filepath.Join(fixture.root, fixture.layout.CacheDirectory), "systemctl daemon-reload", "systemctl enable --now onprem-ai-container-admission-control.service",
		"systemctl enable --now onprem-ai-root-programs.path", "systemctl enable --now onprem-ai-inference-node.service"} {
		if !fixture.runner.has(step) {
			t.Fatalf("the install skipped %q; calls: %v", step, fixture.runner.calls)
		}
	}
	if _, err := os.Stat(filepath.Join(fixture.root, fixture.layout.ServiceFile)); err != nil {
		t.Fatalf("the unit was not written: %v", err)
	}
}

func TestInstallRollsBackToTheKeptPreviousVersionWhenTheNewOneStaysUnhealthy(t *testing.T) {
	fixture := newJoinedInstallFixture(t, "3.2.0")
	// A previous version already active.
	previousDir := filepath.Join(fixture.root, fixture.layout.InstallRoot, "3.1.0")
	_ = os.MkdirAll(previousDir, 0o755)
	_ = os.Symlink(previousDir, filepath.Join(fixture.root, fixture.layout.CurrentLink()))
	fixture.node.set(false, false)
	fixture.runner.serviceActive = true
	// The installer finds 3.1.0 installed and is told to install 3.2.0 over it.
	if code := fixture.run(t, "--if-installed", "reinstall"); code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, fixture.stdout.String())
	}
	errText := fixture.stderr.String()
	if !strings.Contains(errText, "did not become healthy in time, so the previous version 3.1.0 was restored") || !strings.Contains(errText, "the node is back on 3.1.0") {
		t.Fatalf("the rollback message is wrong:\n%s", errText)
	}
	link, _ := os.Readlink(filepath.Join(fixture.root, fixture.layout.CurrentLink()))
	if filepath.Base(link) != "3.1.0" {
		t.Fatalf("current -> %q after the rollback, want 3.1.0", link)
	}
	if fixture.runner.kickstarts < 2 {
		t.Fatalf("the service was not restarted after the rollback: %v", fixture.runner.calls)
	}
}

func TestInstallFirstVersionUnhealthyKeepsTheBytesAndNamesTheConfiguration(t *testing.T) {
	fixture := newJoinedInstallFixture(t, "3.2.0")
	fixture.node.set(false, false)
	if code := fixture.run(t); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(fixture.stderr.String(), "installed at "+filepath.Join(fixture.layout.InstallRoot, "3.2.0")+" but not healthy") {
		t.Fatalf("the first-install failure is wrong:\n%s", fixture.stderr.String())
	}
}

func TestInstallRefusesABadVersionAnotherReleaseAndANonRootCaller(t *testing.T) {
	fixture := newJoinedInstallFixture(t, "3.2.0")
	if code := fixture.run(t, "--release", "3.1"); code != 1 || !strings.Contains(fixture.stderr.String(), "is not a release version") {
		t.Fatalf("exit %d, stderr %s", code, fixture.stderr.String())
	}
	fixture.stderr.Reset()
	if code := fixture.run(t, "--release", "3.3.0"); code != 1 ||
		!strings.Contains(fixture.stderr.String(), "This program does not install release 3.3.0") ||
		!strings.Contains(fixture.stderr.String(), "installs only release 3.2.0") ||
		!strings.Contains(fixture.stderr.String(), "curl -fsSL https://get.onprem.ai/node/v3.3.0 | sh") {
		t.Fatalf("another release: exit %d, stderr %s", code, fixture.stderr.String())
	}
	if fixture.downloads.Load() != 0 {
		t.Fatalf("a refused release downloaded %d files", fixture.downloads.Load())
	}
	fixture.stderr.Reset()
	settings := config.Settings{SoftwareReleaseURL: fixture.distribution.URL}
	code := runInstallCommandWith(settings, nil, installSeams{isRoot: func() bool { return false }, stderr: &fixture.stderr, stdout: &fixture.stdout, layout: &fixture.layout, fsRoot: fixture.root, runner: fixture.runner})
	if code != 1 || !strings.Contains(fixture.stderr.String(), "must run as root") ||
		!strings.Contains(fixture.stderr.String(), "sudo onprem-ai-node install") ||
		!strings.Contains(fixture.stderr.String(), "curl -fsSL https://get.onprem.ai/node | sh\n") {
		t.Fatalf("non-root exit %d, stderr %s", code, fixture.stderr.String())
	}
}

func TestInstallPinnedVersionVerifiesTheManifestAgainstThePublishedDigest(t *testing.T) {
	fixture := newJoinedInstallFixture(t, "3.2.0-rc.1")
	fixture.node.set(true, false)
	if code := fixture.run(t, "--release", "3.2.0-rc.1"); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if !strings.Contains(fixture.stdout.String(), "not connected yet; the node keeps retrying") {
		t.Fatalf("the not-connected branch is missing:\n%s", fixture.stdout.String())
	}
}

// TestTheControlPlaneFlagTakesOneAddressOrSeveral: --control-plane-addresses
// names one control-plane machine or several, comma-separated, each with the
// port 443 when it names none and an IPv6 address bracketed, in the given
// order: the dialable addresses every connection uses.
func TestTheControlPlaneFlagTakesOneAddressOrSeveral(t *testing.T) {
	cases := []struct {
		name  string
		given string
		want  []string
	}{
		{"none", "", nil},
		{"one IPv4 address", "192.168.0.250", []string{"192.168.0.250:443"}},
		{"one address with its port", "192.168.0.250:8443", []string{"192.168.0.250:8443"}},
		{"one bare IPv6 address", "fd00::250", []string{"[fd00::250]:443"}},
		{"one bracketed IPv6 address with its port", "[fd00::250]:9443", []string{"[fd00::250]:9443"}},
		{"several, in the given order", "10.0.0.6,10.0.0.5:8443", []string{"10.0.0.6:443", "10.0.0.5:8443"}},
		{"several with IPv6 and spaces", "10.0.0.5, [fd00::10] ,[fd00::11]:8443", []string{"10.0.0.5:443", "[fd00::10]:443", "[fd00::11]:8443"}},
		{"a trailing comma and a repeated address", "10.0.0.5,10.0.0.5:443,", []string{"10.0.0.5:443"}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := parseControlPlaneFlag(testCase.given)
			if err != nil || strings.Join(got, ",") != strings.Join(testCase.want, ",") {
				t.Fatalf("parseControlPlaneFlag(%q) = %q, %v; want %q", testCase.given, got, err, testCase.want)
			}
		})
	}
}

// TestTheControlPlaneFlagNamesTheUnusableEntry: one unusable entry refuses
// the whole list, and the refusal names that entry and the next step.
func TestTheControlPlaneFlagNamesTheUnusableEntry(t *testing.T) {
	cases := []struct {
		name    string
		given   string
		entry   string
		because string
	}{
		{"a URL alone", "https://192.168.0.250", `"https://192.168.0.250"`, "without a scheme"},
		{"a URL after a good address", "10.0.0.5,https://10.0.0.6", `"https://10.0.0.6"`, "without a scheme"},
		{"an IPv6 address with a port, not bracketed", "10.0.0.5,fd00::10:8443x", `"fd00::10:8443x"`, "written in brackets"},
		{"a port out of range", "10.0.0.5:70000,10.0.0.6", `"10.0.0.5:70000"`, "is not a TCP port"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := parseControlPlaneFlag(testCase.given)
			var failure *installer.Failure
			if !errors.As(err, &failure) || !failure.Expected || failure.Code != "control-plane-address-invalid" {
				t.Fatalf("error = %v, want the expected refusal control-plane-address-invalid", err)
			}
			for _, want := range []string{testCase.entry, testCase.because, "Servers, Add Inference Node"} {
				if !strings.Contains(failure.Message, want) {
					t.Fatalf("the refusal %q lacks %q", failure.Message, want)
				}
			}
		})
	}
}

// TestInstallRefusesAControlPlaneAddressThatIsNotAMachine: a URL is refused
// before anything is downloaded, naming where the right command comes from.
func TestInstallRefusesAControlPlaneAddressThatIsNotAMachine(t *testing.T) {
	fixture := newJoinedInstallFixture(t, "3.2.0")
	if code := fixture.run(t, "--control-plane-addresses", "https://192.168.0.250"); code != 1 {
		t.Fatalf("exit %d, want 1\nstderr:\n%s", code, fixture.stderr.String())
	}
	stderr := fixture.stderr.String()
	if !strings.Contains(stderr, "without a scheme") || !strings.Contains(stderr, "Servers, Add Inference Node") {
		t.Fatalf("stderr = %q, want the refusal with its next step", stderr)
	}
	if strings.Contains(fixture.stdout.String(), "Fetching") {
		t.Fatalf("the install downloaded before refusing:\n%s", fixture.stdout.String())
	}
}

// TestInstallRefusesSnapDockerBeforeItChangesAnything is the ordering rule
// of the machine-kind refusal (inference-node-file-layout.md L6 and L8): the
// refusal lands before the service account, the join and any download, so
// the refused machine is left exactly as it was found.
func TestInstallRefusesSnapDockerBeforeItChangesAnything(t *testing.T) {
	fixture := newInstallFixture(t, "3.2.0")
	fixture.lookPath = func(string) (string, error) { return "/snap/bin/docker", nil }
	code := fixture.run(t, "--control-plane-addresses", "cp.example.com:8451",
		"--join-token", "___probe___join-token", "--control-plane-root-certificate-sha256", strings.Repeat("ab", 32))
	if code != 1 {
		t.Fatalf("exit %d, want 1\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	stderr := fixture.stderr.String()
	for _, want := range []string{"snap", "/var/lib/onprem-ai", "model weights", "docker.com", "run the install again"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr lacks %q:\n%s", want, stderr)
		}
	}
	if fixture.downloads.Load() != 0 {
		t.Fatalf("the install downloaded before refusing snap Docker")
	}
	// The creating forms, not the preflight's `useradd --help` floor probe.
	for _, step := range []string{"useradd --system", "groupadd --system"} {
		if fixture.runner.has(step) {
			t.Fatalf("the install created the service account (%s) on a machine it must refuse; calls: %v", step, fixture.runner.calls)
		}
	}
}

// TestInstallRefusesAnImageBasedSystemBeforeItChangesAnything is the same
// ordering rule for the ostree marker: the machine holds /run/ostree-booted
// under the install's filesystem root and nothing else happened.
func TestInstallRefusesAnImageBasedSystemBeforeItChangesAnything(t *testing.T) {
	fixture := newInstallFixture(t, "3.2.0")
	if err := os.MkdirAll(filepath.Join(fixture.root, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.root, "run", "ostree-booted"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	code := fixture.run(t, "--control-plane-addresses", "cp.example.com:8451",
		"--join-token", "___probe___join-token", "--control-plane-root-certificate-sha256", strings.Repeat("ab", 32))
	if code != 1 {
		t.Fatalf("exit %d, want 1\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
	}
	stderr := fixture.stderr.String()
	for _, want := range []string{"/opt", "/etc", "image updates", "not supported yet"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr lacks %q:\n%s", want, stderr)
		}
	}
	if fixture.downloads.Load() != 0 {
		t.Fatalf("the install downloaded before refusing the image-based system")
	}
	// The creating forms, not the preflight's `useradd --help` floor probe.
	if fixture.runner.has("useradd --system") {
		t.Fatalf("the install created the service account on an image-based system; calls: %v", fixture.runner.calls)
	}
}

// nodeEndpointsAt is a client for the node's health and status endpoints
// that a fake serves: it dials the fake's address whatever the request
// names, the way the real client dials the node's socket.
func nodeEndpointsAt(server *httptest.Server) *http.Client {
	address := server.Listener.Addr().String()
	dialer := &net.Dialer{}
	return &http.Client{Transport: &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", address)
		},
	}}
}
