package managementstream

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestAWakeEndsTheProgressWaitAtOnceAndRepeatedWakesAreOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := New(Settings{}, nil, nil, nil)
		client.ReportProgressNow()
		client.ReportProgressNow() // pending already: the same wake
		started := time.Now()
		if !client.sleepOrWake(context.Background(), time.Hour) {
			t.Fatal("the wait ended as if the node stopped")
		}
		if waited := time.Since(started); waited != 0 {
			t.Fatalf("a wake waited %s", waited)
		}
		if !client.sleepOrWake(context.Background(), time.Minute) || time.Since(started) != time.Minute {
			t.Fatalf("the second wait did not run its interval: %s", time.Since(started))
		}
		stopped, cancel := context.WithCancel(context.Background())
		cancel()
		if client.sleepOrWake(stopped, time.Hour) {
			t.Fatal("a stopped node kept waiting")
		}
	})
}
