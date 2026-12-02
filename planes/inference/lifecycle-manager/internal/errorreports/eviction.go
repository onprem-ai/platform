// Keeping this inference node's error report packages under the cap: when
// the total size of the packages this node holds exceeds
// DesiredState.error_reports.package_cap_bytes (2 GiB by default), the
// oldest packages are deleted and their rows are marked EVICTED until the
// total is under the cap. Rows are never deleted — an operator still sees
// that the failure happened and why the package is gone.

package errorreports

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// DefaultPackageCapBytes is the node's default cap for the whole error
// report package directory, until a desired state names another (docs/architecture/error-reports.md, "The inference node's writer").
const DefaultPackageCapBytes = 2 * 1024 * 1024 * 1024 // 2 GiB

// evictionStore is the store seam eviction needs: the candidate rows, the
// evicted-row update that hands back the row to resend, and the identity
// read that stamps this node's id onto that resend. It is satisfied by
// *state.errorReportStore unchanged.
//
// The identity read supplies the id the outbox seam needs: the Go outbox
// seam is a bare Append (wire.go) that takes the id off the report — and a
// row read from the store carries none, because one database belongs to one
// node and the row does not persist it. Eviction therefore loads the id from
// the same store it reads the rows from, which names the node those rows
// belong to.
type evictionStore interface {
	// ListErrorReportsForEviction returns the rows holding bytes on this
	// node, oldest first — eviction's exact candidates.
	ListErrorReportsForEviction(ctx context.Context) ([]LocalRecord, error)
	// MarkErrorReportEvicted records that a package is gone and hands back
	// the row to resend as EVICTED.
	MarkErrorReportEvicted(ctx context.Context, errorReportID string, reason string) (*LocalRecord, error)
	// LoadInferenceNodeID returns this node's own id, read and nothing else.
	LoadInferenceNodeID(ctx context.Context) (string, error)
}

// UnevictablePackagePathReason returns why a row's package_path may not be
// handed to a recursive delete, or the empty string when it may. The
// inference node file transfer asks the same question for the same reason
// before it zips a directory and uploads it, and puts the answer in the
// FileTransferCompleted an operator reads.
//
// Four rules, all of them about what this node itself wrote there:
//
//  1. the path is non-empty — an empty package_path means stage 1 could not
//     resolve a directory and the row is PARTIAL for exactly that reason;
//     deleting "." would delete the working directory of whatever process
//     ran eviction;
//  2. the path is absolute — a relative one names a different directory
//     depending on where the process was started;
//  3. the last component parses as an error report id (a UUID);
//  4. the parent is the package directory this node is using now — one
//     level, exactly, with `..` components kept as written, so
//     `<pkgdir>/<id>/../<id2>` names a parent that is not the package
//     directory and is refused.
//
// A path that fails any of the four is not a package this node wrote there,
// and the caller reports the reason instead of guessing.
func UnevictablePackagePathReason(packagePath, packageDirectory string) string {
	if packagePath == "" {
		return "this inference node never resolved an error report package path for it"
	}
	if !filepath.IsAbs(packagePath) {
		return fmt.Sprintf("its error report package path '%s' is not absolute", packagePath)
	}
	if _, err := uuid.Parse(lexicalBase(packagePath)); err != nil {
		return fmt.Sprintf(
			"the last component of its error report package path '%s' is not an error report id (%T): %v",
			packagePath, err, err,
		)
	}
	if lexicalParentPath(packagePath) != lexicalDirectoryPath(packageDirectory) {
		return fmt.Sprintf(
			"its error report package path '%s' does not lie in this inference node's error report package directory '%s'",
			packagePath, packageDirectory,
		)
	}
	return ""
}

