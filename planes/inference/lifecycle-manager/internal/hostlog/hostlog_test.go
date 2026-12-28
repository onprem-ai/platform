package hostlog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/platform"
)

const serviceUnit = "onprem-ai-inference-node.service"

var (
	now   = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	since = time.Date(2026, 12, 1, 7, 45, 0, 0, time.UTC)
)

// fakeJournal answers each command by its program name, and records what ran.
type fakeJournal struct {
	stdout map[string][]string
	stderr map[string]string
	err    map[string]error
	ran    [][]string
}

func (f *fakeJournal) run(_ context.Context, argv []string, onLine func([]byte)) (string, error) {
	f.ran = append(f.ran, argv)
	for _, line := range f.stdout[argv[0]] {
		onLine([]byte(line))
	}
	return f.stderr[argv[0]], f.err[argv[0]]
}

func linuxReader(journal *fakeJournal, runsAsService bool) *reader {
	return newReader(Dependencies{
		ServiceUnit:            serviceUnit,
		Run:                    journal.run,
		OperatingSystem:        platform.OperatingSystemLinux,
		RunsAsServiceUnit:      func(string) (bool, error) { return runsAsService, nil },
		ServiceAccount:         "onprem-ai",
		JournalReadGroupExists: func() bool { return true },
		Now:                    func() time.Time { return now },
	})
}

func request(hostLog platformv1.HostLog) *platformv1.HostLogReadRequest {
	return &platformv1.HostLogReadRequest{HostLog: hostLog, Since: timestamppb.New(since)}
}

func entry(microseconds int64, identifier, pid, message string) string {
	return fmt.Sprintf(`{"__REALTIME_TIMESTAMP":"%d","SYSLOG_IDENTIFIER":%q,"_PID":%q,"MESSAGE":%q}`,
		microseconds, identifier, pid, message)
}

func TestKernelLogReadsEveryBootInTheWindowAndFormatsLines(t *testing.T) {
	killedAt := time.Date(2026, 12, 1, 7, 52, 33, 0, time.UTC).UnixMicro()
	journal := &fakeJournal{stdout: map[string][]string{"journalctl": {
		entry(killedAt, "kernel", "", "Out of memory: Killed process 3051524 (VLLM::Worker_TP) anon-rss:4897192kB"),
	}}}
	result := linuxReader(journal, true).Read(context.Background(), request(platformv1.HostLog_HOST_LOG_KERNEL))
	if result.GetError() != nil {
		t.Fatalf("error = %v", result.GetError())
	}
	want := "2026-12-01T07:52:33.000000Z kernel: Out of memory: Killed process 3051524 (VLLM::Worker_TP) anon-rss:4897192kB"
	if !slices.Equal(result.GetLines(), []string{want}) {
		t.Fatalf("lines = %q, want %q", result.GetLines(), want)
	}
	argv := strings.Join(journal.ran[0], " ")
	// -k would read the current boot only; the kill that ended the previous boot counts.
	if !strings.Contains(argv, "_TRANSPORT=kernel") || strings.Contains(argv, " -k") {
		t.Fatalf("argv = %s, want the kernel transport match without -k", argv)
	}
	if !strings.Contains(argv, fmt.Sprintf("--since=@%d", since.Unix())) ||
		!strings.Contains(argv, fmt.Sprintf("--until=@%d", now.Unix())) {
		t.Fatalf("argv = %s, want the window from since to now", argv)
	}
	if len(result.GetUnits()) != 0 || result.GetCropped() {
		t.Fatalf("units = %v cropped = %v, want none and false", result.GetUnits(), result.GetCropped())
	}
}

// journalctl takes whole seconds: the end is rounded up, or the kill of this very second is missed.
func TestAWindowThatEndsWithinASecondHoldsThatSecond(t *testing.T) {
	journal := &fakeJournal{}
	_, err := linuxReader(journal, true).readJournal(context.Background(), JournalQuery{Until: now.Add(200 * time.Millisecond)})
	if err != nil {
		t.Fatal(err)
	}
	if argv := strings.Join(journal.ran[0], " "); !strings.Contains(argv, fmt.Sprintf("--until=@%d", now.Unix()+1)) {
		t.Fatalf("argv = %s, want the window up to the next second", argv)
	}
}

