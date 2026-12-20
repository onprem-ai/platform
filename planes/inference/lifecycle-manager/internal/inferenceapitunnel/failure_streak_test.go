package inferenceapitunnel

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A tunnel that fails or drops again and again writes one error report for
// the streak, naming its first cause; a connection that served long enough
// ends the streak, so its later end is reported again (issue 95).
func TestConnectionFailuresWriteOneReportPerStreak(t *testing.T) {
	client := NewTunnelClient("node-1", "v1", nil, nil, nil)
	var reports []string
	client.SetFailureRecorder(func(_ context.Context, err error, operation string) string {
		reports = append(reports, operation+": "+err.Error())
		return "report-1"
	})
	ctx := context.Background()
	now := time.Now()

	client.reportFailureStreak(ctx, errors.New("the API gateway stopped answering"), now)
	client.reportFailureStreak(ctx, errors.New("the API gateway stopped answering"), now)
	client.reportFailureStreak(ctx, &servedConnectionError{err: errors.New("dropped after 9 s")}, now)
	if len(reports) != 1 {
		t.Fatalf("a streak wrote %d reports, want 1: %v", len(reports), reports)
	}
	if want := "inference API tunnel connection to the API gateway: the API gateway stopped answering"; reports[0] != want {
		t.Fatalf("the report reads %q, want %q", reports[0], want)
	}

	servedLong := now.Add(-2 * connectionStreakResetAfter)
	client.reportFailureStreak(ctx, &servedConnectionError{err: errors.New("dropped after two minutes")}, servedLong)
	if len(reports) != 2 {
		t.Fatalf("the end of a connection that served %s wrote %d reports in all, want 2: %v",
			2*connectionStreakResetAfter, len(reports), reports)
	}
}
