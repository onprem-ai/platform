package controlplane

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestTheKeepersUnitSurvivesAnEngineRestartAndStopsFirstAtShutdown: Wants=,
// never Requires= (a package update that restarts the engine must not stop
// the keeper for good); ordered after the shutdown unit and
// podman-restart.service, so at shutdown it stops first.
func TestTheKeepersUnitSurvivesAnEngineRestartAndStopsFirstAtShutdown(t *testing.T) {
	layout := Layout{Directory: testDirectory}
	for _, engine := range []ContainerEngine{{Name: EngineDocker}, {Name: EnginePodman}} {
		unit := UnitContent(layout, engine)
		engineUnit := engineUnit(engine)
		if strings.Contains(unit, "Requires=") || !strings.Contains(unit, "Wants=network-online.target "+engineUnit) {
			t.Errorf("%s: the keeper must want, not require, %s:\n%s", engine.Recorded(), engineUnit, unit)
		}
		for _, after := range []string{engineUnit, ShutdownUnitName, "podman-restart.service", "time-sync.target"} {
			if !strings.Contains(unitLine(unit, "After="), after) {
				t.Errorf("%s: the keeper is not ordered after %s", engine.Recorded(), after)
			}
		}
		if !strings.Contains(unit, "ExecStart="+layout.Program()+" run") || !strings.Contains(unit, "Type=notify") {
			t.Errorf("%s: %s", engine.Recorded(), unit)
		}
		shutdown := ShutdownUnitContent(layout, engine)
		for _, want := range []string{"Type=oneshot", "RemainAfterExit=yes", "ExecStop=" + layout.Program() + " shutdown-stop",
			"After=" + engineUnit + " podman-restart.service"} {
			if !strings.Contains(shutdown, want) {
				t.Errorf("%s: the shutdown unit lacks %q:\n%s", engine.Recorded(), want, shutdown)
			}
		}
	}
}

// TestTheWatchdogOutlastsTheLongestEngineCall: the keeper tells systemd it is
// alive between engine calls; one call must end before the watchdog does.
func TestTheWatchdogOutlastsTheLongestEngineCall(t *testing.T) {
	if WatchdogInterval <= KeeperCallTimeout || WatchdogInterval <= KeeperLockWait {
		t.Fatalf("watchdog %s, longest call %s, lock wait %s", WatchdogInterval, KeeperCallTimeout, KeeperLockWait)
	}
}

func unitLine(unit, prefix string) string {
	for _, line := range strings.Split(unit, "\n") {
		if strings.HasPrefix(line, prefix) {
			return line
		}
	}
	return ""
}

