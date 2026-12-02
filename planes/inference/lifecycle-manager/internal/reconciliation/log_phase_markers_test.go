package reconciliation

import (
	"context"
	"errors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"regexp"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
)

func markerContainer(name, pattern string) ContainerSpec {
	return ContainerSpec{
		Name:            name,
		LogPhaseMarkers: []logPhaseMarker{{Phase: phaseModelStarting, LogPattern: pattern}},
	}
}

func logLine(stream containers.LogStream, text string) containers.LogLine {
	return containers.LogLine{Stream: stream, Text: text}
}

func TestLogPhaseMarkerBounds(t *testing.T) {
	if logLineMaxCharacters != 16384 {
		t.Fatalf("logLineMaxCharacters = %d, want 16384", logLineMaxCharacters)
	}
	if reportedLogLineMaxCharacters != 200 {
		t.Fatalf("reportedLogLineMaxCharacters = %d, want 200", reportedLogLineMaxCharacters)
	}
}

// The first matching line wins, in log order, and the returned line is the
// bounded line, not the pattern's capture.
func TestFirstLogPhaseMarkerMatchReturnsTheFirstMatchingLine(t *testing.T) {
	markers := compiledLogPhaseMarkers(ContainerSpec{LogPhaseMarkers: []logPhaseMarker{
		{Phase: phaseModelStarting, LogPattern: `weights loaded`},
		{Phase: phaseModelStarting, LogPattern: `serving`},
	}})
	lines := []containers.LogLine{
		logLine(containers.LogStreamStdout, "starting engine"),
		logLine(containers.LogStreamStdout, "weights loaded at step 3"),
		logLine(containers.LogStreamStdout, "server up, serving traffic"),
	}
	match, matched := firstLogPhaseMarkerMatch(markers, lines)
	if !matched {
		t.Fatal("no line matched although one matches")
	}
	if match.Line != "weights loaded at step 3" || match.Phase != phaseModelStarting {
		t.Fatalf("match = %+v, want the first matching line with its phase", match)
	}
}

// A match is truncated to the line bound before the pattern ever sees it.
func TestFirstLogPhaseMarkerMatchTruncatesToTheLineBound(t *testing.T) {
	longLine := "weights loaded " + strings.Repeat("x", logLineMaxCharacters)
	match, matched := firstLogPhaseMarkerMatch(
		compiledLogPhaseMarkers(markerContainer("engine", `weights loaded`)),
		[]containers.LogLine{logLine(containers.LogStreamStdout, longLine)})
	if !matched {
		t.Fatal("the line did not match")
	}
	if got := len([]rune(match.Line)); got != logLineMaxCharacters {
		t.Fatalf("len = %d, want the %d-character line bound", got, logLineMaxCharacters)
	}
}

func TestFirstLogPhaseMarkerMatchWithoutAMatch(t *testing.T) {
	if _, matched := firstLogPhaseMarkerMatch(
		compiledLogPhaseMarkers(markerContainer("engine", `weights loaded`)),
		[]containers.LogLine{logLine(containers.LogStreamStdout, "still loading")},
	); matched {
		t.Fatal("a non-matching log matched")
	}
	if _, matched := firstLogPhaseMarkerMatch(
		compiledLogPhaseMarkers(markerContainer("engine", `.`)), nil); matched {
		t.Fatal("an empty log matched")
	}
}

