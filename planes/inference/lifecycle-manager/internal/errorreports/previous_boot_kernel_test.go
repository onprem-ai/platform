// The out-of-memory restart's tests: the kernel's real lines of a boot that
// ended in an out-of-memory panic become one inference-node-restarted-out-of-
// memory report with the panic line as its cause and the kernel lines as its
// evidence; a streak of such reboots is one report with a count; a refused
// read keeps unclean-shutdown and says why; a boot that ended without an
// out-of-memory panic, or a journal with no previous boot, is never reported
// as out of memory.
package errorreports

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hostlog"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// TestARestartAfterTheSettingWasClearedNamesOnlyTheLoadFix: an administrator
// who set vm.panic_on_oom to 0 since gets no step to change it again, and an
// unreadable setting is said, never guessed.
func TestARestartAfterTheSettingWasClearedNamesOnlyTheLoadFix(t *testing.T) {
	found := &outOfMemoryPanic{PanicLine: "Kernel panic - not syncing: Out of memory: system-wide panic_on_oom is enabled"}
	cleared := outOfMemoryRestartMessage(found, hardware.PanicOnOutOfMemory{Value: "0"}, nil)
	if strings.Contains(cleared, "sysctl") || !strings.HasSuffix(cleared, "\nFix:     1. Deploy fewer replicas on this machine, or a model that fits in its RAM") {
		t.Fatalf("message after the setting was cleared:\n%s", cleared)
	}
	unread := outOfMemoryRestartMessage(found, hardware.PanicOnOutOfMemory{}, errors.New("could not read /proc/sys/vm/panic_on_oom: permission denied"))
	if !strings.Contains(unread, "Fix:     1. Check vm.panic_on_oom on this machine (sysctl vm.panic_on_oom)") {
		t.Fatalf("message with the setting unread:\n%s", unread)
	}
	if got := panicOnOutOfMemoryEvidence(hardware.PanicOnOutOfMemory{}, errors.New("permission denied")); got != "could not be read: permission denied" {
		t.Fatalf("evidence = %q", got)
	}
}

// The boot ids of the tests, shaped like /proc/sys/kernel/random/boot_id.
const (
	deadBootID    = "0b6e6c1e-4a52-4c39-9d43-5a0b8e0f6a11"
	currentBootIs = "7f2d9a40-1c3b-4e8f-a1d2-9b3c4d5e6f70"
)

// outOfMemoryPanicJournal is the kernel log of a boot that ended in an
// out-of-memory panic, as the node's journal reader writes it: the
// incident's real oom-killer and panic lines, with the dump between them in
// the shape kernel 6.12 prints it.
const outOfMemoryPanicJournal = `2026-11-29T10:00:05.001000Z kernel: nvidia: loading out-of-tree module taints kernel.
2026-11-29T10:01:37.638492Z kernel: pt_nccl_watchdg invoked oom-killer: gfp_mask=0x140cca(GFP_HIGHUSER_MOVABLE|__GFP_COMP), order=0, oom_score_adj=0
2026-11-29T10:01:37.638520Z kernel: CPU: 12 PID: 4711 Comm: pt_nccl_watchdg Not tainted 6.12.0-211.68.1.el10_2.x86_64 #1
2026-11-29T10:01:37.638600Z kernel: Mem-Info:
2026-11-29T10:01:37.638700Z kernel: Free swap  = 0kB
2026-11-29T10:01:37.638701Z kernel: Total swap = 0kB
2026-11-29T10:01:37.638702Z kernel: 134139757 pages RAM
2026-11-29T10:01:37.638800Z kernel: Tasks state (memory values in pages):
2026-11-29T10:01:37.638801Z kernel: [  pid  ]   uid  tgid total_vm      rss rss_anon rss_file rss_shmem pgtables_bytes swapents oom_score_adj name
2026-11-29T10:01:37.638802Z kernel: [      1]     0     1    43811     3123     1024     2099         0   200704        0             0 systemd
2026-11-29T10:01:37.638803Z kernel: [    812]     0   812    61234     2010      900     1110         0   188416        0         -1000 systemd-udevd
2026-11-29T10:01:37.638804Z kernel: [   2210]   998  2210 39123456 61200000 61100000   100000         0 501219328        0             0 python3
2026-11-29T10:01:37.638805Z kernel: [   2290]   998  2290 38123456 60100000 60000000   100000         0 491219328        0             0 pt_main_thread
2026-11-29T10:01:37.638806Z kernel: [   3301]   995  3301   912345   400000   390000    10000         0  9019328        0             0 onprem-ai-node
2026-11-29T10:01:37.638807Z kernel: [   3400]     0  3400   212345    90000    80000    10000         0  2019328        0             0 dockerd
2026-11-29T10:01:37.638808Z kernel: [   3401]     0  3401   112345    50000    40000    10000         0  1019328        0             0 containerd
2026-11-29T10:01:37.638809Z kernel: [   4711]   998  4711   512345   300000   290000    10000         0  5019328        0             0 pt_nccl_watchdg
2026-11-29T10:01:37.638900Z kernel: oom-kill:constraint=CONSTRAINT_NONE,nodemask=(null),cpuset=/,mems_allowed=0-1,global_oom,task_memcg=/,task=python3,pid=2210,uid=998
2026-11-29T10:01:37.639000Z kernel: Kernel panic - not syncing: Out of memory: system-wide panic_on_oom is enabled
2026-11-29T10:01:37.639100Z kernel: CPU: 12 PID: 4711 Comm: pt_nccl_watchdg Not tainted 6.12.0-211.68.1.el10_2.x86_64 #1`

