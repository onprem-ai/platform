// The engine output capture: the bounded ring of recent lines, the fan-out
// to followers that never blocks the engine, the counted drop of a follower
// that fell behind, and a real launched process whose standard output and
// standard error both reach a follower while the exit diagnostics keep the
// standard error.
package engines

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines/discovery"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

func TestTheRingKeepsTheNewestLinesOldestFirst(t *testing.T) {
	capture := NewOutputCapture()
	for index := range outputRingLines + 5 {
		capture.Publish(fmt.Sprintf("line %d", index))
	}
	history, subscription := capture.Subscribe(3)
	defer subscription.Close()
	want := []string{
		fmt.Sprintf("line %d", outputRingLines+2),
		fmt.Sprintf("line %d", outputRingLines+3),
		fmt.Sprintf("line %d", outputRingLines+4),
	}
	if strings.Join(history, "|") != strings.Join(want, "|") {
		t.Fatalf("history = %q, want %q", history, want)
	}
	all, second := capture.Subscribe(outputRingLines * 2)
	defer second.Close()
	if len(all) != outputRingLines || all[0] != "line 5" {
		t.Fatalf("the full history holds %d lines starting %q, want %d starting at line 5", len(all), all[0], outputRingLines)
	}
}

func TestEveryFollowerGetsTheLinesAfterItsHistoryAndTheEnd(t *testing.T) {
	capture := NewOutputCapture()
	capture.Publish("before")
	history, first := capture.Subscribe(10)
	_, second := capture.Subscribe(0)
	capture.Publish("after")
	capture.End()
	capture.Publish("after the end")

	if strings.Join(history, "|") != "before" {
		t.Fatalf("history = %q, want the line before the subscription", history)
	}
	for name, subscription := range map[string]*OutputSubscription{"first": first, "second": second} {
		var lines []string
		for line := range subscription.Lines() {
			lines = append(lines, line)
		}
		if strings.Join(lines, "|") != "after" {
			t.Fatalf("the %s follower got %q, want exactly the line after its history", name, lines)
		}
		// Closing after the end is harmless.
		subscription.Close()
	}
}

func TestAFollowerThatFallsBehindLosesLinesCountedNeverBlockingTheEngine(t *testing.T) {
	capture := NewOutputCapture()
	_, slow := capture.Subscribe(0)
	defer slow.Close()
	// Nothing reads: the publishes past the buffer must return, not wait.
	for index := range outputSubscriptionBufferLines + 7 {
		capture.Publish(fmt.Sprintf("line %d", index))
	}
	if omitted := slow.TakeOmittedLineCount(); omitted != 7 {
		t.Fatalf("omitted = %d, want the 7 lines past the follower's buffer", omitted)
	}
	if omitted := slow.TakeOmittedLineCount(); omitted != 0 {
		t.Fatalf("the omitted count was not reset: %d", omitted)
	}
	if first := <-slow.Lines(); first != "line 0" {
		t.Fatalf("the first buffered line = %q, want line 0", first)
	}
}

func TestAClosedFollowerIsNoLongerOffered(t *testing.T) {
	capture := NewOutputCapture()
	_, subscription := capture.Subscribe(0)
	subscription.Close()
	subscription.Close()
	capture.Publish("nobody reads this")
	if _, open := <-subscription.Lines(); open {
		t.Fatal("a closed follower still received a line")
	}
}

func TestTheLineWriterSplitsCutsAndFlushes(t *testing.T) {
	capture := NewOutputCapture()
	writer := &outputLineWriter{capture: capture}
	_, _ = writer.Write([]byte("one\r\ntw"))
	_, _ = writer.Write([]byte("o\n" + strings.Repeat("x", outputLineMaximumBytes+1)))
	_, _ = writer.Write([]byte("\nlast without newline"))
	writer.flush()
	history, subscription := capture.Subscribe(10)
	defer subscription.Close()
	want := []string{"one", "two", strings.Repeat("x", outputLineMaximumBytes), "x", "last without newline"}
	if strings.Join(history, "|") != strings.Join(want, "|") {
		t.Fatalf("lines = %d %q..., want %d", len(history), history[0], len(want))
	}
}