// A marker narrowed to one stream matches only lines that arrived on that
// stream, and never a line whose origin the framing did not tag.
func TestFirstLogPhaseMarkerMatchHonorsTheStreamNarrowing(t *testing.T) {
	markers := compiledLogPhaseMarkers(ContainerSpec{LogPhaseMarkers: []logPhaseMarker{
		{Phase: phaseFailed, LogPattern: `Traceback`, Stream: containers.LogStreamStderr},
	}})
	stdoutOnly := []containers.LogLine{logLine(containers.LogStreamStdout, "Traceback printed but handled")}
	if _, matched := firstLogPhaseMarkerMatch(markers, stdoutOnly); matched {
		t.Fatal("a stderr-narrowed marker matched a stdout line")
	}
	untagged := []containers.LogLine{logLine(containers.LogStreamUnspecified, "Traceback from a TTY container")}
	if _, matched := firstLogPhaseMarkerMatch(markers, untagged); matched {
		t.Fatal("a stderr-narrowed marker matched a line with no stream origin")
	}
	match, matched := firstLogPhaseMarkerMatch(markers, []containers.LogLine{
		logLine(containers.LogStreamStdout, "engine starting"),
		logLine(containers.LogStreamStderr, "Traceback (most recent call last):"),
	})
	if !matched || match.Phase != phaseFailed {
		t.Fatalf("match = %+v, want the stderr line to match the failure marker", match)
	}
	// The unspecified stream applies to either.
	either := compiledLogPhaseMarkers(ContainerSpec{LogPhaseMarkers: []logPhaseMarker{
		{Phase: phaseModelStarting, LogPattern: `ready`},
	}})
	if _, matched := firstLogPhaseMarkerMatch(either, []containers.LogLine{
		logLine(containers.LogStreamStderr, "ready"),
	}); !matched {
		t.Fatal("an either-stream marker refused a stderr line")
	}
}

func TestWaitForLogPhaseMarkersReturnsImmediatelyWithNoMarkers(t *testing.T) {
	containerSpecs := []ContainerSpec{
		{Name: "engine"},
		{Name: "router"},
	}
	readLogs := func(ctx context.Context, containerName string) ([]containers.LogLine, error) {
		return nil, errors.New("no container declares a marker, so no log is read")
	}
	clock := &scriptedReplicaClock{}
	var reported []string
	if err := waitForLogPhaseMarkers(context.Background(), "replica-1", containerSpecs, readLogs, nil,
		clock, 2.0, func(message string) { reported = append(reported, message) }, nil); err != nil {
		t.Fatalf("waitForLogPhaseMarkers() = %v, want nil", err)
	}
	if len(reported) != 0 || len(clock.sleeps) != 0 {
		t.Fatalf("reported = %v, sleeps = %v, want none", reported, clock.sleeps)
	}
}

func TestWaitForLogPhaseMarkersMatchesAndReports(t *testing.T) {
	containerSpecs := []ContainerSpec{markerContainer("engine", `weights loaded`)}
	readLogs := func(ctx context.Context, containerName string) ([]containers.LogLine, error) {
		return []containers.LogLine{
			logLine(containers.LogStreamStdout, "starting"),
			logLine(containers.LogStreamStdout, "weights loaded at step 3"),
		}, nil
	}
	var reported []string
	clock := &scriptedReplicaClock{}
	if err := waitForLogPhaseMarkers(context.Background(), "replica-1", containerSpecs, readLogs, runningInspect,
		clock, 2.0, func(message string) { reported = append(reported, message) }, nil); err != nil {
		t.Fatalf("waitForLogPhaseMarkers() = %v, want nil", err)
	}
	want := `Loading model weights: engine: matched "weights loaded at step 3"`
	if len(reported) != 1 || reported[0] != want {
		t.Fatalf("reported = %v, want exactly %q", reported, want)
	}
	if len(clock.sleeps) != 0 {
		t.Fatalf("sleeps = %v, want none (the only marked container matched)", clock.sleeps)
	}
}

