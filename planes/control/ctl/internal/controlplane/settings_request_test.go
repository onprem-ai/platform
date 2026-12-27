//go:build !windows

package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

const (
	firstChange  = "11111111-1111-4111-8111-111111111111"
	secondChange = "22222222-2222-4222-8222-222222222222"
)

// changeFixture is a control plane that runs, its keeper, and a config file with
// a comment and a setting that no request may touch.
type changeFixture struct {
	operator Operator
	keeper   *Keeper
	machine  *testMachine
	docker   *engine.Fake
	now      time.Time
	reports  []KeeperFailure
}

const changeFixtureConfig = "# ___probe___ by an administrator\nADMIN_HTTPS_PORT=9443\nLOGIN_METHODS=password\n"

func newChangeFixture(t *testing.T) *changeFixture {
	t.Helper()
	operator, machine, docker := installedOperator(t)
	fixture := &changeFixture{operator: operator, machine: machine, docker: docker, now: time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)}
	fixture.applied(t, changeFixtureConfig)
	fixture.keeper = fixture.newKeeper()
	return fixture
}

func (f *changeFixture) newKeeper() *Keeper {
	return &Keeper{
		Layout: f.operator.Layout, Machine: f.machine.Machine, Stack: f.docker,
		Now: func() time.Time { return f.now },
		Report: func(failure KeeperFailure) string {
			f.reports = append(f.reports, failure)
			return "___probe___-report"
		},
	}
}

// applied applies content as the config file.
func (f *changeFixture) applied(t *testing.T, content string) {
	t.Helper()
	f.machine.withConfigFile(t, f.operator.Layout, content)
	if _, err := f.operator.Apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.docker.Reset()
}

