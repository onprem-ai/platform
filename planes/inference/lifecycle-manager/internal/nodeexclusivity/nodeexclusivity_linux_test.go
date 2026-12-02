//go:build linux

// The detection and the takeover on Linux, pinned against a fixture procfs
// and a faked signal seam: no real process is ever stopped by these tests.
// The scanner's cases are the detection spec itself — a development node
// process, a systemd-service node process, the processes that must never
// match (vmagent, a shell, this binary's other subcommands), and this
// process's own exclusion — and the guard's cases are every refusal and
// every stop path, each asserting the complete message an operator reads.
package nodeexclusivity

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fixtureBootTime is the fake machine's boot time; with a start-tick count
// divisible by the clock rate it yields exact, assertable start times.
const fixtureBootTime = 1700000000

// recordingLogger captures the Linux takeover guard's diagnostic output.
func recordingLogger(t *testing.T) (*slog.Logger, *strings.Builder) {
	t.Helper()
	logs := &strings.Builder{}
	return slog.New(slog.NewTextHandler(logs, nil)), logs
}

// procFixtureEntry is one fabricated process in a fake procfs root: the
// four files the scan reads, spelled the way the real kernel spells them.
type procFixtureEntry struct {
	processID  int
	argv       []string
	uid        int
	cgroupPath string
	startTicks int
	// state is the stat file's state character; the default is S (running).
	state string
}

// devNodeEntry is the development holder: this binary under the dev
// runner's built path, in its login session's scope — no systemd unit.
func devNodeEntry(processID int) procFixtureEntry {
	return procFixtureEntry{
		processID:  processID,
		argv:       []string{"/home/ops/run-dev/lifecycle-manager/onprem-ai-node", "run", "--replace-running"},
		uid:        1000,
		cgroupPath: "/user.slice/user-1000.slice/user@1000.slice/session-7.scope",
		startTicks: 123400,
	}
}

// serviceNodeEntry is the installed holder: the same binary inside its
// systemd service's cgroup, running as the service's own user.
func serviceNodeEntry(processID int) procFixtureEntry {
	return procFixtureEntry{
		processID:  processID,
		argv:       []string{"/opt/onprem-ai/inference-node/4.5.0/onprem-ai-node", "run"},
		uid:        998,
		cgroupPath: "/system.slice/onprem-ai-inference-node.service",
		startTicks: 123400,
	}
}

// writeProcFixture writes a fake procfs root — one directory per entry with
// cmdline, status, cgroup, and stat, plus the root stat carrying the boot
// time the start times resolve against.
func writeProcFixture(t *testing.T, entries ...procFixtureEntry) string {
	t.Helper()
	root := t.TempDir()
	writeProcText(t, filepath.Join(root, "stat"),
		fmt.Sprintf("cpu 0 0 0 0 0 0 0 0 0 0\nbtime %d\n", fixtureBootTime))
	for _, entry := range entries {
		writeProcFixtureEntry(t, root, entry)
	}
	return root
}

