package installer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// fakeRunner replays the external commands the installer issues. It is a
// file-backed model of the directory service (records with attribute
// lines, occupied uids) and a scripted launchd/systemd, and it logs every
// call so tests assert the sequence, never the timing.
type fakeRunner struct {
	mu       sync.Mutex
	calls    []string
	records  map[string][]string // dscl record path -> attribute lines
	occupied map[int]bool        // uids dscl -search answers for
	// loseWrites replays macOS 26.4.1: attribute creates exit 0 and never
	// persist.
	loseWrites bool
	// stubbornID refuses to resolve the account however complete the record.
	stubbornID bool
	// launchdLoaded keeps `launchctl print` answering, so the teardown poll
	// runs its full course.
	launchdLoaded     bool
	bootstrapRefuses  bool
	kickstartRefuses  bool
	systemctlRefuses  bool
	systemdVersion    string
	linuxUsers        map[string]bool
	linuxGroups       map[string]bool
	serviceActive     bool
	noUseradd         bool
	journal           string
	swVersProduct     string
	swVersBuild       string
	uname             string
	nextLinuxUserFail string
	// dockerSecurityOptions is what `docker info --format` answers for the
	// daemon's SecurityOptions; dockerInfoFails replays a daemon that does
	// not answer at all.
	dockerSecurityOptions string
	dockerInfoFails       bool
	// dockerMissing replays a machine with no docker command at all.
	dockerMissing bool
	// podmanPresent says whether the machine the fake replays has a podman
	// command.
	podmanPresent bool
	// semanageMissing replays a distribution that provides no policy
	// administration tool: the error is the one the exec layer returns for
	// that, so the installer names the missing package rather than call it
	// a refusal.
	semanageMissing bool
	// semanageRefuses replays the tool present but failing on its own
	// policy store, for every action; semanageWriteRefuses lets the listing
	// answer and refuses only the changes.
	semanageRefuses      bool
	semanageWriteRefuses bool
	// semanageAddRefusesExisting replays semanage up to 3.6, which refuses
	// to add a rule that is already recorded; from 3.7 on an add of an
	// existing rule modifies it and succeeds.
	semanageAddRefusesExisting bool
	// fileContextRules are the persistent local rules on the machine, spec
	// to label type, and restoreconFails refuses to apply a rule to what
	// exists.
	fileContextRules map[string]string
	restoreconFails  bool
	// snapMissing replays a machine with no snap command at all (no snapd):
	// the genuine negative of the snap check. snapListAnswer is what
	// `snap list docker` prints when it succeeds, and snapListRefuses makes
	// it fail with those words instead.
	snapMissing     bool
	snapListAnswer  string
	snapListRefuses string
	// readlinkMissing replays a machine without the readlink tool, and
	// dockerResolvedAs names what `readlink -f` answers for the docker
	// command: the resolved end of its symlink chain.
	readlinkMissing  bool
	dockerResolvedAs string
	// bootcMissing replays a machine without the bootc command: the genuine
	// negative of the image-system check. bootcStatusAnswer is what
	// `bootc status --json` prints when it succeeds, and bootcRefuses makes
	// it fail with those words.
	bootcMissing      bool
	bootcStatusAnswer string
	bootcRefuses      string
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{
		records:        map[string][]string{},
		occupied:       map[int]bool{},
		linuxUsers:     map[string]bool{},
		linuxGroups:    map[string]bool{},
		systemdVersion: "systemd 252 (252.22-1~deb12u1)",
		swVersProduct:  "26.4.1",
		swVersBuild:    "25E253",
		uname:          "24.4.0",
		// A plain classic machine holds no snap daemon and no bootc: the
		// genuine negatives. The machine-kind tests replace these when the
		// machine they replay has either.
		snapMissing:  true,
		bootcMissing: true,
	}
}

func (r *fakeRunner) callsMatching(prefix string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var matched []string
	for _, call := range r.calls {
		if strings.HasPrefix(call, prefix) {
			matched = append(matched, call)
		}
	}
	return matched
}

func (r *fakeRunner) hasAttribute(record, attribute string) bool {
	for _, line := range r.records[record] {
		if strings.HasPrefix(line, attribute+":") {
			return true
		}
	}
	return false
}

func (r *fakeRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	switch name {
	case "dscl":
		return r.dscl(args)
	case "id":
		if len(args) == 2 && args[0] == "-u" {
			if args[1] == "_onprem-ai" {
				if !r.stubbornID && r.hasAttribute(macOSRecord, "UniqueID") {
					for _, line := range r.records[macOSRecord] {
						if strings.HasPrefix(line, "UniqueID: ") {
							return strings.TrimPrefix(line, "UniqueID: "), nil
						}
					}
				}
				return "id: _onprem-ai: no such user", errors.New("exit status 1")
			}
			if r.linuxUsers[args[1]] {
				return "998", nil
			}
			return "id: '" + args[1] + "': no such user", errors.New("exit status 1")
		}
	case "getent":
		if len(args) == 2 && args[0] == "group" && r.linuxGroups[args[1]] {
			return args[1] + ":x:998:", nil
		}
		return "", errors.New("exit status 2")
	case "groupadd":
		r.linuxGroups[args[len(args)-1]] = true
		return "", nil
	case "userdel":
		delete(r.linuxUsers, args[len(args)-1])
		return "", nil
	case "groupdel":
		delete(r.linuxGroups, args[len(args)-1])
		return "", nil
	case "useradd":
		if len(args) == 1 && args[0] == "--help" {
			if r.noUseradd {
				return "", errors.New("executable file not found in $PATH")
			}
			return "Usage: useradd [options] LOGIN", nil
		}
		if r.nextLinuxUserFail != "" {
			return r.nextLinuxUserFail, errors.New("exit status 9")
		}
		r.linuxUsers[args[len(args)-1]] = true
		return "", nil
	case "restorecon":
		if r.restoreconFails {
			return "restorecon: could not set up restore handle: Permission denied", errors.New("exit status 2")
		}
		return "", nil
	case "docker":
		if r.dockerMissing {
			return "", &exec.Error{Name: "docker", Err: exec.ErrNotFound}
		}
		if r.dockerInfoFails {
			return "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?",
				errors.New("exit status 1")
		}
		return r.dockerSecurityOptions, nil
	case "podman":
		if !r.podmanPresent {
			return "", &exec.Error{Name: "podman", Err: exec.ErrNotFound}
		}
		return "podman version 5.2.0", nil
	case "readlink":
		if r.readlinkMissing {
			return "", &exec.Error{Name: "readlink", Err: exec.ErrNotFound}
		}
		if r.dockerResolvedAs != "" {
			return r.dockerResolvedAs, nil
		}
		// A plain machine resolves its paths to themselves.
		return args[len(args)-1], nil
	case "snap":
		if r.snapMissing {
			return "", &exec.Error{Name: "snap", Err: exec.ErrNotFound}
		}
		if r.snapListRefuses != "" {
			return r.snapListRefuses, errors.New("exit status 1")
		}
		return r.snapListAnswer, nil
	case "bootc":
		if r.bootcMissing {
			return "", &exec.Error{Name: "bootc", Err: exec.ErrNotFound}
		}
		if r.bootcRefuses != "" {
			return r.bootcRefuses, errors.New("exit status 1")
		}
		return r.bootcStatusAnswer, nil
	case "semanage":
		return r.semanage(args)
	case "systemd-tmpfiles":
		return "", nil
	case "chown":
		if strings.Contains(args[len(args)-2], "_no_such_") {
			return "chown: _no_such_user:staff: illegal user name", errors.New("exit status 1")
		}
		return "", nil
	case "launchctl":
		switch args[0] {
		case "bootout", "enable", "disable":
			return "", nil
		case "print":
			if r.launchdLoaded {
				return "system/ai.onprem.inference-node = { ... }", nil
			}
			return "Could not find service", errors.New("exit status 113")
		case "bootstrap":
			if r.bootstrapRefuses {
				return "Bootstrap failed: 5: Input/output error", errors.New("exit status 5")
			}
			return "", nil
		case "kickstart":
			if r.kickstartRefuses {
				return "Could not kickstart service: 2: No such process", errors.New("exit status 2")
			}
			return "", nil
		}
	case "systemctl":
		if len(args) == 1 && args[0] == "--version" {
			if r.systemdVersion == "" {
				return "", errors.New("executable file not found in $PATH")
			}
			return r.systemdVersion + "\n+PAM +AUDIT", nil
		}
		if args[0] == "is-active" {
			if r.serviceActive {
				return "", nil
			}
			return "", errors.New("exit status 3")
		}
		if r.systemctlRefuses {
			return "Failed to enable unit: Unit onprem-ai-inference-node.service does not exist.", errors.New("exit status 1")
		}
		return "", nil
	case "journalctl":
		return r.journal, nil
	case "sw_vers":
		if args[0] == "-productVersion" {
			return r.swVersProduct, nil
		}
		return r.swVersBuild, nil
	case "uname":
		return r.uname, nil
	case "log":
		return "2026-09-22 01:00:00 onprem-ai: refused", nil
	}
	return "fake runner: unsupported command " + name, errors.New("exit status 2")
}

// semanage replays the persistent file-context rules in the tool's own
// words, taken from its sources (python/semanage/seobject.py): the local
// list prints one rule per line, the spec padded to a column, the file type
// and the label; an add of a recorded rule prints "already defined" (up to
// 3.6 refusing, from 3.7 on modifying it and succeeding); a delete of a rule
// that is not recorded fails with "ValueError: File context for <spec> is
// not defined". A machine without the package answers with the exec error
// for that, which is the fact the installer's operator message turns on.
func (r *fakeRunner) semanage(args []string) (string, error) {
	if r.semanageMissing {
		return "", &exec.Error{Name: "semanage", Err: exec.ErrNotFound}
	}
	if r.semanageRefuses {
		return "SELinux policy is not managed or store cannot be accessed.", errors.New("exit status 1")
	}
	if len(args) == 4 && args[1] == "-l" && args[2] == "-C" && args[3] == "-n" {
		specs := make([]string, 0, len(r.fileContextRules))
		for spec := range r.fileContextRules {
			specs = append(specs, spec)
		}
		sort.Strings(specs)
		lines := make([]string, 0, len(specs))
		for _, spec := range specs {
			lines = append(lines, fmt.Sprintf("%-50s %-18s system_u:object_r:%s:s0 ", spec, "all files", r.fileContextRules[spec]))
		}
		return strings.Join(lines, "\n"), nil
	}
	if r.semanageWriteRefuses {
		return "ValueError: Could not commit semanage transaction: Read-only file system", errors.New("exit status 1")
	}
	spec := args[len(args)-1]
	if r.fileContextRules == nil {
		r.fileContextRules = map[string]string{}
	}
	switch args[1] {
	case "-a":
		if _, recorded := r.fileContextRules[spec]; recorded {
			if r.semanageAddRefusesExisting {
				return "ValueError: File context for " + spec + " already defined", errors.New("exit status 1")
			}
			r.fileContextRules[spec] = args[3]
			return "File context for " + spec + " already defined, modifying instead", nil
		}
		r.fileContextRules[spec] = args[3]
		return "", nil
	case "-m":
		if _, recorded := r.fileContextRules[spec]; !recorded {
			return "ValueError: File context for " + spec + " is not defined", errors.New("exit status 1")
		}
		r.fileContextRules[spec] = args[3]
		return "", nil
	case "-d":
		if _, recorded := r.fileContextRules[spec]; !recorded {
			return "ValueError: File context for " + spec + " is not defined", errors.New("exit status 1")
		}
		delete(r.fileContextRules, spec)
		return "", nil
	}
	return "mock semanage: unsupported", errors.New("exit status 2")
}

