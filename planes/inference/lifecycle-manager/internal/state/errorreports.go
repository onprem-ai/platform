// The error-report row operations: insert, update package, find coalescable,
// record occurrence, get, list, list awaiting collection, list for eviction,
// and mark evicted, plus the read-only identity load the collector child
// uses. The `error_reports` DDL already lives verbatim in state.go; this
// file adds the rows' CRUD over that table, with SQL and timestamp spelling
// frozen (utcISOFormat, one spelling across tables, required for the `>=`
// text comparison that decides whether a repeat coalesces) and
// nil-when-absent returns.

package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
)

// errorReportTimestampLayout parses the timestamps this table stores: UTC,
// fixed-width microseconds, as utcISOFormat writes them.
const errorReportTimestampLayout = "2006-01-02T15:04:05.999999999-07:00"

// listErrorReportsDefaultLimit is the default listing limit: 200.
const listErrorReportsDefaultLimit = 200

// InsertErrorReport writes one new error report row.
// occurrence_count, last_occurred_at, package_state and package_state_reason
// come from the report itself: they are contract fields now, and a row that
// disagreed with the message the node sends would be two truths. The insert
// names its columns and binds by name, never positionally — twenty-three
// values in table order is one inserted column away from writing every field
// into its neighbour's place.
func (s *Store) InsertErrorReport(
	ctx context.Context,
	report errorreports.Report,
	coalescingKey string,
	packagePath string,
) error {
	occurredAt, err := utcISOFormat(report.OccurredAt, "occurred_at")
	if err != nil {
		return err
	}
	lastOccurredAt := report.LastOccurredAt
	if lastOccurredAt.IsZero() {
		// A zero last_occurred_at stores occurred_at.
		lastOccurredAt = report.OccurredAt
	}
	lastOccurredAtText, err := utcISOFormat(lastOccurredAt, "last_occurred_at")
	if err != nil {
		return err
	}
	errorContext, err := marshalStringMap(report.Error.Context, "error_context")
	if err != nil {
		return err
	}
	involvedObjectIDs, err := marshalStringMap(report.InvolvedObjectIDs, "involved_object_ids")
	if err != nil {
		return err
	}
	packageFiles, err := marshalPackageFiles(report.PackageFiles)
	if err != nil {
		return err
	}
	packageState := report.PackageState
	if packageState == "" {
		// The Go zero value of the state is "not set"; the row stores the
		// default, PENDING.
		packageState = errorreports.PackageStatePending
	}
	errorRetryable := 0
	if report.Error.Retryable {
		errorRetryable = 1
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// The column list and the named arguments below it stay in the same
	// order — review can compare them line by line.
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO error_reports (
			error_report_id, occurred_at, last_occurred_at, occurrence_count,
			domain, operation, error_code, error_message, error_retryable,
			error_context, exception_class_name, source_file, source_function,
			source_line, involved_object_ids, correlation_id, coalescing_key,
			package_state, package_state_reason, package_path,
			package_size_bytes, package_files, event_sequence
		) VALUES (
			:error_report_id, :occurred_at, :last_occurred_at, :occurrence_count,
			:domain, :operation, :error_code, :error_message, :error_retryable,
			:error_context, :exception_class_name, :source_file, :source_function,
			:source_line, :involved_object_ids, :correlation_id, :coalescing_key,
			:package_state, :package_state_reason, :package_path,
			:package_size_bytes, :package_files, :event_sequence
		)`,
		named("error_report_id", report.ErrorReportID),
		named("occurred_at", occurredAt),
		named("last_occurred_at", lastOccurredAtText),
		named("occurrence_count", report.OccurrenceCount),
		named("domain", report.Domain),
		named("operation", report.Operation),
		named("error_code", report.Error.Code),
		named("error_message", report.Error.Message),
		named("error_retryable", errorRetryable),
		named("error_context", errorContext),
		named("exception_class_name", report.ExceptionClassName),
		named("source_file", report.SourceFile),
		named("source_function", report.SourceFunction),
		named("source_line", report.SourceLine),
		named("involved_object_ids", involvedObjectIDs),
		named("correlation_id", report.CorrelationID),
		named("coalescing_key", coalescingKey),
		named("package_state", string(packageState)),
		named("package_state_reason", report.PackageStateReason),
		named("package_path", packagePath),
		named("package_size_bytes", report.PackageSizeBytes),
		named("package_files", packageFiles),
		named("event_sequence", report.EventSequence),
	); err != nil {
		return fmt.Errorf(
			"could not insert the error report %s into %s: %w",
			report.ErrorReportID, s.databasePath, err,
		)
	}
	return nil
}

// UpdateErrorReportPackage records what the package became and hands back the
// whole row. The caller resends the error report after every package state
// change, so it needs the updated row; returning it here saves a second read
// and makes it impossible to resend a state the row does not actually hold.
// Nil when no row carries the id.
func (s *Store) UpdateErrorReportPackage(
	ctx context.Context,
	errorReportID string,
	packageState errorreports.PackageState,
	packageStateReason string,
	packageSizeBytes int64,
	packageFiles []errorreports.PackageFile,
) (*errorreports.LocalRecord, error) {
	serializedFiles, err := marshalPackageFiles(packageFiles)
	if err != nil {
		return nil, err
	}
	if err := s.execLocked(ctx, `
		UPDATE error_reports SET package_state = ?, package_state_reason = ?,
			package_size_bytes = ?, package_files = ?
		WHERE error_report_id = ?`,
		string(packageState), packageStateReason, packageSizeBytes, serializedFiles, errorReportID,
	); err != nil {
		return nil, fmt.Errorf(
			"could not update the error report package of %s in %s: %w",
			errorReportID, s.databasePath, err,
		)
	}
	return s.GetErrorReport(ctx, errorReportID)
}

// FindCoalescableErrorReport returns the newest row for the coalescing key no
// older than notOlderThan, if any. The bound is
// normalized to UTC exactly as the stored value was, because SQLite compares
// these as text: an offset spelling would order rows by their offset rather
// than by their instant, missing a repeat that should coalesce and matching a
// failure that died ten minutes ago. Nil when no row is coalescable.
func (s *Store) FindCoalescableErrorReport(
	ctx context.Context,
	coalescingKey string,
	notOlderThan time.Time,
) (*errorreports.LocalRecord, error) {
	notOlderThanText, err := utcISOFormat(notOlderThan, "not_older_than")
	if err != nil {
		return nil, err
	}
	return s.getErrorReportByQuery(
		ctx,
		`SELECT * FROM error_reports
		WHERE coalescing_key = ? AND last_occurred_at >= ?
		ORDER BY last_occurred_at DESC LIMIT 1`,
		coalescingKey, notOlderThanText,
	)
}

// RecordErrorReportOccurrence counts one coalesced repeat and hands back the
// updated row to resend. Nil when no row carries the id. last_occurred_at
// keeps the later of the stored and the new time: repeats are counted by
// concurrent writer tasks, which can finish out of order. Both are the same
// UTC ISO text form, so the text order is the time order. A detail replaces
// the report's message and context with the ones that describe every
// occurrence so far (a streak of machine restarts grows with each repeat);
// nil keeps them.
func (s *Store) RecordErrorReportOccurrence(
	ctx context.Context,
	errorReportID string,
	occurredAt time.Time,
	detail *errorreports.OccurrenceDetail,
) (*errorreports.LocalRecord, error) {
	occurredAtText, err := utcISOFormat(occurredAt, "last_occurred_at")
	if err != nil {
		return nil, err
	}
	// NULL keeps the stored message and context.
	var errorMessage, errorContextText any
	if detail != nil {
		text, err := marshalStringMap(detail.Context, "error_context")
		if err != nil {
			return nil, err
		}
		errorMessage, errorContextText = detail.Message, text
	}
	if err := s.execLocked(ctx, `
		UPDATE error_reports
		SET occurrence_count = occurrence_count + 1, last_occurred_at = MAX(last_occurred_at, ?),
			error_message = COALESCE(?, error_message), error_context = COALESCE(?, error_context)
		WHERE error_report_id = ?`,
		occurredAtText, errorMessage, errorContextText, errorReportID,
	); err != nil {
		return nil, fmt.Errorf(
			"could not count a repeat of the error report %s in %s: %w",
			errorReportID, s.databasePath, err,
		)
	}
	return s.GetErrorReport(ctx, errorReportID)
}

// GetErrorReport returns one error report row, or nil when no row carries the
// id — never an error for a missing report.
func (s *Store) GetErrorReport(
	ctx context.Context,
	errorReportID string,
) (*errorreports.LocalRecord, error) {
	return s.getErrorReportByQuery(
		ctx, `SELECT * FROM error_reports WHERE error_report_id = ?`, errorReportID,
	)
}

// ListErrorReports returns the rows newest first: the id is a UUIDv7, so
// ordering by it is ordering by time. A limit of zero or less means the
// default of 200.
func (s *Store) ListErrorReports(
	ctx context.Context,
	limit int,
) ([]errorreports.LocalRecord, error) {
	if limit <= 0 {
		limit = listErrorReportsDefaultLimit
	}
	return s.listErrorReportsByQuery(
		ctx, `SELECT * FROM error_reports ORDER BY error_report_id DESC LIMIT ?`, limit,
	)
}

// ListErrorReportsAwaitingCollection returns the rows whose collector never
// reported back — package_state = PENDING. A node that stops between the
// seed and the collector leaves these behind, and
// nothing else ever revisits them: the collector that would have moved the
// row is the process that did not finish.
func (s *Store) ListErrorReportsAwaitingCollection(
	ctx context.Context,
) ([]errorreports.LocalRecord, error) {
	return s.listErrorReportsByQuery(
		ctx,
		`SELECT * FROM error_reports WHERE package_state = 'PENDING' ORDER BY error_report_id`,
	)
}

// ListErrorReportsForEviction returns the rows holding bytes on this node,
// oldest first — eviction's exact candidates. A row with no package_path
// holds no bytes anywhere — stage 1 could not resolve a
// directory for it, and it is PARTIAL for exactly that reason — so it is not
// a candidate; leaving it in the listing would hand eviction a path to
// delete that names nothing this node wrote.
func (s *Store) ListErrorReportsForEviction(
	ctx context.Context,
) ([]errorreports.LocalRecord, error) {
	return s.listErrorReportsByQuery(ctx, `
		SELECT * FROM error_reports
		WHERE package_state IN ('AVAILABLE', 'PARTIAL') AND package_path != ''
		ORDER BY error_report_id`)
}

// MarkErrorReportEvicted records that the package is gone and hands back the
// row to resend as EVICTED: the size is zeroed and the package files list
// emptied, because the bytes no longer exist anywhere. Nil when no row
// carries the id.
func (s *Store) MarkErrorReportEvicted(
	ctx context.Context,
	errorReportID string,
	reason string,
) (*errorreports.LocalRecord, error) {
	if err := s.execLocked(ctx, `
		UPDATE error_reports
		SET package_state = 'EVICTED', package_state_reason = ?,
			package_size_bytes = 0, package_files = '[]'
		WHERE error_report_id = ?`,
		reason, errorReportID,
	); err != nil {
		return nil, fmt.Errorf(
			"could not mark the error report %s evicted in %s: %w",
			errorReportID, s.databasePath, err,
		)
	}
	return s.GetErrorReport(ctx, errorReportID)
}

// LoadInferenceNodeID returns this inference node's own id, read and nothing
// else. Initialize also answers this, but it runs the
// schema script and the identity upsert on the way; the error report
// collector is a second process over the same file whose whole purpose is to
// observe a node that has already failed, and it must not mutate that node's
// database to find out what it is called. Empty when the identity row is
// absent, so the caller (the collector child) can say so instead of an id
// being minted no other process knows.
func (s *Store) LoadInferenceNodeID(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var inferenceNodeID string
	err := s.db.QueryRowContext(
		ctx,
		"SELECT inference_node_id FROM inference_node_identity WHERE singleton_key = 1",
	).Scan(&inferenceNodeID)
	switch err {
	case nil:
		// The stored text is parsed as a UUID and a malformed row raises
		// here, where the field it would corrupt is still known.
		if _, parseErr := uuid.Parse(inferenceNodeID); parseErr != nil {
			return "", fmt.Errorf(
				"the identity persisted in %s is %q, which is not a UUID: %w",
				s.databasePath, inferenceNodeID, parseErr,
			)
		}
		return inferenceNodeID, nil
	case sql.ErrNoRows:
		return "", nil
	default:
		return "", fmt.Errorf(
			"could not read the inference node identity from %s: %w", s.databasePath, err,
		)
	}
}

// ForgetInferenceNodeID deletes the persisted identity, so the next
// Initialize records another one: `onprem-ai-node connect --remove-data` joining another
// control plane as a new inference node replaces the identity the wipe kept.
func (s *Store) ForgetInferenceNodeID(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.ExecContext(ctx, "DELETE FROM inference_node_identity WHERE singleton_key = 1"); err != nil {
		return fmt.Errorf("could not remove the inference node identity from %s: %w", s.databasePath, err)
	}
	return nil
}

// getErrorReportByQuery runs one single-row error report query. The SELECT
// names its table only; scanErrorReportRow reads the columns in
// errorReportColumns order, so the scan and that list are reviewed together.
func (s *Store) getErrorReportByQuery(
	ctx context.Context,
	query string,
	parameters ...any,
) (*errorreports.LocalRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRowContext(ctx, query, parameters...)
	record, err := scanErrorReportRow(row.Scan, s.databasePath)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &record, nil
}

// listErrorReportsByQuery runs one many-row error report query.
func (s *Store) listErrorReportsByQuery(
	ctx context.Context,
	query string,
	parameters ...any,
) ([]errorreports.LocalRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, query, parameters...)
	if err != nil {
		return nil, fmt.Errorf(
			"could not list the error reports from %s: %w", s.databasePath, err,
		)
	}
	// Nothing actionable remains: the rows are iterated to completion and
	// rows.Err() is checked; a close failure adds nothing an operator can act on.
	defer func() { _ = rows.Close() }()
	records := []errorreports.LocalRecord{}
	for rows.Next() {
		record, err := scanErrorReportRow(rows.Scan, s.databasePath)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf(
			"could not finish listing the error reports from %s: %w", s.databasePath, err,
		)
	}
	return records, nil
}

// scanErrorReportRow reads one error_reports row into the record the rest of
// the node uses: the columns in errorReportColumns order, the
// timestamps parsed from the one spelling they are stored with, the JSON
// columns decoded, and the row's report carrying an empty inference node id —
// one database belongs to one node, so the row does not persist it.
func scanErrorReportRow(
	scan func(dest ...any) error,
	databasePath string,
) (errorreports.LocalRecord, error) {
	var (
		errorReportID      string
		occurredAtText     string
		lastOccurredAtText string
		occurrenceCount    int64
		domain             string
		operation          string
		errorCode          string
		errorMessage       string
		errorRetryable     int64
		errorContextText   string
		exceptionClassName string
		sourceFile         string
		sourceFunction     string
		sourceLine         int64
		involvedObjectIDs  string
		correlationID      string
		coalescingKey      string
		packageState       string
		packageStateReason string
		packagePath        string
		packageSizeBytes   int64
		packageFilesText   string
		eventSequence      int64
	)
	if err := scan(
		&errorReportID, &occurredAtText, &lastOccurredAtText, &occurrenceCount,
		&domain, &operation, &errorCode, &errorMessage, &errorRetryable, &errorContextText,
		&exceptionClassName, &sourceFile, &sourceFunction, &sourceLine,
		&involvedObjectIDs, &correlationID, &coalescingKey, &packageState,
		&packageStateReason, &packagePath, &packageSizeBytes, &packageFilesText, &eventSequence,
	); err != nil {
		return errorreports.LocalRecord{}, fmt.Errorf(
			"could not read an error report row from %s: %w", databasePath, err,
		)
	}
	occurredAt, err := time.Parse(errorReportTimestampLayout, occurredAtText)
	if err != nil {
		return errorreports.LocalRecord{}, fmt.Errorf(
			"the occurred_at %q of the error report %s in %s is not the UTC timestamp spelling this table stores: %w",
			occurredAtText, errorReportID, databasePath, err,
		)
	}
	lastOccurredAt, err := time.Parse(errorReportTimestampLayout, lastOccurredAtText)
	if err != nil {
		return errorreports.LocalRecord{}, fmt.Errorf(
			"the last_occurred_at %q of the error report %s in %s is not the UTC timestamp spelling this table stores: %w",
			lastOccurredAtText, errorReportID, databasePath, err,
		)
	}
	errorContext, err := unmarshalStringMap(errorContextText, errorReportID, "error_context", databasePath)
	if err != nil {
		return errorreports.LocalRecord{}, err
	}
	involvedObjectIDMap, err := unmarshalStringMap(involvedObjectIDs, errorReportID, "involved_object_ids", databasePath)
	if err != nil {
		return errorreports.LocalRecord{}, err
	}
	var packageFiles []errorreports.PackageFile
	if err := json.Unmarshal([]byte(packageFilesText), &packageFiles); err != nil {
		return errorreports.LocalRecord{}, fmt.Errorf(
			"the package_files %q of the error report %s in %s could not be decoded: %w",
			packageFilesText, errorReportID, databasePath, err,
		)
	}
	if packageFiles == nil {
		packageFiles = []errorreports.PackageFile{}
	}
	// A package state outside the four the table's CHECK constraint allows
	// is refused on read, with the row and the value named; a hand-edited
	// database gets the same refusal.
	switch errorreports.PackageState(packageState) {
	case errorreports.PackageStatePending, errorreports.PackageStateAvailable,
		errorreports.PackageStatePartial, errorreports.PackageStateEvicted:
	default:
		return errorreports.LocalRecord{}, fmt.Errorf(
			"the error report %s in %s has package state %q, which is not one of PENDING, AVAILABLE, PARTIAL, EVICTED",
			errorReportID, databasePath, packageState,
		)
	}
	return errorreports.LocalRecord{
		Report: errorreports.Report{
			ErrorReportID: errorReportID,
			OccurredAt:    occurredAt,
			// One database belongs to one node, so the row does not persist
			// the node's id; the caller that needs it on the wire stamps it.
			InferenceNodeID: "",
			Domain:          domain,
			Operation:       operation,
			Error: errorreports.ErrorDetail{
				Code:      errorCode,
				Message:   errorMessage,
				Retryable: errorRetryable != 0,
				Context:   errorContext,
			},
			ExceptionClassName: exceptionClassName,
			SourceFile:         sourceFile,
			SourceFunction:     sourceFunction,
			SourceLine:         int(sourceLine),
			InvolvedObjectIDs:  involvedObjectIDMap,
			CorrelationID:      correlationID,
			PackageSizeBytes:   packageSizeBytes,
			PackageFiles:       packageFiles,
			EventSequence:      eventSequence,
			OccurrenceCount:    int(occurrenceCount),
			LastOccurredAt:     lastOccurredAt,
			PackageState:       errorreports.PackageState(packageState),
			PackageStateReason: packageStateReason,
		},
		CoalescingKey: coalescingKey,
		PackagePath:   packagePath,
	}, nil
}

// marshalStringMap persists a string map as a JSON object, never null: the
// column is read back as a map, and the default is an empty mapping.
func marshalStringMap(values map[string]string, fieldName string) (string, error) {
	if values == nil {
		values = map[string]string{}
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return "", fmt.Errorf("could not marshal %s for the error report row: %w", fieldName, err)
	}
	return string(encoded), nil
}

// unmarshalStringMap decodes a JSON-object column into a string map, never
// nil, with the row and column named on failure.
func unmarshalStringMap(text, errorReportID, fieldName, databasePath string) (map[string]string, error) {
	values := map[string]string{}
	if err := json.Unmarshal([]byte(text), &values); err != nil {
		return nil, fmt.Errorf(
			"the %s %q of the error report %s in %s could not be decoded: %w",
			fieldName, text, errorReportID, databasePath, err,
		)
	}
	if values == nil {
		values = map[string]string{}
	}
	return values, nil
}

// marshalPackageFiles persists the package files list as a JSON array, never
// null: each file is stored as JSON with the path, byte_size and description
// fields in that order.
func marshalPackageFiles(files []errorreports.PackageFile) (string, error) {
	if files == nil {
		files = []errorreports.PackageFile{}
	}
	encoded, err := json.Marshal(files)
	if err != nil {
		return "", fmt.Errorf("could not marshal the error report package files: %w", err)
	}
	return string(encoded), nil
}

// execLocked runs one write statement under the store's mutex, so the
// write-then-read methods can release the lock before they read the row
// back.
func (s *Store) execLocked(ctx context.Context, query string, parameters ...any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, query, parameters...)
	return err
}

// named is sql.Named, named for what it is at the call site.
func named(parameter string, value any) any {
	return sql.Named(parameter, value)
}