// shellProvider runs a shell script as the "engine": the real process
// capture, with no engine installed.
type shellProvider struct{ script string }

func (p shellProvider) EngineName() string { return "INFERENCE_ENGINE_TEST_SHELL" }
func (p shellProvider) Discover(context.Context) (discovery.EngineDiscovery, error) {
	return discovery.EngineDiscovery{Command: []string{"/bin/sh"}}, nil
}
func (p shellProvider) BuildLaunchArguments([]string, uint32, string, string) []string {
	return []string{"-c", p.script}
}
func (p shellProvider) EnvironmentVariables([]string) map[string]string { return nil }

func TestALaunchedEngineCapturesBothStreamsAndKeepsTheStderrTail(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the engine executor manages processes on Linux and macOS")
	}
	if _, err := exec.LookPath("/bin/sh"); err != nil {
		t.Skipf("no /bin/sh: %v", err)
	}
	// The engine prints on both streams, then waits for this test's
	// signal file before exiting, so the follower is attached first.
	release := t.TempDir() + "/release"
	script := fmt.Sprintf(
		"echo out-one; echo err-one >&2; while [ ! -e %s ]; do sleep 0.01; done; echo out-two; echo err-two >&2",
		release)
	executor := NewExecutor(DefaultExecutorConfig(), shellProvider{script: script}, nil)
	if err := executor.Launch(context.Background(), nil, 0, "", nil, nil); err != nil {
		t.Fatalf("Launch() = %v", err)
	}
	t.Cleanup(func() { _ = executor.Stop(context.Background(), 1) })

	var history []string
	var subscription *OutputSubscription
	// The first lines come from a real child process: the one sanctioned
	// poll, until both reached the ring.
	testwait.Eventually(t, func() bool {
		if subscription != nil {
			subscription.Close()
		}
		var err error
		history, subscription, err = executor.FollowOutput(10)
		if err != nil {
			t.Fatalf("FollowOutput() = %v", err)
		}
		return len(history) == 2
	}, "the engine's first two lines to be captured")
	joined := strings.Join(history, "|")
	if !strings.Contains(joined, "out-one") || !strings.Contains(joined, "err-one") {
		t.Fatalf("history = %q, want both streams", history)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var live []string
	for line := range subscription.Lines() {
		live = append(live, line)
	}
	if strings.Join(live, "|") != "out-two|err-two" && strings.Join(live, "|") != "err-two|out-two" {
		t.Fatalf("live lines = %q, want out-two and err-two, then the end", live)
	}
	testwait.Eventually(t, func() bool { return !executor.Running() }, "the engine to exit")
	if stderr := executor.Stderr(); !strings.Contains(stderr, "err-one") || !strings.Contains(stderr, "err-two") ||
		strings.Contains(stderr, "out-") {
		t.Fatalf("Stderr() = %q, want exactly the standard error", stderr)
	}
}

func TestAnAdoptedEngineHasNoOutputToFollow(t *testing.T) {
	executor := NewExecutor(DefaultExecutorConfig(), shellProvider{}, nil)
	if _, _, err := executor.FollowOutput(10); !errors.Is(err, ErrOutputNotCaptured) {
		t.Fatalf("FollowOutput() before a launch = %v, want ErrOutputNotCaptured", err)
	}
	if err := executor.Adopt(os.Getpid(), 0, "this test process"); err != nil {
		t.Fatalf("Adopt() = %v", err)
	}
	if _, _, err := executor.FollowOutput(10); !errors.Is(err, ErrOutputNotCaptured) {
		t.Fatalf("FollowOutput() of an adopted engine = %v, want ErrOutputNotCaptured", err)
	}
	if stderr := executor.Stderr(); stderr != "" {
		t.Fatalf("an adopted engine reports stderr %q", stderr)
	}
}
