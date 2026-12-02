package installer

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// newSystemInstaller builds a Linux installer over the fake runner with the
// PATH lookup answered: dockerPath is where this machine's PATH finds its
// docker command, empty for a machine without one (the real exec.LookPath
// answers that with exec.ErrNotFound, which the fake mirrors).
func newSystemInstaller(t *testing.T, runner *fakeRunner, dockerPath string) (*Installer, string) {
	t.Helper()
	layout, err := LayoutFor("linux")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	install, err := New(layout, Dependencies{
		Runner: runner,
		FSRoot: root,
		LookPath: func(string) (string, error) {
			if dockerPath == "" {
				return "", &exec.Error{Name: "docker", Err: exec.ErrNotFound}
			}
			return dockerPath, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return install, root
}

// assertExpectedRefusal is the refusal the installer must hand the operator:
// expected, with the code that names it and wording carrying every fragment
// named.
func assertExpectedRefusal(t *testing.T, err error, code string, wants ...string) {
	t.Helper()
	var failure *Failure
	if !errors.As(err, &failure) || !failure.Expected || failure.Code != code {
		t.Fatalf("got %v (%#v), want expected failure %s", err, err, code)
	}
	for _, want := range wants {
		if !strings.Contains(failure.Message, want) {
			t.Fatalf("the refusal does not name %q: %s", want, failure.Message)
		}
	}
}

func TestRefuseUnsupportedSystemRefusesDockerResolvedUnderSnap(t *testing.T) {
	runner := newFakeRunner()
	install, _ := newSystemInstaller(t, runner, "/snap/bin/docker")
	err := install.RefuseUnsupportedSystem(context.Background())
	assertExpectedRefusal(t, err, "docker-snap-not-supported",
		"snap", "/var/lib/onprem-ai", "model weights", "distribution's packages", "docker.com", "run the install again")
	// The path is snap's own evidence; no further question is needed.
	if len(runner.callsMatching("snap list")) != 0 {
		t.Fatalf("the docker command under /snap is the answer already: %v", runner.calls)
	}
}

func TestRefuseUnsupportedSystemRefusesDockerLinkedIntoSnap(t *testing.T) {
	runner := newFakeRunner()
	runner.dockerResolvedAs = "/snap/docker/current/bin/docker"
	install, _ := newSystemInstaller(t, runner, "/usr/local/bin/docker")
	err := install.RefuseUnsupportedSystem(context.Background())
	assertExpectedRefusal(t, err, "docker-snap-not-supported")
	if len(runner.callsMatching("readlink -f /usr/local/bin/docker")) != 1 {
		t.Fatalf("the docker command was not resolved through its links: %v", runner.calls)
	}
}

func TestRefuseUnsupportedSystemRefusesTheDockerSnapFromSnapsOwnList(t *testing.T) {
	// Root's PATH often does not name /snap/bin at all, so the docker
	// command being absent proves nothing: snap's list is the answer.
	runner := newFakeRunner()
	runner.snapMissing = false
	runner.snapListAnswer = "Name     Version  Rev    Tracking       Publisher      Notes\ndocker     27.3.1   3198   latest/stable  cloud-platform  classic"
	install, _ := newSystemInstaller(t, runner, "")
	err := install.RefuseUnsupportedSystem(context.Background())
	assertExpectedRefusal(t, err, "docker-snap-not-supported")
	if len(runner.callsMatching("snap list docker")) != 1 {
		t.Fatalf("snap was not asked for its list: %v", runner.calls)
	}
}

func TestRefuseUnsupportedSystemNamesTheSnapRefusalBeforeTheImageOne(t *testing.T) {
	// Both refusals fire on a snap-docker CoreOS; the message must name the
	// machine's kind, not a partial reading of it.
	runner := newFakeRunner()
	install, root := newSystemInstaller(t, runner, "/snap/bin/docker")
	if err := os.MkdirAll(filepath.Join(root, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "run", "ostree-booted"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	err := install.RefuseUnsupportedSystem(context.Background())
	assertExpectedRefusal(t, err, "docker-snap-not-supported")
}

func TestRefuseUnsupportedSystemAcceptsAMachineWithoutSnapd(t *testing.T) {
	// The genuine negative: no snap command is no snapd and no snap Docker.
	runner := newFakeRunner()
	install, _ := newSystemInstaller(t, runner, "/usr/bin/docker")
	if err := install.RefuseUnsupportedSystem(context.Background()); err != nil {
		t.Fatalf("a machine without snapd is a plain machine: %v", err)
	}
	if len(runner.callsMatching("snap list docker")) != 1 {
		t.Fatalf("snap was not asked (the negative must come from the machine): %v", runner.calls)
	}
}

func TestRefuseUnsupportedSystemAcceptsASnapdMachineWhoseListHoldsNoDocker(t *testing.T) {
	// The other genuine negative: snapd itself answered that no snap named
	// docker is installed, in each wording snapd has used.
	for _, refusal := range []string{
		"error: no installed snaps matching \"docker\"",
		"error: no matching snaps installed",
	} {
		runner := newFakeRunner()
		runner.snapMissing = false
		runner.snapListRefuses = refusal
		install, _ := newSystemInstaller(t, runner, "/usr/bin/docker")
		if err := install.RefuseUnsupportedSystem(context.Background()); err != nil {
			t.Fatalf("snapd answered no in its own words (%s), and the install read it as a failure: %v", refusal, err)
		}
	}
}

func TestRefuseUnsupportedSystemDoesNotReadADockerComposeSnapAsDocker(t *testing.T) {
	// `snap list docker` matches by pattern; the rows have to be read.
	runner := newFakeRunner()
	runner.snapMissing = false
	runner.snapListAnswer = "Name             Version  Rev    Tracking       Publisher   Notes\ndocker-compose     1.29.2   67     latest/stable  canonical*  -"
	install, _ := newSystemInstaller(t, runner, "/usr/bin/docker")
	if err := install.RefuseUnsupportedSystem(context.Background()); err != nil {
		t.Fatalf("a docker-compose snap is not a Docker snap: %v", err)
	}
}

func TestRefuseUnsupportedSystemStopsWhenSnapdIsPresentButDoesNotAnswer(t *testing.T) {
	// snapd installed and not running is snap present and failing: not a
	// negative. The install stops with snap's own words (CLAUDE.md error
	// transparency; the same rule as the unanswered docker info in L6).
	runner := newFakeRunner()
	runner.snapMissing = false
	runner.snapListRefuses = `error: cannot list snaps: cannot communicate with server: Get "http://localhost/v2/snaps": dial unix /run/snapd.socket: connect: no such file or directory`
	install, _ := newSystemInstaller(t, runner, "/usr/bin/docker")
	err := install.RefuseUnsupportedSystem(context.Background())
	assertExpectedRefusal(t, err, "snap-not-answering",
		"cannot communicate with server", "snapd", "run the install again")
}

func TestRefuseUnsupportedSystemDecidesWithoutReadlink(t *testing.T) {
	// readlink missing decides nothing by itself: the raw path was checked
	// and snap's own list still answers. With no snapd the machine is plain.
	runner := newFakeRunner()
	runner.readlinkMissing = true
	install, _ := newSystemInstaller(t, runner, "/usr/bin/docker")
	if err := install.RefuseUnsupportedSystem(context.Background()); err != nil {
		t.Fatalf("a machine without readlink is still answerable: %v", err)
	}
	if len(runner.callsMatching("snap list docker")) != 1 {
		t.Fatalf("the answer must still come from snap: %v", runner.calls)
	}
}

func TestRefuseUnsupportedSystemRefusesAnOstreeSystem(t *testing.T) {
	runner := newFakeRunner()
	install, root := newSystemInstaller(t, runner, "/usr/bin/docker")
	if err := os.MkdirAll(filepath.Join(root, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "run", "ostree-booted"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	err := install.RefuseUnsupportedSystem(context.Background())
	assertExpectedRefusal(t, err, "image-based-system-not-supported",
		"/opt", "/etc", "image updates", "not supported yet")
	if len(runner.callsMatching("bootc")) != 0 {
		t.Fatalf("the ostree marker is the answer already: %v", runner.calls)
	}
}

func TestRefuseUnsupportedSystemRefusesABootcSystemBootedFromAnImage(t *testing.T) {
	runner := newFakeRunner()
	runner.bootcMissing = false
	runner.bootcStatusAnswer = `{"type":"BootcHost","status":{"booted":{"image":{"image":"ostree-image-signed:docker://quay.io/fedora/fedora-coreos:42"}}}}`
	install, _ := newSystemInstaller(t, runner, "/usr/bin/docker")
	err := install.RefuseUnsupportedSystem(context.Background())
	assertExpectedRefusal(t, err, "image-based-system-not-supported")
	if len(runner.callsMatching("bootc status --json")) != 1 {
		t.Fatalf("bootc was not asked for its status: %v", runner.calls)
	}
}

func TestRefuseUnsupportedSystemAcceptsAClassicMachine(t *testing.T) {
	// Both genuine negatives at once: no /run/ostree-booted under the root
	// and no bootc command on the PATH.
	runner := newFakeRunner()
	install, _ := newSystemInstaller(t, runner, "/usr/bin/docker")
	if err := install.RefuseUnsupportedSystem(context.Background()); err != nil {
		t.Fatalf("a classic machine must pass: %v", err)
	}
}

func TestRefuseUnsupportedSystemAcceptsABootcToolThatReportsNoBootedImage(t *testing.T) {
	// The bootc command installed but nothing booted from an image: the
	// status answers it, twice over — booted null, and bootc's own words.
	runner := newFakeRunner()
	runner.bootcMissing = false
	runner.bootcStatusAnswer = `{"type":"BootcHost","status":{"booted":null}}`
	install, _ := newSystemInstaller(t, runner, "/usr/bin/docker")
	if err := install.RefuseUnsupportedSystem(context.Background()); err != nil {
		t.Fatalf("bootc reported no booted image and the install read it as one: %v", err)
	}

	runner = newFakeRunner()
	runner.bootcMissing = false
	runner.bootcRefuses = "Error: Loading sysroot: System not booted via bootc"
	install, _ = newSystemInstaller(t, runner, "/usr/bin/docker")
	if err := install.RefuseUnsupportedSystem(context.Background()); err != nil {
		t.Fatalf("bootc said it is not booted via bootc and the install read it as a failure: %v", err)
	}
}

func TestRefuseUnsupportedSystemStopsWhenBootcDoesNotAnswer(t *testing.T) {
	// bootc present and failing for its own reasons (a real failure mode of
	// booted image systems) is not a negative: stop with bootc's own words.
	runner := newFakeRunner()
	runner.bootcMissing = false
	runner.bootcRefuses = "error: Computing status: Rollback deployment: Reading deployment metadata: Missing base image ref ostree/container/blob/sha256_3A_0b11f38bc7a3"
	install, _ := newSystemInstaller(t, runner, "/usr/bin/docker")
	err := install.RefuseUnsupportedSystem(context.Background())
	assertExpectedRefusal(t, err, "bootc-not-answering",
		"Missing base image ref", "sudo bootc status", "not supported yet")
}

func TestRefuseUnsupportedSystemStopsWhenBootcAnswersUnreadably(t *testing.T) {
	// An exit 0 with no readable status is not a negative either.
	runner := newFakeRunner()
	runner.bootcMissing = false
	runner.bootcStatusAnswer = "not a status"
	install, _ := newSystemInstaller(t, runner, "/usr/bin/docker")
	err := install.RefuseUnsupportedSystem(context.Background())
	assertExpectedRefusal(t, err, "bootc-not-answering")
}

func TestRefuseUnsupportedSystemAsksNothingOnMacOS(t *testing.T) {
	layout, err := LayoutFor("darwin")
	if err != nil {
		t.Fatal(err)
	}
	runner := newFakeRunner()
	install, err := New(layout, Dependencies{Runner: runner, FSRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := install.RefuseUnsupportedSystem(context.Background()); err != nil {
		t.Fatalf("macOS has no snap, no ostree and no bootc: %v", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("the machine-kind probe ran its Linux questions on macOS: %v", runner.calls)
	}
}
