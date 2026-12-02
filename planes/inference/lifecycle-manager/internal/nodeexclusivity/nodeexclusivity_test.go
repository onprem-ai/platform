package nodeexclusivity

// The start guard's platform-independent behavior, pinned here: a fixed
// loopback port or a health and status socket held by an unidentified
// process is refused and never killed, whatever the flag says, a socket a
// crashed node left is removed, and the platforms that cannot scan
// processes answer honestly — the port probe still runs for a plain start,
// and --replace-running is refused with the reason instead of being silently
// ignored. The Linux detection and the takeover paths it enables are pinned
// in nodeexclusivity_linux_test.go, against a fixture procfs and a faked
// signal seam.

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// signalFake answers the kernel's signal questions for a test: a set of
// live pids the test's reactions mutate as processes "exit", and a record
// of every signal the guard delivered. It is the whole signal seam, so
// EPERM, survival, and revival are all simulated without a real process.
type signalFake struct {
	mu sync.Mutex
	// procRoot is the fixture tree the kernel simulation keeps in step: a
	// real exit removes the process's /proc entry along with its live pid,
	// and the scan reads that tree, so ending a process removes both.
	procRoot string
	// live holds the pids that exist; everything else answers ESRCH to the
	// existence probe.
	live map[int]bool
	sent []string
	// termError is returned for SIGTERM instead of delivering it (EPERM
	// above all); termKills makes SIGTERM end the process, the graceful
	// exit path.
	termError error
	termKills bool
	// killKills makes SIGKILL end the process; without it the process
	// survives both signals, the wedged path.
	killKills bool
	// onTerm runs after SIGTERM is delivered, before the wait starts: the
	// revival test plants the process systemd restarted here.
	onTerm func()
}

func (fake *signalFake) signal(processID int, signal syscall.Signal) error {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.sent = append(fake.sent, fmt.Sprintf("%d:%d", processID, int(signal)))
	switch signal {
	case 0:
		if fake.live[processID] {
			return nil
		}
		return syscall.ESRCH
	case syscall.SIGTERM:
		if fake.termError != nil {
			return fake.termError
		}
		if fake.termKills {
			fake.endProcess(processID)
		}
		if fake.onTerm != nil {
			fake.onTerm()
		}
	case syscall.SIGKILL:
		if fake.killKills {
			fake.endProcess(processID)
		}
	}
	return nil
}

// endProcess simulates the kernel's whole exit, not only the signal answer:
// the pid leaves the live set (ESRCH to the existence probe from then on)
// and its entry disappears from the proc tree the scan reads.
func (fake *signalFake) endProcess(processID int) {
	delete(fake.live, processID)
	if fake.procRoot != "" {
		_ = os.RemoveAll(filepath.Join(fake.procRoot, strconv.Itoa(processID)))
	}
}

// deliveredSignals lists the stop signals sent, without the existence
// probes: what an operator's process actually received.
func (fake *signalFake) deliveredSignals() []string {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	var delivered []string
	for _, entry := range fake.sent {
		if !strings.HasSuffix(entry, ":0") {
			delivered = append(delivered, entry)
		}
	}
	return delivered
}

// fmtEndpoint renders one endpoint the way the refusal messages render it,
// so an assertion spells exactly what an operator reads.
func fmtEndpoint(endpoint LoopbackEndpoint) string {
	return endpoint.Host + ":" + strconv.Itoa(endpoint.Port)
}

// heldLoopbackPort binds one loopback port and keeps it for the test's
// duration: the holder the probe must find, and never kill.
func heldLoopbackPort(t *testing.T) LoopbackEndpoint {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("could not bind a loopback port to hold: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	port := listener.Addr().(*net.TCPAddr).Port
	return LoopbackEndpoint{Host: "127.0.0.1", Port: port}
}

// freeLoopbackEndpoints reserves nothing and asks the kernel for ports that
// are free right now, so the probe's pass is not the test machine's state.
func freeLoopbackEndpoints(t *testing.T, count int) []LoopbackEndpoint {
	t.Helper()
	endpoints := make([]LoopbackEndpoint, 0, count)
	for range count {
		listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("could not find a free loopback port: %v", err)
		}
		port := listener.Addr().(*net.TCPAddr).Port
		if err := listener.Close(); err != nil {
			t.Fatalf("could not release the probe port %d: %v", port, err)
		}
		endpoints = append(endpoints, LoopbackEndpoint{Host: "127.0.0.1", Port: port})
	}
	return endpoints
}