// writeProcFixtureEntry adds or rewrites one pid's directory in a fake
// procfs root; the revival test plants the process systemd restarted with
// it while the stop is in flight.
func writeProcFixtureEntry(t *testing.T, root string, entry procFixtureEntry) {
	t.Helper()
	directory := filepath.Join(root, fmt.Sprintf("%d", entry.processID))
	state := entry.state
	if state == "" {
		state = "S"
	}
	comm := "onprem-ai"
	if len(entry.argv) > 0 {
		comm = filepath.Base(entry.argv[0])
	}
	writeProcText(t, filepath.Join(directory, "cmdline"), strings.Join(entry.argv, "\x00")+"\x00")
	writeProcText(t, filepath.Join(directory, "status"), fmt.Sprintf(
		"Name:\t%s\nUmask:\t0022\nState:\t%s (sleeping)\nTgid:\t%d\nPid:\t%d\nPPid:\t1200\n"+
			"Uid:\t%d\t%d\t%d\t%d\nGid:\t%d\t%d\t%d\t%d\n",
		comm, state, entry.processID, entry.processID,
		entry.uid, entry.uid, entry.uid, entry.uid,
		entry.uid, entry.uid, entry.uid, entry.uid))
	writeProcText(t, filepath.Join(directory, "cgroup"), "0::"+entry.cgroupPath+"\n")
	// The stat line's fields after "(comm)" start at field 3, so starttime
	// (field 22) sits at index 19; the rest is padding the parser walks
	// past, the shape of a real stat line.
	fields := make([]string, 44)
	for index := range fields {
		fields[index] = "0"
	}
	fields[0] = state
	fields[1] = "1200"
	fields[19] = fmt.Sprintf("%d", entry.startTicks)
	writeProcText(t, filepath.Join(directory, "stat"),
		fmt.Sprintf("%d (%s) %s", entry.processID, comm, strings.Join(fields, " ")))
}

func writeProcText(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("could not create %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("could not write %s: %v", path, err)
	}
}

// fixtureUserName is the user name the scan resolves for one uid, computed
// the same way the scan computes it, so the assertions follow the machine's
// own passwd database rather than assuming a user exists.
func fixtureUserName(uid int) string {
	return userNameText(&uid)
}

// fixtureStartedAt is the start time one entry's ticks resolve to: boot
// time plus ticks over the fixed clock rate, exact by construction.
func fixtureStartedAt(startTicks int) string {
	startedAt := time.Unix(int64(fixtureBootTime+startTicks/100), 0).UTC()
	return startedAt.Format(processStartedAtFormat)
}

// guardOptions builds one guard invocation over a fixture root with the
// waits shrunk for tests and the signal seam faked.
func guardOptions(procRoot string, signals *signalFake, takeover bool) Options {
	return Options{
		Takeover:            takeover,
		ProcRoot:            procRoot,
		SignalProcess:       signals.signal,
		TermGraceSeconds:    0.2,
		KillGraceSeconds:    0.2,
		PollIntervalSeconds: 0.01,
		RevivalWaitSeconds:  0.3,
	}
}

// withLogger attaches the recording logger to one guard invocation, so a
// test reads the takeover's own record exactly as the node's log carries it.
func withLogger(options Options, logger *slog.Logger) Options {
	options.Logger = logger
	return options
}

// TestTheScanFindsADevelopmentNodeProcessAndItsFacts pins the primary
// detection: this binary, `onprem-ai-node run`, not this process — with the facts the
// refusal names: the user the uid resolves to, no systemd unit, and the
// start time the stat fields hold.
func TestTheScanFindsADevelopmentNodeProcessAndItsFacts(t *testing.T) {
	root := writeProcFixture(t,
		devNodeEntry(1001),
		procFixtureEntry{
			processID:  1002,
			argv:       []string{"/opt/onprem-ai/vmagent", "-envflag.enable=true", "-httpListenAddr="},
			uid:        1000,
			cgroupPath: "/user.slice/user-1000.slice/user@1000.slice/session-7.scope",
			startTicks: 99900,
		},
		procFixtureEntry{
			processID:  1003,
			argv:       []string{"/bin/bash", "./dev/run-dev.sh", "--status"},
			uid:        1000,
			cgroupPath: "/user.slice/user-1000.slice/user@1000.slice/session-7.scope",
			startTicks: 99900,
		},
	)

	scan, err := scanNodeProcesses(root, os.Getpid())
	if err != nil {
		t.Fatalf("the scan failed: %v", err)
	}
	if !scan.Supported {
		t.Fatal("the Linux scan reported itself unsupported")
	}
	if len(scan.Processes) != 1 {
		t.Fatalf("the scan found %d processes (%v), want only the development node", len(scan.Processes), scan.Processes)
	}
	holder := scan.Processes[0]
	if holder.ProcessID != 1001 {
		t.Fatalf("the holder's pid = %d, want 1001", holder.ProcessID)
	}
	if holder.UserName != fixtureUserName(1000) {
		t.Fatalf("the holder's user = %q, want %q", holder.UserName, fixtureUserName(1000))
	}
	if holder.SystemdUnit != "" {
		t.Fatalf("a development process carries the systemd unit %q, want none", holder.SystemdUnit)
	}
	if holder.StartedAt == nil || startedAtText(holder.StartedAt) != fixtureStartedAt(123400) {
		t.Fatalf("the holder's start time = %v, want %s", holder.StartedAt, fixtureStartedAt(123400))
	}
}