func TestServiceLogReadsTheUnitAndRedactsEveryLine(t *testing.T) {
	journal := &fakeJournal{stdout: map[string][]string{"journalctl": {
		entry(1, "onprem-ai-node", "4242", "joining with --join-token sekrit-join-token-value"),
		entry(2, "systemd", "1", "onprem-ai-inference-node.service: Main process exited, code=killed, status=9/KILL"),
	}}}
	result := linuxReader(journal, true).Read(context.Background(), request(platformv1.HostLog_HOST_LOG_INFERENCE_NODE_SERVICE))
	if result.GetError() != nil {
		t.Fatalf("error = %v", result.GetError())
	}
	if strings.Contains(strings.Join(result.GetLines(), "\n"), "sekrit-join-token-value") {
		t.Fatalf("a secret reached the answer: %q", result.GetLines())
	}
	if !strings.Contains(result.GetLines()[1], "systemd[1]: onprem-ai-inference-node.service: Main process exited") {
		t.Fatalf("line = %q, want the service manager's line kept", result.GetLines()[1])
	}
	if !slices.Contains(journal.ran[0], "--unit="+serviceUnit) {
		t.Fatalf("argv = %v, want the service unit", journal.ran[0])
	}
	if !slices.Equal(result.GetUnits(), []string{serviceUnit}) {
		t.Fatalf("units = %v", result.GetUnits())
	}
}

func TestPermissionNoticeIsARefusalNamingTheGroupNeverAnEmptyLog(t *testing.T) {
	// journalctl run outside systemd-journal exits 0 with the account's own
	// lines only and this notice on stderr.
	journal := &fakeJournal{stderr: map[string]string{"journalctl": "Hint: You are currently not seeing messages from other users and the system.\n" +
		"      Users in groups 'adm', 'systemd-journal', 'wheel' can see all messages.\n"}}
	result := linuxReader(journal, true).Read(context.Background(), request(platformv1.HostLog_HOST_LOG_KERNEL))
	if result.GetError().GetCode() != permissionDeniedCode {
		t.Fatalf("error = %v, want %s", result.GetError(), permissionDeniedCode)
	}
	message := result.GetError().GetMessage()
	for _, want := range []string{
		"The kernel log was not read.\nCause:   the service account onprem-ai may not read the system journal: " +
			"it is not in the systemd-journal group",
		"\nFix:     1. Run the install command from Servers, Add Inference Node on this machine again, " +
			"with --if-installed reinstall",
	} {
		if !strings.Contains(message, want) {
			t.Fatalf("message = %q, want it to name %q", message, want)
		}
	}
	if strings.Contains(message, "groupadd") {
		t.Fatalf("message = %q, want no step that creates a group the machine has", message)
	}
	if len(result.GetLines()) != 0 {
		t.Fatalf("lines = %v, want none beside a refusal", result.GetLines())
	}
}

// TestAMachineWithoutTheJournalGroupIsToldToCreateItFirst: the install
// leaves the group out of the unit where the machine has none, so running it
// again alone would not fix the read.
func TestAMachineWithoutTheJournalGroupIsToldToCreateItFirst(t *testing.T) {
	journal := &fakeJournal{stderr: map[string]string{"journalctl": "Failed to open journal: insufficient permissions\n"}}
	reader := linuxReader(journal, true)
	reader.dependencies.JournalReadGroupExists = func() bool { return false }
	_, err := reader.readJournal(context.Background(), JournalQuery{Selection: []string{"_PID=4242"}})
	var denied *JournalAccessDeniedError
	if !errors.As(err, &denied) {
		t.Fatalf("err = %v, want a refused read", err)
	}
	steps := denied.Fix()
	if len(steps) != 2 || steps[0] != "Create the group on this machine: sudo groupadd --system systemd-journal" ||
		!strings.Contains(steps[1], "--if-installed reinstall") {
		t.Fatalf("fix = %q", steps)
	}
}

// TestAJournalQueryReadsItsSelectionAndOnlyTheBoundsItNames: a read of a
// boot names no window; the node's own bounds apply to one that names none.
func TestAJournalQueryReadsItsSelectionAndOnlyTheBoundsItNames(t *testing.T) {
	journal := &fakeJournal{stdout: map[string][]string{"journalctl": {entry(1, "kernel", "", "Kernel panic - not syncing: Out of memory")}}}
	read, err := linuxReader(journal, true).readJournal(context.Background(),
		JournalQuery{Selection: []string{KernelSelection, "--boot=0123456789abcdef0123456789abcdef"}})
	if err != nil || len(read.Lines) != 1 || read.Cropped {
		t.Fatalf("read = %+v, %v", read, err)
	}
	argv := strings.Join(journal.ran[0], " ")
	if strings.Contains(argv, "--since") || strings.Contains(argv, "--until") ||
		!strings.Contains(argv, fmt.Sprintf("--lines=%d", maximumLines+1)) ||
		!strings.HasSuffix(argv, "_TRANSPORT=kernel --boot=0123456789abcdef0123456789abcdef") {
		t.Fatalf("argv = %s", argv)
	}
}

