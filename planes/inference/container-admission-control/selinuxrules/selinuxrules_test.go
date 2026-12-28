package selinuxrules

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// machine answers semanage and restorecon from a list of recorded rules.
type machine struct {
	rules []string
	calls []string
	fail  map[string]error
}

func (m *machine) rulesOn() Rules {
	return Rules{Enabled: func() bool { return true }, Run: m.run}
}

func (m *machine) run(_ context.Context, program string, arguments ...string) (string, error) {
	line := program + " " + strings.Join(arguments, " ")
	m.calls = append(m.calls, line)
	for part, err := range m.fail {
		if strings.Contains(line, part) {
			return "ValueError: Could not commit semanage transaction: Read-only file system", err
		}
	}
	if line == "semanage fcontext -l -C -n" {
		return strings.Join(m.rules, "\n"), nil
	}
	return "", nil
}

func TestLabelRecordsAMissingRuleAndAppliesItWithTheSharedLevel(t *testing.T) {
	m := &machine{}
	if err := m.rulesOn().Label(context.Background(), "/missing/folder", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	adds := slices.DeleteFunc(slices.Clone(m.calls), func(call string) bool { return !strings.Contains(call, " -a ") })
	if len(adds) != 2 || !strings.Contains(adds[0], `-t container_file_t /missing/folder(/.*)?`) {
		t.Fatalf("want a rule added for each folder, got %v", m.calls)
	}
	restores := slices.DeleteFunc(slices.Clone(m.calls), func(call string) bool { return !strings.HasPrefix(call, "restorecon") })
	if len(restores) != 1 || !strings.HasPrefix(restores[0], "restorecon -R -F ") {
		t.Fatalf("want one forced restorecon, for the folder that exists, got %v", restores)
	}
}

func TestARecordedRuleIsKeptAndAnotherLabelIsChanged(t *testing.T) {
	m := &machine{rules: []string{
		`/kept(/.*)?    all files    system_u:object_r:container_file_t:s0`,
		`/other(/.*)?   all files    system_u:object_r:var_lib_t:s0`,
	}}
	if err := m.rulesOn().Label(context.Background(), "/kept", "/other"); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(m.calls, func(call string) bool {
		return strings.Contains(call, "/kept(/.*)?") && strings.Contains(call, "fcontext -") && !strings.Contains(call, "-l")
	}) {
		t.Errorf("the recorded rule was written again: %v", m.calls)
	}
	if !slices.Contains(m.calls, `semanage fcontext -m -t container_file_t /other(/.*)?`) {
		t.Errorf("the rule with another label was not changed: %v", m.calls)
	}
}

func TestAMachineWithoutSELinuxIsLeftAlone(t *testing.T) {
	m := &machine{}
	rules := m.rulesOn()
	rules.Enabled = func() bool { return false }
	if err := rules.Label(context.Background(), "/a"); err != nil || len(m.calls) != 0 {
		t.Fatalf("ran %v (%v)", m.calls, err)
	}
}

func TestWithoutSemanageLabelRefusesAndRemoveHasNothingToDo(t *testing.T) {
	m := &machine{fail: map[string]error{"semanage": exec.ErrNotFound}}
	if err := m.rulesOn().Label(context.Background(), "/a"); !errors.Is(err, ErrNoSemanage) {
		t.Fatalf("want ErrNoSemanage, got %v", err)
	}
	if err := m.rulesOn().Remove(context.Background(), "/a"); err != nil {
		t.Fatalf("want nothing to remove, got %v", err)
	}
}

func TestRemoveDeletesOnlyRecordedRulesUnderEitherSpec(t *testing.T) {
	m := &machine{rules: []string{`/data/onprem.ai(/.*)?   all files   system_u:object_r:container_file_t:s0`}}
	if err := m.rulesOn().Remove(context.Background(), "/data/onprem.ai", "/never"); err != nil {
		t.Fatal(err)
	}
	deletes := slices.DeleteFunc(slices.Clone(m.calls), func(call string) bool { return !strings.Contains(call, " -d ") })
	if !slices.Equal(deletes, []string{`semanage fcontext -d /data/onprem.ai(/.*)?`}) {
		t.Fatalf("deleted %v", deletes)
	}
}

func TestASpecNamesOneFolderAndNoWiderTree(t *testing.T) {
	if got := Spec("/data/.*/"); got != `/data/\.\*(/.*)?` {
		t.Fatalf("got %s", got)
	}
}

// TestAFailedRemovalNamesTheRuleTheMachineRecorded: a rule an earlier release
// recorded without escaping the path is deleted by its own spec.
func TestAFailedRemovalNamesTheRuleTheMachineRecorded(t *testing.T) {
	m := &machine{
		rules: []string{`/data/onprem.ai(/.*)?   all files   system_u:object_r:container_file_t:s0`},
		fail:  map[string]error{" -d ": errors.New("exit status 1")},
	}
	_, err := m.rulesOn().RemoveRule(context.Background(), "/data/onprem.ai")
	var refused *RemoveError
	if !errors.As(err, &refused) || refused.Spec != `/data/onprem.ai(/.*)?` || !strings.Contains(refused.Reason, "exit status 1") ||
		!strings.Contains(refused.Reason, "Read-only file system") {
		t.Fatalf("want the recorded spec, semanage's words and the exit status, got %v", err)
	}
}
