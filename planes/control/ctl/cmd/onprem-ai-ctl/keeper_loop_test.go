package main

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// TestTheLoopIsReadyAfterTheStartAndFollowsAReplacedProgram: READY after the
// first start, one round and one watchdog line per tick, and an end when the
// program file was replaced (the new program then runs), never when only the
// release record changed.
func TestTheLoopIsReadyAfterTheStartAndFollowsAReplacedProgram(t *testing.T) {
	machine := controlplane.Machine{Root: t.TempDir()}
	layout := controlplane.Layout{Directory: "/opt/onprem-ai/control-plane"}
	if err := machine.WriteFile(layout.ComposeFile(), []byte("services:\n  backend:\n    restart: on-failure\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := &engine.Fake{Services: []engine.ServiceState{{Service: "backend", State: "running", Health: "healthy"}}}
	rounds := make(chan time.Time)
	// Every line the loop tells systemd arrives here; the test reads each,
	// so the loop's round is over before the test goes on.
	told := make(chan string)
	var replaced atomic.Bool
	loop := keeperLoop{
		keeper:         &controlplane.Keeper{Layout: layout, Machine: machine, Stack: fake},
		rounds:         rounds,
		notify:         func(state string) { told <- state },
		programChanged: replaced.Load,
	}
	ended := make(chan loopEnd, 1)
	go func() { ended <- loop.run(context.Background()) }()
	var lines []string
	lines = append(lines, <-told)
	for range 2 {
		rounds <- time.Now()
		lines = append(lines, <-told)
	}
	replaced.Store(true)
	rounds <- time.Now()
	if end := <-ended; end != loopProgramChanged {
		t.Fatalf("end %v", end)
	}
	lines2 := lines
	// The control plane runs already, so the loop's start looks at it and
	// brings nothing up (Keeper.Start).
	if !slices.Equal(lines2, []string{"READY=1", "WATCHDOG=1", "WATCHDOG=1"}) || !slices.Contains(fake.Calls, "list") || slices.Contains(fake.Calls, "start") {
		t.Fatalf("told %v calls %v", lines2, fake.Calls)
	}
}

// TestTheLoopTakesAChangeOfTheSettingsBetweenItsRounds, and leaves it to the new
// program when an update has just replaced this one.
func TestTheLoopTakesAChangeOfTheSettingsBetweenItsRounds(t *testing.T) {
	machine := controlplane.Machine{Root: t.TempDir()}
	layout := controlplane.Layout{Directory: "/opt/onprem-ai/control-plane"}
	const request = `{"change_id": "11111111-1111-4111-8111-111111111111", "settings": {}, "take_before": "2126-01-01T00:00:00Z"}`
	write := func() {
		t.Helper()
		if err := machine.WriteFile(layout.SettingsRequestFile(), []byte(request), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	requests := make(chan time.Time)
	var replaced atomic.Bool
	loop := keeperLoop{
		keeper:   &controlplane.Keeper{Layout: layout, Machine: machine, Stack: &engine.Fake{}},
		requests: requests, notify: func(string) {}, programChanged: replaced.Load,
	}
	ended := make(chan loopEnd, 1)
	go func() { ended <- loop.run(context.Background()) }()
	requests <- time.Now()
	// The loop takes this value once it is done with the first.
	requests <- time.Now()
	if answer, err := machine.ReadFile(layout.SettingsAnswerFile()); err != nil || !strings.Contains(string(answer), `"state": "refused"`) {
		t.Errorf("no answer: %v\n%s", err, answer)
	}
	replaced.Store(true)
	select {
	case requests <- time.Now():
		if end := <-ended; end != loopProgramChanged {
			t.Errorf("end %v", end)
		}
	case end := <-ended:
		if end != loopProgramChanged {
			t.Errorf("end %v", end)
		}
	}
}