func TestWaitForLogPhaseMarkersWaitsForEveryMarkedContainer(t *testing.T) {
	containerSpecs := []ContainerSpec{
		markerContainer("alpha", `alpha ready`),
		markerContainer("zeta", `zeta ready`),
	}
	logs := map[string][]containers.LogLine{
		// alpha matches on the first poll, zeta only on the second.
		"alpha": {logLine(containers.LogStreamStdout, "alpha ready")},
		"zeta":  nil,
	}
	zetaReads := 0
	readLogs := func(ctx context.Context, containerName string) ([]containers.LogLine, error) {
		if containerName == "zeta" {
			zetaReads++
			if zetaReads > 1 {
				return []containers.LogLine{logLine(containers.LogStreamStdout, "zeta ready now")}, nil
			}
		}
		return logs[containerName], nil
	}
	var reported []string
	clock := &scriptedReplicaClock{}
	if err := waitForLogPhaseMarkers(context.Background(), "replica-1", containerSpecs, readLogs, runningInspect,
		clock, 2.0, func(message string) { reported = append(reported, message) }, nil); err != nil {
		t.Fatalf("waitForLogPhaseMarkers() = %v, want nil", err)
	}
	want := []string{
		`Loading model weights: alpha: matched "alpha ready", zeta: loading`,
		`Loading model weights: alpha: matched "alpha ready", zeta: matched "zeta ready now"`,
	}
	if len(reported) != len(want) {
		t.Fatalf("reported = %v, want %v", reported, want)
	}
	for index, line := range want {
		if reported[index] != line {
			t.Fatalf("reported[%d] = %q, want %q", index, reported[index], line)
		}
	}
	if len(clock.sleeps) != 1 || clock.sleeps[0] != 2.0 {
		t.Fatalf("sleeps = %v, want one poll interval", clock.sleeps)
	}
}

func TestWaitForLogPhaseMarkersSanitizesThenCutsTheReportedLine(t *testing.T) {
	containerSpecs := []ContainerSpec{markerContainer("engine", `weights loaded`)}
	// A credential on the matched line must never reach the status message,
	// and the sanitized line is cut to 200 characters -- sanitizing first, so
	// cutting cannot split the credential and leave its head behind.
	logLineText := "weights loaded, hf_token=" + strings.Repeat("X", 64) + " " + strings.Repeat("y", 300)
	readLogs := func(ctx context.Context, containerName string) ([]containers.LogLine, error) {
		return []containers.LogLine{logLine(containers.LogStreamStdout, logLineText)}, nil
	}
	var reported []string
	if err := waitForLogPhaseMarkers(context.Background(), "replica-1", containerSpecs, readLogs, runningInspect,
		&scriptedReplicaClock{}, 2.0,
		func(message string) { reported = append(reported, message) }, nil); err != nil {
		t.Fatalf("waitForLogPhaseMarkers() = %v, want nil", err)
	}
	if len(reported) != 1 {
		t.Fatalf("reported = %v", reported)
	}
	if strings.Contains(reported[0], "XXXX") {
		t.Fatalf("reported = %q, want the credential redacted", reported[0])
	}
	if !strings.Contains(reported[0], "hf_token=[REDACTED]") {
		t.Fatalf("reported = %q, want the redacted assignment", reported[0])
	}
	// The matched line inside the report is cut to the 200-character bound.
	if !strings.HasPrefix(reported[0], `Loading model weights: engine: matched "`) {
		t.Fatalf("reported = %q", reported[0])
	}
	reportedLine := strings.TrimSuffix(strings.TrimPrefix(reported[0], `Loading model weights: engine: matched "`), `"`)
	if got := len([]rune(reportedLine)); got != reportedLogLineMaxCharacters {
		t.Fatalf("reported line len = %d, want %d", got, reportedLogLineMaxCharacters)
	}
}

func TestWaitForLogPhaseMarkersPropagatesTheReadError(t *testing.T) {
	containerSpecs := []ContainerSpec{markerContainer("engine", `weights loaded`)}
	readLogs := func(ctx context.Context, containerName string) ([]containers.LogLine, error) {
		return nil, errors.New("the container is gone from the runtime")
	}
	err := waitForLogPhaseMarkers(context.Background(), "replica-1", containerSpecs, readLogs, runningInspect,
		&scriptedReplicaClock{}, 2.0, func(string) {}, nil)
	if err == nil || !strings.Contains(err.Error(), "the container is gone from the runtime") {
		t.Fatalf("waitForLogPhaseMarkers() = %v, want the read error unchanged", err)
	}
}

