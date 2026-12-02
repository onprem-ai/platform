// The operator-facing `onprem-ai-node cached-file-set-dir` command: get or change where this
// inference node keeps its model weights, on the machine itself. The change
// runs the same implementation as the control plane's
// ChangeCachedFileSetDirectoryRequest (modelweights' change directory), so
// the conditions and the messages are one. It runs only while the inference
// node service is stopped: the running service owns the directory, and a
// change beside it would switch the path under its feet. With the service
// running, the control plane's Config tab is the path.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/diagnostics"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeexclusivity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/telemetry"
)

const cachedFileSetDirUsage = "Usage: onprem-ai-node cached-file-set-dir get\n" +
	"       onprem-ai-node cached-file-set-dir set PATH\n" +
	"  'get' prints the directory where this inference node keeps its model weights.\n" +
	"  'set' makes PATH that directory. It never moves or deletes model weights: it refuses while the current\n" +
	"  directory holds any or a download is queued or running, and then removes only the empty previous directory.\n" +
	"  It runs only while the inference node service is stopped (sudo onprem-ai-node stop); with the node running,\n" +
	"  change it in the control plane: Servers, the node, Config."

// cachedFileSetDirSeams lets the tests run the command without a real machine
// scan and without the machine's own directory-preparation; production uses the
// defaults.
type cachedFileSetDirSeams struct {
	runningNode func(settings config.Settings) (bool, string, error)
	// rootPreparer is the preparer the change asks to create the new directory
	// as root; nil leaves it to the service account, as on a machine without
	// directory-preparation.
	rootPreparer func() modelweights.RootPreparer
}

var defaultCachedFileSetDirSeams = cachedFileSetDirSeams{
	runningNode: func(settings config.Settings) (bool, string, error) {
		return nodeexclusivity.RunningNode(nodeexclusivity.Options{
			DiagnosticsSocket: diagnostics.SocketPath(settings.InferenceNodeDataDirectory),
			Endpoints: []nodeexclusivity.LoopbackEndpoint{
				{Host: telemetry.MetricsRelayListenHost, Port: telemetry.MetricsRelayListenPort},
			},
		})
	},
	rootPreparer: rootPreparer,
}

func runCachedFileSetDirCommand(settings config.Settings, args []string) int {
	return runCachedFileSetDirCommandWith(settings, args, defaultCachedFileSetDirSeams)
}

func runCachedFileSetDirCommandWith(settings config.Settings, args []string, seams cachedFileSetDirSeams) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, cachedFileSetDirUsage)
		return 2
	}
	switch args[0] {
	case "help", "--help", "-h":
		fmt.Println(cachedFileSetDirUsage)
		return 0
	case "get":
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, cachedFileSetDirUsage)
			return 2
		}
		return runCLICommand("onprem-ai-node cached-file-set-dir get", func() (int, error) {
			return cachedFileSetDirGet(settings)
		})
	case "set":
		if len(args) != 2 {
			fmt.Fprintln(os.Stderr, cachedFileSetDirUsage)
			return 2
		}
		return runCLICommand("onprem-ai-node cached-file-set-dir set", func() (int, error) {
			return cachedFileSetDirSet(settings, args[1], seams)
		})
	default:
		fmt.Fprintln(os.Stderr, cachedFileSetDirUsage)
		return 2
	}
}

func cachedFileSetDirGet(settings config.Settings) (int, error) {
	ctx := context.Background()
	store, err := openInitializedStore(ctx, settings)
	if err != nil {
		return 1, err
	}
	defer func() { _ = store.Close() }()
	directory, err := resolveCachedFileSetDirectory(ctx, store, settings)
	if err != nil {
		return 1, err
	}
	fmt.Println(directory)
	return 0, nil
}