func (r *fakeRunner) dscl(args []string) (string, error) {
	var sub string
	var rest []string
	for index, arg := range args {
		if arg == "-read" || arg == "-search" || arg == "-create" {
			sub, rest = arg, args[index+1:]
			break
		}
	}
	switch sub {
	case "-read":
		lines, exists := r.records[rest[0]]
		if !exists {
			return "<dscl_cmd> DS Error: -14136 (eDSRecordNotFound)", errors.New("exit status 56")
		}
		if len(rest) == 1 {
			return strings.Join(lines, "\n"), nil
		}
		var out []string
		found := false
		for _, line := range lines {
			if strings.HasPrefix(line, rest[1]+":") {
				found = true
				out = append(out, line)
				continue
			}
			if found && strings.HasPrefix(line, " ") {
				out = append(out, line)
				continue
			}
			if found {
				break
			}
		}
		if !found {
			return "No such key: " + rest[1], nil
		}
		return strings.Join(out, "\n"), nil
	case "-search":
		uid, _ := strconv.Atoi(rest[2])
		if r.occupied[uid] {
			return fmt.Sprintf("mockuser\t\tUniqueID = (\n    %d\n)", uid), nil
		}
		return "", nil
	case "-create":
		if len(rest) == 1 {
			if _, exists := r.records[rest[0]]; exists {
				return "record already exists", errors.New("exit status 1")
			}
			r.records[rest[0]] = nil
			return "", nil
		}
		if r.loseWrites {
			return "", nil
		}
		r.records[rest[0]] = append(r.records[rest[0]], rest[1]+": "+rest[2])
		return "", nil
	}
	return "mock dscl: unsupported", errors.New("exit status 2")
}

func newTestInstaller(t *testing.T, goos string, runner *fakeRunner) (*Installer, Layout, string) {
	t.Helper()
	layout, err := LayoutFor(goos)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	var said bytes.Buffer
	install, err := New(layout, Dependencies{
		Runner:   runner,
		Say:      func(format string, args ...any) { fmt.Fprintf(&said, format+"\n", args...) },
		Sleep:    func(context.Context, time.Duration) error { return nil },
		FSRoot:   root,
		LookPath: dockerOnlyPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	return install, layout, root
}

func TestLayoutForRefusesAnUnsupportedOperatingSystem(t *testing.T) {
	_, err := LayoutFor("plan9")
	var failure *Failure
	if !errors.As(err, &failure) || !failure.Expected || !strings.Contains(failure.Message, "plan9") {
		t.Fatalf("LayoutFor(plan9) = %v, want an expected refusal naming the system", err)
	}
}

// TestRootProgramPathsPutEachFileInTheTreeOfItsOwner is the layout rule of
// docs/architecture/inference-node-root-program-updates.md read against L1: the
// request the inference node writes lives in a tree it owns, and the answer and the
// record root writes live where the service account may not write. The paths are the
// ones the design names, so they are asserted exactly: the inference node's updater
// and the root updater find each other through them and through nothing else.
func TestRootProgramPathsPutEachFileInTheTreeOfItsOwner(t *testing.T) {
	linux, err := LayoutFor("linux")
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		linux.RootProgramsRequestFile:    "/var/lib/onprem-ai/inference-node/root-programs/request.json",
		linux.RootProgramsResultFile:     "/run/onprem-ai/root-programs-result.json",
		linux.RootProgramsRecordFile:     "/var/lib/onprem-ai/root-programs.json",
		linux.RootProgramsCacheDirectory: "/var/cache/onprem-ai/root-programs",
	} {
		if path != want {
			t.Fatalf("a root program path = %q, want %q", path, want)
		}
	}
	if !strings.HasPrefix(linux.RootProgramsRequestFile, linux.DataDirectory+"/") {
		t.Fatalf("the request %s is not in the data directory %s the service account owns and writes",
			linux.RootProgramsRequestFile, linux.DataDirectory)
	}
	if filepath.Dir(linux.RootProgramsResultFile) != linux.RuntimeDirectory {
		t.Fatalf("the answer %s is not in the runtime directory %s that root owns and the service group reads",
			linux.RootProgramsResultFile, linux.RuntimeDirectory)
	}
	if filepath.Dir(linux.RootProgramsRecordFile) != linux.StateRoot {
		t.Fatalf("the record %s is not directly in root's state directory %s",
			linux.RootProgramsRecordFile, linux.StateRoot)
	}
	// What the root updater downloads to install from is its own, beside the
	// inference node's cache and never inside it: a program running as root reads
	// and writes that tree, and L1 allows it to hand a file to a service account
	// only in the one direction of an answer the requester reads back.
	if filepath.Dir(linux.RootProgramsCacheDirectory) != filepath.Dir(linux.CacheDirectory) {
		t.Fatalf("the root updater's cache %s is not beside the inference node's %s, in the shared directory the "+
			"uninstall prunes when empty", linux.RootProgramsCacheDirectory, linux.CacheDirectory)
	}
	for _, tree := range linux.ServiceOwnedTrees() {
		for _, path := range []string{linux.RootProgramsResultFile, linux.RootProgramsRecordFile, linux.RootProgramsCacheDirectory} {
			if strings.HasPrefix(path, tree+"/") {
				t.Fatalf("%s is inside the tree the service account owns (%s); a file root writes there is the ownership handover L1 forbids",
					path, tree)
			}
		}
	}

	macOS, err := LayoutFor("darwin")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{macOS.RootProgramsRequestFile, macOS.RootProgramsResultFile, macOS.RootProgramsRecordFile,
		macOS.RootProgramsCacheDirectory} {
		if path != "" {
			t.Fatalf("the macOS layout names the root program path %q; macOS installs no program that runs as root, so it has no request to make, no answer to read, no release to record, and nothing to download one into", path)
		}
	}
}

func TestMacOSAccountIsCreatedBareThenOneAttributePerCall(t *testing.T) {
	runner := newFakeRunner()
	install, _, _ := newTestInstaller(t, "darwin", runner)
	if err := install.EnsureServiceAccount(context.Background()); err != nil {
		t.Fatalf("EnsureServiceAccount() error = %v", err)
	}
	creates := runner.callsMatching("dscl . -create")
	if len(creates) == 0 || creates[0] != "dscl . -create /Users/_onprem-ai" {
		t.Fatalf("the record was not created bare first: %v", creates)
	}
	for _, attribute := range []string{"UniqueID: 200", "PrimaryGroupID: 20", "RealName: onprem.ai inference node", "Password: *", "UserShell: /usr/bin/false"} {
		found := false
		for _, line := range runner.records[macOSRecord] {
			if line == attribute {
				found = true
			}
		}
		if !found {
			t.Fatalf("the record lacks %q: %v", attribute, runner.records[macOSRecord])
		}
	}
}

func TestMacOSAccountSilentAttributeLossIsADefectNamingTheRecovery(t *testing.T) {
	runner := newFakeRunner()
	runner.loseWrites = true
	install, _, _ := newTestInstaller(t, "darwin", runner)
	err := install.EnsureServiceAccount(context.Background())
	var failure *Failure
	if !errors.As(err, &failure) || failure.Expected {
		t.Fatalf("a lost write must be a defect, got %v", err)
	}
	for _, want := range []string{"UniqueID", "entry 1", macOSRecovery} {
		if !strings.Contains(failure.Message, want) {
			t.Fatalf("the silent-loss message lacks %q: %s", want, failure.Message)
		}
	}
}

func TestMacOSUIDSearchStepsPastOccupiedNumbersAndStopsAt499(t *testing.T) {
	runner := newFakeRunner()
	runner.occupied[200], runner.occupied[201], runner.occupied[202] = true, true, true
	install, _, _ := newTestInstaller(t, "darwin", runner)
	uid, err := install.nextMacOSSystemUID(context.Background(), 200)
	if err != nil || uid != 203 {
		t.Fatalf("nextMacOSSystemUID = %d, %v; want 203", uid, err)
	}
	for candidate := 200; candidate <= 499; candidate++ {
		runner.occupied[candidate] = true
	}
	_, err = install.nextMacOSSystemUID(context.Background(), 200)
	var failure *Failure
	if !errors.As(err, &failure) || !strings.Contains(failure.Message, "200-499") {
		t.Fatalf("an exhausted range must fail naming the range, got %v", err)
	}
}

func TestMacOSIncompleteRecordIsCompletedNeverRecreated(t *testing.T) {
	runner := newFakeRunner()
	runner.records[macOSRecord] = []string{"RealName: onprem.ai inference node"}
	install, _, _ := newTestInstaller(t, "darwin", runner)
	if err := install.EnsureServiceAccount(context.Background()); err != nil {
		t.Fatalf("EnsureServiceAccount() error = %v", err)
	}
	if bare := runner.callsMatching("dscl . -create /Users/_onprem-ai"); len(bare) > 0 && bare[0] == "dscl . -create /Users/_onprem-ai" {
		t.Fatalf("an existing record was recreated: %v", bare)
	}
	if !runner.hasAttribute(macOSRecord, "UniqueID") || !runner.hasAttribute(macOSRecord, "PrimaryGroupID") {
		t.Fatalf("the incomplete record was not completed: %v", runner.records[macOSRecord])
	}
	if rewrites := runner.callsMatching("dscl . -create /Users/_onprem-ai RealName"); len(rewrites) != 0 {
		t.Fatalf("an already-present attribute was rewritten: %v", rewrites)
	}
}

func TestMacOSUnresolvableAccountIsADefectCarryingTheRecordState(t *testing.T) {
	runner := newFakeRunner()
	runner.stubbornID = true
	install, _, _ := newTestInstaller(t, "darwin", runner)
	err := install.EnsureServiceAccount(context.Background())
	var failure *Failure
	if !errors.As(err, &failure) || failure.Expected {
		t.Fatalf("an unresolvable account must be a defect, got %v", err)
	}
	for _, want := range []string{"does not resolve as a user", "RealName:", macOSRecovery} {
		if !strings.Contains(failure.Message, want) {
			t.Fatalf("the unresolvable-account message lacks %q: %s", want, failure.Message)
		}
	}
	if polls := runner.callsMatching("id -u _onprem-ai"); len(polls) < 10 {
		t.Fatalf("the resolvability poll ran %d times, want the full 10", len(polls))
	}
}

func TestDsclAttributePresentParsesOutputNotExitCode(t *testing.T) {
	runner := newFakeRunner()
	runner.records[macOSRecord] = []string{"UniqueID: 250", "NFSHomeDirectory:", " /first", " /second"}
	install, _, _ := newTestInstaller(t, "darwin", runner)
	ctx := context.Background()
	if !install.dsclAttributePresent(ctx, "UniqueID") {
		t.Fatal("a present attribute was not found")
	}
	if install.dsclAttributePresent(ctx, "Bogus") {
		t.Fatal("a missing attribute dscl reports with exit 0 was counted present")
	}
	if !install.dsclAttributePresent(ctx, "NFSHomeDirectory") {
		t.Fatal("a multi-line value was not counted present")
	}
}

func TestLinuxAccountCreatesTheGroupExplicitlyAndVerifiesBoth(t *testing.T) {
	runner := newFakeRunner()
	install, _, _ := newTestInstaller(t, "linux", runner)
	if err := install.EnsureServiceAccount(context.Background()); err != nil {
		t.Fatalf("EnsureServiceAccount() error = %v", err)
	}
	if adds := runner.callsMatching("groupadd --system"); len(adds) != 2 || adds[0] != "groupadd --system onprem-ai" ||
		adds[1] != "groupadd --system onprem-ai-readers" {
		t.Fatalf("groupadd calls = %v, want the service group, then the reader group", adds)
	}
	// Both exist now: a second run creates neither again.
	if err := install.EnsureServiceAccount(context.Background()); err != nil {
		t.Fatalf("a second EnsureServiceAccount() error = %v", err)
	}
	if adds := runner.callsMatching("groupadd"); len(adds) != 2 {
		t.Fatalf("groupadd calls after a second run = %v, want the two of the first", adds)
	}
	useradds := runner.callsMatching("useradd --system")
	if len(useradds) != 1 || !strings.Contains(useradds[0], "--gid onprem-ai") {
		t.Fatalf("useradd must name the group explicitly: %v", useradds)
	}
	runner.nextLinuxUserFail = "useradd: UID 998 is not unique"
	runner.linuxUsers = map[string]bool{}
	err := install.EnsureServiceAccount(context.Background())
	var failure *Failure
	if !errors.As(err, &failure) || !strings.Contains(failure.Message, "UID 998 is not unique") {
		t.Fatalf("useradd's own reason must travel: %v", err)
	}
}

func TestLinuxPreflightNamesTheFloorAndTheBusyboxGap(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*fakeRunner)
		wantIn  string
		defectp bool
	}{
		{"no systemctl", func(r *fakeRunner) { r.systemdVersion = "" }, "systemctl is not present", false},
		{"below the floor", func(r *fakeRunner) { r.systemdVersion = "systemd 219" }, "systemd 219", false},
		{"unreadable version", func(r *fakeRunner) { r.systemdVersion = "systemd" }, "cannot be checked", true},
		{"busybox", func(r *fakeRunner) { r.noUseradd = true }, "entry 7", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := newFakeRunner()
			tc.mutate(runner)
			install, _, _ := newTestInstaller(t, "linux", runner)
			err := install.LinuxPreflight(context.Background())
			var failure *Failure
			if !errors.As(err, &failure) || !strings.Contains(failure.Message, tc.wantIn) || failure.Expected == tc.defectp {
				t.Fatalf("LinuxPreflight() = %v, want %q with expected=%v", err, tc.wantIn, !tc.defectp)
			}
		})
	}
	install, _, _ := newTestInstaller(t, "linux", newFakeRunner())
	if err := install.LinuxPreflight(context.Background()); err != nil {
		t.Fatalf("a supported system failed the preflight: %v", err)
	}
}

