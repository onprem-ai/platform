package installer

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// TestEveryLayoutPathIsRemovedOrDeclaredShared pins that install and
// uninstall read one list: a path field added to the layout without
// uninstall handling (removed, shared, or kept on purpose) fails here, so the
// two can never drift apart.
func TestEveryLayoutPathIsRemovedOrDeclaredShared(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		install, layout, _ := newTestInstaller(t, goos, newFakeRunner())
		removed := install.UninstallPaths(layout.DataDirectory, false)
		covered := slices.Concat(removed, install.SharedParents(), install.KeptPaths())
		value := reflect.ValueOf(layout)
		for index := range value.NumField() {
			field := value.Type().Field(index)
			path, isString := value.Field(index).Interface().(string)
			if !isString || !strings.HasPrefix(path, "/") {
				continue // OS, the account names, the labels, the restart command
			}
			if !slices.Contains(covered, path) && !removedWithADirectory(removed, path) {
				t.Fatalf("%s: the layout path %s (%s) is neither removed by the uninstall nor declared shared", goos, field.Name, path)
			}
		}
	}
}

// removedWithADirectory says whether a path goes with a directory the uninstall
// removes recursively: a request file under the data directory, or an answer file
// under the runtime directory, cannot outlive the uninstall that sweeps the
// directory it is written in. Only the removals count, never the shared parents:
// one of those is pruned only when empty, so a file inside it survives unless the
// uninstall names the file, which is the drift this test exists to catch.
func removedWithADirectory(removed []string, path string) bool {
	for _, directory := range removed {
		if strings.HasPrefix(path, strings.TrimSuffix(directory, "/")+"/") {
			return true
		}
	}
	return false
}

func TestSharedParentsAreRemovedOnlyWhenEmpty(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	controlPlane := filepath.Join(root, "/opt/onprem-ai/control-plane")
	if err := os.MkdirAll(controlPlane, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, layout.InstallRoot), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, filepath.Dir(layout.EnvFile)), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := install.RemovePaths(install.UninstallPaths(layout.DataDirectory, false)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(controlPlane); err != nil {
		t.Fatalf("the control plane's directory under the shared parent was touched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.Dir(layout.EnvFile))); !os.IsNotExist(err) {
		t.Fatalf("the empty configuration directory survived: %v", err)
	}
}

func TestThePathLinkIsPlacedFollowsTheCurrentVersionAndRespectsAnotherOne(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	if err := install.PlacePathLink(); err != nil {
		t.Fatal(err)
	}
	target, err := os.Readlink(filepath.Join(root, PathLink))
	if err != nil || target != filepath.Join(layout.CurrentLink(), ProgramName) {
		t.Fatalf("link -> %q (%v), want it through the current symlink", target, err)
	}
	// A link somebody else placed is never overwritten.
	_ = os.Remove(filepath.Join(root, PathLink))
	_ = os.Symlink("/opt/elsewhere/onprem-ai", filepath.Join(root, PathLink))
	if err := install.PlacePathLink(); err != nil {
		t.Fatal(err)
	}
	if target, _ := os.Readlink(filepath.Join(root, PathLink)); target != "/opt/elsewhere/onprem-ai" {
		t.Fatalf("another installation's link was overwritten: -> %q", target)
	}
}

// sudo on Red Hat family systems leaves /usr/local/bin out of its PATH, so
// on Linux the link is placed in /usr/bin too, and an uninstall removes both;
// macOS gets the one link (its sudo keeps /usr/local/bin).
func TestOnLinuxTheCommandIsLinkedWhereSudoFindsIt(t *testing.T) {
	install, layout, root := newTestInstaller(t, "linux", newFakeRunner())
	if err := install.PlacePathLink(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{PathLink, SudoPathLink} {
		if target, err := os.Readlink(filepath.Join(root, name)); err != nil || target != filepath.Join(layout.CurrentLink(), ProgramName) {
			t.Fatalf("%s -> %q (%v)", name, target, err)
		}
	}
	removals, err := install.RemovePaths(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{PathLink, SudoPathLink} {
		if _, err := os.Lstat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("%s survived the uninstall: %v (%+v)", name, err, removals)
		}
	}

	mac, _, macRoot := newTestInstaller(t, "darwin", newFakeRunner())
	if err := mac.PlacePathLink(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(macRoot, SudoPathLink)); !os.IsNotExist(err) {
		t.Fatalf("macOS got a link in /usr/bin: %v", err)
	}
}

func TestRemovingTheServiceAccountChecksItIsGone(t *testing.T) {
	runner := newFakeRunner()
	runner.linuxUsers["onprem-ai"] = true
	runner.linuxGroups["onprem-ai"] = true
	runner.linuxGroups["onprem-ai-readers"] = true
	install, _, _ := newTestInstaller(t, "linux", runner)
	if err := install.RemoveServiceAccount(t.Context()); err != nil {
		t.Fatalf("RemoveServiceAccount() error = %v", err)
	}
	groupdels := runner.callsMatching("groupdel")
	if len(runner.callsMatching("userdel onprem-ai")) != 1 || len(groupdels) != 2 ||
		groupdels[0] != "groupdel onprem-ai" || groupdels[1] != "groupdel onprem-ai-readers" {
		t.Fatalf("calls: %v", runner.callsMatching(""))
	}
	// Absent already: nothing to do, no error.
	if err := install.RemoveServiceAccount(t.Context()); err != nil {
		t.Fatalf("a second removal must succeed: %v", err)
	}
}
