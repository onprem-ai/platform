package main

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
)

// The keeper after an update through the update job: the program of 5.8.0
// under the unit of 5.7.1, which may write only the install directory.
func TestTheKeeperUnderTheUnitOfAReleaseBeforeWritesItsOwnUnitAndStartsAgain(t *testing.T) {
	layout := controlplane.Layout{Directory: "/opt/onprem-ai/control-plane", Data: "/var/lib/onprem-ai/control-plane"}
	var ran []string
	var said []string
	restart := refreshKeeperUnit(context.Background(), layout, "/opt/onprem-ai/control-plane/bin/onprem-ai-ctl",
		func(string) (bool, error) { return false, nil },
		func(_ context.Context, arguments ...string) (string, error) { ran = arguments; return "", nil },
		func(format string, _ ...any) { said = append(said, format) })
	if !restart {
		t.Fatal("the keeper must start again under the new unit")
	}
	if !slices.Contains(ran, "--wait") || !slices.Contains(ran, controlplane.KeeperUnitRefreshName) ||
		ran[len(ran)-2] != "/opt/onprem-ai/control-plane/bin/onprem-ai-ctl" || ran[len(ran)-1] != "keeper-unit" {
		t.Fatalf("systemd-run %v", ran)
	}
	if len(said) != 1 || !strings.Contains(said[0], "unit of a release before") {
		t.Fatalf("the keeper says %v", said)
	}
}

func TestTheKeeperThatMayWriteItsDataFolderLeavesItsUnit(t *testing.T) {
	for name, layout := range map[string]controlplane.Layout{
		"data folder writable":             {Directory: "/opt/onprem-ai/control-plane", Data: "/var/lib/onprem-ai/control-plane"},
		"data still in the install folder": {Directory: "/opt/onprem-ai/control-plane", Data: "/opt/onprem-ai/control-plane"},
	} {
		t.Run(name, func(t *testing.T) {
			restart := refreshKeeperUnit(context.Background(), layout, "/opt/onprem-ai/control-plane/bin/onprem-ai-ctl",
				func(string) (bool, error) { return name == "data folder writable", nil },
				func(context.Context, ...string) (string, error) { t.Fatal("systemd-run ran"); return "", nil },
				func(string, ...any) {})
			if restart {
				t.Fatal("the keeper must go on")
			}
		})
	}
}

// The unit of a release before may write the data folder and not the config
// file's folder, or that folder does not exist yet.
func TestTheKeeperThatMayNotWriteTheConfigFilesFolderWritesItsUnit(t *testing.T) {
	layout := controlplane.Layout{Directory: "/opt/onprem-ai/control-plane", Data: "/var/lib/onprem-ai/control-plane", ConfigDirectory: "/etc/onprem-ai/control-plane"}
	for name, answer := range map[string]error{"read-only": nil, "missing": fs.ErrNotExist} {
		t.Run(name, func(t *testing.T) {
			ran := false
			restart := refreshKeeperUnit(context.Background(), layout, "/opt/onprem-ai/control-plane/bin/onprem-ai-ctl",
				func(folder string) (bool, error) {
					if folder == "/etc/onprem-ai/control-plane" {
						return false, answer
					}
					return true, nil
				},
				func(context.Context, ...string) (string, error) { ran = true; return "", nil },
				func(string, ...any) {})
			if !restart || !ran {
				t.Fatal("the keeper must start again under the new unit")
			}
		})
	}
}

func TestAKeeperUnitThatCannotBeWrittenLetsTheKeeperGoOn(t *testing.T) {
	layout := controlplane.Layout{Directory: "/opt/onprem-ai/control-plane", Data: "/var/lib/onprem-ai/control-plane"}
	var said []string
	restart := refreshKeeperUnit(context.Background(), layout, "/opt/onprem-ai/control-plane/bin/onprem-ai-ctl",
		func(string) (bool, error) { return false, nil },
		func(context.Context, ...string) (string, error) {
			return "___probe___ no bus", errors.New("exit status 1")
		},
		func(format string, _ ...any) { said = append(said, format) })
	if restart {
		t.Fatal("a keeper whose unit could not be written must go on, not loop")
	}
	if len(said) != 2 || !strings.Contains(said[1], "sudo onprem-ai-ctl start") {
		t.Fatalf("the keeper says %v", said)
	}
}

func TestTheWriteCheckTellsAReadOnlyFolderFromOtherErrors(t *testing.T) {
	if ok, err := folderWritable(t.TempDir()); !ok || err != nil {
		t.Fatalf("a writable folder: %t %v", ok, err)
	}
	if ok, err := folderWritable("/___probe___/missing"); ok || err == nil {
		t.Fatalf("a missing folder is no read-only file system: %t %v", ok, err)
	}
}