// withScanStub stands the platform seam in for one test and restores it
// after: the guard's behavior when a platform cannot scan is testable
// everywhere, not only on that platform.
func withScanStub(t *testing.T, result scanResult) {
	t.Helper()
	real := scanNodeProcesses
	scanNodeProcesses = func(procRoot string, selfProcessID int) (scanResult, error) {
		return result, nil
	}
	t.Cleanup(func() { scanNodeProcesses = real })
}

// TestAPortHeldByAnUnidentifiedProcessIsRefusedAndNeverSignalled pins the
// safety rule the whole check stands on: a holder the detection did not
// identify is never killed — not by the plain start, and not by the flag
// that authorizes stopping a node process, because an unidentified holder
// is not that authorization.
func TestAPortHeldByAnUnidentifiedProcessIsRefusedAndNeverSignalled(t *testing.T) {
	held := heldLoopbackPort(t)
	signals := &signalFake{live: map[int]bool{}}
	options := Options{
		Endpoints:     []LoopbackEndpoint{held},
		ProcRoot:      t.TempDir(),
		SignalProcess: signals.signal,
	}

	guardError := Ensure(context.Background(), options)
	if guardError == nil {
		t.Fatal("the start was allowed although a fixed port is held")
	}
	if !strings.Contains(guardError.Error(), "refusing to stop an unidentified process") {
		t.Fatalf("the refusal %q does not say the holder was not stopped", guardError.Error())
	}
	if !strings.Contains(guardError.Error(), fmtEndpoint(held)) {
		t.Fatalf("the refusal %q does not name the held endpoint %s", guardError.Error(), fmtEndpoint(held))
	}
	if delivered := signals.deliveredSignals(); len(delivered) != 0 {
		t.Fatalf("signals were delivered to the unidentified holder: %v", delivered)
	}
}

// TestTakeoverNeverKillsAnUnidentifiedPortHolder runs the same held port
// with the takeover flag: the flag authorizes stopping a detected node
// process, and an unidentified holder stays outside what it authorizes.
func TestTakeoverNeverKillsAnUnidentifiedPortHolder(t *testing.T) {
	withScanStub(t, scanResult{Supported: true})
	held := heldLoopbackPort(t)
	signals := &signalFake{live: map[int]bool{}}
	options := Options{
		Takeover:      true,
		Endpoints:     []LoopbackEndpoint{held},
		ProcRoot:      t.TempDir(),
		SignalProcess: signals.signal,
	}

	guardError := Ensure(context.Background(), options)
	if guardError == nil {
		t.Fatal("the takeover start was allowed although a fixed port is held")
	}
	if !strings.Contains(guardError.Error(), "refusing to stop an unidentified process") {
		t.Fatalf("the refusal %q does not say the holder was not stopped", guardError.Error())
	}
	if delivered := signals.deliveredSignals(); len(delivered) != 0 {
		t.Fatalf("signals were delivered to the unidentified holder: %v", delivered)
	}
}

