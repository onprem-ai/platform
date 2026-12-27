package main

import (
	"testing"
)

// TestTheUpdateJobReadsTheReleaseURLUnderBothNames: the job of this release is
// started by the release that is updated, which may use the earlier name.
func TestTheUpdateJobReadsTheReleaseURLUnderBothNames(t *testing.T) {
	for name, scenario := range map[string]struct {
		variables map[string]string
		want      string
	}{
		"the name of today": {map[string]string{"SOFTWARE_RELEASE_URL": "https://mirror.example.com"}, "https://mirror.example.com"},
		"the earlier name":  {map[string]string{"DISTRIBUTION_BASE_URL": "https://mirror.example.com"}, "https://mirror.example.com"},
		"neither":           {nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			if got := updateJobReleaseURL(func(name string) string { return scenario.variables[name] }); got != scenario.want {
				t.Errorf("got %q, want %q", got, scenario.want)
			}
		})
	}
}