func (f *changeFixture) write(t *testing.T, request SettingsRequest) {
	t.Helper()
	if request.TakeBefore.IsZero() {
		request.TakeBefore = f.now.Add(time.Minute)
	}
	content, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.machine.PrepareSettingsRequestDirectories(f.operator.Layout); err != nil {
		t.Fatal(err)
	}
	if err := f.machine.WriteFile(f.operator.Layout.SettingsRequestFile(), content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *changeFixture) request(t *testing.T, id string, settings map[string]string, alsoApply ...string) SettingsChange {
	t.Helper()
	f.write(t, SettingsRequest{ChangeID: id, Settings: settings, AlsoApplyEdits: alsoApply})
	f.keeper.TakeSettingsRequest(context.Background())
	return f.change(t)
}

func (f *changeFixture) answer(t *testing.T) SettingsAnswer {
	t.Helper()
	var answer SettingsAnswer
	if err := json.Unmarshal([]byte(f.machine.read(t, f.operator.Layout.SettingsAnswerFile())), &answer); err != nil {
		t.Fatal(err)
	}
	return answer
}

func (f *changeFixture) change(t *testing.T) SettingsChange {
	t.Helper()
	change := f.answer(t).Change
	if change == nil {
		t.Fatal("the answer names no change")
	}
	return *change
}

func (f *changeFixture) config(t *testing.T) string {
	t.Helper()
	return f.machine.read(t, f.operator.Layout.AdministratorConfigFile())
}

func (f *changeFixture) generated(t *testing.T) string {
	t.Helper()
	return f.machine.read(t, f.operator.Layout.EnvironmentFile())
}

func (f *changeFixture) requestWaits() bool {
	return f.machine.Exists(f.operator.Layout.SettingsRequestFile())
}

// The answer to the person or agent goes through the services that restart, so the
// change is recorded as begun before they do.
func TestAChangeIsRecordedAsBegunBeforeAnythingRestarts(t *testing.T) {
	fixture := newChangeFixture(t)
	calls := 0
	fixture.keeper.BeforeRequestedRestart = func() {
		calls++
		if change := fixture.change(t); change.ChangeID != firstChange || change.State != ChangeApplying || change.EndedAt != nil {
			t.Errorf("before the restart the answer says %+v", change)
		}
		if len(fixture.docker.Calls) != 0 {
			t.Errorf("services were touched already: %v", fixture.docker.Calls)
		}
	}

	if change := fixture.request(t, firstChange, map[string]string{"API_HTTPS_PORT": "8443"}); change.State != ChangeApplied || calls != 1 {
		t.Errorf("state %s, called %d times", change.State, calls)
	}
	if change := fixture.request(t, secondChange, map[string]string{"API_HTTPS_PORT": "8443"}); change.State != ChangeApplied || calls != 1 {
		t.Errorf("nothing restarts for the same value: state %s, called %d times", change.State, calls)
	}
}

func TestARequestedChangeIsWrittenIntoTheConfigFileAndApplied(t *testing.T) {
	fixture := newChangeFixture(t)
	if err := os.Chmod(fixture.machine.Path(fixture.operator.Layout.AdministratorConfigFile()), 0o640); err != nil {
		t.Fatal(err)
	}

	change := fixture.request(t, firstChange, map[string]string{"API_HTTPS_PORT": "8443", "API_ADDRESS": "ai.example.com"})

	if change.ChangeID != firstChange || change.State != ChangeApplied || change.EndedAt == nil || change.ErrorReportID != "" {
		t.Errorf("the change %+v", change)
	}
	if !strings.HasPrefix(change.Message, "The control plane runs with the settings.\n") || !strings.Contains(change.Message, "8443") {
		t.Errorf("the message does not say what moved: %s", change.Message)
	}
	config := fixture.config(t)
	for _, line := range []string{"# ___probe___ by an administrator\n", "ADMIN_HTTPS_PORT=9443\n", "LOGIN_METHODS=password\n", "API_HTTPS_PORT=8443\n", "API_ADDRESS=ai.example.com\n"} {
		if !strings.Contains(config, line) {
			t.Errorf("the config file has no %q:\n%s", line, config)
		}
	}
	if mode := fixture.machine.mode(t, fixture.operator.Layout.AdministratorConfigFile()); mode.Perm() != 0o640 {
		t.Errorf("the config file's mode is %v now", mode)
	}
	if !strings.Contains(fixture.generated(t), "\nAPI_HTTPS_PORT=8443\n") || !fixture.docker.Ran("start") {
		t.Errorf("not applied: %v\n%s", fixture.docker.Calls, fixture.generated(t))
	}
	answer := fixture.answer(t)
	if fmt.Sprint(answer.Settings) != "map[ADMIN_HTTPS_PORT:9443 API_ADDRESS:ai.example.com API_HTTPS_PORT:8443]" ||
		!answer.ConfigFileExists || len(answer.EditsNotApplied) != 0 || len(answer.Mistakes) != 0 || answer.PreviousAdminHTTPSPort != nil || !answer.ReportedAt.Equal(fixture.now) {
		t.Errorf("the answer %+v", answer)
	}
	if previous := answer.PreviousNodeConnectHTTPSPort; previous == nil || *previous != 443 {
		t.Errorf("port 443 is open for the inference nodes that have not moved, and the answer names %v", previous)
	}
	if fixture.requestWaits() {
		t.Error("the request is still there")
	}

	fixture.docker.Reset()
	change = fixture.request(t, secondChange, map[string]string{"API_HTTPS_PORT": "", "API_ADDRESS": ""})
	if config := fixture.config(t); change.State != ChangeApplied || strings.Contains(config, "API_") || !strings.Contains(fixture.generated(t), "\nAPI_HTTPS_PORT=443\n") {
		t.Errorf("an empty value must give the setting its default again: %+v\n%s", change, config)
	}

	fixture.docker.Reset()
	change = fixture.request(t, firstChange, map[string]string{"ADMIN_HTTPS_PORT": "9443"})
	if change.State != ChangeApplied || !strings.Contains(change.Message, "Nothing was restarted") || fixture.docker.Ran("start") {
		t.Errorf("settings that are the same must restart nothing: %+v %v", change, fixture.docker.Calls)
	}
}

// The message of a change is read long after it too: the inference nodes that had
// not moved at its end are not in it.
func TestTheMessageOfAChangeSaysNothingThatIsTrueOnlyAtItsEnd(t *testing.T) {
	fixture := newChangeFixture(t)
	answerPreviousPort(fixture.docker, oneLine(twoNodesWait))

	change := fixture.request(t, firstChange, map[string]string{"API_HTTPS_PORT": "8443"})

	if want := "The port for inference nodes is 8443 now. Port 443 closes by itself when every one has moved."; change.State != ChangeApplied || !strings.Contains(change.Message, want) {
		t.Errorf("the change %s does not say %q:\n%s", change.State, want, change.Message)
	}
	if strings.Contains(change.Message, "gpu-") || strings.Contains(change.Message, "not moved") || strings.Contains(change.Message, "stays open") {
		t.Errorf("the message names a state that ends:\n%s", change.Message)
	}
}

func TestARequestThatMustNotBeCarriedOutChangesNothing(t *testing.T) {
	ports := map[string]string{"API_HTTPS_PORT": "8443"}
	for name, scenario := range map[string]struct {
		settings map[string]string
		also     []string
		prepare  func(t *testing.T, fixture *changeFixture)
		want     []string
		reject   string
	}{
		"a setting of another kind":  {settings: map[string]string{"TLS_PRIVATE_KEY_FILE": "/etc/shadow"}, want: []string{`"TLS_PRIVATE_KEY_FILE" cannot be changed here`}},
		"no setting":                 {settings: map[string]string{}, want: []string{"names no setting"}},
		"a second line in the value": {settings: map[string]string{"API_ADDRESS": "ai.example.com\nTLS_PRIVATE_KEY_FILE=/etc/shadow"}, want: []string{"API_ADDRESS=", "is not an address"}},
		"a comment in the value":     {settings: map[string]string{"API_ADDRESS": "ai.example.com # x"}, want: []string{"is not an address"}},
		"a value that is wrong":      {settings: map[string]string{"API_HTTPS_PORT": "70000"}, want: []string{"API_HTTPS_PORT", "70000"}, reject: "line "},
		"two settings on one port":   {settings: map[string]string{"API_HTTPS_PORT": "9443"}, want: []string{"API_HTTPS_PORT and ADMIN_HTTPS_PORT are both 9443"}},
		"an edit nobody agreed to": {settings: ports, prepare: func(t *testing.T, fixture *changeFixture) {
			fixture.machine.withConfigFile(t, fixture.operator.Layout, changeFixtureConfig+"NODE_CONNECT_ADDRESS=10.0.4.20\n")
		}, want: []string{"did not apply it yet: NODE_CONNECT_ADDRESS", "Agree to that"}},
		"a mistake that is there already": {settings: ports, prepare: func(t *testing.T, fixture *changeFixture) {
			fixture.machine.withConfigFile(t, fixture.operator.Layout, changeFixtureConfig+"API_TLS_MODE=___probe___\n")
		}, want: []string{"has a mistake already", "line 4: API_TLS_MODE=___probe___"}},
		"no config file": {settings: ports, prepare: func(t *testing.T, fixture *changeFixture) {
			fixture.machine.withoutConfigFile(t, fixture.operator.Layout)
		}, want: []string{"this machine has no config file", "Write the file"}},
		"another command runs": {settings: ports, prepare: func(t *testing.T, fixture *changeFixture) {
			lock, held, err := fixture.machine.TryLock(fixture.operator.Layout, LockHolder{Command: "onprem-ai-ctl ___probe___"})
			if err != nil || !held {
				t.Fatal(held, err)
			}
			t.Cleanup(lock.Release)
		}, want: []string{"onprem-ai-ctl ___probe___", "changes the control plane now", "Wait until it has ended"}},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newChangeFixture(t)
			if scenario.prepare != nil {
				scenario.prepare(t, fixture)
			}
			path := fixture.machine.Path(fixture.operator.Layout.AdministratorConfigFile())
			before, _ := os.ReadFile(path)
			generated := fixture.generated(t)

			change := fixture.request(t, firstChange, scenario.settings, scenario.also...)

			if change.State != ChangeRefused || !strings.HasPrefix(change.Message, "The settings were not changed. Nothing was restarted.\nCause: ") || !strings.Contains(change.Message, "\nFix: ") {
				t.Errorf("the change %+v", change)
			}
			for _, want := range scenario.want {
				if !strings.Contains(change.Message, want) {
					t.Errorf("the message has no %q:\n%s", want, change.Message)
				}
			}
			if scenario.reject != "" && strings.Contains(change.Message, scenario.reject) {
				t.Errorf("the message names a line of a file nobody wrote:\n%s", change.Message)
			}
			if len(change.Message) > 1000 {
				t.Errorf("the message has %d characters", len(change.Message))
			}
			if after, _ := os.ReadFile(path); string(after) != string(before) || fixture.generated(t) != generated || fixture.docker.Ran("start") {
				t.Errorf("something changed: %v\n%s", fixture.docker.Calls, after)
			}
			if fixture.requestWaits() {
				t.Error("the request is still there")
			}
		})
	}
}

