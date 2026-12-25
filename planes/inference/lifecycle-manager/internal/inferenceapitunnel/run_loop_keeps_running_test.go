// The run loop never gives up: an attempt that times out is retried like
// every other failure, and a loop that ends without being told to is
// reported and started again (issue 185).

package inferenceapitunnel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

func TestAnAttemptThatTimesOutIsReportedAndRetried(t *testing.T) {
	fake := startFakeGateway(t)
	client := NewTunnelClient(testNodeID, "v1", func() []ReplicaForRoutes { return nil }, nil, nodeCredentials(t))
	var dials atomic.Int32
	client.networkDial = func(ctx context.Context, address string) (net.Conn, error) {
		if dials.Add(1) == 1 {
			// The address accepts nothing and refuses nothing until the
			// attempt's own time limit ends it.
			limited, cancel := context.WithTimeout(ctx, time.Millisecond)
			defer cancel()
			<-limited.Done()
			return nil, fmt.Errorf("dial tcp %s: %w", address, limited.Err())
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", address)
	}
	reports := make(chan string, 8)
	client.SetFailureRecorder(func(_ context.Context, err error, _ string) string {
		reports <- err.Error()
		return "report-1"
	})
	runTunnel(t, client)

	client.Reconcile(endpointFor(fake, "gateway-hangs-once"))

	testwait.Eventually(t, func() bool {
		return client.ConnectionStatus().GetPhase() == platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED
	}, "the tunnel to connect after an attempt that timed out")
	select {
	case report := <-reports:
		if !strings.Contains(report, context.DeadlineExceeded.Error()) {
			t.Fatalf("the error report reads %q, want the timeout's own reason", report)
		}
	default:
		t.Fatal("the attempt that timed out wrote no error report")
	}
}

func TestARunLoopThatEndsWithoutBeingToldToIsReportedAndStartedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := NewTunnelClient("node-1", "v1", nil, nil, nil)
		var mu sync.Mutex
		var reports []string
		client.SetFailureRecorder(func(_ context.Context, err error, _ string) string {
			mu.Lock()
			defer mu.Unlock()
			reports = append(reports, err.Error())
			return "report-1"
		})
		ends := []error{nil, errors.New("a defect")}
		runs := 0
		done := make(chan error, 1)
		go func() {
			done <- client.keepRunning(t.Context(), func(context.Context) error {
				runs++
				if runs <= len(ends) {
					return ends[runs-1]
				}
				<-client.stopRequested
				return nil
			})
		}()
		// Past the longest waits before both new starts.
		time.Sleep(time.Minute)
		synctest.Wait()
		if runs != 3 {
			t.Fatalf("the loop ran %d times, want 3: started again after each unexpected end", runs)
		}
		mu.Lock()
		if len(reports) != 2 || !strings.Contains(reports[1], "a defect") {
			t.Fatalf("the error reports read %q, want one per unexpected end with its reason", reports)
		}
		mu.Unlock()
		client.Stop()
		if err := <-done; err != nil {
			t.Fatalf("after Stop the loop answered %v, want nil", err)
		}
	})
}

func TestARemovedNodesRunLoopIsNotStartedAgain(t *testing.T) {
	client := NewTunnelClient("node-1", "v1", nil, nil, nil)
	runs := 0
	err := client.keepRunning(t.Context(), func(context.Context) error {
		runs++
		return ErrInferenceNodeRemoved
	})
	if !errors.Is(err, ErrInferenceNodeRemoved) || runs != 1 {
		t.Fatalf("a removed node's loop ran %d times and answered %v, want once and ErrInferenceNodeRemoved", runs, err)
	}
}
