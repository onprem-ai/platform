package main

import (
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
)

func TestRuntimeEnforcesSELinuxReadsTheSecurityOptions(t *testing.T) {
	cases := []struct {
		name    string
		options []string
		want    bool
	}{
		{"nothing reported", nil, false},
		{"seccomp only, Docker CE's default", []string{"name=seccomp,profile=builtin"}, false},
		{"selinux among the options", []string{"name=seccomp,profile=builtin", "name=selinux"}, true},
	}
	for _, test := range cases {
		if got := runtimeEnforcesSELinux(containers.DaemonFacts{SecurityOptions: test.options}); got != test.want {
			t.Errorf("%s: runtimeEnforcesSELinux() = %v, want %v", test.name, got, test.want)
		}
	}
}

func TestSELinuxLabelTypeIsTheFieldTheReadDecisionTurnsOn(t *testing.T) {
	for label, want := range map[string]string{
		"system_u:object_r:container_file_t:s0": "container_file_t",
		"system_u:object_r:var_lib_t:s0":        "var_lib_t",
		"container_file_t":                      "container_file_t",
		"unconfined_u:object_r":                 "unconfined_u:object_r",
	} {
		if got := selinuxLabelType(label); got != want {
			t.Errorf("selinuxLabelType(%q) = %q, want %q", label, got, want)
		}
	}
}

func TestDoctorCachedFileSetDirectoryLabelLinesNamesTheCommandsForAMissingLabel(t *testing.T) {
	lines := doctorCachedFileSetDirectoryLabelLines(doctorCachedFileSetDirectoryLabelRow{
		Directory: "/data/models", State: doctorLabelMissing, Label: "system_u:object_r:var_t:s0",
	})
	if len(lines) != 1 {
		t.Fatalf("one cause, one line: %v", lines)
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{
		"/data/models",
		"system_u:object_r:var_t:s0",
		"container_file_t",
		`sudo semanage fcontext -a -t container_file_t '/data/models(/.*)?'`,
		"sudo restorecon -R /data/models",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("the line lacks %q: %s", want, joined)
		}
	}
}

// Only the missing label is a cause: everything else the check can answer is
// a fact, not a fault, and the degraded output says nothing about it.
func TestDoctorCachedFileSetDirectoryLabelLinesOnlyForTheMissingLabel(t *testing.T) {
	for _, state := range []string{
		doctorLabelNotApplicable, doctorLabelNotEnforced, doctorLabelUndetermined, doctorLabelLabelled,
	} {
		if lines := doctorCachedFileSetDirectoryLabelLines(doctorCachedFileSetDirectoryLabelRow{Directory: "/data/models", State: state}); lines != nil {
			t.Fatalf("state %q produced a cause: %v", state, lines)
		}
	}
}

func TestDoctorOutcomeLinesCarryTheMissingWeightsLabelOnlyWhenMissing(t *testing.T) {
	report := doctorTestReport(doctorStatusDegraded, doctorTestProbe(containers.NodeStatusAvailable), nil, containers.ExecutionClassContainer)
	report.Providers[0].Usable = true
	report.CachedFileSetDirectoryLabel = doctorCachedFileSetDirectoryLabelRow{
		Directory: "/data/models", State: doctorLabelMissing, Label: "system_u:object_r:var_t:s0",
	}
	lines := strings.Join(doctorOutcomeLines(report, ""), "\n")
	if !strings.Contains(lines, "sudo restorecon -R /data/models") {
		t.Fatalf("the degraded output must name the fix: %s", lines)
	}
	report.CachedFileSetDirectoryLabel.State = doctorLabelLabelled
	lines = strings.Join(doctorOutcomeLines(report, ""), "\n")
	if strings.Contains(lines, "restorecon") {
		t.Fatalf("a labelled directory is not a cause: %s", lines)
	}
}