// TestTheScanCarriesTheSystemdUnitThatOwnsTheNode pins the service case:
// the cgroup's .service suffix is carried as the unit, so the refusal can
// name the one command that actually clears the machine.
func TestTheScanCarriesTheSystemdUnitThatOwnsTheNode(t *testing.T) {
	root := writeProcFixture(t, serviceNodeEntry(4101))

	scan, err := scanNodeProcesses(root, os.Getpid())
	if err != nil {
		t.Fatalf("the scan failed: %v", err)
	}
	if len(scan.Processes) != 1 {
		t.Fatalf("the scan found %d processes, want the service's node", len(scan.Processes))
	}
	if scan.Processes[0].SystemdUnit != "onprem-ai-inference-node.service" {
		t.Fatalf("the systemd unit = %q, want onprem-ai-inference-node.service", scan.Processes[0].SystemdUnit)
	}
	if scan.Processes[0].UserName != fixtureUserName(998) {
		t.Fatalf("the service user = %q, want %q", scan.Processes[0].UserName, fixtureUserName(998))
	}
}

// TestTheScanNeverMatchesWhatIsNotThisBinaryRunningNodeRun pins the
// negative space of the detection: vmagent, a shell, this binary's other
// subcommands (doctor, the hidden collector, version), and a renamed copy
// of the binary that is not this executable and not the installation name.
func TestTheScanNeverMatchesWhatIsNotThisBinaryRunningNodeRun(t *testing.T) {
	root := writeProcFixture(t,
		procFixtureEntry{
			processID:  1002,
			argv:       []string{"/opt/onprem-ai/vmagent", "-envflag.enable=true", "-httpListenAddr="},
			uid:        1000,
			cgroupPath: "/user.slice/user-1000.slice/session-7.scope",
			startTicks: 99900,
		},
		procFixtureEntry{
			processID:  1003,
			argv:       []string{"/bin/bash", "./dev/run-dev.sh", "--status"},
			uid:        1000,
			cgroupPath: "/user.slice/user-1000.slice/session-7.scope",
			startTicks: 99900,
		},
		procFixtureEntry{
			processID:  1004,
			argv:       []string{"/usr/local/bin/onprem-ai-node", "doctor", "--verify-containers"},
			uid:        1000,
			cgroupPath: "/user.slice/user-1000.slice/session-7.scope",
			startTicks: 99900,
		},
		procFixtureEntry{
			processID:  1005,
			argv:       []string{"/usr/local/bin/onprem-ai-node", "error-reports", "collect", "er-1"},
			uid:        1000,
			cgroupPath: "/user.slice/user-1000.slice/session-7.scope",
			startTicks: 99900,
		},
		procFixtureEntry{
			processID:  1006,
			argv:       []string{"/usr/local/bin/onprem-ai-node", "version"},
			uid:        1000,
			cgroupPath: "/user.slice/user-1000.slice/session-7.scope",
			startTicks: 99900,
		},
		procFixtureEntry{
			processID:  1007,
			argv:       []string{"/opt/onprem-ai-2.9/onprem-ai-2.9", "run"},
			uid:        1000,
			cgroupPath: "/user.slice/user-1000.slice/session-7.scope",
			startTicks: 99900,
		},
		procFixtureEntry{
			processID:  1008,
			argv:       []string{"/usr/bin/llama-server", "--model", "/models/qwen.gguf"},
			uid:        1000,
			cgroupPath: "/user.slice/user-1000.slice/session-7.scope",
			startTicks: 99900,
		},
	)

	scan, err := scanNodeProcesses(root, os.Getpid())
	if err != nil {
		t.Fatalf("the scan failed: %v", err)
	}
	if len(scan.Processes) != 0 {
		t.Fatalf("the scan matched %v, want nothing: none of these is this binary running the node service", scan.Processes)
	}
}