func TestAnEditTheUserAgreedToIsAppliedWithTheChange(t *testing.T) {
	fixture := newChangeFixture(t)
	fixture.machine.withConfigFile(t, fixture.operator.Layout, changeFixtureConfig+"NODE_CONNECT_ADDRESS=10.0.4.20\n")

	change := fixture.request(t, firstChange, map[string]string{"API_HTTPS_PORT": "8443"}, "NODE_CONNECT_ADDRESS")

	if config := fixture.config(t); change.State != ChangeApplied || !strings.Contains(config, "NODE_CONNECT_ADDRESS=10.0.4.20\n") || !strings.Contains(config, "API_HTTPS_PORT=8443\n") {
		t.Errorf("%+v\n%s", change, config)
	}
	if answer := fixture.answer(t); len(answer.EditsNotApplied) != 0 {
		t.Errorf("edits left: %v", answer.EditsNotApplied)
	}
}

func TestAChangeTheControlPlaneIsNotHealthyWithIsTakenBack(t *testing.T) {
	fixture := newChangeFixture(t)
	generated := fixture.generated(t)
	starts := failStarts(fixture.docker, 1)

	change := fixture.request(t, firstChange, map[string]string{"API_HTTPS_PORT": "8443", "ADMIN_HTTPS_PORT": ""})

	if change.State != ChangeTakenBack || change.ErrorReportID != "___probe___-report" || len(fixture.reports) != 1 {
		t.Errorf("%+v, reports %+v", change, fixture.reports)
	}
	for _, want := range []string{"The settings were not changed", "It runs with the settings it had before", "the edge did not become healthy", "Change the settings again"} {
		if !strings.Contains(change.Message, want) {
			t.Errorf("the message has no %q:\n%s", want, change.Message)
		}
	}
	if config := fixture.config(t); config != changeFixtureConfig {
		t.Errorf("the config file is not as before:\n%s", config)
	}
	if after := fixture.generated(t); after != generated || *starts != 2 {
		t.Errorf("%d starts, and the settings in effect are\n%s", *starts, after)
	}
	if answer := fixture.answer(t); len(answer.EditsNotApplied) != 0 {
		t.Errorf("edits left: %v", answer.EditsNotApplied)
	}
}

