// The launcher's re-exec dispatch and the real-collector-child test, in the
// external test package because the child's own dependencies open the real
// durable state: internal/state imports internal/errorreports for the row
// models, so an in-package test cannot import state back without closing a
// cycle the toolchain refuses. This file re-executes the test binary with
// an environment switch routed to the child: the launcher spawns this very test binary, TestMain
// recognizes the invocation, and the child runs for real — its own memory
// bound, its own SQLite connections over the database path the parent stamped
// into its environment, and the row it leaves behind.
//
// The dispatch on ["error-reports", "collect", <id>] is exactly the
// wiring the cmd owner registers under the hidden subcommand in step 13; the
// scripted --child-* modes are stand-ins for a misbehaving child, used by the
// in-package launcher tests.
package errorreports_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

func TestMain(m *testing.M) {
	// The hidden subcommand's real shape: the launcher re-execs this test
	// binary as [binary, error-reports, collect, <id>], and this
	// dispatch is the wiring the cmd owner registers in step 13.
	if len(os.Args) > 3 && os.Args[1] == "error-reports" && os.Args[2] == "collect" {
		os.Exit(errorreports.RunCollectorChild(os.Args[3:], realCollectorChildDependencies()))
	}
	if len(os.Args) > 2 {
		switch os.Args[1] {
		case "--child-write-stderr":
			// --child-write-stderr <text> <exit-code>
			// The child exits with its script code regardless; output is best-effort.
			_, _ = fmt.Fprintf(os.Stderr, "%s\n", os.Args[2])
			os.Exit(childScriptCode(os.Args[3]))
		case "--child-write-stdout":
			// --child-write-stdout <text> <exit-code>
			// The child exits with its script code regardless; output is best-effort.
			_, _ = fmt.Fprintf(os.Stdout, "%s\n", os.Args[2])
			os.Exit(childScriptCode(os.Args[3]))
		case "--child-flood-stderr":
			// --child-flood-stderr <byte-count> <exit-code>
			count, _ := strconv.Atoi(os.Args[2])
			chunk := strings.Repeat("x", 4096)
			for written := 0; written < count; written += len(chunk) {
				_, _ = os.Stderr.WriteString(chunk)
			}
			os.Exit(childScriptCode(os.Args[3]))
		case "--child-sleep":
			// --child-sleep <seconds>
			seconds, _ := strconv.ParseFloat(os.Args[2], 64)
			time.Sleep(time.Duration(seconds * float64(time.Second)))
			os.Exit(0)
		case "--child-hold":
			// --child-hold <entered-path> <release-path>: publish entry by
			// creating the entered file, then exit 0 once the release file
			// exists. The parent controls the child's lifetime exactly.
			if err := os.WriteFile(os.Args[2], nil, 0o644); err != nil {
				os.Exit(3)
			}
			for {
				if _, err := os.Stat(os.Args[3]); err == nil {
					os.Exit(0)
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
	}
	os.Exit(m.Run())
}

func childScriptCode(text string) int {
	code, err := strconv.Atoi(text)
	if err != nil {
		os.Exit(2)
	}
	return code
}

// collectorStoreAdapter is the binding CollectorStore's doc comment spells:
// *state.Store plus the four snapshot listings as JSON-marshalable values,
// the conversion the import cycle forbids this package from naming directly.
type collectorStoreAdapter struct{ *state.Store }

func (a collectorStoreAdapter) ListInferenceServiceReplicas(
	ctx context.Context,
) ([]any, error) {
	rows, err := a.Store.ListInferenceServiceReplicas(ctx)
	if err != nil {
		return nil, err
	}
	values := make([]any, len(rows))
	for index, row := range rows {
		values[index] = row
	}
	return values, nil
}

func (a collectorStoreAdapter) ListInferenceServiceReplicaContainers(
	ctx context.Context, replicaID string,
) ([]any, error) {
	rows, err := a.Store.ListInferenceServiceReplicaContainers(ctx, replicaID)
	if err != nil {
		return nil, err
	}
	values := make([]any, len(rows))
	for index, row := range rows {
		values[index] = row
	}
	return values, nil
}

func (a collectorStoreAdapter) ListModelWeightDirectories(
	ctx context.Context,
) ([]any, error) {
	rows, err := a.Store.ListModelWeightDirectories(ctx)
	if err != nil {
		return nil, err
	}
	values := make([]any, len(rows))
	for index, row := range rows {
		values[index] = row
	}
	return values, nil
}

func (a collectorStoreAdapter) ListModelImages(ctx context.Context) ([]any, error) {
	rows, err := a.Store.ListModelImages(ctx)
	if err != nil {
		return nil, err
	}
	values := make([]any, len(rows))
	for index, row := range rows {
		values[index] = row
	}
	return values, nil
}

// emptyHardwareRegistry stands in for the composition root's registry: no
// provider is probed in the child test, so gpus.json records that no GPU was
// sampled rather than touching NVML on the machine running the tests.
type emptyHardwareRegistry struct{}

func (r *emptyHardwareRegistry) Initialize(context.Context) ([]domain.ComputeDevice, error) {
	return nil, nil
}

func (r *emptyHardwareRegistry) Sample(
	context.Context,
) ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error) {
	return nil, nil, nil
}

func (r *emptyHardwareRegistry) Close(context.Context) error { return nil }

// realCollectorChildDependencies is what the cmd wiring will bind: state.Open
// wrapped in the snapshot adapter, the outbox over the same store, and the
// composition root's registry (an empty one here, so the test probes no
// hardware).
func realCollectorChildDependencies() errorreports.CollectorChildDependencies {
	return errorreports.CollectorChildDependencies{
		OpenStore: func(databasePath string) (errorreports.CollectorStore, error) {
			store, err := state.Open(databasePath)
			if err != nil {
				return nil, err
			}
			return collectorStoreAdapter{store}, nil
		},
		NewOutbox: func(
			store errorreports.CollectorStore, inferenceNodeID string,
		) (errorreports.Outbox, error) {
			adapter, ok := store.(collectorStoreAdapter)
			if !ok {
				return nil, fmt.Errorf(
					"the outbox binding did not receive the state-store adapter it is " +
						"built over",
				)
			}
			return nodeevents.New(adapter.Store, inferenceNodeID, nil), nil
		},
		NewHardwareRegistry: func() errorreports.HardwareRegistry {
			return &emptyHardwareRegistry{}
		},
	}
}

// TestTheRealCollectorChildCompletesThePackageItIsGiven runs the real child —
// the default command path, a re-exec of this test binary under the hidden
// subcommand — against a temporary data directory: its own memory bound, its
// own SQLite connections, and the row it leaves behind. There is no Docker
// daemon configured and no GPU registry, so the package records both reasons
// and is still AVAILABLE.
func TestTheRealCollectorChildCompletesThePackageItIsGiven(t *testing.T) {
	dataDirectory := t.TempDir()
	databasePath := filepath.Join(dataDirectory, "inference-node.sqlite3")
	ctx := context.Background()

	// The node's own state: an identity (Initialize is the node's job, never
	// the child's) and one PENDING error report the seed left behind.
	nodeStore, err := state.Open(databasePath)
	if err != nil {
		t.Fatalf("opening the node's database: %v", err)
	}
	defer func() { _ = nodeStore.Close() }()
	inferenceNodeID, err := nodeStore.Initialize(ctx, "", nil)
	if err != nil {
		t.Fatalf("initializing the node's identity: %v", err)
	}
	errorReportID := "0a1b2c3d-4e5f-7a8b-9c0d-1e2f3a4b5c6d"
	packageDirectory := filepath.Join(dataDirectory, "error-reports", errorReportID)
	if err := os.MkdirAll(packageDirectory, 0o755); err != nil {
		t.Fatalf("creating the package directory: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(packageDirectory, "stack_trace.txt"), []byte("boom\n"), 0o644,
	); err != nil {
		t.Fatalf("writing the seed's stack trace: %v", err)
	}
	report := errorreports.Report{
		ErrorReportID:   errorReportID,
		OccurredAt:      time.Now().UTC(),
		Domain:          errorreports.DomainInferenceServices,
		Operation:       "reconcile inference service replica",
		Error:           errorreports.ErrorDetail{Code: "container-exited", Message: "refused", Retryable: true},
		OccurrenceCount: 1,
		LastOccurredAt:  time.Now().UTC(),
		PackageState:    errorreports.PackageStatePending,
		PackageFiles: []errorreports.PackageFile{{
			Path: "stack_trace.txt", ByteSize: 5, Description: "seed file",
		}},
	}
	if err := nodeStore.InsertErrorReport(ctx, report, "real-child-key", packageDirectory); err != nil {
		t.Fatalf("inserting the PENDING row: %v", err)
	}

	// The launcher with no command override: the default re-exec under the
	// hidden subcommand, resolved against this test binary.
	launcher := errorreports.NewLauncher(errorreports.LauncherDependencies{
		DataDirectory: dataDirectory,
		DatabasePath:  databasePath,
		Store:         nodeStore,
		Outbox:        nil,
	})
	if err := launcher.Launch(ctx, errorReportID); err != nil {
		t.Fatalf("Launch() error = %v", err)
	}

	row, err := nodeStore.GetErrorReport(ctx, errorReportID)
	if err != nil {
		t.Fatalf("reading the row back: %v", err)
	}
	if row == nil {
		t.Fatal("the row vanished")
	}
	if row.PackageState() != errorreports.PackageStateAvailable {
		t.Fatalf("the row's package state = %q, want AVAILABLE (reason: %q)",
			row.PackageState(), row.PackageStateReason())
	}
	if row.PackageStateReason() != "" {
		t.Fatalf("the completed row's reason = %q, want empty", row.PackageStateReason())
	}
	for _, name := range []string{"state_snapshot.json", "host.json", "manifest.json"} {
		if _, err := os.Stat(filepath.Join(packageDirectory, name)); err != nil {
			t.Fatalf("the completed package has no %s: %v", name, err)
		}
	}
	manifest := map[string]any{}
	manifestContent, err := os.ReadFile(filepath.Join(packageDirectory, "manifest.json"))
	if err != nil {
		t.Fatalf("reading the manifest: %v", err)
	}
	if err := json.Unmarshal(manifestContent, &manifest); err != nil {
		t.Fatalf("decoding the manifest: %v", err)
	}
	if manifest["inferenceNodeId"] != inferenceNodeID {
		t.Fatalf("the manifest's node id = %v, want the identity the node minted", manifest["inferenceNodeId"])
	}
	if size, err := strconv.ParseInt(manifest["packageSizeBytes"].(string), 10, 64); err != nil ||
		size != row.Report.PackageSizeBytes {
		t.Fatalf("the manifest's packageSizeBytes = %v, want the row's %d",
			manifest["packageSizeBytes"], row.Report.PackageSizeBytes)
	}

	// The child's own resend, through the real outbox table: the collector
	// process appended it over its own outbox on the same SQLite file.
	events, err := nodeStore.ListNodeEventsAbove(ctx, "error-report", 0)
	if err != nil {
		t.Fatalf("listing the outbox rows: %v", err)
	}
	found := false
	for _, eventRow := range events {
		if eventRow.PayloadKind != "error-report" {
			continue
		}
		nodeEvent := &platformv1.NodeEvent{}
		if err := proto.Unmarshal(eventRow.Protobuf, nodeEvent); err != nil {
			t.Fatalf("decoding an outbox row: %v", err)
		}
		if nodeEvent.GetErrorReport().GetErrorReportId() != errorReportID {
			continue
		}
		found = true
		if nodeEvent.GetErrorReport().GetPackageState() !=
			platformv1.ErrorReportPackageState_ERROR_REPORT_PACKAGE_STATE_AVAILABLE {
			t.Fatalf("the child's resend carries %v",
				nodeEvent.GetErrorReport().GetPackageState())
		}
	}
	if !found {
		t.Fatalf("the collector child appended no resend of %s", errorReportID)
	}
}