// TestTheScanAlwaysExcludesThisProcessItself pins the self-exclusion: this
// process's own `onprem-ai-node run` is the start the check guards, and a scan that
// refused over its caller would make every start impossible.
func TestTheScanAlwaysExcludesThisProcessItself(t *testing.T) {
	selfEntry := devNodeEntry(os.Getpid())
	root := writeProcFixture(t, selfEntry, devNodeEntry(1001))

	scan, err := scanNodeProcesses(root, os.Getpid())
	if err != nil {
		t.Fatalf("the scan failed: %v", err)
	}
	if len(scan.Processes) != 1 || scan.Processes[0].ProcessID != 1001 {
		t.Fatalf("the scan found %v, want only the other holder: this process itself is always excluded",
			scan.Processes)
	}
}

// TestTheScanMatchesTheRunningExecutablesOwnName pins the second matching
// arm: a holder invoked under this executable's own basename — the test
// binary's name here, a build-tree binary's name in a development session —
// is this binary, whatever the literal installation name is.
func TestTheScanMatchesTheRunningExecutablesOwnName(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("could not resolve this test binary's own path: %v", err)
	}
	root := writeProcFixture(t, procFixtureEntry{
		processID:  1009,
		argv:       []string{executable, "run", "--replace-running"},
		uid:        1000,
		cgroupPath: "/user.slice/user-1000.slice/session-7.scope",
		startTicks: 123400,
	})

	scan, err := scanNodeProcesses(root, os.Getpid())
	if err != nil {
		t.Fatalf("the scan failed: %v", err)
	}
	if len(scan.Processes) != 1 || scan.Processes[0].ProcessID != 1009 {
		t.Fatalf("the scan found %v, want the holder running under this executable's own name", scan.Processes)
	}
}

// TestTheScanIgnoresAProcessThatAlreadyExited pins the zombie rule: a
// process that has exited holds no ports and stops nothing, and refusing a
// start over one would block the machine on a reaping that is someone
// else's business.
func TestTheScanIgnoresAProcessThatAlreadyExited(t *testing.T) {
	zombie := devNodeEntry(1001)
	zombie.state = "Z"
	root := writeProcFixture(t, zombie)

	scan, err := scanNodeProcesses(root, os.Getpid())
	if err != nil {
		t.Fatalf("the scan failed: %v", err)
	}
	if len(scan.Processes) != 0 {
		t.Fatalf("the scan found %v, want nothing: an exited process is not a running node", scan.Processes)
	}
}

