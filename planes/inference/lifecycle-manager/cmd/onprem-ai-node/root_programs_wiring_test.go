package main

import (
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/updater"
)

// The running node asks the root updater through the layout's own paths, and the
// service it names to the operator is the root updater's unit as journalctl takes
// it; a layout with no program that runs as root asks nothing.
func TestTheUpdateAsksTheRootUpdaterThroughTheLayoutsPaths(t *testing.T) {
	linux, err := installer.LayoutFor("linux")
	if err != nil {
		t.Fatal(err)
	}
	got := rootProgramsUpdateFor(linux)
	want := updater.RootProgramsUpdate{
		ProgramDirectory: "/opt/onprem-ai/libexec",
		PathUnitFile:     "/etc/systemd/system/onprem-ai-root-programs.path",
		RequestFile:      "/var/lib/onprem-ai/inference-node/root-programs/request.json",
		ResultFile:       "/run/onprem-ai/root-programs-result.json",
		ServiceName:      "onprem-ai-root-programs",
	}
	if got.ProgramDirectory != want.ProgramDirectory || got.PathUnitFile != want.PathUnitFile ||
		got.RequestFile != want.RequestFile || got.ResultFile != want.ResultFile || got.ServiceName != want.ServiceName {
		t.Fatalf("rootProgramsUpdateFor(linux) = %+v, want %+v", got, want)
	}
	darwin, err := installer.LayoutFor("darwin")
	if err != nil {
		t.Fatal(err)
	}
	if got := rootProgramsUpdateFor(darwin); got.ProgramDirectory != "" || got.RequestFile != "" {
		t.Fatalf("a layout with no program that runs as root must ask nothing, got %+v", got)
	}
}