// TestTheStubScanRefusesTakeoverWithTheReason pins the stub platforms'
// answer to --replace-running: the flag is refused with the complete reason —
// process-scan takeover is Linux-only for now — never silently ignored,
// because a takeover that killed nothing and named no one would look like
// success while the machine still runs two nodes' worth of collision.
func TestTheStubScanRefusesTakeoverWithTheReason(t *testing.T) {
	withScanStub(t, scanResult{
		Supported: false,
		UnsupportedReason: "replacing a running inference node requires the Linux process scan, " +
			"which this operating system (stub) does not expose.",
	})
	options := Options{Takeover: true, Endpoints: freeLoopbackEndpoints(t, 1)}

	guardError := Ensure(context.Background(), options)
	if guardError == nil {
		t.Fatal("the stub scan allowed --replace-running, which it cannot honor")
	}
	for _, expected := range []string{
		"Starting with --replace-running is not supported on this operating system",
		"requires the Linux process scan",
		"Stop the running inference node by hand, then start this node again",
	} {
		if !strings.Contains(guardError.Error(), expected) {
			t.Fatalf("the takeover refusal %q does not carry %q", guardError.Error(), expected)
		}
	}
}

// TestTheStubScanStillProbesThePortsForAPlainStart pins what the stub
// platforms keep: the port probe, the one check that needs no process
// tree. A plain start passes over free ports and refuses over a held one —
// naming the holder as unidentified, which on a platform without a scan is
// the honest statement, not the Linux branch's checked "not an inference
// node".
func TestTheStubScanStillProbesThePortsForAPlainStart(t *testing.T) {
	withScanStub(t, scanResult{Supported: false, UnsupportedReason: "the stub cannot scan"})
	if err := Ensure(context.Background(), Options{
		Endpoints: freeLoopbackEndpoints(t, 1),
		ProcRoot:  t.TempDir(),
	}); err != nil {
		t.Fatalf("a plain start over free ports was refused: %v", err)
	}

	held := heldLoopbackPort(t)
	guardError := Ensure(context.Background(), Options{
		Endpoints: []LoopbackEndpoint{held},
		ProcRoot:  t.TempDir(),
	})
	if guardError == nil {
		t.Fatal("a plain start over a held port was allowed")
	}
	for _, expected := range []string{
		fmtEndpoint(held),
		"a process this start cannot identify on this operating system",
		"refusing to stop an unidentified process",
	} {
		if !strings.Contains(guardError.Error(), expected) {
			t.Fatalf("the held-port refusal %q does not carry %q", guardError.Error(), expected)
		}
	}
}

// TestAProbeFailureThatIsNotAnAddressInUseCarriesItsWholeReason pins the
// error-transparency boundary of the probe itself: a bind failure that is
// not "already in use" is an unexpected failure and reaches the operator
// with its complete reason, never as a claim about a holder that was never
// identified.
func TestAProbeFailureThatIsNotAnAddressInUseCarriesItsWholeReason(t *testing.T) {
	// A port outside the TCP range fails the bind inside the network stack,
	// deterministically and without touching the network.
	invalid := LoopbackEndpoint{Host: "127.0.0.1", Port: 70000}
	withScanStub(t, scanResult{Supported: true})

	guardError := Ensure(context.Background(), Options{Endpoints: []LoopbackEndpoint{invalid}})
	if guardError == nil {
		t.Fatal("the probe of an invalid endpoint was allowed")
	}
	for _, expected := range []string{
		"this start could not check whether 127.0.0.1:70000 is free to listen on",
		"invalid port",
	} {
		if !strings.Contains(guardError.Error(), expected) {
			t.Fatalf("the probe failure %q does not carry %q", guardError.Error(), expected)
		}
	}
	if strings.Contains(guardError.Error(), "held by") {
		t.Fatalf("the probe failure %q claims a holder it never identified", guardError.Error())
	}
}

// shortSocketPath is a socket path in a short temporary directory: a Unix
// socket path has a length limit, and a test's own directory can be long.
func shortSocketPath(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("", "excl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	return filepath.Join(directory, "diagnostics.sock")
}

// staleSocket leaves a socket file nothing listens on, the way a node that
// was killed leaves its own: the listener is closed without unlinking.
func staleSocket(t *testing.T) string {
	t.Helper()
	path := shortSocketPath(t)
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("the stale socket file was not left behind: %v", err)
	}
	return path
}