// TestASecondStartRefusesNamingTheDevelopmentHolderAndTheNextStep pins the
// always-on check's plain refusal for a development holder: the holder
// named completely, why two nodes cannot share this machine, and both next
// steps — the dev session's stop for the session that supervises it, and
// --replace-running for a process this start may stop itself.
func TestASecondStartRefusesNamingTheDevelopmentHolderAndTheNextStep(t *testing.T) {
	root := writeProcFixture(t, devNodeEntry(1001))
	signals := &signalFake{live: map[int]bool{1001: true}}
	logger, logs := recordingLogger(t)

	guardError := Ensure(context.Background(), withLogger(guardOptions(root, signals, false), logger))
	if guardError == nil {
		t.Fatal("a second start was allowed although a node process is running")
	}
	for _, expected := range []string{
		fmt.Sprintf("Another inference-node process is already running on this machine "+
			"(PID 1001, user %s, started %s).", fixtureUserName(1000), fixtureStartedAt(123400)),
		"One machine runs one inference node: two would manage the same GPUs, containers and local endpoints.",
		"Stop it first -- for a development node, stop the dev session (./dev/run-dev.sh --stop) " +
			"-- or start with --replace-running to replace a node process you may stop.",
	} {
		if !strings.Contains(guardError.Error(), expected) {
			t.Fatalf("the refusal %q does not carry %q", guardError.Error(), expected)
		}
	}
	if strings.Contains(guardError.Error(), "systemd") {
		t.Fatalf("the refusal %q names systemd, but the holder is a development process", guardError.Error())
	}
	if delivered := signals.deliveredSignals(); len(delivered) != 0 {
		t.Fatalf("a plain start signalled the holder: %v", delivered)
	}
	if logs.Len() != 0 {
		t.Fatalf("a refusal was logged as though it were the takeover's own record: %q", logs.String())
	}
}

// TestASecondStartRefusesNamingTheSystemdServiceAndTheStopCommand pins the
// plain refusal for a service holder: the same opening, then the unit, its
// user, and the administrator's stop command — because killing the process
// alone would have systemd restart it.
func TestASecondStartRefusesNamingTheSystemdServiceAndTheStopCommand(t *testing.T) {
	root := writeProcFixture(t, serviceNodeEntry(4101))
	signals := &signalFake{live: map[int]bool{4101: true}}

	guardError := Ensure(context.Background(), guardOptions(root, signals, false))
	if guardError == nil {
		t.Fatal("a second start was allowed although a node process is running")
	}
	for _, expected := range []string{
		fmt.Sprintf("Another inference-node process is already running on this machine "+
			"(PID 4101, user %s, started %s).", fixtureUserName(998), fixtureStartedAt(123400)),
		"It runs as the onprem-ai-inference-node.service systemd service under user " + fixtureUserName(998) + ".",
		"Stop it as an administrator: sudo systemctl stop onprem-ai-inference-node.service " +
			"-- then start this node again.",
	} {
		if !strings.Contains(guardError.Error(), expected) {
			t.Fatalf("the refusal %q does not carry %q", guardError.Error(), expected)
		}
	}
	if strings.Contains(guardError.Error(), "./dev/run-dev.sh") {
		t.Fatalf("the refusal %q sends a development holder's next step to a systemd service", guardError.Error())
	}
	if delivered := signals.deliveredSignals(); len(delivered) != 0 {
		t.Fatalf("a plain start signalled the holder: %v", delivered)
	}
}

// TestTakeoverStopsTheHolderWithSIGTERMAndLogsTheTakeover pins the graceful
// path: one SIGTERM, the holder exits inside the wait, no SIGKILL is ever
// sent, the takeover's record is logged (not an error), and the start
// proceeds.
func TestTakeoverStopsTheHolderWithSIGTERMAndLogsTheTakeover(t *testing.T) {
	root := writeProcFixture(t, devNodeEntry(1001))
	signals := &signalFake{procRoot: root, live: map[int]bool{1001: true}, termKills: true}
	logger, logs := recordingLogger(t)

	guardError := Ensure(context.Background(), withLogger(guardOptions(root, signals, true), logger))
	if guardError != nil {
		t.Fatalf("the takeover was refused although the holder stopped cleanly: %v", guardError)
	}
	if delivered := signals.deliveredSignals(); delivered == nil ||
		strings.Join(delivered, ",") != "1001:15" {
		t.Fatalf("the stop signals = %v, want exactly one SIGTERM to pid 1001", signals.deliveredSignals())
	}
	for _, expected := range []string{
		"stopping the running inference-node process to take over",
		fmt.Sprintf("Stopped the running inference-node process (PID 1001, user %s) and took over.",
			fixtureUserName(1000)),
	} {
		if !strings.Contains(logs.String(), expected) {
			t.Fatalf("the takeover's log %q does not carry %q", logs.String(), expected)
		}
	}
}