func TestWaitForLogPhaseMarkersPropagatesTheInspectError(t *testing.T) {
	containerSpecs := []ContainerSpec{markerContainer("engine", `weights loaded`)}
	readLogs := func(ctx context.Context, containerName string) ([]containers.LogLine, error) {
		return nil, nil
	}
	inspect := func(ctx context.Context) ([]ContainerStatusObservation, error) {
		return nil, errors.New("the daemon reset the connection mid-inspect")
	}
	err := waitForLogPhaseMarkers(context.Background(), "replica-1", containerSpecs, readLogs, inspect,
		&scriptedReplicaClock{}, 2.0, func(string) {}, nil)
	if err == nil || !strings.Contains(err.Error(), "the daemon reset the connection mid-inspect") {
		t.Fatalf("waitForLogPhaseMarkers() = %v, want the inspect error unchanged", err)
	}
}

func TestWaitForLogPhaseMarkersPropagatesThePhaseLimit(t *testing.T) {
	containerSpecs := []ContainerSpec{markerContainer("engine", `weights loaded`)}
	readLogs := func(ctx context.Context, containerName string) ([]containers.LogLine, error) {
		return nil, nil
	}
	limitErr := errors.New("phase time limit exceeded")
	rounds := 0
	err := waitForLogPhaseMarkers(context.Background(), "replica-1", containerSpecs, readLogs, runningInspect,
		&scriptedReplicaClock{}, 2.0, func(string) {}, func() error {
			rounds++
			return limitErr
		})
	if !errors.Is(err, limitErr) {
		t.Fatalf("waitForLogPhaseMarkers() = %v, want the phase-limit error", err)
	}
	if rounds != 1 {
		t.Fatalf("limit checks = %d, want one before the first poll", rounds)
	}
}

// A FAILED-marker match fails the replica at once with the engine's own
// line in the reason -- even while the container still runs, which is the
// case the liveness check cannot catch: an engine that printed its fatal
// line and then hung.
func TestWaitForLogPhaseMarkersFailsOnAFailureMarkerMatch(t *testing.T) {
	containerSpecs := []ContainerSpec{{
		Name: "engine",
		LogPhaseMarkers: []logPhaseMarker{
			{Phase: phaseModelStarting, LogPattern: `weights loaded`},
			{Phase: phaseFailed, LogPattern: `EngineCore failed to start`, Stream: containers.LogStreamUnspecified},
		},
	}}
	readLogs := func(ctx context.Context, containerName string) ([]containers.LogLine, error) {
		return []containers.LogLine{
			logLine(containers.LogStreamStdout, "loading weights"),
			logLine(containers.LogStreamStdout, "EngineCore failed to start."),
		}, nil
	}
	err := waitForLogPhaseMarkers(context.Background(), "replica-1", containerSpecs, readLogs, runningInspect,
		&scriptedReplicaClock{}, 2.0, func(string) {}, nil)
	var reconciliationErr *replicaReconciliationError
	if !errors.As(err, &reconciliationErr) {
		t.Fatalf("waitForLogPhaseMarkers() = %v, want a reconciliation error", err)
	}
	if reconciliationErr.Code != engineLogDeclaredFailureCode {
		t.Fatalf("code = %q, want %q", reconciliationErr.Code, engineLogDeclaredFailureCode)
	}
	for _, want := range []string{
		"EngineCore failed to start.",
	} {
		if !strings.Contains(reconciliationErr.Message, want) {
			t.Fatalf("message = %q, want it to carry %q", reconciliationErr.Message, want)
		}
	}
	if reconciliationErr.Context["matched_line"] != "EngineCore failed to start." {
		t.Fatalf("context = %v, want the matched line carried whole", reconciliationErr.Context)
	}
}