// EvictErrorReportPackages deletes the oldest error report packages until
// the total is under the cap and returns the ids actually evicted. The
// candidates come oldest-first from the store, the store's own ordering by
// error_report_id, which a UUIDv7 makes a mint-time ordering.
//
// Each evicted error report is resent with package_state EVICTED and the
// reason, so an operator on the control plane learns the package is gone
// before asking for it rather than by a failed retrieval. A package
// directory that cannot be deleted still counts toward the cap — its row is
// left AVAILABLE/PARTIAL and eviction continues with the next-oldest
// package, logging the complete reason for the one it skipped; a row whose
// package_path may not be deleted (UnevictablePackagePathReason) is refused,
// logged with its reason, and also still counts.
//
// A nil outbox means no resend. A store failure or a resend failure is
// returned to the caller — the collector that calls this last wraps it in
// its own never-raise guard — and the ids evicted before the failure are
// handed back with the error because each of those rows is already EVICTED
// and the caller must not believe otherwise.
func EvictErrorReportPackages(
	ctx context.Context,
	store evictionStore,
	outbox Outbox,
	packageDirectory string,
	packageCapBytes int64,
	observedRevision uint64,
) ([]string, error) {
	if store == nil {
		return nil, fmt.Errorf(
			"the error report eviction was given no store, so it cannot list this " +
				"inference node's error report packages",
		)
	}
	rows, err := store.ListErrorReportsForEviction(ctx)
	if err != nil {
		return nil, fmt.Errorf(
			"could not list the error report packages to evict on this inference node: %w", err,
		)
	}
	var totalBytes int64
	for _, row := range rows {
		totalBytes += row.Report.PackageSizeBytes
	}
	if totalBytes <= packageCapBytes {
		return nil, nil
	}
	// The identity for the resends is loaded before anything is deleted, so
	// a store that cannot answer it costs no package: the eviction itself
	// has not started and the caller sees the complete reason.
	var inferenceNodeID string
	if outbox != nil {
		inferenceNodeID, err = store.LoadInferenceNodeID(ctx)
		if err != nil {
			return nil, fmt.Errorf(
				"could not read this inference node's identity to stamp the resend of an "+
					"evicted error report: %w", err,
			)
		}
	}
	evicted := []string{}
	for _, row := range rows {
		if totalBytes <= packageCapBytes {
			break
		}
		errorReportID := row.Report.ErrorReportID
		if refusal := UnevictablePackagePathReason(row.PackagePath, packageDirectory); refusal != "" {
			slog.Error(fmt.Sprintf(
				"The error report package of %s was not deleted because %s; it still "+
					"counts against the cap of %d bytes",
				errorReportID, refusal, packageCapBytes,
			))
			continue
		}
		// os.RemoveAll of a path that is already gone is not an error: an
		// earlier eviction attempt, or an operator, may have removed it
		// first, and the row should still be marked EVICTED.
		if err := os.RemoveAll(row.PackagePath); err != nil {
			slog.Error(fmt.Sprintf(
				"Could not delete the error report package of %s at %s (%T): %v; it "+
					"still counts against the cap",
				errorReportID, row.PackagePath, err, err,
			))
			continue
		}
		evictedRow, err := store.MarkErrorReportEvicted(ctx, errorReportID, evictedPackageReason(packageCapBytes))
		if err != nil {
			return evicted, fmt.Errorf(
				"could not mark the error report %s evicted on this inference node: %w",
				errorReportID, err,
			)
		}
		if outbox != nil && evictedRow != nil {
			report := evictedRow.Report
			report.InferenceNodeID = inferenceNodeID
			if _, err := AppendErrorReportEvent(ctx, outbox, report, observedRevision); err != nil {
				return evicted, fmt.Errorf(
					"could not resend the evicted error report %s on this inference "+
						"node's event outbox: %w",
					errorReportID, err,
				)
			}
		}
		totalBytes -= row.Report.PackageSizeBytes
		evicted = append(evicted, errorReportID)
		slog.Info(fmt.Sprintf(
			"Evicted the error report package of %s to stay under the cap of %d bytes",
			errorReportID, packageCapBytes,
		))
	}
	return evicted, nil
}

// evictedPackageReason is the exact sentence the evicted row carries as its
// package_state_reason: it reaches the operator on the
// control plane, through the row and the resend, and names what was deleted,
// why, and what was not.
func evictedPackageReason(packageCapBytes int64) string {
	return fmt.Sprintf(
		"The error report package was deleted on this inference node because its "+
			"total error report package size exceeded the cap of %d bytes. The error "+
			"report itself is unchanged.",
		packageCapBytes,
	)
}

// lexicalComponents splits a path into its components: empty components
// (duplicate separators, trailing slashes) and "." go away, ".." stays as
// written. Both separator spellings split: the collector builds package
// paths with
// the host's own separator, and on Windows that is a backslash — a walk
// that split on "/" alone once left every Windows-built path as one
// giant component, so no package ever matched its parent directory and
// the eviction cap was silently unenforced.
func lexicalComponents(path string) []string {
	components := []string{}
	for _, component := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if component == "" || component == "." {
			continue
		}
		components = append(components, component)
	}
	return components
}

// lexicalBase is the path's last component after lexical normalization.
func lexicalBase(path string) string {
	components := lexicalComponents(path)
	if len(components) == 0 {
		return ""
	}
	return components[len(components)-1]
}

// lexicalParentPath is the path's parent after lexical normalization:
// components joined with "/" under a leading "/", and the root as "/".
func lexicalParentPath(path string) string {
	components := lexicalComponents(path)
	if len(components) <= 1 {
		return "/"
	}
	return "/" + strings.Join(components[:len(components)-1], "/")
}

// lexicalDirectoryPath normalizes the package directory the same way, with
// an empty one rendered as ".", so an unwired directory never compares equal
// to a real parent.
func lexicalDirectoryPath(directory string) string {
	if directory == "" {
		return "."
	}
	components := lexicalComponents(directory)
	if len(components) == 0 {
		return "/"
	}
	return "/" + strings.Join(components, "/")
}