func cachedFileSetDirSet(settings config.Settings, requested string, seams cachedFileSetDirSeams) (int, error) {
	running, holder, err := seams.runningNode(settings)
	if err != nil {
		return 1, err
	}
	if running {
		fmt.Fprintf(os.Stderr,
			"Error: the inference node service is running on this machine (%s), so the model weights "+
				"directory was not changed. Change it from the control plane under Servers, the node, "+
				"Config -- or stop the inference node first (sudo onprem-ai-node stop), run this command again, "+
				"and start it afterwards (sudo onprem-ai-node start).\n", holder)
		return 1, nil
	}
	ctx := context.Background()
	store, err := openInitializedStore(ctx, settings)
	if err != nil {
		return 1, err
	}
	defer func() { _ = store.Close() }()
	current, err := resolveCachedFileSetDirectory(ctx, store, settings)
	if err != nil {
		return 1, err
	}
	result, changeErr := modelweights.ChangeDirectoryOffline(ctx, current, store, store,
		audit.NewRecorder(store), openDownloadRecords, seams.rootPreparer(), serviceAccountName(), requested)
	var refusal *modelweights.ChangeDirectoryError
	if errors.As(changeErr, &refusal) {
		if !refusal.Expected() {
			// No operator action fixes it: the wrapper writes the error
			// report and names its id.
			return 1, refusal
		}
		fmt.Fprintln(os.Stderr, "Error: "+refusal.Message)
		return 1, nil
	}
	if changeErr != nil {
		return 1, changeErr
	}
	fmt.Printf("The cached file set directory is now %s (it was %s).\n",
		result.CachedFileSetDirectory, result.PreviousDirectory)
	if result.PreviousDirectoryRemovalError != "" {
		fmt.Fprintln(os.Stderr, "Warning: "+result.PreviousDirectoryRemovalError)
	}
	return 0, nil
}

// openInitializedStore opens this node's database with its schema in
// place, so the setting's table exists on a node that never ran this
// release.
func openInitializedStore(ctx context.Context, settings config.Settings) (*state.Store, error) {
	store, err := state.Open(settings.InferenceNodeDatabasePath)
	if err != nil {
		return nil, err
	}
	if _, err := store.Initialize(ctx, settings.ConfiguredInferenceNodeID, settings.BootstrapControlPlaneAddresses); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}

// openDownloadRecords opens the download records database of the current
// cached file set directory for the offline change's check.
func openDownloadRecords(databasePath string) (modelweights.DownloadQueue, func(), error) {
	store, err := downloadqueue.Open(databasePath)
	if err != nil {
		return nil, nil, err
	}
	// No manager: only the records are read (List), no worker ever starts.
	return modelweights.NewQueue(filepath.Dir(databasePath), store, nil, nil), func() { _ = store.Close() }, nil
}

// resolveCachedFileSetDirectory is the cached file set directory in effect: the
// operator's persisted choice, or <data directory>/cached-file-sets.
func resolveCachedFileSetDirectory(ctx context.Context, store *state.Store, settings config.Settings) (string, error) {
	directory, err := store.CachedFileSetDirectory(ctx)
	if err != nil {
		return "", err
	}
	if directory == "" {
		return modelweights.DefaultDirectory(settings.InferenceNodeDataDirectory), nil
	}
	return directory, nil
}

// changeCachedFileSetDirectoryResult maps one change's outcome onto the
// contract's answer.
func changeCachedFileSetDirectoryResult(
	inEffect string,
	result modelweights.ChangeDirectoryResult,
	changeErr error,
) *platformv1.ChangeCachedFileSetDirectoryResult {
	if changeErr == nil {
		return &platformv1.ChangeCachedFileSetDirectoryResult{
			CachedFileSetDirectory:        result.CachedFileSetDirectory,
			PreviousDirectoryRemovalError: result.PreviousDirectoryRemovalError,
		}
	}
	detail := &platformv1.ErrorDetail{
		Code:    modelweights.ChangeDirectoryNotPersisted,
		Message: changeErr.Error(),
	}
	var refusal *modelweights.ChangeDirectoryError
	if errors.As(changeErr, &refusal) {
		detail = &platformv1.ErrorDetail{
			Code:      refusal.Code,
			Message:   refusal.Message,
			Retryable: refusal.Expected(),
			Context:   refusal.Context,
		}
	}
	return &platformv1.ChangeCachedFileSetDirectoryResult{
		CachedFileSetDirectory: inEffect,
		Error:                  detail,
	}
}