// TestAChangeThatAKeeperBeganIsFinishedByTheNextOne: the machine stopped after
// the files were written and before the services ran on them.
func TestAChangeThatAKeeperBeganIsFinishedByTheNextOne(t *testing.T) {
	begin := func(t *testing.T) *changeFixture {
		t.Helper()
		fixture := newChangeFixture(t)
		fixture.write(t, SettingsRequest{ChangeID: firstChange, Settings: map[string]string{"API_HTTPS_PORT": "8443"}})
		change := &SettingsChange{ChangeID: firstChange, State: ChangeApplying, StartedAt: fixture.now, Before: map[string]string{"API_HTTPS_PORT": ""}}
		if err := fixture.keeper.answerSettings(change); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.keeper.writeSettings(map[string]string{"API_HTTPS_PORT": "8443"}); err != nil {
			t.Fatal(err)
		}
		// Long after the request's time: it was taken in time.
		fixture.now = fixture.now.Add(time.Hour)
		fixture.keeper = fixture.newKeeper()
		return fixture
	}

	t.Run("healthy", func(t *testing.T) {
		fixture := begin(t)
		fixture.keeper.TakeSettingsRequest(context.Background())
		if change := fixture.change(t); change.State != ChangeApplied || !fixture.docker.Ran("start") || fixture.requestWaits() {
			t.Errorf("%+v %v", change, fixture.docker.Calls)
		}
	})
	t.Run("not healthy", func(t *testing.T) {
		fixture := begin(t)
		failStarts(fixture.docker, 1)
		fixture.keeper.TakeSettingsRequest(context.Background())
		if change := fixture.change(t); change.State != ChangeTakenBack || change.ErrorReportID == "" {
			t.Errorf("%+v", change)
		}
		if config := fixture.config(t); config != changeFixtureConfig || !strings.Contains(fixture.generated(t), "\nAPI_HTTPS_PORT=443\n") {
			t.Errorf("not as before:\n%s\n%s", config, fixture.generated(t))
		}
	})
}