// TestTheJournalIsReadOnLinuxOnly: another operating system has no journal,
// and says so instead of running a reader that is not there.
func TestTheJournalIsReadOnLinuxOnly(t *testing.T) {
	journal := &fakeJournal{}
	reader := newReader(Dependencies{Run: journal.run, OperatingSystem: platform.OperatingSystemMacOS})
	_, err := reader.readJournal(context.Background(), JournalQuery{Selection: []string{KernelSelection}})
	if err == nil || !strings.Contains(err.Error(), "Linux only, and this machine runs macos") || len(journal.ran) != 0 {
		t.Fatalf("err = %v ran = %v", err, journal.ran)
	}
}

func TestOOMDaemonReadsTheInstalledDaemonsOnly(t *testing.T) {
	journal := &fakeJournal{stdout: map[string][]string{
		"systemctl":  {"Id=earlyoom.service", "LoadState=loaded", "", "Id=systemd-oomd.service", "LoadState=not-found"},
		"journalctl": {entry(1, "earlyoom", "811", `sending SIGTERM to process 3515806 uid 0 "VLLM::EngineCor"`)},
	}}
	result := linuxReader(journal, true).Read(context.Background(), request(platformv1.HostLog_HOST_LOG_OOM_DAEMON))
	if result.GetError() != nil {
		t.Fatalf("error = %v", result.GetError())
	}
	if !slices.Equal(result.GetUnits(), []string{"earlyoom.service"}) {
		t.Fatalf("units = %v, want earlyoom only", result.GetUnits())
	}
	journalArgv := journal.ran[1]
	if !slices.Contains(journalArgv, "--unit=earlyoom.service") || slices.Contains(journalArgv, "--unit=systemd-oomd.service") {
		t.Fatalf("argv = %v", journalArgv)
	}
}

func TestNoOOMDaemonIsARefusalPointingAtTheKernelLog(t *testing.T) {
	journal := &fakeJournal{stdout: map[string][]string{
		"systemctl": {"Id=earlyoom.service", "LoadState=not-found", "", "Id=systemd-oomd.service", "LoadState=not-found"},
	}}
	result := linuxReader(journal, true).Read(context.Background(), request(platformv1.HostLog_HOST_LOG_OOM_DAEMON))
	if result.GetError().GetCode() != oomDaemonNotInstalledCode || !strings.Contains(result.GetError().GetMessage(), "kernel log") {
		t.Fatalf("error = %v", result.GetError())
	}
	if len(journal.ran) != 1 {
		t.Fatalf("ran = %v, want no journal read", journal.ran)
	}
}

func TestNodeOutsideItsServiceRefusesTheServiceLog(t *testing.T) {
	result := linuxReader(&fakeJournal{}, false).Read(context.Background(), request(platformv1.HostLog_HOST_LOG_INFERENCE_NODE_SERVICE))
	if result.GetError().GetCode() != notAServiceCode {
		t.Fatalf("error = %v", result.GetError())
	}
}

func TestReaderFailureKeepsItsCompleteReason(t *testing.T) {
	journal := &fakeJournal{
		stderr: map[string]string{"journalctl": "Failed to open journal: Too many open files"},
		err:    map[string]error{"journalctl": errors.New("exit status 1")},
	}
	result := linuxReader(journal, true).Read(context.Background(), request(platformv1.HostLog_HOST_LOG_KERNEL))
	if result.GetError().GetCode() != ReadFailedCode ||
		!strings.Contains(result.GetError().GetMessage(), "Too many open files") ||
		!strings.Contains(result.GetError().GetMessage(), "exit status 1") {
		t.Fatalf("error = %v", result.GetError())
	}
}