// TestTakeoverEscalatesToSIGKILLWhenSIGTERMIsIgnored pins the escalation: a
// holder that outlives SIGTERM's whole wait gets SIGKILL within it, and the
// start proceeds once the process is gone.
func TestTakeoverEscalatesToSIGKILLWhenSIGTERMIsIgnored(t *testing.T) {
	root := writeProcFixture(t, devNodeEntry(1001))
	signals := &signalFake{procRoot: root, live: map[int]bool{1001: true}, killKills: true}
	logger, logs := recordingLogger(t)

	guardError := Ensure(context.Background(), withLogger(guardOptions(root, signals, true), logger))
	if guardError != nil {
		t.Fatalf("the takeover was refused although SIGKILL stopped the holder: %v", guardError)
	}
	if delivered := signals.deliveredSignals(); delivered == nil ||
		strings.Join(delivered, ",") != "1001:15,1001:9" {
		t.Fatalf("the stop signals = %v, want SIGTERM then SIGKILL to pid 1001", signals.deliveredSignals())
	}
	if !strings.Contains(logs.String(), "Stopped the running inference-node process (PID 1001") {
		t.Fatalf("the takeover's log %q does not carry its record", logs.String())
	}
}

// TestTakeoverRefusedByAnotherUsersProcessNamesTheStopCommand pins the
// EPERM path: the kernel refuses the signal across owners, and the refusal
// carries the instruction that actually clears the machine — the service's
// own stop command — because this process may neither stop the node nor
// prevent systemd from restarting it.
func TestTakeoverRefusedByAnotherUsersProcessNamesTheStopCommand(t *testing.T) {
	root := writeProcFixture(t, serviceNodeEntry(4101))
	signals := &signalFake{
		live:      map[int]bool{4101: true},
		termError: syscall.EPERM,
	}

	guardError := Ensure(context.Background(), guardOptions(root, signals, true))
	if guardError == nil {
		t.Fatal("the takeover was allowed although the kernel refuses the signal")
	}
	for _, expected := range []string{
		fmt.Sprintf("The takeover could not stop the running inference node (PID 4101, user %s): "+
			"this process may not stop another user's process, and a systemd service restarts its node anyway.",
			fixtureUserName(998)),
		"Stop the service as an administrator: sudo systemctl stop onprem-ai-inference-node.service " +
			"-- then start with --replace-running again.",
	} {
		if !strings.Contains(guardError.Error(), expected) {
			t.Fatalf("the refusal %q does not carry %q", guardError.Error(), expected)
		}
	}
	if delivered := signals.deliveredSignals(); delivered == nil ||
		strings.Join(delivered, ",") != "4101:15" {
		t.Fatalf("the stop signals = %v, want only the refused SIGTERM", signals.deliveredSignals())
	}
}

// TestTakeoverRefusedWhenTheSystemdServiceRevivesItsNode pins the revival
// path: the stop worked, and the service's Restart=always brought the node
// straight back under a new pid — so the takeover refuses with the service
// stop instruction instead of starting beside the revived node.
func TestTakeoverRefusedWhenTheSystemdServiceRevivesItsNode(t *testing.T) {
	root := writeProcFixture(t, serviceNodeEntry(4101))
	revived := serviceNodeEntry(4202)
	signals := &signalFake{
		procRoot:  root,
		live:      map[int]bool{4101: true},
		termKills: true,
		onTerm:    func() { writeProcFixtureEntry(t, root, revived) },
	}

	guardError := Ensure(context.Background(), guardOptions(root, signals, true))
	if guardError == nil {
		t.Fatal("the takeover was allowed although the stopped node came back")
	}
	for _, expected := range []string{
		"The running inference node was stopped but came back (PID 4202): " +
			"the onprem-ai-inference-node.service systemd service owns it and restarts it.",
		"Stop the service as an administrator: sudo systemctl stop onprem-ai-inference-node.service " +
			"-- then start with --replace-running again.",
	} {
		if !strings.Contains(guardError.Error(), expected) {
			t.Fatalf("the refusal %q does not carry %q", guardError.Error(), expected)
		}
	}
}