// TestAStaleDiagnosticsSocketIsRemovedAndTheStartProceeds: a node that
// crashed leaves its socket file; the next start removes it, never refuses.
func TestAStaleDiagnosticsSocketIsRemovedAndTheStartProceeds(t *testing.T) {
	withScanStub(t, scanResult{Supported: true})
	path := staleSocket(t)
	if err := Ensure(context.Background(), Options{DiagnosticsSocket: path}); err != nil {
		t.Fatalf("Ensure() = %v, want the stale socket removed and the start to proceed", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("the stale socket is still there (lstat err=%v)", err)
	}
	running, _, err := RunningNode(Options{DiagnosticsSocket: path})
	if err != nil || running {
		t.Fatalf("RunningNode() = %v, %v; want no node running", running, err)
	}
}

// TestAServedDiagnosticsSocketIsRefusedAndKept: a process that answers on
// the socket is another node with this data directory; it is refused, its
// socket is kept, and it is never signalled.
func TestAServedDiagnosticsSocketIsRefusedAndKept(t *testing.T) {
	for _, supported := range []bool{true, false} {
		withScanStub(t, scanResult{Supported: supported, UnsupportedReason: "___probe___ no scan."})
		path := shortSocketPath(t)
		listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", path)
		if err != nil {
			t.Fatal(err)
		}
		fake := &signalFake{live: map[int]bool{}}
		guardError := Ensure(context.Background(), Options{DiagnosticsSocket: path, SignalProcess: fake.signal})
		if guardError == nil {
			t.Fatalf("scan supported=%v: Ensure() = nil, want the served socket refused", supported)
		}
		for _, want := range []string{path, "Another inference node already serves", "Stop it first"} {
			if !strings.Contains(guardError.Error(), want) {
				t.Fatalf("scan supported=%v: the refusal lacks %q: %v", supported, want, guardError)
			}
		}
		if delivered := fake.deliveredSignals(); len(delivered) != 0 {
			t.Fatalf("an unidentified socket holder was signalled: %v", delivered)
		}
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("the served socket was removed: %v", err)
		}
		if !supported {
			// Without the process scan, the served socket is the answer.
			running, description, err := RunningNode(Options{DiagnosticsSocket: path})
			if err != nil || !running || !strings.Contains(description, path) {
				t.Fatalf("RunningNode() = %v, %q, %v; want the served socket reported", running, description, err)
			}
		}
		_ = listener.Close()
	}
}

// TestAFileThatIsNotASocketIsRefusedAndKept: whatever sits at the socket's
// path that is not a socket is not this node's to remove.
func TestAFileThatIsNotASocketIsRefusedAndKept(t *testing.T) {
	withScanStub(t, scanResult{Supported: true})
	path := shortSocketPath(t)
	if err := os.WriteFile(path, []byte("___probe___"), 0o600); err != nil {
		t.Fatal(err)
	}
	guardError := Ensure(context.Background(), Options{DiagnosticsSocket: path})
	if guardError == nil || !strings.Contains(guardError.Error(), "is not a socket") || !strings.Contains(guardError.Error(), path) {
		t.Fatalf("Ensure() = %v, want the refusal naming the file", guardError)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != "___probe___" {
		t.Fatalf("the file was changed: %q, %v", body, err)
	}
}

// TestAnotherProgramOnTheFormerNodePortsDoesNotStopTheStart: the node no
// longer listens on 9317 or 8429, so a program holding them is no concern
// of the start guard. The guard probes only the metrics relay's port and
// the socket, and with both free the start proceeds whatever holds the
// former ports.
func TestAnotherProgramOnTheFormerNodePortsDoesNotStopTheStart(t *testing.T) {
	withScanStub(t, scanResult{Supported: true})
	for _, port := range []int{9317, 8429} {
		listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			// Another program on this machine already holds it: the same
			// situation the test sets up.
			continue
		}
		t.Cleanup(func() { _ = listener.Close() })
	}
	if err := Ensure(context.Background(), Options{
		DiagnosticsSocket: shortSocketPath(t),
		Endpoints:         freeLoopbackEndpoints(t, 1),
	}); err != nil {
		t.Fatalf("Ensure() = %v, want the start to proceed with the former node ports held", err)
	}
}