func TestARequestWaitsForAStoppedControlPlaneAndForAnUpdateThatStopped(t *testing.T) {
	for name, prepare := range map[string]func(t *testing.T, fixture *changeFixture){
		"stopped by an operator": func(t *testing.T, fixture *changeFixture) {
			if err := fixture.machine.WriteOperatorStop(fixture.operator.Layout, OperatorStop{StoppedAt: fixture.now, Command: "onprem-ai-ctl stop"}); err != nil {
				t.Fatal(err)
			}
		},
		"an update stopped half way": func(t *testing.T, fixture *changeFixture) {
			content, err := json.Marshal(UpdateStatus{Phase: InFlightPhases[0]})
			if err != nil {
				t.Fatal(err)
			}
			if err := fixture.machine.WriteFile(fixture.operator.Layout.UpdateStatusFile(), content, 0o644); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newChangeFixture(t)
			prepare(t, fixture)
			fixture.write(t, SettingsRequest{ChangeID: firstChange, Settings: map[string]string{"API_HTTPS_PORT": "8443"}})
			fixture.keeper.TakeSettingsRequest(context.Background())
			if !fixture.requestWaits() || fixture.config(t) != changeFixtureConfig || fixture.docker.Ran("start") {
				t.Errorf("it did not wait: %v\n%s", fixture.docker.Calls, fixture.config(t))
			}
		})
	}
}

func TestAnOldRequestIsNotCarriedOut(t *testing.T) {
	fixture := newChangeFixture(t)
	fixture.write(t, SettingsRequest{ChangeID: firstChange, Settings: map[string]string{"API_HTTPS_PORT": "8443"}, TakeBefore: fixture.now.Add(-time.Second)})
	fixture.keeper.TakeSettingsRequest(context.Background())
	if fixture.requestWaits() || fixture.config(t) != changeFixtureConfig || fixture.docker.Ran("start") {
		t.Errorf("it was carried out: %v\n%s", fixture.docker.Calls, fixture.config(t))
	}
}

