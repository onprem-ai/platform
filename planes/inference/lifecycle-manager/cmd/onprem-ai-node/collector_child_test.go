// The collector-child half of the wiring tests: the TestMain dispatch that
// routes a re-exec of this very test binary to the real collector child —
// the wiring main() registers under the hidden `onprem-ai-node error-reports collect`
// subcommand, mirrored here so a collector launched by a test's writer runs
// the real child against the inherited environment, never the test suite
// again — and the real-binary path itself (the real child completes the
// package it is given), driven through the composition the
// way the node drives it: one report recorded through the process's own
// writer, whose collector launcher is the real one.
package main

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
)

// runMainEnvironment makes a re-exec of this test binary run main().
const runMainEnvironment = "ONPREM_AI_NODE_TEST_RUN_MAIN"

// TestMain dispatches the hidden collector-child subcommand exactly the way
// main() dispatches it: the launcher re-execs this binary as
// [binary, error-reports, collect, <error_report_id>], and without
// this dispatch that re-exec would run the whole test suite as the child.
func TestMain(m *testing.M) {
	if len(os.Args) >= 4 && os.Args[1] == "error-reports" && os.Args[2] == "collect" {
		os.Exit(errorreports.RunCollectorChild(os.Args[3:], collectorChildDependencies()))
	}
	// A test that needs the whole program (its command dispatch) re-execs
	// this binary with runMainEnvironment set; the binary then is main().
	if os.Getenv(runMainEnvironment) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestTheRealCollectorChildCompletesThePackageTheSeedGivesIt pins the
// real-binary path (the real child completes the package it is given): a
// report written through the process's own writer launches the
// real collector — a re-exec of this test binary, dispatched by TestMain
// above — and the row ends AVAILABLE with a completed package, exactly what
// a node's first failure produces.
func TestTheRealCollectorChildCompletesThePackageTheSeedGivesIt(t *testing.T) {
	node := newWiredNode(t)
	ctx := context.Background()

	errorreports.RecordUnexpectedException(ctx,
		errors.New("the failure the real collector completes the package of"),
		errorreports.Site{
			Domain:    errorreports.DomainInferenceNodes,
			Operation: "the wiring test's real collector child",
		})

	// The drain waits for the writer's background chain, whose last step is
	// the launcher awaiting the child, bounded so a hung child fails the
	// test rather than hanging it (the child itself is killed at the
	// launcher's own 60-second budget).
	node.wiring.writer.Drain(ctx, 60*time.Second)

	rows, err := node.store.ListErrorReports(ctx, 10)
	if err != nil {
		t.Fatalf("listing the error reports: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("the rows after the collection = %d, want the one report", len(rows))
	}
	row := rows[0]
	if row.PackageState() != errorreports.PackageStateAvailable {
		t.Fatalf("the report's package state = %q (%s), want AVAILABLE from a finished collection",
			row.PackageState(), row.PackageStateReason())
	}
	if row.Report.PackageSizeBytes <= 0 {
		t.Fatalf("the report's package size = %d, want a completed package's", row.Report.PackageSizeBytes)
	}
	if information, statErr := os.Stat(row.PackagePath + "/manifest.json"); statErr != nil ||
		information.Size() == 0 {
		t.Fatalf("the completed manifest at %s: stat error = %v, want the collector's own write",
			row.PackagePath, statErr)
	}
}
