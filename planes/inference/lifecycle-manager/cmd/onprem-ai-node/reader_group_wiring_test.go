package main

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// TestTheContainersGetTheReaderGroupByItsID: the id is passed as a number, so
// the container runtime never resolves the name inside the image, whose group
// database knows nothing of the machine's groups.
func TestTheContainersGetTheReaderGroupByItsID(t *testing.T) {
	t.Cleanup(func() { lookupReaderGroup = defaultLookupReaderGroup })
	lookupReaderGroup = func() (int, bool, error) { return 989, true, nil }
	id, err := containerReaderGroupID(slog.New(slog.DiscardHandler))
	if err != nil || id != "989" {
		t.Fatalf("got %q, %v; want 989", id, err)
	}
}

// TestAMachineWithoutTheReaderGroupGivesNoneAndSaysSo: a development node has
// no group; the containers get none, and the log says why once.
func TestAMachineWithoutTheReaderGroupGivesNoneAndSaysSo(t *testing.T) {
	t.Cleanup(func() { lookupReaderGroup = defaultLookupReaderGroup })
	lookupReaderGroup = func() (int, bool, error) { return 0, false, nil }
	var logged bytes.Buffer
	id, err := containerReaderGroupID(slog.New(slog.NewTextHandler(&logged, nil)))
	if err != nil || id != "" {
		t.Fatalf("got %q, %v; want none", id, err)
	}
	if strings.Count(logged.String(), "level=INFO") != 1 || !strings.Contains(logged.String(), "this machine has no group onprem-ai-readers") {
		t.Fatalf("the log does not say it once:\n%s", logged.String())
	}
}

// TestAGroupDatabaseThatCannotBeReadStopsTheStart: the reason travels.
func TestAGroupDatabaseThatCannotBeReadStopsTheStart(t *testing.T) {
	t.Cleanup(func() { lookupReaderGroup = defaultLookupReaderGroup })
	lookupReaderGroup = func() (int, bool, error) { return 0, false, errors.New("___probe___ /etc/group unreadable") }
	if _, err := containerReaderGroupID(slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), "___probe___ /etc/group unreadable") {
		t.Fatalf("got %v", err)
	}
}

var defaultLookupReaderGroup = lookupReaderGroup