func TestNewestLinesAreKeptWithinTheBoundsAndCroppedIsSet(t *testing.T) {
	lines := []string{}
	for index := range 5 {
		lines = append(lines, entry(int64(index), "kernel", "", fmt.Sprintf("line %d", index)))
	}
	journal := &fakeJournal{stdout: map[string][]string{"journalctl": lines}}
	asked := request(platformv1.HostLog_HOST_LOG_KERNEL)
	asked.MaxLines = 2
	result := linuxReader(journal, true).Read(context.Background(), asked)
	if len(result.GetLines()) != 2 || !strings.HasSuffix(result.GetLines()[1], "line 4") || !result.GetCropped() {
		t.Fatalf("lines = %q cropped = %v, want the newest two and cropped", result.GetLines(), result.GetCropped())
	}
	if !slices.Contains(journal.ran[0], "--lines=3") {
		t.Fatalf("argv = %v, want one line beyond the bound asked for", journal.ran[0])
	}
}

func TestByteBoundDropsTheOldestLines(t *testing.T) {
	tail := newLineTail(100, 10)
	tail.add("aaaaaa")
	tail.add("bbbbbb")
	lines, cropped := tail.result()
	if !slices.Equal(lines, []string{"bbbbbb"}) || !cropped {
		t.Fatalf("lines = %q cropped = %v", lines, cropped)
	}
}

func TestInvalidRequestsAreRefused(t *testing.T) {
	reader := linuxReader(&fakeJournal{}, true)
	withoutSince := &platformv1.HostLogReadRequest{HostLog: platformv1.HostLog_HOST_LOG_KERNEL}
	unspecified := request(platformv1.HostLog_HOST_LOG_UNSPECIFIED)
	backwards := request(platformv1.HostLog_HOST_LOG_KERNEL)
	backwards.Until = timestamppb.New(since.Add(-time.Minute))
	for _, asked := range []*platformv1.HostLogReadRequest{withoutSince, unspecified, backwards} {
		if code := reader.Read(context.Background(), asked).GetError().GetCode(); code != requestInvalidCode {
			t.Fatalf("code = %q for %v", code, asked)
		}
	}
}

func TestMacOSReadsTheKernelWithLogShowAndRefusesTheOthers(t *testing.T) {
	journal := &fakeJournal{stdout: map[string][]string{"log": {
		"Timestamp                       (process)[PID]",
		"2026-12-01 07:52:33.000000+0000  localhost kernel[0]: memorystatus: killing process 42",
	}}}
	reader := newReader(Dependencies{Run: journal.run, OperatingSystem: platform.OperatingSystemMacOS, Now: func() time.Time { return now }})
	result := reader.Read(context.Background(), request(platformv1.HostLog_HOST_LOG_KERNEL))
	if result.GetError() != nil || len(result.GetLines()) != 1 || !strings.Contains(result.GetLines()[0], "memorystatus") {
		t.Fatalf("result = %v", result)
	}
	if journal.ran[0][0] != "log" || !slices.Contains(journal.ran[0], "processID == 0") {
		t.Fatalf("argv = %v", journal.ran[0])
	}
	if code := reader.Read(context.Background(), request(platformv1.HostLog_HOST_LOG_INFERENCE_NODE_SERVICE)).GetError().GetCode(); code != unsupportedOperatingSystemCode {
		t.Fatalf("service log on macOS: code = %q", code)
	}
}

func TestMessageAsBytesIsDecoded(t *testing.T) {
	line, ok := formatJournalEntry([]byte(`{"__REALTIME_TIMESTAMP":"0","SYSLOG_IDENTIFIER":"kernel","MESSAGE":[104,105]}`))
	if !ok || !strings.HasSuffix(line, "kernel: hi") {
		t.Fatalf("line = %q", line)
	}
}

// TestACancelledReadSaysSoAndWrapsTheCancellation: a reader stopped by its
// caller is not one that failed, and the caller can tell.
func TestACancelledReadSaysSoAndWrapsTheCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := runCommand(ctx, []string{"sh", "-c", "exec sleep 30"}, func([]byte) {})
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want a wrapped cancellation", err)
	}
}

func TestRunCommandReadsARealProcessLineByLine(t *testing.T) {
	var lines []string
	stderr, err := runCommand(context.Background(), []string{"sh", "-c", "printf 'a\\nb\\n'; echo oops >&2"}, func(line []byte) {
		lines = append(lines, string(line))
	})
	if err != nil || !slices.Equal(lines, []string{"a", "b"}) || strings.TrimSpace(stderr) != "oops" {
		t.Fatalf("lines = %q stderr = %q err = %v", lines, stderr, err)
	}
}