// A container the runtime reports exited fails the replica within the same
// poll, with the exit code and the freshest log output beside it: the
// regression that replaces the incident where a crashed container sat in
// MODEL_LOADING until the 30-minute phase limit.
func TestWaitForLogPhaseMarkersFailsWhenAContainerExited(t *testing.T) {
	containerSpecs := []ContainerSpec{markerContainer("engine", `weights loaded`)}
	readLogs := func(ctx context.Context, containerName string) ([]containers.LogLine, error) {
		return []containers.LogLine{
			logLine(containers.LogStreamStdout, "loading weights"),
			logLine(containers.LogStreamStderr, "ValueError: Free memory on device cuda:0 is less than desired"),
		}, nil
	}
	inspect := func(ctx context.Context) ([]ContainerStatusObservation, error) {
		return []ContainerStatusObservation{{
			Name:     "engine",
			State:    "CONTAINER_STATE_EXITED",
			ExitCode: 1,
		}}, nil
	}
	err := waitForLogPhaseMarkers(context.Background(), "replica-1", containerSpecs, readLogs, inspect,
		&scriptedReplicaClock{}, 2.0, func(string) {}, nil)
	var reconciliationErr *replicaReconciliationError
	if !errors.As(err, &reconciliationErr) {
		t.Fatalf("waitForLogPhaseMarkers() = %v, want a reconciliation error", err)
	}
	if reconciliationErr.Code != containerExitedCode {
		t.Fatalf("code = %q, want %q", reconciliationErr.Code, containerExitedCode)
	}
	for _, want := range []string{
		"container \"engine\" exited with code 1",
	} {
		if !strings.Contains(reconciliationErr.Message, want) {
			t.Fatalf("message = %q, want it to carry %q", reconciliationErr.Message, want)
		}
	}
	if quote := reconciliationErr.Context[knownerrors.LogOutput]; !strings.Contains(quote, "ValueError: Free memory on device cuda:0") {
		t.Fatalf("log output = %q, want the engine's reason", quote)
	}
	if reconciliationErr.Context["exit_code"] != "1" {
		t.Fatalf("context = %v, want the exit code carried", reconciliationErr.Context)
	}
}

// The exited container may be one that declared no marker, so the marker
// loop never read its log: the failure still quotes one read of what it
// printed before it died, and a read that cannot be done names why instead
// of silently omitting the output.
func TestWaitForLogPhaseMarkersQuotesAnUnmarkedExitedContainersLog(t *testing.T) {
	containerSpecs := []ContainerSpec{
		markerContainer("engine", `weights loaded`),
		{Name: "sidecar"},
	}
	logs := map[string][]containers.LogLine{
		"engine":  {logLine(containers.LogStreamStdout, "still loading")},
		"sidecar": {logLine(containers.LogStreamStderr, "sidecar died: port already in use")},
	}
	readLogs := func(ctx context.Context, containerName string) ([]containers.LogLine, error) {
		return logs[containerName], nil
	}
	inspect := func(ctx context.Context) ([]ContainerStatusObservation, error) {
		return []ContainerStatusObservation{{
			Name:     "sidecar",
			State:    "CONTAINER_STATE_DEAD",
			ExitCode: 78,
		}}, nil
	}
	err := waitForLogPhaseMarkers(context.Background(), "replica-1", containerSpecs, readLogs, inspect,
		&scriptedReplicaClock{}, 2.0, func(string) {}, nil)
	var reconciliationErr *replicaReconciliationError
	if !errors.As(err, &reconciliationErr) {
		t.Fatalf("waitForLogPhaseMarkers() = %v, want a reconciliation error", err)
	}
	if reconciliationErr.Code != containerExitedCode {
		t.Fatalf("code = %q, want %q", reconciliationErr.Code, containerExitedCode)
	}
	if quote := reconciliationErr.Context[knownerrors.LogOutput]; !strings.Contains(quote, "sidecar died: port already in use") {
		t.Fatalf("log output = %q, want the unmarked container's log quoted", quote)
	}
}

// runningInspect is the inspect seam of a runtime whose every container
// runs: the waits' liveness guard finds nothing to fail.
func runningInspect(ctx context.Context) ([]ContainerStatusObservation, error) {
	return []ContainerStatusObservation{{Name: "engine", State: "CONTAINER_STATE_RUNNING"}}, nil
}