// outOfMemoryPanicCrashFile is the same panic as kdump's vmcore-dmesg.txt
// holds it: no host and no "kernel:" tag.
const outOfMemoryPanicCrashFile = `[   97.638492] pt_nccl_watchdg invoked oom-killer: gfp_mask=0x140cca(GFP_HIGHUSER_MOVABLE|__GFP_COMP), order=0, oom_score_adj=0
[   97.638700] Free swap  = 0kB
[   97.638801] [  pid  ]   uid  tgid total_vm      rss rss_anon rss_file rss_shmem pgtables_bytes swapents oom_score_adj name
[   97.638804] [   2210]   998  2210 39123456 61200000 61100000   100000         0 501219328        0             0 python3
[   97.639000] Kernel panic - not syncing: Out of memory: system-wide panic_on_oom is enabled
`

// stubPreviousBoot names this boot and replaces the kernel log reader for
// one test. A nil reader fails the test when it is called: the test's boot
// did not end, so nothing may read its kernel log.
func stubPreviousBoot(
	t *testing.T, bootID string,
	reader func(previousBootID string, previousStartedAt time.Time) (previousBootKernelLog, error),
) {
	t.Helper()
	previousBootIDSource, previousReader := currentBootID, readPreviousBootKernelLog
	currentBootID = func() (string, string) { return bootID, "" }
	if reader == nil {
		reader = func(previousBootID string, _ time.Time) (previousBootKernelLog, error) {
			t.Errorf("the kernel log of boot %s was read, but the machine did not restart", previousBootID)
			return previousBootKernelLog{}, errors.New("not expected")
		}
	}
	readPreviousBootKernelLog = reader
	t.Cleanup(func() {
		currentBootID, readPreviousBootKernelLog = previousBootIDSource, previousReader
	})
	// The start reads the dead process's own journal too; a test never reads
	// the journal of the machine it runs on. A test that needs lines stubs
	// them again after this.
	stubPreviousProcessLog(t, "", errors.New("___probe___ this test reads no journal"))
	// Nor the machine's own vm.panic_on_oom: the incident's setting, set in
	// the incident's file.
	stubPanicOnOutOfMemory(t, hardware.PanicOnOutOfMemory{
		Value: "1", SetIn: []string{"/etc/sysctl.d/60-onprem-ai.conf (line 1): vm.panic_on_oom = 1"},
	}, nil)
}

// stubPanicOnOutOfMemory answers the read of the machine's vm.panic_on_oom.
func stubPanicOnOutOfMemory(t *testing.T, setting hardware.PanicOnOutOfMemory, err error) {
	t.Helper()
	previous := readPanicOnOutOfMemory
	readPanicOnOutOfMemory = func() (hardware.PanicOnOutOfMemory, error) { return setting, err }
	t.Cleanup(func() { readPanicOnOutOfMemory = previous })
}