// TestTheKeeperBelievesNothingAboutTheSharedFile: who writes the folder is not
// root, and the keeper is.
func TestTheKeeperBelievesNothingAboutTheSharedFile(t *testing.T) {
	valid := `{"change_id": "` + firstChange + `", "settings": {"API_HTTPS_PORT": "8443"}, "take_before": "2126-01-01T00:00:00Z"}`
	for name, place := range map[string]func(path string) error{
		"a link to another file": func(path string) error {
			if err := os.WriteFile(path+".elsewhere", []byte(valid), 0o600); err != nil {
				return err
			}
			return os.Symlink(path+".elsewhere", path)
		},
		"a pipe nobody writes": func(path string) error { return syscall.Mkfifo(path, 0o600) },
		"a large file":         func(path string) error { return os.WriteFile(path, make([]byte, sharedFileMaximumBytes+1), 0o600) },
		"no request":           func(path string) error { return os.WriteFile(path, []byte("___probe___"), 0o600) },
		"a number that is a path": func(path string) error {
			return os.WriteFile(path, []byte(strings.Replace(valid, firstChange, "../../etc/shadow", 1)), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newChangeFixture(t)
			if err := fixture.machine.PrepareSettingsRequestDirectories(fixture.operator.Layout); err != nil {
				t.Fatal(err)
			}
			if err := place(fixture.machine.Path(fixture.operator.Layout.SettingsRequestFile())); err != nil {
				t.Fatal(err)
			}
			fixture.keeper.TakeSettingsRequest(context.Background())
			fixture.keeper.TakeSettingsRequest(context.Background())
			if fixture.config(t) != changeFixtureConfig || fixture.docker.Ran("start") {
				t.Errorf("it was carried out: %v\n%s", fixture.docker.Calls, fixture.config(t))
			}
			if len(fixture.reports) != 1 || fixture.reports[0].Code != "settings-request-unreadable" {
				t.Errorf("want one report, got %+v", fixture.reports)
			}
		})
	}
}

func TestTheKeeperTellsTheControlPlaneWhatTheConfigFileSays(t *testing.T) {
	fixture := newChangeFixture(t)
	fixture.machine.withConfigFile(t, fixture.operator.Layout, "ADMIN_HTTPS_PORT=9443\nCONTROL_PLANE_PUBLIC_ADDRESS=ai.example.com\nAPI_HTTP_PORT=8080\n")

	fixture.keeper.AnswerSettings()

	answer := fixture.answer(t)
	if answer.Change != nil || answer.Settings["ADMIN_HTTPS_PORT"] != "9443" || answer.Settings["API_HTTP_PORT"] != "8080" ||
		len(answer.LinesWithoutEffect) != 1 || !strings.Contains(strings.Join(answer.EditsNotApplied, " "), "LOGIN_METHODS") {
		t.Errorf("the answer %+v", answer)
	}
	layout := fixture.operator.Layout
	if mode := fixture.machine.mode(t, layout.SettingsAnswerFile()); mode.Perm() != 0o644 {
		t.Errorf("the control plane cannot read the answer: %v", mode)
	}
	if err := fixture.machine.PrepareSettingsRequestDirectories(layout); err != nil {
		t.Fatal(err)
	}
	if mode := fixture.machine.mode(t, layout.SettingsRequestDirectory()); mode.Perm() != 0o700 || fixture.machine.owners[layout.SettingsRequestDirectory()] != ControlPlaneUID {
		t.Errorf("the folder for requests: %v, owner %d", mode, fixture.machine.owners[layout.SettingsRequestDirectory()])
	}
	if _, given := fixture.machine.owners[layout.SettingsAnswerDirectory()]; given {
		t.Error("the control plane must not own the folder for answers")
	}
	// ControlPlaneUID can be a person's account on the machine, who must not hand
	// in a change.
	if mode := fixture.machine.mode(t, filepath.Dir(layout.SettingsRequestDirectory())); mode.Perm() != 0o700 || filepath.Dir(layout.SettingsRequestDirectory()) == layout.StateDirectory() {
		t.Errorf("others than root open the folder around the requests: %v", mode)
	}
}