func TestServiceDirectoriesGiveOnlyTheEmptyTopDirectoryToTheAccount(t *testing.T) {
	runner := newFakeRunner()
	install, layout, root := newTestInstaller(t, "linux", runner)
	// A file root never wrote, already in the data directory: its owner is
	// left alone, never handed over recursively.
	if err := os.MkdirAll(filepath.Join(root, layout.DataDirectory), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := install.EnsureServiceDirectories(context.Background()); err != nil {
		t.Fatalf("EnsureServiceDirectories() error = %v", err)
	}
	for _, directory := range []string{layout.InstallRoot, layout.DataDirectory, layout.CacheDirectory} {
		want := "chown -h onprem-ai:onprem-ai " + filepath.Join(root, directory)
		if len(runner.callsMatching(want)) != 1 {
			t.Fatalf("%s was not given to the service account: %v", directory, runner.callsMatching("chown"))
		}
	}
	for _, call := range runner.callsMatching("chown") {
		if strings.Contains(call, "-R") {
			t.Fatalf("a recursive ownership change ran: %s", call)
		}
	}
	if info, err := os.Stat(filepath.Join(root, layout.DataDirectory)); err != nil || info.Mode().Perm() != 0o750 {
		t.Fatalf("data directory mode = %v (%v), want 0750", info.Mode().Perm(), err)
	}
}

func TestServiceDirectoriesRefuseALinkInTheirPlace(t *testing.T) {
	runner := newFakeRunner()
	install, layout, root := newTestInstaller(t, "linux", runner)
	elsewhere := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, filepath.Dir(layout.CacheDirectory)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(root, layout.CacheDirectory)); err != nil {
		t.Fatal(err)
	}
	err := install.EnsureServiceDirectories(context.Background())
	var failure *Failure
	if !errors.As(err, &failure) || !failure.Expected || !strings.Contains(failure.Message, layout.CacheDirectory) {
		t.Fatalf("EnsureServiceDirectories() = %v, want the expected refusal naming the cache directory", err)
	}
	if len(runner.callsMatching("chown -h onprem-ai:onprem-ai "+filepath.Join(root, layout.CacheDirectory))) != 0 {
		t.Fatal("the link was given to the service account")
	}
}

