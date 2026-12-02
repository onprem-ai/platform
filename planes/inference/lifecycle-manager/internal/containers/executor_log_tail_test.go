package containers

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// longLogDocker is a Docker whose container log is longer than
// ContainerLogLimitBytes and whose last line names the cause. It honours the
// logs endpoint's tail query the way the daemon does: the last N lines.
func longLogDocker(t *testing.T, cause string) *EngineClient {
	t.Helper()
	filler := strings.Repeat("x", 200)
	var lines []string
	size := 0
	for index := 0; size <= ContainerLogLimitBytes+(1<<20); index++ {
		line := fmt.Sprintf("INFO loading shard %d %s", index, filler)
		lines = append(lines, line)
		size += len(line) + 9
	}
	lines = append(lines, cause)
	return newEngineTestServer(t, func(w http.ResponseWriter, r *http.Request) {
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
			_, _ = w.Write(dockerLogFrame(2, line+"\n"))
		}
	})
}

// A container that logged more than the read limit before it failed: the
// start failure's log is the END of the log, where the cause is, never the
// head the read limit keeps.
func TestAStartFailureQuotesTheEndOfALogLongerThanTheReadLimit(t *testing.T) {
	cause := "torch.OutOfMemoryError: CUDA out of memory ___probe___"
	executor := NewExecutor(longLogDocker(t, cause))
	failure := executor.startFailure(context.Background(), ContainerStartFailedCode, "engine", "container-long",
		ContainerInspection{}, "The engine's container \"engine\" exited while starting.", "")
	if !strings.HasSuffix(failure.LogText, cause) {
		end := failure.LogText[max(0, len(failure.LogText)-200):]
		t.Fatalf("the start failure's log ends with %q, want the cause %q", end, cause)
	}
}

// ReadContainerLogTail is the end of the log, also past the read limit, with
// the stream each line arrived on.
func TestExecutorReadContainerLogTailIsTheEndOfALongLog(t *testing.T) {
	cause := "ValueError: ___probe___ the cause"
	executor := NewExecutor(longLogDocker(t, cause))
	lines, err := executor.ReadContainerLogTail(context.Background(), "container-long", 100)
	if err != nil {
		t.Fatalf("ReadContainerLogTail() error = %v", err)
	}
	if len(lines) != 100 || lines[len(lines)-1].Text != cause || lines[len(lines)-1].Stream != LogStreamStderr {
		t.Fatalf("got %d lines ending with %+v, want 100 ending with the cause on stderr", len(lines), lines[len(lines)-1])
	}
}