// journalWith is a reader that answers the given kernel log for the dead
// boot, and records the boot it was asked for.
func journalWith(t *testing.T, text string) func(string, time.Time) (previousBootKernelLog, error) {
	return func(previousBootID string, _ time.Time) (previousBootKernelLog, error) {
		if previousBootID != deadBootID {
			t.Errorf("the kernel log of boot %q was read, want the dead boot %s", previousBootID, deadBootID)
		}
		return previousBootKernelLog{Text: text, Source: "the journal of boot " + previousBootID}, nil
	}
}

func TestTheKernelLinesOfAnOutOfMemoryPanicAreFound(t *testing.T) {
	found, ok := findOutOfMemoryPanic(outOfMemoryPanicJournal)
	if !ok {
		t.Fatal("the out-of-memory panic was not found")
	}
	if found.PanicLine != "Kernel panic - not syncing: Out of memory: system-wide panic_on_oom is enabled" {
		t.Fatalf("panic line = %q", found.PanicLine)
	}
	if found.LargestProcess != "python3 (pid 2210)" {
		t.Fatalf("largest process = %q", found.LargestProcess)
	}
	lines := strings.Split(found.KernelLines, "\n")
	// The oom-killer line, the header, the five largest rows, the note on
	// the rows left out, the three memory lines and the panic, in that order.
	want := []string{
		"pt_nccl_watchdg invoked oom-killer: gfp_mask=0x140cca(GFP_HIGHUSER_MOVABLE|__GFP_COMP)",
		"[  pid  ]   uid  tgid total_vm      rss",
		"python3",
		"pt_main_thread",
		"onprem-ai-node",
		"pt_nccl_watchdg",
		"dockerd",
		"... 3 smaller processes of the table are in the error report package",
		"Free swap  = 0kB",
		"Total swap = 0kB",
		"134139757 pages RAM",
		"Kernel panic - not syncing: Out of memory: system-wide panic_on_oom is enabled",
	}
	if len(lines) != len(want) {
		t.Fatalf("kernel lines = %d lines, want %d:\n%s", len(lines), len(want), found.KernelLines)
	}
	for index, fragment := range want {
		if !strings.Contains(lines[index], fragment) {
			t.Fatalf("kernel line %d = %q, want it to hold %q", index, lines[index], fragment)
		}
	}
	if strings.Contains(found.KernelLines, "systemd-udevd") {
		t.Fatalf("a small process was kept: %s", found.KernelLines)
	}
	if found.HostMemory != "Free swap  = 0kB; Total swap = 0kB; 134139757 pages RAM" {
		t.Fatalf("host memory = %q", found.HostMemory)
	}
}

