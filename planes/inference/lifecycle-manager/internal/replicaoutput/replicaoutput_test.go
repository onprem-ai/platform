package replicaoutput

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hostlog"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
)

const replicaID = "replica-a"

var start = time.Date(2026, 12, 1, 7, 51, 0, 0, time.UTC)

func at(second int) time.Time { return start.Add(time.Duration(second) * time.Second) }

type fakeContainers struct {
	lines   map[string][]containers.TimedLogLine
	err     map[string]error
	windows []containers.ContainerLogWindow
}

func (f *fakeContainers) ReadContainerLogs(
	_ context.Context, containerID string, window containers.ContainerLogWindow, onLine func(containers.TimedLogLine),
) error {
	f.windows = append(f.windows, window)
	for _, line := range f.lines[containerID] {
		onLine(line)
	}
	return f.err[containerID]
}

func line(second int, text string) containers.TimedLogLine {
	return containers.TimedLogLine{At: at(second), LogLine: containers.LogLine{Text: text}}
}

type fakeEngine struct {
	reconciliation.EngineOutputFollower
	lines []engines.OutputLine
	err   error
}

func (f fakeEngine) RecentOutput() ([]engines.OutputLine, error) { return f.lines, f.err }

func twoContainers() reconciliation.ReplicaOutputSources {
	return reconciliation.ReplicaOutputSources{Tracked: true, Containers: []reconciliation.ReplicaContainerOutput{
		{ContainerName: "vllm", ContainerID: "container-vllm"},
		{ContainerName: "router", ContainerID: "container-router"},
	}}
}

// read asks as the control plane does: through the reader of the node's logs.
func read(
	sources reconciliation.ReplicaOutputSources, reader containerLogReader, request *platformv1.HostLogReadRequest,
) *platformv1.HostLogReadResult {
	request.HostLog = platformv1.HostLog_HOST_LOG_INFERENCE_SERVICE_REPLICA_OUTPUT
	request.InferenceServiceReplicaId = replicaID
	return hostlog.New(hostlog.Dependencies{ReplicaOutput: New(Dependencies{
		ReplicaOutputSources: func(string) reconciliation.ReplicaOutputSources { return sources },
		Containers:           reader,
	})})(context.Background(), request)
}

func TestTheContainersLinesAreOneLogByTimeRedactedAndPlain(t *testing.T) {
	reader := &fakeContainers{lines: map[string][]containers.TimedLogLine{
		"container-vllm":   {line(1, "\x1b[32mloading\x1b[0m"), line(3, "Authorization: Bearer abcdefghijklmnop1234567890")},
		"container-router": {line(2, "listening")},
	}}
	result := read(twoContainers(), reader, &platformv1.HostLogReadRequest{})
	if result.GetError() != nil {
		t.Fatalf("error = %v", result.GetError())
	}
	lines := result.GetLines()
	if len(lines) != 3 || lines[0] != "2026-12-01T07:51:01.000000Z vllm: loading" ||
		lines[1] != "2026-12-01T07:51:02.000000Z router: listening" {
		t.Fatalf("lines = %q", lines)
	}
	if strings.Contains(lines[2], "abcdefghijklmnop") {
		t.Fatalf("a secret left the node: %q", lines[2])
	}
	if reader.windows[0].Tail == 0 {
		t.Fatal("a window that ends now read the whole log instead of its newest lines")
	}
}

func TestAWindowThatEndedIsReadWithoutTheNewestLinesBound(t *testing.T) {
	reader := &fakeContainers{lines: map[string][]containers.TimedLogLine{
		"container-vllm": {line(1, "before"), line(2, "inside"), line(3, "after")},
	}}
	result := read(twoContainers(), reader, &platformv1.HostLogReadRequest{
		Since: timestamppb.New(at(2)), Until: timestamppb.New(at(3)),
	})
	if lines := result.GetLines(); len(lines) != 1 || !strings.HasSuffix(lines[0], "vllm: inside") {
		t.Fatalf("lines = %q", lines)
	}
	if window := reader.windows[0]; window.Tail != 0 || !window.Since.Equal(at(2)) || !window.Until.Equal(at(3)) {
		t.Fatalf("window = %+v", window)
	}
}

