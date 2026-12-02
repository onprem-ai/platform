package errorreports

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
)

// boolOrder is 1 for true and 0 for false, for sorting by a condition.
func boolOrder(condition bool) int {
	if condition {
		return 1
	}
	return 0
}

// submitPath is the control plane's route for a report another component wrote.
const submitPath = "/api/v1/error-reports/submit"

// submitRequest is the route's request body.
type submitRequest struct {
	ErrorReportID      string            `json:"error_report_id"`
	Plane              string            `json:"plane"`
	OccurredAt         string            `json:"occurred_at"`
	LastOccurredAt     string            `json:"last_occurred_at"`
	OccurrenceCount    int               `json:"occurrence_count"`
	Domain             string            `json:"domain"`
	Operation          string            `json:"operation"`
	ErrorCode          string            `json:"error_code"`
	ErrorMessage       string            `json:"error_message"`
	ErrorContext       map[string]string `json:"error_context"`
	ExceptionClassName string            `json:"exception_class_name"`
	SourceFile         string            `json:"source_file"`
	SourceFunction     string            `json:"source_function"`
	SourceLine         int               `json:"source_line"`
	InvolvedObjectIDs  map[string]string `json:"involved_object_ids"`
	Files              []submitFile      `json:"files"`
}

type submitFile struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Text        string `json:"text"`
}

// maximumSubmittedText is the most of the stack trace sent; the route accepts
// 4 MiB for every file together, and the complete trace stays here.
const maximumSubmittedText = 1 << 20

// The route's own limits (the control plane's error_reports/submit.py): how
// many files one report carries, and how many bytes they hold together. The
// files that do not fit stay in the package here, and files-not-sent.txt
// names them in the control plane's copy; one file and notSentBudget bytes
// are kept free for it.
const (
	maximumSubmittedFiles = 16
	maximumSubmittedBytes = 3 << 20
	notSentBudget         = 16 << 10
)

// notSentFile names, in the control plane's copy of a report, the files that
// stayed in the package on the machine that wrote it.
const notSentFile = "files-not-sent.txt"

// Submit hands the report to the control plane at controlPlaneURL as the
// person whose key it is, with its stack trace and as many of its further
// files, in the package's order, as the route takes: the list of left-out
// files first. It answers the names of the files that did not fit, which
// files-not-sent.txt names in the control plane's copy too. Submitting the
// same id again only moves its count forward, so a retry is safe.
func Submit(ctx context.Context, client *http.Client, controlPlaneURL, apiKey string, report Report, stackTrace string, further []File) ([]string, error) {
	files := []submitFile{{
		Name:        stackTraceFile,
		Description: report.PackageFiles[0].Description,
		Text:        Crop(strings.ToValidUTF8(stackTrace, "\uFFFD"), maximumSubmittedText),
	}}
	ordered := slices.Clone(further)
	slices.SortStableFunc(ordered, func(a, b File) int {
		return boolOrder(b.Name == leftOutFile) - boolOrder(a.Name == leftOutFile)
	})
	sent := len(files[0].Text)
	var notSent []string
	for _, file := range ordered {
		// Invalid UTF-8 becomes U+FFFD in the JSON text: count what is sent.
		file.Text = strings.ToValidUTF8(file.Text, "\uFFFD")
		if len(files) >= maximumSubmittedFiles-1 || sent+len(file.Text) > maximumSubmittedBytes-notSentBudget {
			notSent = append(notSent, file.Name)
			continue
		}
		files = append(files, submitFile(file))
		sent += len(file.Text)
	}
	if len(notSent) > 0 {
		var note strings.Builder
		for _, name := range notSent {
			fmt.Fprintf(&note, "%s: not sent, because the control plane takes at most %d files and %d MiB for one report. "+
				"It stays in the report on the machine that wrote it: 'onprem-ai-ctl error-reports export %s' writes the whole report into a file.\n",
				name, maximumSubmittedFiles, maximumSubmittedBytes>>20, report.ErrorReportID)
		}
		files = append(files, submitFile{
			Name:        notSentFile,
			Description: "The files of this report that stayed on the machine that wrote it, and how to get them.",
			Text:        CropStart(note.String(), notSentBudget),
		})
	}
	body, err := json.Marshal(submitRequest{
		ErrorReportID:      report.ErrorReportID,
		Plane:              report.Plane,
		OccurredAt:         report.OccurredAt.UTC().Format("2006-01-02T15:04:05.000Z"),
		LastOccurredAt:     report.LastOccurredAt.UTC().Format("2006-01-02T15:04:05.000Z"),
		OccurrenceCount:    report.OccurrenceCount,
		Domain:             report.Domain,
		Operation:          report.Operation,
		ErrorCode:          report.Error.Code,
		ErrorMessage:       report.Error.Message,
		ErrorContext:       report.Error.Context,
		ExceptionClassName: report.ExceptionClassName,
		SourceFile:         report.SourceFile,
		SourceFunction:     report.SourceFunction,
		SourceLine:         report.SourceLine,
		InvolvedObjectIDs:  report.InvolvedObjectIDs,
		Files:              files,
	})
	if err != nil {
		return nil, fmt.Errorf("could not render error report %s for the control plane: %w", report.ErrorReportID, err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, controlPlaneURL+submitPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+apiKey)
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("could not reach the control plane at %s: %s", controlPlaneURL, RedactText(err.Error(), MessageLimit))
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusOK {
		return notSent, nil
	}
	detail, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	return nil, fmt.Errorf("the control plane at %s answered %s: %s", controlPlaneURL, response.Status,
		RedactText(strings.TrimSpace(string(detail)), 1000))
}