// TestTheAnswerHoldsNoValueASettingCannotHave: everyone who may read the settings
// reads the answer, and a mistaken line can hold a password.
func TestTheAnswerHoldsNoValueASettingCannotHave(t *testing.T) {
	for _, line := range []string{
		"API_ADDRESS=https://user:___probe___pw@ai.example.com", "NODE_CONNECT_ADDRESS=user:a/___probe___pw@10.0.0.5",
		"HTTPS_PROXY=ftp://user:a/___probe___pw@10.0.0.9:3128", "HTTPS_PROXY=HTTP//user:a@___probe___pw@10.0.0.9:3128",
		"SOFTWARE_RELEASE_URL=mirror://user:a ___probe___pw@10.0.0.9", "HTTPS_PROXY: http://user:___probe___pw=x@10.0.0.9:3128",
		"HTTPS_PROXY http://user:___probe___pw@10.0.0.9:3128", "HTTPS_PROXY=ftp://user:" + strings.Repeat("x", 300) + "___probe___pw@10.0.0.9:3128",
	} {
		fixture := newChangeFixture(t)
		fixture.machine.withConfigFile(t, fixture.operator.Layout, line+"\n")
		fixture.keeper.AnswerSettings()
		report, err := fixture.machine.ReadSettingsReport(fixture.operator.Layout, true)
		if err != nil {
			t.Fatal(err)
		}
		shown, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(shown), "line 1") {
			t.Errorf("%s: the report does not name the line\n%s", line, shown)
		}
		if answer := fixture.machine.read(t, fixture.operator.Layout.SettingsAnswerFile()); strings.Contains(answer+string(shown), "___probe___") {
			t.Errorf("%s: the answer\n%s\nthe report\n%s", line, answer, shown)
		}
	}
}