func TestOwnershipChangeCarriesChownsOwnReason(t *testing.T) {
	runner := newFakeRunner()
	layout, _ := LayoutFor("darwin")
	layout.ServiceAccount = "_no_such_onprem_user_"
	install, err := New(layout, Dependencies{Runner: runner, FSRoot: t.TempDir(), Sleep: func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	err = install.EnsureServiceDirectories(context.Background())
	var failure *Failure
	if !errors.As(err, &failure) || !strings.Contains(failure.Message, "illegal user name") {
		t.Fatalf("chown's own reason must travel: %v", err)
	}
}

func TestConfigurationIsWrittenOnceThenKept(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	applied, err := install.WriteConfiguration([]string{"cp.example.com:8451"}, "", ForwardProxy{})
	if err != nil || !applied {
		t.Fatalf("WriteConfiguration = %v, %v; want applied", applied, err)
	}
	content, _ := os.ReadFile(filepath.Join(root, layout.EnvFile))
	for _, want := range []string{"BOOTSTRAP_CONTROL_PLANE_ADDRESSES=cp.example.com:8451", "CONTAINER_ADMISSION_CONTROL_SOCKET_PATH=", "VMAGENT_EXECUTABLE=/opt/onprem-ai/inference-node/vmagent", "systemctl restart onprem-ai-inference-node",
		"INFERENCE_NODE_CACHE_DIRECTORY=/var/cache/onprem-ai/inference-node", "MACHINE_IDENTITY_FILE=/run/onprem-ai/machine-identity.json"} {
		if !strings.Contains(string(content), want) {
			t.Fatalf("the configuration lacks %q:\n%s", want, content)
		}
	}
	info, _ := os.Stat(filepath.Join(root, layout.EnvFile))
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("configuration mode = %o, want 0600", info.Mode().Perm())
	}
	applied, err = install.WriteConfiguration(nil, "", ForwardProxy{})
	if err != nil || applied {
		t.Fatalf("a second install without an address must keep the file as it is: %v, %v", applied, err)
	}
	again, _ := os.ReadFile(filepath.Join(root, layout.EnvFile))
	if !bytes.Equal(content, again) {
		t.Fatal("the existing configuration was rewritten")
	}
}

// TestANewConfigurationGetsEveryAddressInTheGivenOrder: the addresses of
// several control-plane machines are written comma-separated, the spelling
// the node reads, in the order the operator gave them.
func TestANewConfigurationGetsEveryAddressInTheGivenOrder(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	addresses := []string{"10.0.0.6:8443", "10.0.0.5:443", "[fd00::10]:443"}
	if applied, err := install.WriteConfiguration(addresses, "", ForwardProxy{}); err != nil || !applied {
		t.Fatalf("WriteConfiguration = %v, %v; want applied", applied, err)
	}
	content, _ := os.ReadFile(filepath.Join(root, layout.EnvFile))
	if !strings.Contains(string(content), "\nBOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.6:8443,10.0.0.5:443,[fd00::10]:443\n") {
		t.Fatalf("the configuration lacks every address in the given order:\n%s", content)
	}
}

// TestAnInstallOverAnInstalledNodeAppliesTheOperatorsAddress: an operator
// who passes --control-plane-gateway-address over an installed node states where
// it connects; the address in the file is replaced, every other value
// stays, and the run says once what changed (#124: the run claimed the
// address was applied, then kept the stale one, and the node retried a
// dead address).
func TestAnInstallOverAnInstalledNodeAppliesTheOperatorsAddress(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	path := filepath.Join(root, layout.EnvFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	earlier := "# kept\nBOOTSTRAP_CONTROL_PLANE_ADDRESSES=192.168.0.245:8451\nINFERENCE_NODE_DISPLAY_NAME=___probe___-gpu\n"
	if err := os.WriteFile(path, []byte(earlier), 0o600); err != nil {
		t.Fatal(err)
	}
	var said bytes.Buffer
	install.deps.Say = func(format string, args ...any) { fmt.Fprintf(&said, format+"\n", args...) }
	applied, err := install.WriteConfiguration([]string{"192.168.0.245:443"}, "", ForwardProxy{})
	if err != nil || !applied {
		t.Fatalf("WriteConfiguration = %v, %v; want the address applied", applied, err)
	}
	content, _ := os.ReadFile(path)
	text := string(content)
	if !strings.Contains(text, "BOOTSTRAP_CONTROL_PLANE_ADDRESSES=192.168.0.245:443\n") || strings.Contains(text, ":8451") {
		t.Fatalf("the operator's address must replace the old one:\n%s", text)
	}
	if !strings.HasPrefix(text, "# kept\n") || !strings.Contains(text, "INFERENCE_NODE_DISPLAY_NAME=___probe___-gpu\n") {
		t.Fatalf("every other value must stay as the operator left it:\n%s", text)
	}
	output := said.String()
	if !strings.Contains(output, "Changed the control plane addresses in /etc/onprem-ai/inference-node/config.env from 192.168.0.245:8451 to 192.168.0.245:443") {
		t.Fatalf("the run must name the old and the new address once:\n%s", output)
	}
	if strings.Contains(output, "not applied") {
		t.Fatalf("the run must not contradict itself:\n%s", output)
	}

	said.Reset()
	if _, err := install.WriteConfiguration([]string{"192.168.0.245:443"}, "", ForwardProxy{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(said.String(), "are already 192.168.0.245:443") {
		t.Fatalf("the same address again changes nothing and says so:\n%s", said.String())
	}
}

// TestAnExistingConfigurationGetsTheSettingsItLacks: a configuration file
// an earlier release wrote keeps every value the operator set, and gains
// only the required settings it lacks, so an upgraded node is not left
// with a default that no longer fits (the update cache under a root-owned
// home, the machine identity read from where no unit writes it).
func TestAnExistingConfigurationGetsTheSettingsItLacks(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	path := filepath.Join(root, layout.EnvFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	earlier := "# written by an earlier release\nBOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.1\n" +
		"INFERENCE_NODE_DATA_DIRECTORY=/data/inference-node\nCONTAINER_ADMISSION_CONTROL_SOCKET_PATH=/run/onprem-ai/container-admission-control.sock\n"
	if err := os.WriteFile(path, []byte(earlier), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := install.WriteConfiguration(nil, "", ForwardProxy{}); err != nil {
		t.Fatal(err)
	}
	content, _ := os.ReadFile(path)
	text := string(content)
	if !strings.HasPrefix(text, earlier) {
		t.Fatalf("the operator's values must stay exactly as they were:\n%s", text)
	}
	for _, want := range []string{"INFERENCE_NODE_CACHE_DIRECTORY=/var/cache/onprem-ai/inference-node", "MACHINE_IDENTITY_FILE=/run/onprem-ai/machine-identity.json", "VMAGENT_EXECUTABLE="} {
		if !strings.Contains(text, want) {
			t.Fatalf("the missing setting %q was not added:\n%s", want, text)
		}
	}
	if strings.Count(text, "INFERENCE_NODE_DATA_DIRECTORY=") != 1 || strings.Contains(text, "INFERENCE_NODE_DATA_DIRECTORY=/var/lib") {
		t.Fatalf("a setting the file already has must not be added again or changed:\n%s", text)
	}
	if !strings.Contains(text, "BOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.1\n") {
		t.Fatal("without --control-plane-gateway-address the existing address stays")
	}
}

// TestAMirrorIsWrittenSoLaterUpdatesUseIt: a node installed from a mirror
// downloads its later updates from the same mirror; the default download
// service needs no line.
func TestAMirrorIsWrittenSoLaterUpdatesUseIt(t *testing.T) {
	for _, tc := range []struct {
		baseURL string
		want    bool
	}{
		{"https://mirror.example.internal", true},
		{"https://get.onprem.ai", false},
		// The default before 5.0: the same releases, not a mirror.
		{"https://license.api.onprem.ai", false},
		{"https://license.api.onprem.ai/", false},
		{"", false},
	} {
		install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
		if _, err := install.WriteConfiguration([]string{"10.0.0.1"}, tc.baseURL, ForwardProxy{}); err != nil {
			t.Fatal(err)
		}
		content, _ := os.ReadFile(filepath.Join(root, layout.EnvFile))
		if got := strings.Contains(string(content), "DISTRIBUTION_BASE_URL="); got != tc.want {
			t.Fatalf("base URL %q: DISTRIBUTION_BASE_URL written = %v, want %v:\n%s", tc.baseURL, got, tc.want, content)
		}
	}
}

// TestAnUpdateDropsTheRetiredDefaultDownloadAddress: a configuration a
// release before 5.0 wrote with DISTRIBUTION_BASE_URL naming its default
// loses the line at the next install or update, so the node downloads from
// the current default; a mirror stays.
func TestAnUpdateDropsTheRetiredDefaultDownloadAddress(t *testing.T) {
	for _, tc := range []struct {
		line string
		kept bool
	}{
		{"DISTRIBUTION_BASE_URL=https://license.api.onprem.ai", false},
		{"DISTRIBUTION_BASE_URL=https://license.api.onprem.ai/", false},
		{"DISTRIBUTION_BASE_URL=https://mirror.example.internal", true},
	} {
		install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
		path := filepath.Join(root, layout.EnvFile)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		before := "# the operator's comment\nBOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.1\n" + tc.line + "\nHTTPS_PROXY=http://proxy.invalid:3128\n"
		if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := install.WriteConfiguration(nil, "", ForwardProxy{}); err != nil {
			t.Fatal(err)
		}
		content, _ := os.ReadFile(path)
		text := string(content)
		if got := strings.Contains(text, tc.line+"\n"); got != tc.kept {
			t.Fatalf("%q kept = %v, want %v:\n%s", tc.line, got, tc.kept, text)
		}
		for _, operator := range []string{"# the operator's comment\n", "HTTPS_PROXY=http://proxy.invalid:3128\n", "BOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.1\n"} {
			if !strings.Contains(text, operator) {
				t.Fatalf("the operator's line %q is gone:\n%s", operator, text)
			}
		}
	}
}

func TestMacOSConfigurationCarriesNoAdmissionControlSocket(t *testing.T) {
	install, layout, root := newTestInstaller(t, "darwin", newFakeRunner())
	if _, err := install.WriteConfiguration(nil, "", ForwardProxy{}); err != nil {
		t.Fatal(err)
	}
	content, _ := os.ReadFile(filepath.Join(root, layout.EnvFile))
	if strings.Contains(string(content), "CONTAINER_ADMISSION_CONTROL") {
		t.Fatalf("the macOS configuration names a proxy socket:\n%s", content)
	}
	if !strings.Contains(string(content), "launchctl kickstart -k system/ai.onprem.inference-node") {
		t.Fatalf("the macOS configuration lacks its restart command:\n%s", content)
	}
}

func TestPlistEscapesAHostileAddressAndCarriesTheOperatorsMirror(t *testing.T) {
	install, layout, root := newTestInstaller(t, "darwin", newFakeRunner())
	envPath := filepath.Join(root, layout.EnvFile)
	if err := os.MkdirAll(filepath.Dir(envPath), 0o755); err != nil {
		t.Fatal(err)
	}
	env := "BOOTSTRAP_CONTROL_PLANE_ADDRESSES=cp&one<two>\"three\":8451\n" +
		"INFERENCE_NODE_DATA_DIRECTORY=" + layout.DataDirectory + "\n" +
		"VMAGENT_EXECUTABLE=" + layout.InstallRoot + "/vmagent\n" +
		"DISTRIBUTION_BASE_URL=http://203.0.113.9/mirror\n"
	if err := os.WriteFile(envPath, []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := install.WriteServiceDefinitions(); err != nil {
		t.Fatal(err)
	}
	plistPath := filepath.Join(root, layout.ServiceFile)
	plist, _ := os.ReadFile(plistPath)
	text := string(plist)
	for _, want := range []string{
		"<key>BOOTSTRAP_CONTROL_PLANE_ADDRESSES</key><string>cp&amp;one&lt;two&gt;&quot;three&quot;:8451</string>",
		"<key>DISTRIBUTION_BASE_URL</key><string>http://203.0.113.9/mirror</string>",
		"<key>VMAGENT_EXECUTABLE</key>",
		"<key>StandardOutPath</key>", "<key>StandardErrorPath</key>",
		"<key>UserName</key><string>_onprem-ai</string>",
		"<string>" + layout.CurrentLink() + "/" + ProgramName + "</string>",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("the plist lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "CONTAINER_ADMISSION_CONTROL") {
		t.Fatal("the macOS plist names a proxy socket")
	}
	stripped := strings.NewReplacer("&amp;", "", "&lt;", "", "&gt;", "", "&quot;", "").Replace(text)
	if strings.Contains(stripped, "&") {
		t.Fatal("the plist holds an unescaped ampersand")
	}
	if runtime.GOOS == "darwin" {
		if output, err := exec.CommandContext(context.Background(), "plutil", "-lint", plistPath).CombinedOutput(); err != nil {
			t.Fatalf("plutil -lint refused the plist: %s", output)
		}
	}
}

func TestLinuxUnitsAreWrittenWithTheHelperAndTheRestartAlwaysRule(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	if err := install.WriteServiceDefinitions(); err != nil {
		t.Fatal(err)
	}
	node, _ := os.ReadFile(filepath.Join(root, layout.ServiceFile))
	for _, want := range []string{"User=onprem-ai", "EnvironmentFile=-" + layout.EnvFile, "ExecStart=" + layout.CurrentLink() + "/onprem-ai-node run", "Restart=always",
		"StateDirectory=" + strings.TrimPrefix(layout.DataDirectory, "/var/lib/"), "CacheDirectory=" + strings.TrimPrefix(layout.CacheDirectory, "/var/cache/"), "StateDirectoryMode=0750", "CacheDirectoryMode=0750", "ProtectSystem=full"} {
		if !strings.Contains(string(node), want) {
			t.Fatalf("the node unit lacks %q:\n%s", want, node)
		}
	}
	if strings.Contains(string(node), "ProtectSystem=strict") {
		t.Fatal("the node unit uses ProtectSystem=strict, which would make a moved cached file set directory read-only")
	}
	helper, err := os.Stat(filepath.Join(root, layout.IdentityHelper))
	if err != nil || helper.Mode().Perm()&0o111 == 0 {
		t.Fatalf("the machine-identity helper is missing or not executable: %v", err)
	}
	if !strings.HasPrefix(layout.IdentityHelper, layout.LibexecDirectory+"/") || filepath.Base(layout.LibexecDirectory) != "libexec" {
		t.Fatalf("the helper %s is not in root's program directory named libexec (%s)", layout.IdentityHelper, layout.LibexecDirectory)
	}
	helperText, _ := os.ReadFile(filepath.Join(root, layout.IdentityHelper))
	if !strings.Contains(string(helperText), "chown root:"+layout.ServiceGroup+" ") || strings.Contains(string(helperText), "@SERVICE_GROUP@") {
		t.Fatalf("the helper does not hand its output to the service group:\n%s", helperText)
	}
	identity, _ := os.ReadFile(filepath.Join(root, layout.IdentityUnitFile))
	proxy, _ := os.ReadFile(filepath.Join(root, layout.AdmissionControlUnitFile))
	if !strings.Contains(string(identity), layout.MachineIdentityFile()) || !strings.Contains(string(proxy), "ExecStart="+layout.RootProgram("container-admission-control")+" ") {
		t.Fatalf("the root units do not use root's program directory and runtime directory:\n%s\n%s", identity, proxy)
	}
	if !strings.Contains(string(proxy), "-docker-socket /var/run/docker.sock -container-engine docker\n") {
		t.Fatalf("the admission control's unit does not name the engine whose certs.d it writes:\n%s", proxy)
	}
	for name, unit := range map[string][]byte{"identity": identity, "proxy": proxy} {
		if strings.Contains(string(unit), "\nRuntimeDirectory=") {
			t.Fatalf("the %s unit declares RuntimeDirectory=; the tmpfiles.d rule owns the runtime directory:\n%s", name, unit)
		}
	}
	rule, err := os.ReadFile(filepath.Join(root, layout.TmpfilesFile))
	if err != nil || !strings.Contains(string(rule), "d "+layout.RuntimeDirectory+" 0750 root "+layout.ServiceGroup+" -") {
		t.Fatalf("the tmpfiles.d rule = %q (%v)", rule, err)
	}
	for _, path := range []string{layout.ServiceFile, layout.IdentityHelper, layout.TmpfilesFile} {
		if strings.HasPrefix(path, "/usr/") {
			t.Fatalf("%s is under /usr, which image-based systems mount read-only", path)
		}
	}
}

func TestTheRootProgramUnitsWatchTheRequestAndFallBackToTheKeptVersion(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	if err := install.WriteServiceDefinitions(); err != nil {
		t.Fatal(err)
	}

	read := func(path string) string {
		t.Helper()
		body, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			t.Fatalf("%s was not written: %v", path, err)
		}
		return string(body)
	}

	watcher := read(layout.RootProgramsPathUnitFile)
	for _, want := range []string{
		"PathChanged=" + layout.RootProgramsRequestFile,
		"Unit=onprem-ai-root-programs.service",
		"WantedBy=multi-user.target",
	} {
		if !strings.Contains(watcher, want) {
			t.Fatalf("the unit that watches the request lacks %q, so a written request would start nothing:\n%s", want, watcher)
		}
	}

	updater := read(layout.RootProgramsUnitFile)
	for _, want := range []string{
		"Type=oneshot",
		"User=root",
		"ExecStart=" + layout.RootProgram("update-root-programs"),
		"OnFailure=onprem-ai-root-programs-previous.service",
	} {
		if !strings.Contains(updater, want) {
			t.Fatalf("the root updater's unit lacks %q:\n%s", want, updater)
		}
	}
	// Longer than the two minutes the inference node waits for its answer: a run
	// cut short by the default start timeout answers nothing. It must sit in
	// [Service], where systemd reads it; in [Unit] systemd ignores it.
	_, service, found := strings.Cut(updater, "[Service]")
	if !found || !strings.Contains(service, "\nTimeoutStartSec=5min\n") {
		t.Fatalf("the root updater's unit has no TimeoutStartSec=5min in [Service]:\n%s", updater)
	}
	previous := read(layout.RootProgramsPreviousUnitFile)
	for _, want := range []string{
		"Type=oneshot",
		"User=root",
		"ExecStart=" + layout.PreviousRootProgram("update-root-programs"),
	} {
		if !strings.Contains(previous, want) {
			t.Fatalf("the unit of the kept version lacks %q, which is the version a run that answered nothing falls back to:\n%s",
				want, previous)
		}
	}
	if strings.Contains(unitDirectives(previous), "OnFailure=") {
		t.Fatalf("the kept version names a version to fall back to of its own, which is a loop and not a fallback:\n%s", previous)
	}

	// The run writes these very files, so a sandbox that makes the directory read
	// only would stop the update path itself. The two services that already run as
	// root carry no sandboxing options and these follow them.
	for name, text := range map[string]string{"root updater": updater, "kept version": previous} {
		if strings.Contains(unitDirectives(text), "ProtectSystem=") {
			t.Fatalf("the %s unit sandboxes the file system, which is where this run writes its units and its programs:\n%s", name, text)
		}
	}
	// The tmpfiles.d rule owns the runtime directory; a unit claiming it would have
	// the service manager remove it when that one service stops.
	for name, text := range map[string]string{
		"watcher": watcher, "root updater": updater, "kept version": previous,
	} {
		if strings.Contains(unitDirectives(text), "\nRuntimeDirectory=") {
			t.Fatalf("the %s unit declares RuntimeDirectory=; the tmpfiles.d rule owns the runtime directory:\n%s", name, text)
		}
	}
	if info, err := os.Stat(filepath.Join(root, layout.RootProgramsUnitFile)); err != nil {
		t.Fatal(err)
	} else if mode := info.Mode().Perm(); mode != 0o644 {
		t.Fatalf("the root updater's unit is mode %o, want 0644: the service manager must be able to read it", mode)
	}
}

// unitDirectives is a unit's text with its comment lines dropped: the lines the
// service manager acts on. A comment explaining why some option is absent is not
// that option, and a check that reads comments would fail on the explanation.
func unitDirectives(text string) string {
	var kept []string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

func TestWriteRootServiceUnitsWritesNoUnitForTheInferenceNodesOwnProcess(t *testing.T) {
	// The inference node's own unit belongs to the install, and to the account that
	// runs it. A program running as root that rewrote it could change what that
	// account runs and when it restarts, which is the handover the layout forbids
	// (docs/architecture/inference-node-file-layout.md, L1).
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	if err := install.WriteRootServiceUnits(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{layout.AdmissionControlUnitFile, layout.IdentityUnitFile,
		layout.RootProgramsPathUnitFile, layout.RootProgramsUnitFile, layout.RootProgramsPreviousUnitFile} {
		if _, err := os.Stat(filepath.Join(root, path)); err != nil {
			t.Fatalf("the unit of a service that runs as root, %s, was not written: %v", path, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(root, layout.ServiceFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the inference node's own unit %s was written by the call that runs as root (%v)", layout.ServiceFile, err)
	}
}

func TestTheRootServiceUnitStepsRefuseASystemWithNoServiceThatRunsAsRoot(t *testing.T) {
	// A macOS install has no program that runs as root, and the root updater that
	// asks for these units is not running there either. A step that quietly wrote
	// nothing, or quietly restarted nothing, would look like it worked.
	install, _, _ := newTestInstaller(t, "darwin", newFakeRunner())
	var failure *Failure
	err := install.WriteRootServiceUnits()
	if !errors.As(err, &failure) || !strings.Contains(failure.Message, "darwin") {
		t.Fatalf("WriteRootServiceUnits() on macOS error = %v, want a refusal naming the system", err)
	}
	err = install.ReloadAndRestartRootServices(context.Background())
	if !errors.As(err, &failure) || !strings.Contains(failure.Message, "darwin") {
		t.Fatalf("ReloadAndRestartRootServices() on macOS error = %v, want a refusal naming the system", err)
	}
}

func TestReloadAndRestartRootServicesReloadsBeforeItRestartsAndRestartsOnlyWhatRunsAsRoot(t *testing.T) {
	runner := newFakeRunner()
	install, layout, _ := newTestInstaller(t, "linux", runner)
	if err := install.ReloadAndRestartRootServices(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"systemctl daemon-reload",
		"systemctl restart " + filepath.Base(layout.AdmissionControlUnitFile),
		"systemctl restart " + filepath.Base(layout.IdentityUnitFile),
		// The unit that hands the kdump kernel log to the node runs no program
		// of a release, so an update enables it on every machine that lacks it.
		"systemctl enable --now " + filepath.Base(layout.CrashKernelLogUnitFile),
	}
	calls := runner.callsMatching("systemctl")
	if len(calls) != len(want) {
		t.Fatalf("the service manager was asked %v, want %v", calls, want)
	}
	for index, one := range want {
		if !strings.HasPrefix(calls[index], one) {
			t.Fatalf("the service manager was asked %q where %q was asked for, and the order is the point: a restart before the "+
				"reload restarts what the old units described", calls[index], one)
		}
	}
}

func TestRootProgramsAreInstalledByRenameInRootsDirectory(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	if err := install.InstallRootProgram("container-admission-control", []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := install.InstallRootProgram("container-admission-control", []byte("second")); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(root, layout.RootProgram("container-admission-control")))
	if err != nil || string(body) != "second" {
		t.Fatalf("the program = %q (%v), want the second install", body, err)
	}
	entries, _ := os.ReadDir(filepath.Join(root, layout.LibexecDirectory))
	if len(entries) != 1 {
		t.Fatalf("root's program directory holds %v, want only the program (no staging file left)", entries)
	}
	info, _ := os.Stat(filepath.Join(root, layout.RootProgram("container-admission-control")))
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("the program mode = %o, want 0755", info.Mode().Perm())
	}
}

// TestTheRequestDirectoryIsTheServiceAccountsAndTheRecordDirectoryIsRoots is
// the pair of directories an update that replaces a program running as root
// needs, and the line between them (docs/architecture/inference-node-root-program-updates.md):
// the inference node writes its request, so its directory is the account's, and
// root writes its own record of the installed release, so that directory never
// becomes the account's. The chown is the one the layout allows: the directory,
// non-recursively, while it is still empty.
func TestTheRequestDirectoryIsTheServiceAccountsAndTheRecordDirectoryIsRoots(t *testing.T) {
	runner := newFakeRunner()
	install, layout, root := newTestInstaller(t, "linux", runner)
	if err := install.EnsureRootProgramDirectories(context.Background()); err != nil {
		t.Fatal(err)
	}
	request := filepath.Join(root, layout.RootProgramsRequestDirectory())
	info, err := os.Stat(request)
	if err != nil {
		t.Fatalf("the directory the inference node writes its request into was not created: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("%s is not a directory", request)
	}
	if mode := info.Mode().Perm(); mode != 0o750 {
		t.Fatalf("the request directory is mode %o, want 0750 like the data directory it sits in", mode)
	}
	chowns := runner.callsMatching("chown")
	preparationRequest := filepath.Join(root, layout.DirectoryPreparationRequestDirectory())
	if len(chowns) != 2 || chowns[0] != "chown -h "+layout.ServiceAccount+":"+layout.ServiceGroup+" "+request ||
		chowns[1] != "chown -h "+layout.ServiceAccount+":"+layout.ServiceGroup+" "+preparationRequest {
		t.Fatalf("the ownership set was %v, want only the two empty request directories given to the service account", chowns)
	}
	// Root's record of which release its programs were installed from is what
	// lets a later run refuse a downgrade: a directory the service account could
	// write in would be a downgrade waiting to be arranged.
	recordDirectory := filepath.Join(root, filepath.Dir(layout.RootProgramsRecordFile))
	recordInfo, err := os.Stat(recordDirectory)
	if err != nil {
		t.Fatalf("the directory root keeps its record in was not created: %v", err)
	}
	if mode := recordInfo.Mode().Perm(); mode != 0o755 {
		t.Fatalf("root's record directory is mode %o, want 0755: world-traversable, written by root alone", mode)
	}
	// Nothing here writes a file: a directory is created, never filled. The state
	// directory holds the inference node's own data directory beside the record,
	// so only the request directory is checked for standing empty.
	if names, err := os.ReadDir(request); err == nil && len(names) > 0 {
		t.Fatalf("the request directory was created with contents %v; what is written into it is the account's to write", names)
	}
	if _, err := os.Lstat(filepath.Join(root, layout.RootProgramsRecordFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the record of an installed release was written by creating its directory (%v); the release is written by the run "+
			"that installs one", err)
	}
	// A second run, as an update over an installed node is: same answer, no
	// further change to anything.
	if err := install.EnsureRootProgramDirectories(context.Background()); err != nil {
		t.Fatalf("the directories are not idempotent: %v", err)
	}
	if again := runner.callsMatching("chown"); len(again) != 4 {
		t.Fatalf("the second run changed the ownership of something besides the request directory it re-created: %v", again)
	}
}

// TestTheRequestDirectoryRefusesALinkInItsPlace is the refusal the service trees
// get, read at the new entry point: giving a link to the account would give it
// whatever the link points at, which is not this installation's directory to
// give, so the operator is told what stands in the way instead.
func TestTheRequestDirectoryRefusesALinkInItsPlace(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	elsewhere := filepath.Join(root, "somewhere-else")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Join(root, layout.RootProgramsRequestDirectory())), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(root, layout.RootProgramsRequestDirectory())); err != nil {
		t.Fatal(err)
	}
	err := install.EnsureRootProgramDirectories(context.Background())
	var failure *Failure
	if !errors.As(err, &failure) || !failure.Expected || !strings.Contains(failure.Message, layout.RootProgramsRequestDirectory()) {
		t.Fatalf("a link in the request directory's place error = %v, want an expected refusal naming the path", err)
	}
}

// TestTheRootProgramDirectoriesAreNotCreatedWhereNoProgramRunsAsRoot keeps the
// macOS install, which has no root updater and no request to make, from being
// told it failed at a step that has nothing to do there.
func TestTheRootProgramDirectoriesAreNotCreatedWhereNoProgramRunsAsRoot(t *testing.T) {
	runner := newFakeRunner()
	install, _, _ := newTestInstaller(t, "darwin", runner)
	if err := install.EnsureRootProgramDirectories(context.Background()); err != nil {
		t.Fatalf("EnsureRootProgramDirectories() on macOS error = %v, want nothing to do", err)
	}
	if calls := runner.callsMatching("chown"); len(calls) != 0 {
		t.Fatalf("macOS gave a directory to a service account that owns no root program: %v", calls)
	}
}

// TestStartServiceWatchesTheRequestWhenTheRootUpdaterIsInstalled is the enable
// that makes the request path work at all: without the watcher, the file the
// inference node writes starts nothing until the machine reboots.
func TestStartServiceWatchesTheRequestWhenTheRootUpdaterIsInstalled(t *testing.T) {
	runner := newFakeRunner()
	install, layout, root := newTestInstaller(t, "linux", runner)
	if err := os.MkdirAll(filepath.Join(root, layout.LibexecDirectory), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, layout.RootProgram("update-root-programs")), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := install.StartService(context.Background()); err != nil {
		t.Fatal(err)
	}
	watcher := "systemctl enable --now " + filepath.Base(layout.RootProgramsPathUnitFile)
	node := "systemctl enable --now " + layout.ServiceLabel
	calls := runner.callsMatching("systemctl")
	watcherAt, nodeAt := -1, -1
	for index, call := range calls {
		if strings.HasPrefix(call, watcher) {
			watcherAt = index
		}
		if strings.HasPrefix(call, node) {
			nodeAt = index
		}
	}
	if watcherAt < 0 {
		t.Fatalf("the watcher of the root programs' request was never enabled, so a request the inference node writes would wait "+
			"for the next boot: %v", calls)
	}
	if nodeAt < 0 || watcherAt > nodeAt {
		t.Fatalf("the watcher was not enabled before the inference node's own service started, which is the order that lets the node "+
			"ask as soon as it runs: %v", calls)
	}
}

// TestStartServiceSkipsAWatcherWhoseProgramIsNotOnTheMachine is the other half
// of installing a root updater: a release older than it ships no program for the
// watcher to start, and enabling a watcher that watches a request nothing on
// this machine can answer would fail the install for a service this node does
// not have.
func TestStartServiceSkipsAWatcherWhoseProgramIsNotOnTheMachine(t *testing.T) {
	runner := newFakeRunner()
	install, layout, _ := newTestInstaller(t, "linux", runner)
	if err := install.StartService(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, call := range runner.callsMatching("systemctl enable") {
		if strings.Contains(call, "root-programs") {
			t.Fatalf("a watcher whose service has no program to run was enabled: %s", call)
		}
	}
	if len(runner.callsMatching("systemctl enable --now "+layout.ServiceLabel)) != 1 {
		t.Fatalf("skipping the watcher must not skip the inference node's own service: %v", runner.callsMatching("systemctl"))
	}
}

// TestStopServiceDisablesTheWatcherAndNeverARootProgramRun is the uninstall's
// half of the same pair: the watcher of the request is disabled with the other
// units that want something at boot, while the two oneshot units of the root
// updater are named by no systemctl call at all. Disabling them would undo
// nothing (they name no [Install] section) and stopping one would cut short a
// run that is in the middle of replacing a program that runs as root, which is
// the state an update cannot be left in.
func TestStopServiceDisablesTheWatcherAndNeverARootProgramRun(t *testing.T) {
	runner := newFakeRunner()
	install, layout, _ := newTestInstaller(t, "linux", runner)
	if err := install.WriteServiceDefinitions(); err != nil {
		t.Fatal(err)
	}
	if err := install.StopService(context.Background()); err != nil {
		t.Fatal(err)
	}
	var disables []string
	for _, call := range runner.callsMatching("systemctl disable") {
		disables = append(disables, strings.TrimPrefix(call, "systemctl disable --now "))
	}
	if len(disables) != 7 || disables[3] != filepath.Base(layout.RootProgramsPathUnitFile) ||
		disables[4] != filepath.Base(layout.DirectoryPreparationPathUnitFile) ||
		disables[5] != filepath.Base(layout.ContainerDirectoriesUnitFile) ||
		disables[6] != filepath.Base(layout.CrashKernelLogUnitFile) {
		t.Fatalf("the units the uninstall disabled = %v, want the inference node's, the proxy's, the machine identity's, the "+
			"watcher of the root programs' request, the watcher of the directory preparation request, the unit that "+
			"prepares the directories the node's containers read and the unit that hands it the kdump kernel log", disables)
	}
	for _, call := range runner.callsMatching("systemctl") {
		for _, unit := range []string{filepath.Base(layout.RootProgramsUnitFile), filepath.Base(layout.RootProgramsPreviousUnitFile)} {
			if strings.Contains(call, unit) {
				t.Fatalf("the uninstall asked the service manager about the root updater's own unit %q, which is removed with the "+
					"other paths instead: %s", unit, call)
			}
		}
	}
}

// TestStopServiceSkipsAWatcherThatWasNeverInstalled is a node installed before
// the root updater existed: its machine has no such unit, and the uninstall
// still runs to completion, which is what makes an interrupted one runnable
// again.
func TestStopServiceSkipsAWatcherThatWasNeverInstalled(t *testing.T) {
	runner := newFakeRunner()
	install, layout, root := newTestInstaller(t, "linux", runner)
	if err := os.MkdirAll(filepath.Join(root, filepath.Dir(layout.ServiceFile)), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, unit := range []string{layout.ServiceFile, layout.AdmissionControlUnitFile, layout.IdentityUnitFile} {
		if err := os.WriteFile(filepath.Join(root, unit), []byte("[Unit]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := install.StopService(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, call := range runner.callsMatching("systemctl disable") {
		if strings.Contains(call, "root-programs") {
			t.Fatalf("a unit this machine never had was disabled: %s", call)
		}
	}
}

func TestTheRuntimeDirectoryIsCreatedFromTheTmpfilesRuleAtStart(t *testing.T) {
	runner := newFakeRunner()
	install, layout, root := newTestInstaller(t, "linux", runner)
	if err := install.StartService(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(runner.callsMatching("systemd-tmpfiles --create "+filepath.Join(root, layout.TmpfilesFile))) != 1 {
		t.Fatalf("the runtime directory was not created from the rule: %v", runner.callsMatching(""))
	}
}

func TestLaunchdTeardownPollWaitsBeforeBootstrap(t *testing.T) {
	runner := newFakeRunner()
	runner.launchdLoaded = true
	install, _, _ := newTestInstaller(t, "darwin", runner)
	if err := install.StartService(context.Background()); err != nil {
		t.Fatalf("StartService() error = %v", err)
	}
	prints := runner.callsMatching("launchctl print")
	if len(prints) != 10 {
		t.Fatalf("the teardown poll ran %d times, want the full 10 while the label stays loaded", len(prints))
	}
	calls := runner.callsMatching("launchctl")
	if !strings.HasPrefix(calls[len(calls)-1], "launchctl bootstrap system") {
		t.Fatalf("bootstrap must follow the poll: %v", calls)
	}
	// The stop disabled the service so it stays stopped after a restart of
	// the machine; the start enables it again before loading it.
	if !strings.HasPrefix(calls[len(calls)-2], "launchctl enable system/ai.onprem.inference-node") {
		t.Fatalf("the start must enable the service before it loads it: %v", calls)
	}
}

// TestLaunchdStopKeepsTheServiceStoppedAfterARestart: the stop unloads the
// service and disables it, so launchd does not load it at the next boot.
func TestLaunchdStopKeepsTheServiceStoppedAfterARestart(t *testing.T) {
	runner := newFakeRunner()
	install, _, _ := newTestInstaller(t, "darwin", runner)
	if err := install.StopService(context.Background()); err != nil {
		t.Fatalf("StopService() error = %v", err)
	}
	calls := runner.callsMatching("launchctl")
	if !strings.HasPrefix(calls[len(calls)-1], "launchctl disable system/ai.onprem.inference-node") {
		t.Fatalf("the stop must disable the service after it unloads it: %v", calls)
	}
}

func TestLaunchdRefusalsCarryLaunchdsOwnReason(t *testing.T) {
	runner := newFakeRunner()
	runner.bootstrapRefuses = true
	install, _, _ := newTestInstaller(t, "darwin", runner)
	err := install.StartService(context.Background())
	var failure *Failure
	if !errors.As(err, &failure) || !strings.Contains(failure.Message, "Bootstrap failed: 5: Input/output error") || !strings.Contains(failure.Message, "loading the service definition") {
		t.Fatalf("the bootstrap refusal lost launchd's reason: %v", err)
	}
	runner.kickstartRefuses = true
	err = install.RestartService(context.Background())
	if !errors.As(err, &failure) || !strings.Contains(failure.Message, "No such process") {
		t.Fatalf("the kickstart refusal lost launchd's reason: %v", err)
	}
}

func TestSystemctlRefusalNamesTheStepAndCarriesTheReason(t *testing.T) {
	runner := newFakeRunner()
	runner.systemctlRefuses = true
	install, _, _ := newTestInstaller(t, "linux", runner)
	err := install.StartService(context.Background())
	var failure *Failure
	if !errors.As(err, &failure) || !strings.Contains(failure.Message, "systemctl daemon-reload") || !strings.Contains(failure.Message, "does not exist") {
		t.Fatalf("the systemctl refusal lost its step or reason: %v", err)
	}
}

func TestSystemdRestartsAnAlreadyActiveServiceInsteadOfEnabling(t *testing.T) {
	runner := newFakeRunner()
	runner.serviceActive = true
	install, _, _ := newTestInstaller(t, "linux", runner)
	if err := install.StartService(context.Background()); err != nil {
		t.Fatal(err)
	}
	if restarts := runner.callsMatching("systemctl restart onprem-ai-inference-node.service"); len(restarts) != 1 {
		t.Fatalf("an active service must be restarted so the gate judges the new version: %v", runner.calls)
	}
}

func TestHealthEndpointIsTheSocketInTheConfiguredDataDirectory(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	if got, want := install.ConfiguredHealthEndpoint().SocketPath,
		filepath.Join(root, "/var/lib/onprem-ai/inference-node/diagnostics.sock"); got != want {
		t.Fatalf("default socket = %q, want %q", got, want)
	}
	envPath := filepath.Join(root, layout.EnvFile)
	_ = os.MkdirAll(filepath.Dir(envPath), 0o755)
	_ = os.WriteFile(envPath, []byte("# INFERENCE_NODE_DATA_DIRECTORY=/commented\nINFERENCE_NODE_DATA_DIRECTORY=/srv/node\n"), 0o600)
	if got, want := install.ConfiguredHealthEndpoint().SocketPath, filepath.Join(root, "/srv/node/diagnostics.sock"); got != want {
		t.Fatalf("configured socket = %q, want %q", got, want)
	}
}

// fakeNode answers the health and readiness endpoints with scripted
// states on a real Unix socket, so every gate branch runs through the
// socket client a real run uses, without a node.
type fakeNode struct {
	healthy   bool
	connected bool
	address   string
	refuse    bool
}

func (n fakeNode) serve(t *testing.T) HealthEndpoint {
	t.Helper()
	// A short directory: a Unix socket path has a length limit, and a test's
	// own temporary directory can be long.
	directory, err := os.MkdirTemp("", "node")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	socketPath := filepath.Join(directory, "diagnostics.sock")
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			if !n.healthy {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/readyz":
			if !n.connected {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			address := "null"
			if n.address != "" {
				address = `"` + n.address + `"`
			}
			_, _ = fmt.Fprintf(w, `{"status":"ready","management_connected":%v,"control_plane_address":%s}`, n.connected, address)
		}
	}))
	_ = server.Listener.Close()
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	if n.refuse {
		server.Close()
	}
	return HealthEndpoint{SocketPath: socketPath}
}

func TestReadinessPollReportsEveryBranch(t *testing.T) {
	cases := []struct {
		name string
		node fakeNode
		want Readiness
	}{
		{"connected", fakeNode{healthy: true, connected: true, address: "192.168.0.241:8451"}, Readiness{true, "192.168.0.241:8451"}},
		{"not connected keeps the reported address", fakeNode{healthy: true, address: "cp.example.com:8451"}, Readiness{false, "cp.example.com:8451"}},
		{"unreachable leaves everything empty", fakeNode{refuse: true}, Readiness{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := tc.node.serve(t)
			layout, _ := LayoutFor("linux")
			install, _ := New(layout, Dependencies{Runner: newFakeRunner(), Sleep: func(context.Context, time.Duration) error { return nil }})
			if got := install.WaitControlPlaneConnection(context.Background(), endpoint, 3); got != tc.want {
				t.Fatalf("readiness = %+v, want %+v", got, tc.want)
			}
			if healthy := install.NodeIsHealthy(context.Background(), endpoint); healthy != tc.node.healthy {
				t.Fatalf("NodeIsHealthy = %v, want %v", healthy, tc.node.healthy)
			}
		})
	}
}

func TestSummariesSpeakToTheOperator(t *testing.T) {
	install, layout, _ := newTestInstaller(t, "linux", newFakeRunner())
	release, _ := version.ParseReleaseVersion("3.2.0")
	previous, _ := version.ParseReleaseVersion("3.1.0")
	var out bytes.Buffer
	install.SuccessSummary(&out, release, previous, "linux-amd64", Readiness{true, "cp:8451"}, nil)
	for _, want := range []string{"SUCCESS: the onprem.ai inference node 3.2.0 (linux-amd64) is installed, running, and healthy.", "previous kept:     3.1.0", "connection to cp:8451 as established", "Next: open the control plane UI", layout.EnvFile} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("the summary lacks %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	install.SuccessSummary(&out, release, version.ReleaseVersion{}, "linux-amd64", Readiness{}, []string{"fallback:8451", "second:8451"})
	if strings.Contains(out.String(), "previous kept") || !strings.Contains(out.String(), "keeps retrying fallback:8451, second:8451") || !strings.Contains(out.String(), "check that the control plane is reachable at fallback:8451, second:8451") {
		t.Fatalf("the not-connected summary is wrong:\n%s", out.String())
	}
}

func TestRunHeaderNeverFailsAndNamesTheSystem(t *testing.T) {
	runner := newFakeRunner()
	install, _, _ := newTestInstaller(t, "darwin", runner)
	var out bytes.Buffer
	install.RunHeader(context.Background(), &out, Options{BaseURL: "https://get.onprem.ai", Arguments: "--control-plane-gateway-address backend:8451", Target: "darwin-arm64"}, "3.2.0")
	for _, want := range []string{"onprem.ai inference-node installer", "onprem-ai-node install, version 3.2.0", "download source:  https://get.onprem.ai", "arguments:        --control-plane-gateway-address backend:8451", "macOS 26.4.1 (build 25E253)", "kernel 24.4.0", "build target:     darwin-arm64"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("the run header lacks %q:\n%s", want, out.String())
		}
	}
	runner.swVersProduct, runner.swVersBuild = "", ""
	out.Reset()
	install.RunHeader(context.Background(), &out, Options{}, "3.2.0")
	if !strings.Contains(out.String(), "macOS (version unknown)") || !strings.Contains(out.String(), "arguments:        (none)") {
		t.Fatalf("degraded lines are wrong:\n%s", out.String())
	}
}

func TestServiceLogExcerptIsBoundedAndBestEffort(t *testing.T) {
	install, layout, root := newTestInstaller(t, "darwin", newFakeRunner())
	excerpt := install.ServiceLogExcerpt(context.Background())
	if !strings.Contains(excerpt, "still empty") || !strings.Contains(excerpt, "log show --last 30m") {
		t.Fatalf("the empty-log excerpt is wrong:\n%s", excerpt)
	}
	logPath := filepath.Join(root, layout.MacOSLogDir, "inference-node.err.log")
	_ = os.MkdirAll(filepath.Dir(logPath), 0o755)
	var lines []string
	for i := range 50 {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	_ = os.WriteFile(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
	excerpt = install.ServiceLogExcerpt(context.Background())
	if strings.Contains(excerpt, "line 19\n") || !strings.Contains(excerpt, "line 20\n") || !strings.Contains(excerpt, "line 49") {
		t.Fatalf("the excerpt is not the last 30 lines:\n%s", excerpt)
	}
}

func TestSetControlPlaneAddressesReplacesOnlyTheAddresses(t *testing.T) {
	root := t.TempDir()
	layout, err := LayoutFor("linux")
	if err != nil {
		t.Fatal(err)
	}
	install, err := New(layout, Dependencies{Runner: OSRunner{}, FSRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, layout.EnvFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("# a comment\nBOOTSTRAP_CONTROL_PLANE_ADDRESSES=old.example.com:8451\nINFERENCE_NODE_DISPLAY_NAME=___probe___-gpu\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := install.SetControlPlaneAddresses([]string{"new.example.com:8451", "[fd00::10]:443", "10.0.0.6:8443"}); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "# a comment\nBOOTSTRAP_CONTROL_PLANE_ADDRESSES=new.example.com:8451,[fd00::10]:443,10.0.0.6:8443\nINFERENCE_NODE_DISPLAY_NAME=___probe___-gpu\n"
	if string(content) != want {
		t.Fatalf("configuration =\n%s\nwant\n%s", content, want)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v (%v), want 0600", info.Mode().Perm(), err)
	}
}

// TestRootProgramLabelsAreRestoredOnlyWithSELinux: on a machine with SELinux
// the root program directory gets its default labels (restorecon), so
// systemd may start the programs; without SELinux nothing runs.
func TestRootProgramLabelsAreRestoredOnlyWithSELinux(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		original := selinuxEnabled
		selinuxEnabled = func() bool { return enabled }
		runner := newFakeRunner()
		install, layout, root := newTestInstaller(t, "linux", runner)
		if err := install.RestoreRootProgramLabels(t.Context()); err != nil {
			t.Fatalf("RestoreRootProgramLabels() error = %v", err)
		}
		selinuxEnabled = original
		calls := runner.callsMatching("restorecon")
		if enabled && (len(calls) != 1 || calls[0] != "restorecon -R "+filepath.Join(root, layout.LibexecDirectory)) {
			t.Fatalf("with SELinux: calls = %v, want one restorecon -R of the root program directory", calls)
		}
		if !enabled && len(calls) != 0 {
			t.Fatalf("without SELinux: calls = %v, want none", calls)
		}
	}
}

// TestAnInstallWritesTheOperatorsForwardProxy: --outbound-proxy-url and --outbound-proxy-exceptions
// are written into a new configuration file, and over an existing one they
// replace the file's values the way --control-plane-gateway-address does, every
// other value kept; a flag not passed leaves the file's value as it is; the
// run never prints the proxy's password.
func TestAnInstallWritesTheOperatorsForwardProxy(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	path := filepath.Join(root, layout.EnvFile)
	proxy := ForwardProxy{HTTPSProxy: "http://proxyuser:___probe___secret@10.0.0.9:3128", NoProxy: "10.0.0.0/8,.corp.example"}
	if _, err := install.WriteConfiguration([]string{"10.0.0.1"}, "", proxy); err != nil {
		t.Fatal(err)
	}
	content, _ := os.ReadFile(path)
	for _, want := range []string{"HTTPS_PROXY=http://proxyuser:___probe___secret@10.0.0.9:3128\n", "NO_PROXY=10.0.0.0/8,.corp.example\n"} {
		if !strings.Contains(string(content), want) {
			t.Fatalf("a new configuration lacks %q:\n%s", want, content)
		}
	}

	earlier := "# kept\nBOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.1\nHTTPS_PROXY=http://10.0.0.8:3128\nNO_PROXY=.corp.example\nINFERENCE_NODE_DISPLAY_NAME=___probe___-gpu\n"
	if err := os.WriteFile(path, []byte(earlier), 0o600); err != nil {
		t.Fatal(err)
	}
	var said bytes.Buffer
	install.deps.Say = func(format string, args ...any) { fmt.Fprintf(&said, format+"\n", args...) }
	if _, err := install.WriteConfiguration(nil, "", ForwardProxy{HTTPSProxy: proxy.HTTPSProxy}); err != nil {
		t.Fatal(err)
	}
	content, _ = os.ReadFile(path)
	text := string(content)
	if !strings.Contains(text, "HTTPS_PROXY=http://proxyuser:___probe___secret@10.0.0.9:3128\n") || strings.Contains(text, "10.0.0.8") {
		t.Fatalf("the operator's proxy must replace the file's:\n%s", text)
	}
	if strings.Count(text, "HTTPS_PROXY=") != 1 {
		t.Fatalf("the proxy must be replaced in place, not added again:\n%s", text)
	}
	if !strings.Contains(text, "NO_PROXY=.corp.example\n") || !strings.HasPrefix(text, "# kept\n") || !strings.Contains(text, "INFERENCE_NODE_DISPLAY_NAME=___probe___-gpu\n") {
		t.Fatalf("every value the operator did not pass must stay:\n%s", text)
	}
	output := said.String()
	if !strings.Contains(output, "Set HTTPS_PROXY in /etc/onprem-ai/inference-node/config.env to http://[REDACTED]@10.0.0.9:3128") {
		t.Fatalf("the run must say what it set, redacted:\n%s", output)
	}
	if strings.Contains(output, "___probe___secret") {
		t.Fatalf("the run printed the proxy password:\n%s", output)
	}

	said.Reset()
	if _, err := install.WriteConfiguration(nil, "", ForwardProxy{}); err != nil {
		t.Fatal(err)
	}
	again, _ := os.ReadFile(path)
	if !bytes.Equal(again, content) || strings.Contains(said.String(), "Set ") {
		t.Fatalf("an install without the flags must change nothing:\n%s\n%s", again, said.String())
	}
}

func TestThePlistCarriesTheForwardProxy(t *testing.T) {
	install, layout, root := newTestInstaller(t, "darwin", newFakeRunner())
	if _, err := install.WriteConfiguration([]string{"10.0.0.1"}, "", ForwardProxy{HTTPSProxy: "http://10.0.0.9:3128", NoProxy: "10.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	if err := install.WriteServiceDefinitions(); err != nil {
		t.Fatal(err)
	}
	plist, _ := os.ReadFile(filepath.Join(root, layout.ServiceFile))
	for _, want := range []string{"<key>HTTPS_PROXY</key><string>http://10.0.0.9:3128</string>", "<key>NO_PROXY</key><string>10.0.0.1</string>"} {
		if !strings.Contains(string(plist), want) {
			t.Fatalf("the plist lacks %q:\n%s", want, plist)
		}
	}
}

// TestAPodmanMachineRunsTheNodeOnPodman: a first install on a machine that
// serves Podman's socket records CONTAINER_ENGINE=podman, and the container
// admission control's unit starts after podman.socket and forwards to Podman's
// socket; a configuration that already names an engine keeps it.
func TestAPodmanMachineRunsTheNodeOnPodman(t *testing.T) {
	layout, err := LayoutFor("linux")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	install, err := New(layout, Dependencies{
		Runner: newFakeRunner(), FSRoot: root,
		SocketExists: func(string) bool { return false },
		LookPath: func(name string) (string, error) {
			if name == "podman" {
				return "/usr/bin/podman", nil
			}
			return "", exec.ErrNotFound
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := install.WriteConfiguration([]string{"10.0.0.1"}, "", ForwardProxy{}); err != nil {
		t.Fatal(err)
	}
	configuration, _ := os.ReadFile(filepath.Join(root, layout.EnvFile))
	if !strings.Contains(string(configuration), "CONTAINER_ENGINE=podman\n") {
		t.Fatalf("the configuration does not record Podman:\n%s", configuration)
	}
	if err := install.WriteRootServiceUnits(); err != nil {
		t.Fatal(err)
	}
	unit, _ := os.ReadFile(filepath.Join(root, layout.AdmissionControlUnitFile))
	for _, want := range []string{"After=podman.socket podman.service ", "-docker-socket /run/podman/podman.sock -container-engine podman\n"} {
		if !strings.Contains(string(unit), want) {
			t.Fatalf("the admission control's unit lacks %q:\n%s", want, unit)
		}
	}

	// Docker installed later changes nothing: the recorded engine stays.
	docker, _ := New(layout, Dependencies{Runner: newFakeRunner(), FSRoot: root, SocketExists: func(string) bool { return false }})
	if engine, err := docker.ContainerEngine(); err != nil || engine != config.EnginePodman {
		t.Fatalf("the recorded engine = %q, %v; want Podman kept", engine, err)
	}
}

// TestTheDirectoryPreparationUnitsNameTheOwnerAndThePolicyNeverTheRequest pins
// the two units of directory-preparation: the path unit watches the one request
// file, and the service names the policy, both files and the owner itself, so
// the request the service account writes can name a path and nothing else.
func TestTheDirectoryPreparationUnitsNameTheOwnerAndThePolicyNeverTheRequest(t *testing.T) {
	runner := newFakeRunner()
	install, layout, root := newTestInstaller(t, "linux", runner)
	if err := install.WriteServiceDefinitions(); err != nil {
		t.Fatal(err)
	}
	read := func(path string) string {
		t.Helper()
		content, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}
		return string(content)
	}
	watcher := read(layout.DirectoryPreparationPathUnitFile)
	for _, want := range []string{"PathChanged=" + layout.DirectoryPreparationRequestFile, "Unit=" + filepath.Base(layout.DirectoryPreparationUnitFile)} {
		if !strings.Contains(watcher, want) {
			t.Fatalf("the watcher lacks %q:\n%s", want, watcher)
		}
	}
	service := read(layout.DirectoryPreparationUnitFile)
	want := "ExecStart=" + layout.RootProgram("directory-preparation") + " -policy inference-node -request " +
		layout.DirectoryPreparationRequestFile + " -result " + layout.DirectoryPreparationResultFile + " -owner " + layout.ServiceAccount
	if !strings.Contains(service, want) || !strings.Contains(service, "Type=oneshot") || !strings.Contains(service, "User=root") {
		t.Fatalf("the service does not run %q as a root oneshot:\n%s", want, service)
	}
	if strings.HasPrefix(layout.DirectoryPreparationResultFile, layout.DataDirectory) {
		t.Fatalf("the answer %s is in the service account's tree; root writes it in its own runtime directory", layout.DirectoryPreparationResultFile)
	}
}

// TestStartWritesTheDirectoryPreparationUnitsAManualUpdateLeftOut is the
// machine a manual update from 5.5 leaves: the program is installed (the 5.5
// command installs every program the release names) and its two units are
// not (it writes only the units it knows). Start writes them from this
// release's rendering, has the service manager read them, and enables the
// watcher, instead of failing on a unit that does not exist.
func TestStartWritesTheDirectoryPreparationUnitsAManualUpdateLeftOut(t *testing.T) {
	runner := newFakeRunner()
	install, layout, root := newTestInstaller(t, "linux", runner)
	program := filepath.Join(root, layout.RootProgram("directory-preparation"))
	if err := os.MkdirAll(filepath.Dir(program), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(program, []byte("___probe___"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := install.enableDirectoryPreparationWatcher(context.Background()); err != nil {
		t.Fatalf("enableDirectoryPreparationWatcher() = %v", err)
	}
	for _, unit := range []string{layout.DirectoryPreparationPathUnitFile, layout.DirectoryPreparationUnitFile, layout.ContainerDirectoriesUnitFile} {
		if _, err := os.Stat(filepath.Join(root, unit)); err != nil {
			t.Fatalf("the unit %s was not written: %v", unit, err)
		}
	}
	calls := runner.callsMatching("systemctl")
	want := []string{"systemctl daemon-reload", "systemctl enable --now " + filepath.Base(layout.DirectoryPreparationPathUnitFile),
		"systemctl enable --now " + filepath.Base(layout.ContainerDirectoriesUnitFile)}
	if !slices.Equal(calls, want) {
		t.Fatalf("the service manager was asked %v, want %v", calls, want)
	}
}

// TestTheContainerDirectoriesUnitRunsBeforeEveryStartOfTheNode: the unit that
// prepares the directories the node's containers read is wanted by the node's
// own unit and ordered before it, so it runs at every start, an automatic
// restart included, without the node's unit (which no update writes) naming
// it; and it names exactly the directories the install labels, inside the
// data directory, for the service account.
func TestTheContainerDirectoriesUnitRunsBeforeEveryStartOfTheNode(t *testing.T) {
	install, layout, _ := newTestInstaller(t, "linux", newFakeRunner())
	unit, ok := install.rootUnits()[layout.ContainerDirectoriesUnitFile]
	if !ok {
		t.Fatalf("the root units lack %s", layout.ContainerDirectoriesUnitFile)
	}
	node := filepath.Base(layout.ServiceFile)
	for _, want := range []string{
		"Before=" + node + "\n", "WantedBy=" + node + "\n", "Type=oneshot\n", "User=root\n",
		"ExecStart=" + layout.RootProgram("directory-preparation") + " -policy inference-node -area " + layout.DataDirectory +
			" -owner " + layout.ServiceAccount,
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("the unit lacks %q:\n%s", want, unit)
		}
	}
	for _, directory := range ContainerReadDirectories(layout.DataDirectory) {
		if !strings.Contains(unit, " -container-directory "+directory) {
			t.Fatalf("the unit does not prepare %s:\n%s", directory, unit)
		}
	}
	if strings.Contains(unit, "Requires=") || strings.Contains(unit, "RequiredBy=") {
		t.Fatalf("a failure of the unit must not keep the node from starting:\n%s", unit)
	}
}

// TestTheReleasesUnitsStepEnablesTheContainerDirectoriesUnitOnAMachineThatWatchesAlready:
// a machine whose directory-preparation watcher is enabled already (any 5.6
// node) still gets the container directories unit enabled by the release's
// units step, which is the only step of a software update that runs the new
// release's code.
func TestTheReleasesUnitsStepEnablesTheContainerDirectoriesUnitOnAMachineThatWatchesAlready(t *testing.T) {
	runner := newFakeRunner()
	install, layout, root := newTestInstaller(t, "linux", runner)
	program := filepath.Join(root, layout.RootProgram("directory-preparation"))
	if err := os.MkdirAll(filepath.Dir(program), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(program, []byte("___probe___"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := install.WriteRootServiceUnits(); err != nil {
		t.Fatal(err)
	}
	watcher := filepath.Join(root, filepath.Dir(layout.DirectoryPreparationPathUnitFile), "multi-user.target.wants",
		filepath.Base(layout.DirectoryPreparationPathUnitFile))
	if err := os.MkdirAll(filepath.Dir(watcher), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(layout.DirectoryPreparationPathUnitFile, watcher); err != nil {
		t.Fatal(err)
	}
	if err := install.StartRootRequestWatchers(context.Background()); err != nil {
		t.Fatalf("StartRootRequestWatchers() = %v", err)
	}
	if !slices.Contains(runner.callsMatching("systemctl"), "systemctl enable --now "+filepath.Base(layout.ContainerDirectoriesUnitFile)) {
		t.Fatalf("the units step did not enable %s: %v", filepath.Base(layout.ContainerDirectoriesUnitFile), runner.callsMatching("systemctl"))
	}
}

// TestTheNodeUnitReadsTheOlderFileThenTheNewOneBothOptional: systemd reads
// EnvironmentFile= lines in order and the later value wins, so the new file
// wins and a node with only one of the two still starts.
func TestTheNodeUnitReadsTheOlderFileThenTheNewOneBothOptional(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	if err := install.WriteServiceDefinitions(); err != nil {
		t.Fatal(err)
	}
	node, err := os.ReadFile(filepath.Join(root, layout.ServiceFile))
	if err != nil {
		t.Fatal(err)
	}
	want := "EnvironmentFile=-/etc/onprem-ai/inference-node.env\nEnvironmentFile=-/etc/onprem-ai/inference-node/config.env\n"
	if !strings.Contains(string(node), want) {
		t.Fatalf("the node unit lacks the two optional EnvironmentFile lines in order:\n%s", node)
	}
	if strings.Count(string(node), "EnvironmentFile=") != 2 {
		t.Fatalf("the node unit must have exactly two EnvironmentFile lines:\n%s", node)
	}
}

func TestTheNodeUnitOnMacOSHasNoEnvironmentFile(t *testing.T) {
	layout, err := LayoutFor("darwin")
	if err != nil {
		t.Fatal(err)
	}
	if layout.LegacyEnvFile != "" || layout.EnvFile != "/Library/Application Support/onprem.ai/inference-node.env" {
		t.Fatalf("the macOS layout must keep its one file: %q, %q", layout.EnvFile, layout.LegacyEnvFile)
	}
}

// TestTheInstallWritesTheNewFileFromTheOlderOneAndLeavesTheOlderOne: values of
// the older file are the starting point; nothing in the older file changes,
// and the new file is 0600 in a 0755 folder.
func TestTheInstallWritesTheNewFileFromTheOlderOneAndLeavesTheOlderOne(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	older := filepath.Join(root, layout.LegacyEnvFile)
	if err := os.MkdirAll(filepath.Dir(older), 0o755); err != nil {
		t.Fatal(err)
	}
	earlier := "# kept\nBOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.1\nINFERENCE_NODE_DISPLAY_NAME=___probe___-gpu\n"
	if err := os.WriteFile(older, []byte(earlier), 0o600); err != nil {
		t.Fatal(err)
	}
	var said bytes.Buffer
	install.deps.Say = func(format string, args ...any) { fmt.Fprintf(&said, format+"\n", args...) }
	if _, err := install.WriteConfiguration([]string{"10.0.0.2:443"}, "", ForwardProxy{}); err != nil {
		t.Fatal(err)
	}
	newPath := filepath.Join(root, layout.EnvFile)
	content, err := os.ReadFile(newPath)
	if err != nil {
		t.Fatalf("the install must write the new file: %v", err)
	}
	text := string(content)
	if !strings.HasPrefix(text, "# kept\n") || !strings.Contains(text, "INFERENCE_NODE_DISPLAY_NAME=___probe___-gpu\n") ||
		!strings.Contains(text, "BOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.2:443\n") || strings.Contains(text, "=10.0.0.1\n") {
		t.Fatalf("the new file must start from the older values, with the operator's address:\n%s", text)
	}
	info, err := os.Stat(newPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the new file's mode = %v, %v; want 0600", info, err)
	}
	if after, _ := os.ReadFile(older); string(after) != earlier {
		t.Fatalf("the older file must stay as it was:\n%s", after)
	}
	if !strings.Contains(said.String(), "Copied the settings from /etc/onprem-ai/inference-node.env to /etc/onprem-ai/inference-node/config.env") {
		t.Fatalf("the run must say it copied the settings:\n%s", said.String())
	}
}

func TestTheInstallLeavesAnExistingNewFileAloneWhenTheOlderOneExists(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	for path, content := range map[string]string{
		layout.LegacyEnvFile: "INFERENCE_NODE_DISPLAY_NAME=older\n",
		layout.EnvFile:       "BOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.1\nINFERENCE_NODE_DISPLAY_NAME=new\n",
	} {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := install.WriteConfiguration(nil, "", ForwardProxy{}); err != nil {
		t.Fatal(err)
	}
	content, _ := os.ReadFile(filepath.Join(root, layout.EnvFile))
	if !strings.Contains(string(content), "INFERENCE_NODE_DISPLAY_NAME=new\n") || strings.Contains(string(content), "older") {
		t.Fatalf("the new file must keep its own values and take nothing from the older one:\n%s", content)
	}
}

func TestTheInstallReplacesALowerCaseProxyLineWhenTheOperatorPassesOne(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	path := filepath.Join(root, layout.EnvFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("BOOTSTRAP_CONTROL_PLANE_ADDRESSES=10.0.0.1\nhttps_proxy=http://10.0.0.8:3128\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := install.WriteConfiguration(nil, "", ForwardProxy{HTTPSProxy: "http://10.0.0.9:3128"}); err != nil {
		t.Fatal(err)
	}
	content, _ := os.ReadFile(path)
	if strings.Contains(string(content), "https_proxy=") || !strings.Contains(string(content), "HTTPS_PROXY=http://10.0.0.9:3128\n") {
		t.Fatalf("one spelling must be left, the operator's:\n%s", content)
	}
}

func TestReadersFallBackToTheOlderFileOnlyWhenTheNewOneIsMissing(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	older := filepath.Join(root, layout.LegacyEnvFile)
	if err := os.MkdirAll(filepath.Dir(older), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(older, []byte("INFERENCE_NODE_DATA_DIRECTORY=/srv/older\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := install.ConfiguredHealthEndpoint().SocketPath; !strings.HasPrefix(got, filepath.Join(root, "srv/older")) {
		t.Fatalf("with only the older file, the health socket = %q, want it under /srv/older", got)
	}
	newPath := filepath.Join(root, layout.EnvFile)
	if err := os.MkdirAll(filepath.Dir(newPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newPath, []byte("INFERENCE_NODE_DATA_DIRECTORY=/srv/new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := install.ConfiguredHealthEndpoint().SocketPath; !strings.HasPrefix(got, filepath.Join(root, "srv/new")) {
		t.Fatalf("with both files, the health socket = %q, want it under /srv/new", got)
	}
}

func TestUninstallRemovesBothSettingsFilesAndTheirEmptyFolders(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	for _, path := range []string{layout.EnvFile, layout.LegacyEnvFile} {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("A=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	paths := install.UninstallPaths(layout.DataDirectory, false)
	if !slices.Contains(paths, layout.EnvFile) || !slices.Contains(paths, layout.LegacyEnvFile) {
		t.Fatalf("the uninstall must remove both config files: %v", paths)
	}
	if _, err := install.RemovePaths(paths); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "etc/onprem-ai/inference-node")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the settings folder must go once empty: %v", err)
	}
}