func TestTheNewestLinesOfAllProcessesAreKeptAndCroppedSaysSo(t *testing.T) {
	reader := &fakeContainers{lines: map[string][]containers.TimedLogLine{
		"container-vllm":   {line(1, "one"), line(4, "four")},
		"container-router": {line(2, "two"), line(3, "three")},
	}}
	result := read(twoContainers(), reader, &platformv1.HostLogReadRequest{MaxLines: 2})
	lines := result.GetLines()
	if len(lines) != 2 || !strings.HasSuffix(lines[0], "three") || !strings.HasSuffix(lines[1], "four") || !result.GetCropped() {
		t.Fatalf("lines = %q, cropped = %v", lines, result.GetCropped())
	}
}

func TestAPlainProcessIsReadFromItsCapturedLines(t *testing.T) {
	sources := reconciliation.ReplicaOutputSources{Tracked: true, Engine: fakeEngine{
		lines: []engines.OutputLine{{At: at(1), Text: "ready"}},
	}}
	result := read(sources, nil, &platformv1.HostLogReadRequest{})
	if lines := result.GetLines(); len(lines) != 1 || lines[0] != "2026-12-01T07:51:01.000000Z engine: ready" {
		t.Fatalf("lines = %q", lines)
	}
}

func TestAReplicaWithoutReadableOutputIsRefusedWithTheNextStep(t *testing.T) {
	gone := &fakeContainers{err: map[string]error{"container-vllm": &containers.DockerNotFoundError{What: "x"}}}
	for name, test := range map[string]struct {
		sources reconciliation.ReplicaOutputSources
		reader  containerLogReader
		cause   string
	}{
		"not here":        {reconciliation.ReplicaOutputSources{}, gone, "does not run replica replica-a"},
		"nothing running": {reconciliation.ReplicaOutputSources{Tracked: true}, gone, "nothing running"},
		"no Docker":       {twoContainers(), nil, "no connection to its container engine"},
		"removed":         {twoContainers(), gone, "the container vllm was removed"},
		"adopted": {reconciliation.ReplicaOutputSources{
			Tracked: true, Engine: fakeEngine{err: engines.ErrOutputNotCaptured},
		}, nil, "before the inference node's software last restarted"},
	} {
		refusal := read(test.sources, test.reader, &platformv1.HostLogReadRequest{}).GetError()
		if refusal.GetCode() != "host-log-replica-output-unavailable" ||
			!strings.Contains(refusal.GetMessage(), test.cause) || !strings.Contains(refusal.GetMessage(), "Fix:") {
			t.Errorf("%s: refusal = %v", name, refusal)
		}
	}
}

func TestAFailedReadKeepsItsReasonAndAnswersNoLines(t *testing.T) {
	reader := &fakeContainers{
		lines: map[string][]containers.TimedLogLine{"container-vllm": {line(1, "partial")}},
		err:   map[string]error{"container-vllm": errors.New("connection reset by the container engine")},
	}
	result := read(twoContainers(), reader, &platformv1.HostLogReadRequest{})
	if result.GetError().GetCode() != hostlog.ReadFailedCode || len(result.GetLines()) != 0 ||
		!strings.Contains(result.GetError().GetMessage(), "container vllm failed: connection reset by the container engine") {
		t.Fatalf("result = %v", result)
	}
}

func TestARequestThatNamesNoReplicaOrABackwardWindowIsInvalid(t *testing.T) {
	reader := hostlog.New(hostlog.Dependencies{ReplicaOutput: New(Dependencies{})})
	for _, request := range []*platformv1.HostLogReadRequest{
		{},
		{InferenceServiceReplicaId: replicaID, Since: timestamppb.New(at(2)), Until: timestamppb.New(at(1))},
	} {
		request.HostLog = platformv1.HostLog_HOST_LOG_INFERENCE_SERVICE_REPLICA_OUTPUT
		if code := reader(context.Background(), request).GetError().GetCode(); code != "host-log-request-invalid" {
			t.Errorf("code = %q for %v", code, request)
		}
	}
}