// TestTheJournalOfTheBootThatEndedIsReadByItsID: the node's journal reader
// reads the kernel's lines of that boot, named by its id, and its lines are
// the ones the panic is found in.
func TestTheJournalOfTheBootThatEndedIsReadByItsID(t *testing.T) {
	previous := readJournal
	t.Cleanup(func() { readJournal = previous })
	var asked hostlog.JournalQuery
	readJournal = func(_ context.Context, query hostlog.JournalQuery) (hostlog.JournalLines, error) {
		asked = query
		return hostlog.JournalLines{Lines: []string{
			"2026-11-29T10:02:28.000000Z kernel: python3 invoked oom-killer: gfp_mask=0x0",
			"2026-11-29T10:02:28.100000Z kernel: Free swap  = 0kB",
			"2026-11-29T10:02:29.000000Z kernel: Kernel panic - not syncing: Out of memory: system-wide panic_on_oom is enabled",
		}}, nil
	}
	kernelLog, err := readPreviousBootKernelLogFromJournal("01234567-89ab-cdef-0123-456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked.Selection, []string{hostlog.KernelSelection, "--boot=0123456789abcdef0123456789abcdef"}) ||
		!asked.Since.IsZero() || !asked.Until.IsZero() {
		t.Fatalf("query = %+v, want the kernel lines of that boot", asked)
	}
	found, ok := findOutOfMemoryPanic(kernelLog.Text)
	if !ok || found.HostMemory != "Free swap  = 0kB" {
		t.Fatalf("found = %+v, %v; want the panic and the memory line without its prefix", found, ok)
	}

	readJournal = func(context.Context, hostlog.JournalQuery) (hostlog.JournalLines, error) {
		return hostlog.JournalLines{}, nil
	}
	if _, err := readPreviousBootKernelLogFromJournal("01234567-89ab-cdef-0123-456789abcdef"); err == nil ||
		!strings.Contains(err.Error(), "the journal holds no kernel line of boot 01234567-89ab-cdef-0123-456789abcdef") {
		t.Fatalf("an empty journal: err = %v", err)
	}
}

func TestTheKdumpFileFormIsFoundToo(t *testing.T) {
	found, ok := findOutOfMemoryPanic(outOfMemoryPanicCrashFile)
	if !ok {
		t.Fatal("the out-of-memory panic of the kdump file was not found")
	}
	if found.LargestProcess != "python3 (pid 2210)" ||
		!strings.HasSuffix(found.KernelLines,
			"Kernel panic - not syncing: Out of memory: system-wide panic_on_oom is enabled") {
		t.Fatalf("found = %+v", found)
	}
}

func TestABootThatEndedWithoutAnOutOfMemoryPanicIsNotOne(t *testing.T) {
	for name, kernelLog := range map[string]string{
		"a clean reboot": "2026-11-29T10:00:05.000000Z kernel: nvidia: loading module\n" +
			"2026-11-29T10:08:20.000000Z kernel: reboot: Restarting system",
		"another panic": "2026-11-29T10:03:20.000000Z kernel: Kernel panic - not syncing: Fatal exception in interrupt",
		"an oom kill that did not panic": "2026-11-29T10:01:37.600000Z kernel: python3 invoked oom-killer: gfp_mask=0x0\n" +
			"2026-11-29T10:01:37.700000Z kernel: Out of memory: Killed process 2210 (python3)",
		"no lines at all": "",
	} {
		t.Run(name, func(t *testing.T) {
			if found, ok := findOutOfMemoryPanic(kernelLog); ok {
				t.Fatalf("an out-of-memory panic was found: %+v", found)
			}
		})
	}
}

func TestAPanicAfterAnOomKillerLineIsOutOfMemory(t *testing.T) {
	kernelLog := "2026-11-29T10:01:37.600000Z kernel: python3 invoked oom-killer: gfp_mask=0x0\n" +
		"2026-11-29T10:01:37.700000Z kernel: Out of memory: Killed process 2210 (python3) total-vm:1kB\n" +
		"2026-11-29T10:01:38.000000Z kernel: Kernel panic - not syncing: Attempted to kill init! exitcode=0x00000009"
	found, ok := findOutOfMemoryPanic(kernelLog)
	if !ok {
		t.Fatal("a panic after an oom-killer line was not taken as out of memory")
	}
	if !strings.Contains(found.KernelLines, "Out of memory: Killed process 2210") {
		t.Fatalf("the kill line is missing: %s", found.KernelLines)
	}
	if found.LargestProcess != "" {
		t.Fatalf("a largest process was invented without a task table: %q", found.LargestProcess)
	}
}

func TestTheKernelLinesAreRedactedAndKeepTheirNewestLines(t *testing.T) {
	lines := []string{"2026-11-29T10:00:01.000000Z kernel: python3 invoked oom-killer: gfp_mask=0x0"}
	for index := range 200 {
		lines = append(lines, fmt.Sprintf("[ 2.%d] host kernel: Free swap  = %dkB %s", index, index,
			strings.Repeat("x", 100)))
	}
	lines = append(lines,
		"2026-11-29T10:00:03.000000Z kernel: Kernel panic - not syncing: Out of memory: api_key=sk-live-supersecret")
	found, ok := findOutOfMemoryPanic(strings.Join(lines, "\n"))
	if !ok {
		t.Fatal("the out-of-memory panic was not found")
	}
	if strings.Contains(found.KernelLines, "sk-live-supersecret") ||
		strings.Contains(found.PanicLine, "sk-live-supersecret") {
		t.Fatalf("a secret survived: %s", found.KernelLines)
	}
	if len([]rune(found.KernelLines)) > previousBootKernelLinesMaxCharacters {
		t.Fatalf("kernel lines are %d characters, above %d",
			len([]rune(found.KernelLines)), previousBootKernelLinesMaxCharacters)
	}
	if !strings.Contains(found.KernelLines, "Kernel panic - not syncing: Out of memory") {
		t.Fatalf("the newest line, the panic, was cropped: %s", found.KernelLines)
	}
}

// TestAnOutOfMemoryRestartSeedsTheDeadProcesssLines: the start reads the
// dead process's own lines once, whatever the cause, so an out-of-memory
// restart's package holds them as an unclean shutdown's does.
func TestAnOutOfMemoryRestartSeedsTheDeadProcesssLines(t *testing.T) {
	fixture := installTestWriter(t)
	dataDirectory := t.TempDir()
	writeLeftoverMarker(t, dataDirectory, 3301, deadBootID, "3.1.0")
	stubPreviousBoot(t, currentBootIs, journalWith(t, outOfMemoryPanicJournal))
	stubPreviousProcessLog(t, "2026-11-29T10:01:30.000000Z onprem-ai-node[3301]: loading the model", nil)

	row := fixture.store.row(ReportUncleanShutdownIfMarked(dataDirectory, nil).ErrorReportID)

	if row.Report.Error.Code != CodeInferenceNodeRestartedOutOfMemory {
		t.Fatalf("error.code = %q", row.Report.Error.Code)
	}
	logTail, err := os.ReadFile(filepath.Join(row.PackagePath, "log_tail.txt"))
	if err != nil || !strings.Contains(string(logTail), "onprem-ai-node[3301]: loading the model") {
		t.Fatalf("log_tail.txt = %q (%v), want the dead process's lines the start read", logTail, err)
	}
}

// TestTheDeathContextIsRedactedWhereItLeavesTheNode: the log read's reason
// and vm.panic_on_oom's evidence are stored as read, and redacted at the one
// boundary every context value leaves the node by.
func TestTheDeathContextIsRedactedWhereItLeavesTheNode(t *testing.T) {
	installTestWriter(t)
	writer := ErrorReportWriter()
	stubPreviousBoot(t, currentBootIs, journalWith(t, outOfMemoryPanicJournal))
	stubPreviousProcessLog(t, "", errors.New("journalctl failed: api_key=sk-live-supersecret"))
	stubPanicOnOutOfMemory(t, hardware.PanicOnOutOfMemory{}, errors.New("could not read: token=sk-live-othersecret"))
	marker := &StartMarker{PID: 3301, BootID: deadBootID, Version: "3.1.0"}
	found, ok := findOutOfMemoryPanic(outOfMemoryPanicJournal)
	if !ok {
		t.Fatal("no panic in the fixture")
	}

	request, _, _ := deathReportRequest(writer, marker, previousBootFinding{OutOfMemory: &found, Source: "the journal"})

	sent := errorReportToProtobuf(Report{Error: request.Error}).GetError().GetContext()
	for _, key := range []string{knownerrors.PreviousProcessLogReadError, knownerrors.PanicOnOutOfMemory} {
		if request.Error.Context[key] == "" {
			t.Fatalf("context[%s] is empty, want the reason", key)
		}
		if strings.Contains(sent[key], "sk-live") || !strings.Contains(sent[key], "[REDACTED]") {
			t.Fatalf("sent context[%s] = %q, want the secret redacted", key, sent[key])
		}
	}
}

func TestAnOutOfMemoryRestartWritesOneReportNamingTheCause(t *testing.T) {
	fixture := installTestWriter(t)
	dataDirectory := t.TempDir()
	writeLeftoverMarker(t, dataDirectory, 3301, deadBootID, "3.1.0")
	stubPreviousBoot(t, currentBootIs, journalWith(t, outOfMemoryPanicJournal))

	errorReportID := ReportUncleanShutdownIfMarked(dataDirectory, nil).ErrorReportID

	row := fixture.store.row(errorReportID)
	if row.Report.Error.Code != CodeInferenceNodeRestartedOutOfMemory {
		t.Fatalf("error.code = %q, want %s", row.Report.Error.Code, CodeInferenceNodeRestartedOutOfMemory)
	}
	message := row.Report.Error.Message
	// What happened, the cause, the setting that turned the out-of-memory
	// event into a restart and where it is set, and the fix: the node
	// reports the setting and never changes it.
	if message != "The machine restarted after it ran out of memory.\n"+
		"Cause:   Kernel panic - not syncing: Out of memory: system-wide panic_on_oom is enabled\n"+
		"Largest process in memory: python3 (pid 2210)\n"+
		"Setting: vm.panic_on_oom = 1, set in /etc/sysctl.d/60-onprem-ai.conf (line 1): vm.panic_on_oom = 1\n"+
		"Fix:     1. Change the line above to 'vm.panic_on_oom = 0' in every file it names\n"+
		"         2. sudo sysctl --system\n"+
		"         3. Deploy fewer replicas on this machine, or a model that fits in its RAM" {
		t.Fatalf("error.message = %q", message)
	}
	if got := row.Report.Error.Context[knownerrors.PanicOnOutOfMemory]; got !=
		"1; set in /etc/sysctl.d/60-onprem-ai.conf (line 1): vm.panic_on_oom = 1" {
		t.Fatalf("context[%s] = %q", knownerrors.PanicOnOutOfMemory, got)
	}
	if len([]rune(message)) > 1000 {
		t.Fatalf("error.message is %d characters, above 1000", len([]rune(message)))
	}
	errorContext := row.Report.Error.Context
	if !strings.Contains(errorContext[knownerrors.PreviousBootKernelLines], "pt_nccl_watchdg invoked oom-killer") ||
		!strings.HasSuffix(errorContext[knownerrors.PreviousBootKernelLines],
			"Kernel panic - not syncing: Out of memory: system-wide panic_on_oom is enabled") {
		t.Fatalf("previous_boot_kernel_lines = %q", errorContext[knownerrors.PreviousBootKernelLines])
	}
	if errorContext[knownerrors.HostMemoryAtFailure] == "" {
		t.Fatal("host_memory_at_failure is missing")
	}
	if errorContext["previous_process_id"] != "3301" || errorContext["previous_boot_id"] != deadBootID ||
		errorContext["previous_version"] != "3.1.0" ||
		errorContext["kernel_log_source"] != "the journal of boot "+deadBootID {
		t.Fatalf("context = %v", errorContext)
	}
	if len(row.Report.InvolvedObjectIDs) != 0 {
		t.Fatalf("involved_object_ids = %v, want none: per-boot ids would split the streak",
			row.Report.InvolvedObjectIDs)
	}
	if ReadStartMarker(dataDirectory) != nil {
		t.Fatal("the stale marker survived the report")
	}
}

func TestARefusedKernelLogReadKeepsUncleanShutdownAndSaysWhy(t *testing.T) {
	fixture := installTestWriter(t)
	dataDirectory := t.TempDir()
	writeLeftoverMarker(t, dataDirectory, 3301, deadBootID, "3.1.0")
	stubPreviousBoot(t, currentBootIs, func(string, time.Time) (previousBootKernelLog, error) {
		return previousBootKernelLog{}, errors.New(
			"the kernel log of the boot that ended could not be read. The journal: " +
				"`journalctl -k -b 0b6e6c1e` failed: exit status 1: Failed to open journal: " +
				"Permission denied; this inference node's service account (uid 995) is in none " +
				"of the groups systemd-journal, adm, wheel. The kdump files: could not read the " +
				"newest kdump file /var/crash/127.0.0.1-2026-11-22-23:24:28/vmcore-dmesg.txt: " +
				"open: permission denied")
	})

	row := fixture.store.row(ReportUncleanShutdownIfMarked(dataDirectory, nil).ErrorReportID)

	if row.Report.Error.Code != CodeUncleanShutdown {
		t.Fatalf("error.code = %q, want unclean-shutdown", row.Report.Error.Code)
	}
	note := row.Report.Error.Context[knownerrors.PreviousBootKernelLines]
	for _, fragment := range []string{
		"not read: the machine restarted", "Permission denied", "systemd-journal",
		"vmcore-dmesg.txt",
	} {
		if !strings.Contains(note, fragment) {
			t.Fatalf("previous_boot_kernel_lines = %q, want it to say %q", note, fragment)
		}
	}
	if row.Report.Error.Context["previous_boot_id"] != deadBootID {
		t.Fatalf("involved_object_ids = %v", row.Report.InvolvedObjectIDs)
	}
}

func TestAJournalWithNoPreviousBootIsNoOutOfMemory(t *testing.T) {
	fixture := installTestWriter(t)
	dataDirectory := t.TempDir()
	writeLeftoverMarker(t, dataDirectory, 3301, deadBootID, "3.1.0")
	stubPreviousBoot(t, currentBootIs, func(string, time.Time) (previousBootKernelLog, error) {
		return previousBootKernelLog{}, errors.New(
			"the journal: `journalctl -k -b 0b6e6c1e` failed: exit status 1: Data from the " +
				"specified boot (0b6e6c1e) is not available: No such boot ID in journal. " +
				"The kdump files: no kdump file matches /var/crash/*/vmcore-dmesg.txt")
	})

	row := fixture.store.row(ReportUncleanShutdownIfMarked(dataDirectory, nil).ErrorReportID)

	if row.Report.Error.Code != CodeUncleanShutdown {
		t.Fatalf("error.code = %q, want unclean-shutdown", row.Report.Error.Code)
	}
	if !strings.Contains(row.Report.Error.Context[knownerrors.PreviousBootKernelLines], "No such boot ID") {
		t.Fatalf("context = %v", row.Report.Error.Context)
	}
}

func TestAPreviousBootThatEndedOtherwiseIsSaid(t *testing.T) {
	fixture := installTestWriter(t)
	dataDirectory := t.TempDir()
	writeLeftoverMarker(t, dataDirectory, 3301, deadBootID, "3.1.0")
	stubPreviousBoot(t, currentBootIs, journalWith(t,
		"2026-11-29T10:03:20.000000Z kernel: Kernel panic - not syncing: Fatal exception in interrupt"))

	row := fixture.store.row(ReportUncleanShutdownIfMarked(dataDirectory, nil).ErrorReportID)

	if row.Report.Error.Code != CodeUncleanShutdown {
		t.Fatalf("error.code = %q, want unclean-shutdown", row.Report.Error.Code)
	}
	note := row.Report.Error.Context[knownerrors.PreviousBootKernelLines]
	if !strings.Contains(note, "names no out-of-memory panic") ||
		!strings.Contains(note, "Fatal exception in interrupt") {
		t.Fatalf("previous_boot_kernel_lines = %q", note)
	}
}

func TestAnUnstableBootIDSaysTheRestartIsUnknown(t *testing.T) {
	fixture := installTestWriter(t)
	dataDirectory := t.TempDir()
	writeLeftoverMarker(t, dataDirectory, 3301, deadBootID, "3.1.0")
	stubPreviousBoot(t, "unstable-1d2c", nil)

	row := fixture.store.row(ReportUncleanShutdownIfMarked(dataDirectory, nil).ErrorReportID)

	if row.Report.Error.Code != CodeUncleanShutdown ||
		!strings.Contains(row.Report.Error.Context[knownerrors.PreviousBootKernelLines],
			"whether the machine restarted is not known") {
		t.Fatalf("report = %+v", row.Report.Error)
	}
}

// TestTheKdumpFileHandedOverAfterThePreviousStartIsRead: the node reads the
// copy the crash kernel log unit hands over, never /var/crash itself, and
// every way the copy is missing or not this restart's is said with its reason.
func TestTheKdumpFileHandedOverAfterThePreviousStartIsRead(t *testing.T) {
	runtimeDirectory := t.TempDir()
	previousCopy, previousResult := crashKernelLogFile, crashKernelLogResultFile
	crashKernelLogFile = filepath.Join(runtimeDirectory, "crash-kernel-log.txt")
	crashKernelLogResultFile = filepath.Join(runtimeDirectory, "crash-kernel-log-result.txt")
	t.Cleanup(func() { crashKernelLogFile, crashKernelLogResultFile = previousCopy, previousResult })
	previousStartedAt := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	handOver := func(source, text string, written time.Time) {
		t.Helper()
		if err := os.WriteFile(crashKernelLogFile, []byte(text), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(crashKernelLogFile, written, written); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(crashKernelLogResultFile, []byte("copied "+source+"\n"), 0o640); err != nil {
			t.Fatal(err)
		}
	}

	// The unit did not complete: the reason names it and its own log.
	if _, err := readNewestCrashKernelLog(previousStartedAt); err == nil ||
		!strings.Contains(err.Error(), "did not complete since this machine started") ||
		!strings.Contains(err.Error(), "sudo journalctl -u onprem-ai-crash-kernel-log.service") {
		t.Fatalf("no answer from the unit: err = %v", err)
	}

	// The unit found no kdump file.
	if err := os.WriteFile(crashKernelLogResultFile, []byte("none\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := readNewestCrashKernelLog(previousStartedAt); err == nil ||
		!strings.Contains(err.Error(), "no kdump file matches /var/crash/*/vmcore-dmesg.txt") {
		t.Fatalf("no kdump file: err = %v", err)
	}

	// A file from an earlier crash is refused with the reason: its panic is
	// not this restart's.
	earlier := "/var/crash/127.0.0.1-2026-11-28-09:00:00/vmcore-dmesg.txt"
	handOver(earlier, outOfMemoryPanicCrashFile, previousStartedAt.Add(-24*time.Hour))
	if _, err := readNewestCrashKernelLog(previousStartedAt); err == nil ||
		!strings.Contains(err.Error(), "belongs to an earlier crash") || !strings.Contains(err.Error(), earlier) {
		t.Fatalf("an earlier crash: err = %v", err)
	}

	newest := "/var/crash/127.0.0.1-2026-11-29-10:02:30/vmcore-dmesg.txt"
	handOver(newest, outOfMemoryPanicCrashFile, previousStartedAt.Add(150*time.Second))
	kernelLog, err := readNewestCrashKernelLog(previousStartedAt)
	if err != nil {
		t.Fatalf("readNewestCrashKernelLog() error = %v", err)
	}
	if kernelLog.Source != "the kdump file "+newest {
		t.Fatalf("source = %q", kernelLog.Source)
	}
	if _, ok := findOutOfMemoryPanic(kernelLog.Text); !ok {
		t.Fatalf("the kdump file's panic was not found in %q", kernelLog.Text)
	}

	// An answer that names no file is said as it is, never read as a copy.
	if err := os.WriteFile(crashKernelLogResultFile, []byte("___probe___\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := readNewestCrashKernelLog(previousStartedAt); err == nil ||
		!strings.Contains(err.Error(), "names no copied kdump file") {
		t.Fatalf("an answer naming nothing: err = %v", err)
	}

	if os.Geteuid() != 0 {
		// A copy this account may not read names the file and the reason.
		handOver(newest, outOfMemoryPanicCrashFile, previousStartedAt.Add(150*time.Second))
		if err := os.Chmod(crashKernelLogFile, 0o000); err != nil {
			t.Fatal(err)
		}
		if _, err := readNewestCrashKernelLog(previousStartedAt); err == nil ||
			!strings.Contains(err.Error(), newest) ||
			!strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("an unreadable copy: err = %v", err)
		}
	}
}

func TestReadFileTailKeepsTheEndOfALargeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vmcore-dmesg.txt")
	var text strings.Builder
	for index := range 1000 {
		fmt.Fprintf(&text, "[ %d.0] line %d\n", index, index)
	}
	if err := os.WriteFile(path, []byte(text.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	tail, err := readFileTail(path, 200)
	if err != nil {
		t.Fatalf("readFileTail() error = %v", err)
	}
	lines := strings.Split(tail, "\n")
	if !strings.HasPrefix(lines[0], "[ ") || lines[len(lines)-1] != "[ 999.0] line 999" {
		t.Fatalf("tail = %q, want whole lines ending with the last", tail)
	}
}