// Every pattern the node carries compiles and names a phase the wait acts
// on: compiledLogPhaseMarkers compiles with MustCompile, so a pattern that
// does not compile under RE2 would panic the first replica that ran it.
func TestEveryCatalogLogPhaseMarkerCompiles(t *testing.T) {
	catalog := map[string][]logPhaseMarker{"generic failure": genericFailureLogPhaseMarkers}
	for engine, markers := range engineLogPhaseMarkers {
		catalog[engine] = markers
	}
	for name, markers := range catalog {
		for _, marker := range markers {
			if _, err := regexp.Compile(marker.LogPattern); err != nil {
				t.Errorf("%s marker %q does not compile: %v", name, marker.LogPattern, err)
			}
			if marker.Phase != phaseModelStarting && marker.Phase != phaseFailed {
				t.Errorf("%s marker %q evidences %q, which the wait does not act on", name, marker.LogPattern, marker.Phase)
			}
		}
	}
}

// A container with failure markers only -- an engine the node knows no
// advance line for, carrying just the stderr traceback -- never holds
// MODEL_LOADING open: the wait returns at once and the health probe decides.
func TestWaitForLogPhaseMarkersIgnoresFailureOnlyContainers(t *testing.T) {
	containerSpecs := []ContainerSpec{{Name: "engine", LogPhaseMarkers: genericFailureLogPhaseMarkers}}
	readLogs := func(ctx context.Context, containerName string) ([]containers.LogLine, error) {
		return nil, errors.New("no container declares an advance marker, so no log is read")
	}
	clock := &scriptedReplicaClock{}
	if err := waitForLogPhaseMarkers(context.Background(), "replica-1", containerSpecs, readLogs, nil,
		clock, 2.0, func(string) {}, nil); err != nil {
		t.Fatalf("waitForLogPhaseMarkers() = %v, want nil", err)
	}
	if len(clock.sleeps) != 0 {
		t.Fatalf("sleeps = %v, want none", clock.sleeps)
	}
}

// Beside a container that advances, a failure-only container is still
// watched: its traceback fails the replica, and its missing advance line
// does not keep the wait open once the advancing container matched.
func TestWaitForLogPhaseMarkersWatchesFailureOnlyContainersBesideAdvancingOnes(t *testing.T) {
	containerSpecs := []ContainerSpec{
		markerContainer("engine", `weights loaded`),
		{Name: "router", LogPhaseMarkers: genericFailureLogPhaseMarkers},
	}
	inspect := func(ctx context.Context) ([]ContainerStatusObservation, error) {
		return []ContainerStatusObservation{
			{Name: "engine", State: "CONTAINER_STATE_RUNNING"},
			{Name: "router", State: "CONTAINER_STATE_RUNNING"},
		}, nil
	}
	quiet := func(ctx context.Context, containerName string) ([]containers.LogLine, error) {
		if containerName == "engine" {
			return []containers.LogLine{logLine(containers.LogStreamStdout, "weights loaded")}, nil
		}
		return []containers.LogLine{logLine(containers.LogStreamStdout, "router listening")}, nil
	}
	var reported []string
	if err := waitForLogPhaseMarkers(context.Background(), "replica-1", containerSpecs, quiet, inspect,
		&scriptedReplicaClock{}, 2.0, func(message string) { reported = append(reported, message) }, nil); err != nil {
		t.Fatalf("waitForLogPhaseMarkers() = %v, want nil once the engine matched", err)
	}
	if len(reported) != 1 || strings.Contains(reported[0], "router") {
		t.Fatalf("reported = %v, want one report naming only the advancing engine", reported)
	}

	crashed := func(ctx context.Context, containerName string) ([]containers.LogLine, error) {
		if containerName == "engine" {
			return []containers.LogLine{logLine(containers.LogStreamStdout, "loading weights")}, nil
		}
		return []containers.LogLine{logLine(containers.LogStreamStderr, "Traceback (most recent call last):")}, nil
	}
	err := waitForLogPhaseMarkers(context.Background(), "replica-1", containerSpecs, crashed, inspect,
		&scriptedReplicaClock{}, 2.0, func(string) {}, nil)
	var reconciliationErr *replicaReconciliationError
	if !errors.As(err, &reconciliationErr) || reconciliationErr.Code != engineLogDeclaredFailureCode ||
		reconciliationErr.Context["container_name"] != "router" {
		t.Fatalf("waitForLogPhaseMarkers() = %v, want the router's traceback to fail the replica", err)
	}
}

