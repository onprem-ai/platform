package controlplane

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
)

// TestASocketCountsOnlyWhileSomethingListens: a stopped Docker leaves its
// socket file behind, and that file is no engine; a socket that accepts a
// connection is.
func TestASocketCountsOnlyWhileSomethingListens(t *testing.T) {
	directory, err := os.MkdirTemp("/tmp", "sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	path := filepath.Join(directory, "engine.sock")
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}
	if !SocketExists(path) {
		t.Fatal("a listening socket was not counted")
	}
	// Close without removing the file, as a stopped daemon leaves it.
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = listener.Close()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the socket file is gone: %v", err)
	}
	if SocketExists(path) {
		t.Fatal("a socket file nothing listens on was counted as an engine")
	}
	if SocketExists(filepath.Join(directory, "missing.sock")) {
		t.Fatal("a missing socket was counted")
	}
}
