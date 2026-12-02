package installer

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// notTheUnit matches a systemctl or journalctl command naming onprem-ai-node
// as a unit. The node's unit is onprem-ai-inference-node.service; onprem-ai-node
// is the command, and no unit has that name, so telling an operator to restart
// it fails on their machine.
var notTheUnit = regexp.MustCompile(`(systemctl|journalctl)\s+[^\n"'` + "`" + `,]*\bonprem-ai-node(\.service)?\b|-u\s+onprem-ai-node\b`)

// TestNoMessageNamesAUnitThatDoesNotExist reads every Go source of the
// inference plane (tests aside) and refuses a command naming the node's
// command as its unit.
func TestNoMessageNamesAUnitThatDoesNotExist(t *testing.T) {
	plane := filepath.Join("..", "..", "..")
	err := filepath.WalkDir(plane, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		content, err := os.ReadFile(path) //nolint:gosec // a source file of this repository found by the walk
		if err != nil {
			return err
		}
		if found := notTheUnit.Find(content); found != nil {
			t.Errorf("%s tells the operator to use a unit that does not exist: %q; the unit is onprem-ai-inference-node", path, found)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestTheRestartCommandNamesTheRealUnit(t *testing.T) {
	layout, err := LayoutFor("linux")
	if err != nil {
		t.Fatal(err)
	}
	if layout.RestartCommand != "systemctl restart onprem-ai-inference-node" || layout.ServiceLabel != "onprem-ai-inference-node.service" {
		t.Fatalf("restart command %q, label %q", layout.RestartCommand, layout.ServiceLabel)
	}
}
