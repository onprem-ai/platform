package reconciliation

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// adapterOnLongLogDocker is an adapter whose Docker holds one container log
// longer than the read limit, ending with the cause. Its logs endpoint
// honours the tail query the way the daemon does: the last N lines.
func adapterOnLongLogDocker(t *testing.T, cause string) *ContainerExecutorAdapter {
	t.Helper()
	filler := strings.Repeat("x", 200)
	var lines []string
	size := 0
	for index := 0; size <= containers.ContainerLogLimitBytes+(1<<20); index++ {
		line := fmt.Sprintf("INFO loading shard %d %s", index, filler)
		lines = append(lines, line)
		size += len(line) + 9
	}
	lines = append(lines, cause)
	directory, err := os.MkdirTemp("", "sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", filepath.Join(directory, "docker.sock"))
	if err != nil {
		t.Fatalf("could not listen on a unix socket: %v", err)
	}
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/containers/container-long/logs") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		served := lines
		if tail := r.URL.Query().Get("tail"); tail != "" && tail != "all" {
			count, err := strconv.Atoi(tail)
			if err != nil {
				t.Errorf("tail = %q", tail)
			}
			served = lines[max(0, len(lines)-count):]
		}
		w.WriteHeader(http.StatusOK)
		for _, line := range served {
			frame := make([]byte, 8+len(line)+1)
			frame[0] = 2
			binary.BigEndian.PutUint32(frame[4:8], uint32(len(line)+1)) //nolint:gosec // a test line is short
			copy(frame[8:], line+"\n")
			_, _ = w.Write(frame)
		}
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	client, err := containers.Dial(listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return NewContainerExecutorAdapter(containers.NewExecutor(client), nil, "node-1", nil, 0, "", nil, nil)
}

// A replica that ran long enough to log more than the read limit: the
// failure's evidence is the END of its log, where the cause is.
func TestTheEvidenceOfALongRunIsTheEndOfTheLog(t *testing.T) {
	cause := "torch.OutOfMemoryError: CUDA out of memory ___probe___"
	adapter := adapterOnLongLogDocker(t, cause)
	runtime := &ContainerRuntime{Containers: []containerRecordBoundary{{ContainerName: "engine", ContainerID: "container-long"}}}
	spec := &ReplicaSpec{Containers: &containerExecution{Containers: []ContainerSpec{{Name: "engine"}}}}

	evidence := containerLogEvidence(context.Background(), adapter, runtime, spec, "engine")
	if got := evidence[knownerrors.EngineErrorLine]; got != cause {
		t.Fatalf("engine_error_line = %q, want the log's last line %q", got, cause)
	}
	if tail := evidence[knownerrors.LogOutput]; !strings.HasSuffix(tail, cause) {
		t.Fatalf("log_output ends with %q, want the cause", tail[max(0, len(tail)-200):])
	}
}

// An empty log is evidence too: it was read, and the engine printed nothing.
func TestAnEmptyLogIsEvidence(t *testing.T) {
	runtime := &ContainerRuntime{Containers: []containerRecordBoundary{{ContainerName: "engine", ContainerID: "container-1"}}}
	evidence := containerLogEvidence(context.Background(), &fakeContainerExecutor{}, runtime, &ReplicaSpec{}, "engine")
	if got := engineLogWithoutError(evidence[knownerrors.LogOutput]); got != "the engine printed nothing" {
		t.Fatalf("the engine's log = %q", got)
	}
}

// A log text longer than the redaction bound: its evidence is its end, the
// error line included, never the front the redaction would keep.
func TestTheLogEvidenceOfALongLogTextIsItsEnd(t *testing.T) {
	var text strings.Builder
	for index := 0; text.Len() <= 4*redactionTextLimit; index++ {
		fmt.Fprintf(&text, "INFO step %d %s\n", index, strings.Repeat("y", 100))
	}
	cause := "ValueError: ___probe___ the cause"
	text.WriteString(cause)
	evidence := logEvidence(text.String())
	if got := evidence[knownerrors.EngineErrorLine]; got != cause {
		t.Fatalf("engine_error_line = %q, want %q", got, cause)
	}
	if tail := evidence[knownerrors.LogOutput]; !strings.HasSuffix(tail, cause) || !strings.HasPrefix(tail, "... ") {
		t.Fatalf("log_output = %.200q..., want the end of the log with the earlier lines counted", tail)
	}
}