func TestBothUnitsAreWrittenEnabledAndRemoved(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(root+"/run/systemd/system", 0o755); err != nil {
		t.Fatal(err)
	}
	var calls []string
	unit := SystemdKeeperUnit{Root: root, Systemctl: func(_ context.Context, arguments ...string) (string, error) {
		calls = append(calls, strings.Join(arguments, " "))
		return "", nil
	}}
	if err := unit.Install(context.Background(), Layout{Directory: testDirectory}, ContainerEngine{Name: EnginePodman}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{unit.UnitFile(), unit.ShutdownUnitFile()} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(calls, "; ") != "daemon-reload; enable "+KeeperUnitName+" "+ShutdownUnitName {
		t.Fatalf("calls %v", calls)
	}
	calls = nil
	if err := unit.Remove(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(unit.ShutdownUnitFile()); !errors.Is(err, os.ErrNotExist) || len(calls) != 3 {
		t.Fatalf("calls %v", calls)
	}
}

func TestARequestOfTheInferenceNodeDuringAReloadStartsItsService(t *testing.T) {
	refused := errors.New("___probe___ refused")
	for name, trial := range map[string]struct {
		before        bool
		during, fails string
		starts        bool
		want          error
	}{
		"no inference node":                    {},
		"an earlier request":                   {before: true},
		"the first request, in daemon-reload":  {during: "daemon-reload", starts: true},
		"another request, in daemon-reload":    {before: true, during: "daemon-reload", starts: true},
		"another request, in enable":           {before: true, during: "enable", starts: true},
		"a request, and enable fails":          {during: "daemon-reload", fails: "enable", starts: true, want: refused},
		"a request, and its service is masked": {during: "enable", fails: "start", starts: true},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			request := filepath.Join(root, rootProgramsRequestFile)
			ask := func() {
				if err := errors.Join(os.MkdirAll(filepath.Dir(request), 0o755), os.WriteFile(request+".tmp", nil, 0o600), os.Rename(request+".tmp", request)); err != nil {
					t.Fatal(err)
				}
			}
			if trial.before {
				ask()
			}
			var calls []string
			unit := SystemdKeeperUnit{Root: root, Systemctl: func(_ context.Context, arguments ...string) (string, error) {
				calls = append(calls, strings.Join(arguments, " "))
				if arguments[0] == trial.during {
					ask()
				}
				if arguments[0] == trial.fails {
					return "", refused
				}
				return "", nil
			}}
			if err := unit.Install(context.Background(), Layout{Directory: testDirectory}, ContainerEngine{}); !errors.Is(err, trial.want) {
				t.Fatalf("Install() error = %v, want %v", err, trial.want)
			}
			want := []string{"daemon-reload", "enable " + KeeperUnitName + " " + ShutdownUnitName}
			if trial.starts {
				want = append(want, "start --no-block onprem-ai-root-programs.service")
			}
			if !slices.Equal(calls, want) {
				t.Fatalf("calls %q, want %q", calls, want)
			}
		})
	}
}

// TestAUnitStateSystemdCannotAnswerIsAnError: status must not tell the
// operator to run start when systemd itself does not answer.
func TestAUnitStateSystemdCannotAnswerIsAnError(t *testing.T) {
	root := t.TempDir()
	unit := SystemdKeeperUnit{Root: root, Systemctl: func(_ context.Context, arguments ...string) (string, error) {
		if arguments[0] == "is-enabled" {
			return "", errors.New("___probe___ Failed to connect to bus")
		}
		return "inactive", errors.New("exit status 3")
	}}
	state, err := unit.State(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Failed to connect to bus") || state.Enabled {
		t.Fatalf("state %+v err %v", state, err)
	}
	unit.Systemctl = func(_ context.Context, arguments ...string) (string, error) {
		if arguments[0] == "is-enabled" {
			return "disabled", errors.New("exit status 1")
		}
		return "inactive", errors.New("exit status 3")
	}
	if state, err := unit.State(context.Background()); err != nil || state.Enabled || state.Active {
		t.Fatalf("plain negative answers are no error: %+v %v", state, err)
	}
}

// TestAUnitThatStartsIsNotTakenForAStoppedOne: after a boot the unit is
// "activating" until the control plane is healthy, for minutes, and nobody has
// to do anything.
func TestAUnitThatStartsIsNotTakenForAStoppedOne(t *testing.T) {
	answer := func(ofKeeper, ofShutdown string) SystemdKeeperUnit {
		unit := SystemdKeeperUnit{Root: t.TempDir(), Systemctl: func(_ context.Context, arguments ...string) (string, error) {
			switch {
			case arguments[0] == "is-enabled":
				return "enabled", nil
			case arguments[1] == KeeperUnitName:
				return ofKeeper, errors.New("exit status 3")
			}
			return ofShutdown, errors.New("exit status 3")
		}}
		return unit
	}
	state, err := answer("activating", "active").State(context.Background())
	if err != nil || state.Active || !state.Starting {
		t.Fatalf("state %+v err %v", state, err)
	}
	check := keeperCheck(context.Background(), answer("activating", "active"))
	if !check.OK || !strings.Contains(check.Detail, "is starting the control plane now") {
		t.Errorf("doctor: %+v", check)
	}
	if state, err := answer("activating", "failed").State(context.Background()); err != nil || state.Starting {
		t.Errorf("a failed unit does not start: %+v %v", state, err)
	}
}
