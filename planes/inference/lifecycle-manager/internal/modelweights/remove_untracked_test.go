package modelweights

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func untrackedDirectory(t *testing.T, root, relative string) string {
	t.Helper()
	directory := filepath.Join(root, relative)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "model.safetensors"), []byte("___probe___"), 0o644); err != nil {
		t.Fatal(err)
	}
	return directory
}

// requireUntrackedCode answers the refusal's message once its code is the one wanted.
func requireUntrackedCode(t *testing.T, err error, code string) string {
	t.Helper()
	var refusal *RemoveUntrackedError
	if !errors.As(err, &refusal) || refusal.Code != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
	return refusal.Message
}

func requireStays(t *testing.T, directory string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(directory, "model.safetensors")); err != nil {
		t.Fatalf("the directory must stay untouched: %v", err)
	}
}

func TestAnUntrackedDirectoryIsDeletedAndLeavesNothingHidden(t *testing.T) {
	reconciler, _, root := newTestReconciler(t)
	reconciler.location.SetDirectoryUsers(func() []DirectoryUse { return nil })
	directory := untrackedDirectory(t, root, "onprem-ai/org--copied-by-hand")
	topLevel := untrackedDirectory(t, root, "kept-from-before")

	if err := reconciler.RemoveUntrackedDirectory(context.Background(), onpremAiProvider, "org--copied-by-hand"); err != nil {
		t.Fatalf("RemoveUntrackedDirectory() error = %v", err)
	}
	if err := reconciler.RemoveUntrackedDirectory(context.Background(), "", "kept-from-before"); err != nil {
		t.Fatalf("RemoveUntrackedDirectory(top level) error = %v", err)
	}

	for _, gone := range []string{directory, topLevel} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s must be gone: %v", gone, err)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(root, onpremAiProvider))
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".removing.") {
			t.Fatalf("the directory moved aside must be deleted too: %s", entry.Name())
		}
	}
}

func TestAnUntrackedDirectoryAlreadyGoneCountsAsRemoved(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)
	reconciler.location.SetDirectoryUsers(func() []DirectoryUse { return nil })
	if err := reconciler.RemoveUntrackedDirectory(context.Background(), onpremAiProvider, "org--gone"); err != nil {
		t.Fatalf("RemoveUntrackedDirectory() error = %v, want nil", err)
	}
}

func TestATrackedDirectoryIsRefused(t *testing.T) {
	reconciler, store, root := newTestReconciler(t)
	reconciler.location.SetDirectoryUsers(func() []DirectoryUse { return nil })
	directory := untrackedDirectory(t, root, "onprem-ai/org--tracked")
	if err := store.UpsertModelWeightDirectory(context.Background(), onpremAiProvider, "org--tracked", "CONTENT_KIND_MODEL_WEIGHTS", nil, 1, nil); err != nil {
		t.Fatal(err)
	}

	err := reconciler.RemoveUntrackedDirectory(context.Background(), onpremAiProvider, "org--tracked")

	requireUntrackedCode(t, err, RemoveUntrackedTracked)
	requireStays(t, directory)
}

func TestADirectoryAReplicaMayUseIsRefused(t *testing.T) {
	for name, uses := range map[string][]DirectoryUse{
		"this directory":            {{ModelWeightDirectory: "onprem-ai/org--mounted"}},
		"directories not known yet": {{ModelWeightDirectory: ""}},
	} {
		t.Run(name, func(t *testing.T) {
			reconciler, _, root := newTestReconciler(t)
			reconciler.location.SetDirectoryUsers(func() []DirectoryUse { return uses })
			directory := untrackedDirectory(t, root, "onprem-ai/org--mounted")

			err := reconciler.RemoveUntrackedDirectory(context.Background(), onpremAiProvider, "org--mounted")

			requireUntrackedCode(t, err, RemoveUntrackedInUse)
			requireStays(t, directory)
		})
	}
	t.Run("uses unknown", func(t *testing.T) {
		reconciler, _, root := newTestReconciler(t)
		directory := untrackedDirectory(t, root, "onprem-ai/org--mounted")
		requireUntrackedCode(t, reconciler.RemoveUntrackedDirectory(context.Background(), onpremAiProvider, "org--mounted"), RemoveUntrackedInUse)
		requireStays(t, directory)
	})
}

func TestADirectoryADownloadWritesIntoIsRefused(t *testing.T) {
	reconciler, _, root := newTestReconciler(t)
	reconciler.location.SetDirectoryUsers(func() []DirectoryUse { return nil })
	reconciler.SetQueue(&fakeQueue{jobs: []Job{
		{ID: "busy", Source: onpremAiJobSource("org--busy"), Destination: "onprem-ai/org--busy", State: jobStateDownloading},
	}})
	directory := untrackedDirectory(t, root, "onprem-ai/org--busy")

	err := reconciler.RemoveUntrackedDirectory(context.Background(), onpremAiProvider, "org--busy")

	message := requireUntrackedCode(t, err, RemoveUntrackedDownloadActive)
	if !strings.Contains(message, "busy") {
		t.Fatalf("the refusal must name the download: %s", message)
	}
	requireStays(t, directory)
}

func TestPathsThatAreNotOneUntrackedDirectoryAreRefused(t *testing.T) {
	reconciler, _, root := newTestReconciler(t)
	reconciler.location.SetDirectoryUsers(func() []DirectoryUse { return nil })
	untrackedDirectory(t, root, "lost+found")
	for name, path := range map[string][2]string{
		"unknown provider": {"elsewhere", "org--a"},
		"nested":           {onpremAiProvider, "org--a/b"},
		"parent":           {onpremAiProvider, ".."},
		"hidden":           {onpremAiProvider, ".blobs"},
		"empty":            {onpremAiProvider, ""},
		"provider itself":  {"", onpremAiProvider},
		"lost+found":       {"", "lost+found"},
	} {
		t.Run(name, func(t *testing.T) {
			requireUntrackedCode(t, reconciler.RemoveUntrackedDirectory(context.Background(), path[0], path[1]), RemoveUntrackedInvalid)
		})
	}
	requireStays(t, filepath.Join(root, "lost+found"))
}