// A failure marker whose log shows the engine ran out of GPU memory carries
// the out-of-memory code, so the operator sees "Not enough VRAM" instead of
// a generic engine failure. The message quotes the line that names the
// cause, not the engine's generic last line, which stays in matched_line.
func TestWaitForLogPhaseMarkersNamesGPUOutOfMemory(t *testing.T) {
	containerSpecs := []ContainerSpec{{
		Name: "engine",
		LogPhaseMarkers: []logPhaseMarker{
			{Phase: phaseModelStarting, LogPattern: `weights loaded`},
			{Phase: phaseFailed, LogPattern: `EngineCore failed to start`, Stream: containers.LogStreamUnspecified},
		},
	}}
	readLogs := func(ctx context.Context, containerName string) ([]containers.LogLine, error) {
		return []containers.LogLine{
			logLine(containers.LogStreamStderr, "torch.OutOfMemoryError: CUDA out of memory. Tried to allocate 2.00 GiB"),
			logLine(containers.LogStreamStdout, "EngineCore failed to start."),
		}, nil
	}
	err := waitForLogPhaseMarkers(context.Background(), "replica-1", containerSpecs, readLogs, runningInspect,
		&scriptedReplicaClock{}, 2.0, func(string) {}, nil)
	var reconciliationErr *replicaReconciliationError
	if !errors.As(err, &reconciliationErr) {
		t.Fatalf("waitForLogPhaseMarkers() = %v, want a reconciliation error", err)
	}
	if reconciliationErr.Code != gpuOutOfMemoryCode {
		t.Fatalf("code = %q, want %q", reconciliationErr.Code, gpuOutOfMemoryCode)
	}
	if !strings.Contains(reconciliationErr.Message, "torch.OutOfMemoryError: CUDA out of memory") {
		t.Fatalf("message = %q, want the engine's own error line", reconciliationErr.Message)
	}
	if reconciliationErr.Context["matched_line"] != "EngineCore failed to start." {
		t.Fatalf("matched_line = %q, want the matched line kept", reconciliationErr.Context["matched_line"])
	}
	if got := reconciliationErr.Context["engine_error_line"]; got != "torch.OutOfMemoryError: CUDA out of memory. Tried to allocate 2.00 GiB" {
		t.Fatalf("engine_error_line = %q, want the exception line", got)
	}
	if !strings.Contains(reconciliationErr.Context[knownerrors.LogOutput], "EngineCore failed to start.") {
		t.Fatalf("log_output = %q, want the log's last lines", reconciliationErr.Context[knownerrors.LogOutput])
	}
}

func TestFailureCodeFromLogKeepsTheCodeWithoutAnOutOfMemoryLine(t *testing.T) {
	for _, text := range []string{
		"",
		"Traceback (most recent call last):\nValueError: bad config",
		"INFO memory profiling took 2s",
	} {
		if got := failureCodeFromLog(containerExitedCode, text); got != containerExitedCode {
			t.Fatalf("failureCodeFromLog(%q) = %q, want %q", text, got, containerExitedCode)
		}
	}
	for _, text := range []string{
		"torch.OutOfMemoryError: CUDA out of memory. Tried to allocate 20.00 MiB",
		"RuntimeError: CUDA error: out of memory",
		"ValueError: No available memory for the cache blocks. Try increasing `gpu_memory_utilization`",
		"ValueError: 4.0 GiB KV cache is needed, which is larger than the available KV cache memory (1.2 GiB).",
		"RuntimeError: Not enough memory. Please try to increase --mem-fraction-static.",
	} {
		if got := failureCodeFromLog(containerExitedCode, text); got != gpuOutOfMemoryCode {
			t.Fatalf("failureCodeFromLog(%q) = %q, want %q", text, got, gpuOutOfMemoryCode)
		}
	}
}