func TestTheWebUIsPortBeforeStaysOpenUntilSomebodySignedInOnTheNewOne(t *testing.T) {
	fixture := newChangeFixture(t)
	change := fixture.request(t, firstChange, map[string]string{"ADMIN_HTTPS_PORT": "9444"})
	if generated := fixture.generated(t); change.State != ChangeApplied || !strings.Contains(generated, "\nADMIN_HTTPS_PORT=9444\nCONTAINER_ENGINE") || !strings.Contains(generated, "\nPREVIOUS_ADMIN_HTTPS_PORT=9443\n") {
		t.Fatalf("%+v\n%s", change, generated)
	}
	if !strings.Contains(change.Message, "Port 9443 stays open until somebody has signed in to the web UI on port 9444") {
		t.Errorf("the message: %s", change.Message)
	}
	if previous := fixture.answer(t).PreviousAdminHTTPSPort; previous == nil || *previous != 9443 {
		t.Errorf("the answer names the previous port %v", previous)
	}

	// Another change before anybody signed in keeps the port that is known to work.
	change = fixture.request(t, secondChange, map[string]string{"ADMIN_HTTPS_PORT": "9445"})
	if generated := fixture.generated(t); change.State != ChangeApplied || !strings.Contains(generated, "\nPREVIOUS_ADMIN_HTTPS_PORT=9443\n") || !strings.Contains(generated, "\nADMIN_HTTPS_PORT=9445\n") {
		t.Errorf("%+v\n%s", change, generated)
	}
	if change = fixture.request(t, firstChange, map[string]string{"API_HTTPS_PORT": "9443"}); change.State != ChangeRefused || !strings.Contains(change.Message, "stays open for the web UI until somebody has signed in on port 9445") {
		t.Errorf("%+v", change)
	}

	reached := func(port int) string {
		t.Helper()
		if port != 0 {
			if err := fixture.machine.WriteFile(fixture.operator.Layout.WebUIReachedFile(), fmt.Appendf(nil, `{"admin_https_port": %d}`, port), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		fixture.docker.Reset()
		fixture.keeper.followAdminPortChange()
		return fixture.generated(t)
	}
	if generated := reached(0); !strings.Contains(generated, "PREVIOUS_ADMIN_HTTPS_PORT=9443") {
		t.Errorf("closed before anybody signed in:\n%s", generated)
	}
	if generated := reached(9444); !strings.Contains(generated, "PREVIOUS_ADMIN_HTTPS_PORT=9443") {
		t.Errorf("closed after a sign-in on a port that is not the web UI's any more:\n%s", generated)
	}
	fixture.docker.Fail = func(operation string) error {
		if operation == "start-service "+PreviousAdminPortService {
			return errors.New("___probe___ the engine did not answer")
		}
		return nil
	}
	if generated := reached(9445); !strings.Contains(generated, "PREVIOUS_ADMIN_HTTPS_PORT=9443") || len(fixture.reports) != 1 {
		t.Errorf("a port that could not be closed must stay recorded and be reported: %+v\n%s", fixture.reports, generated)
	}
	fixture.docker.Fail = nil
	if generated := reached(9445); strings.Contains(generated, "PREVIOUS_ADMIN") || !fixture.docker.Ran("start-service "+PreviousAdminPortService) {
		t.Errorf("not closed: %v\n%s", fixture.docker.Calls, generated)
	}
	if fixture.machine.Exists(fixture.operator.Layout.WebUIReachedFile()) {
		t.Error("the note of the sign-in is still there")
	}
}

func TestGoingBackAndAChangeOnTheMachineCloseTheWebUIsPortBefore(t *testing.T) {
	fixture := newChangeFixture(t)
	fixture.request(t, firstChange, map[string]string{"ADMIN_HTTPS_PORT": "9444"})
	change := fixture.request(t, secondChange, map[string]string{"ADMIN_HTTPS_PORT": "9443"})
	if generated := fixture.generated(t); change.State != ChangeApplied || strings.Contains(generated, "PREVIOUS_ADMIN") || !strings.Contains(generated, "\nADMIN_HTTPS_PORT=9443\n") {
		t.Errorf("%+v\n%s", change, generated)
	}

	fixture.request(t, firstChange, map[string]string{"ADMIN_HTTPS_PORT": "9444"})
	if err := fixture.operator.Start(context.Background()); err != nil || !strings.Contains(fixture.generated(t), "PREVIOUS_ADMIN_HTTPS_PORT=9443") {
		t.Errorf("a start must leave the port open: %v", err)
	}
	if _, err := fixture.operator.Apply(context.Background()); err != nil || strings.Contains(fixture.generated(t), "PREVIOUS_ADMIN") {
		t.Errorf("onprem-ai-ctl config apply must close it: %v\n%s", err, fixture.generated(t))
	}
	fixture.applied(t, "ADMIN_HTTPS_PORT=9445\n")
	if strings.Contains(fixture.generated(t), "PREVIOUS_ADMIN") {
		t.Errorf("a change on the machine must leave no port open:\n%s", fixture.generated(t))
	}
}

// An automatic upgrade of the operating system may restart the keeper at any
// moment. systemd ends what the keeper runs with it, so the start fails for a
// reason that says nothing about the settings.
func TestAKeeperStoppedDuringAChangeLeavesItToTheNextOne(t *testing.T) {
	fixture := newChangeFixture(t)
	before := fixture.generated(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	fixture.docker.Fail = func(operation string) error {
		if operation == "start" {
			stop()
			return errors.New("___probe___ signal: terminated")
		}
		return nil
	}
	fixture.write(t, SettingsRequest{ChangeID: firstChange, Settings: map[string]string{"API_HTTPS_PORT": "8443"}})

	fixture.keeper.TakeSettingsRequest(ctx)

	if change := fixture.change(t); change.State != ChangeApplying || change.EndedAt != nil || len(fixture.reports) != 0 {
		t.Errorf("the change was judged: %+v, reports %+v", change, fixture.reports)
	}
	if !fixture.requestWaits() || !strings.Contains(fixture.config(t), "API_HTTPS_PORT=8443\n") {
		t.Errorf("the next keeper has nothing to go on with: the request waits %v, config file:\n%s", fixture.requestWaits(), fixture.config(t))
	}
	if after := fixture.generated(t); after != before {
		t.Errorf("the next start could not go back to the settings that work:\n%s", after)
	}

	fixture.docker.Fail = nil
	fixture.keeper = fixture.newKeeper()
	fixture.keeper.TakeSettingsRequest(context.Background())

	if change := fixture.change(t); change.State != ChangeApplied || change.EndedAt == nil || fixture.requestWaits() {
		t.Errorf("the next keeper left it: %+v, the request waits %v", change, fixture.requestWaits())
	}
	if !strings.Contains(fixture.generated(t), "API_HTTPS_PORT=8443") {
		t.Errorf("the settings are not in effect:\n%s", fixture.generated(t))
	}
}