// TestTakeoverRefusedWhenTheProcessSurvivesBothSignals pins the wedge path:
// SIGTERM's whole wait and SIGKILL's whole wait expired and the process is
// still there — a process that survives SIGKILL is stuck in the kernel, and
// the refusal says so with where to look and what to do.
func TestTakeoverRefusedWhenTheProcessSurvivesBothSignals(t *testing.T) {
	root := writeProcFixture(t, devNodeEntry(1001))
	signals := &signalFake{live: map[int]bool{1001: true}}

	guardError := Ensure(context.Background(), guardOptions(root, signals, true))
	if guardError == nil {
		t.Fatal("the takeover was allowed although the holder survived SIGKILL")
	}
	for _, expected := range []string{
		fmt.Sprintf("The takeover could not stop the running inference node (PID 1001, user %s): "+
			"it did not exit within 0.2 seconds of SIGTERM followed by 0.2 seconds of SIGKILL.",
			fixtureUserName(1000)),
		"A process that survives SIGKILL is wedged in the kernel (usually uninterruptible I/O); " +
			"see /proc/1001/stack.",
		"Stop it as an administrator, then start with --replace-running again.",
	} {
		if !strings.Contains(guardError.Error(), expected) {
			t.Fatalf("the refusal %q does not carry %q", guardError.Error(), expected)
		}
	}
}

// TestAPortHeldByAnUnidentifiedProcessNamesThePortAndTheFinderCommand pins
// the Linux wording of the port refusal in full: the endpoint, the refusal
// to stop what was not identified, and ss — the socket inspector this
// operating system has — scoped to exactly the held port.
func TestAPortHeldByAnUnidentifiedProcessNamesThePortAndTheFinderCommand(t *testing.T) {
	held := heldLoopbackPort(t)
	root := writeProcFixture(t)
	signals := &signalFake{live: map[int]bool{}}

	guardError := Ensure(context.Background(), Options{
		Endpoints:     []LoopbackEndpoint{held},
		ProcRoot:      root,
		SignalProcess: signals.signal,
	})
	if guardError == nil {
		t.Fatal("the start was allowed although a fixed port is held")
	}
	expected := fmt.Sprintf(
		"The port %s:%d is held by a process that is not an inference node; "+
			"refusing to stop an unidentified process. Find it with: ss -tlnp sport = :%d",
		held.Host, held.Port, held.Port)
	if guardError.Error() != expected {
		t.Fatalf("the refusal = %q, want exactly %q", guardError.Error(), expected)
	}
}

// TestTheStartPassesWhenTheMachineIsFree pins the quiet case: no other node
// process, both fixed ports free, the start proceeds and nothing is
// signalled or logged beyond silence.
func TestTheStartPassesWhenTheMachineIsFree(t *testing.T) {
	root := writeProcFixture(t)
	signals := &signalFake{live: map[int]bool{}}
	logger, logs := recordingLogger(t)
	endpoints := freeLoopbackEndpoints(t, 2)

	guardError := Ensure(context.Background(), withLogger(Options{
		ProcRoot:      root,
		SignalProcess: signals.signal,
		Endpoints:     endpoints,
	}, logger))
	if guardError != nil {
		t.Fatalf("a start over a free machine was refused: %v", guardError)
	}
	if delivered := signals.deliveredSignals(); len(delivered) != 0 {
		t.Fatalf("a free machine was signalled: %v", delivered)
	}
	if logs.Len() != 0 {
		t.Fatalf("a free machine produced log lines: %q", logs.String())
	}
}
