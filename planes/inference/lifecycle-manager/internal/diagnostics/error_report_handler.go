// The catch-all diagnostics handler: every unhandled failure from the
// node's loopback API is answered with a 500 whose body is the
// ErrorReportResponse model, and is recorded as one error report. No stack
// frames ever cross this boundary (they live in the package), and one log
// line carries what the outer logger cannot know: the error report id.

package diagnostics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
)

// errorReportResponse is the body of a 500 from this inference node: the
// contract's ErrorReportResponse minus stack_trace — the control plane
// sends frames only for an authenticated request, and this loopback
// diagnostics API has no sessions to authenticate. The field order follows
// the contract's ErrorReportResponse so a reader of either plane sees one
// contract.
type errorReportResponse struct {
	ErrorReportID      string                   `json:"error_report_id"`
	OccurredAt         string                   `json:"occurred_at"`
	Domain             string                   `json:"domain"`
	Operation          string                   `json:"operation"`
	Error              errorReportResponseError `json:"error"`
	ExceptionClassName string                   `json:"exception_class_name"`
	Detail             string                   `json:"detail"`
}

type errorReportResponseError struct {
	Code      string            `json:"code"`
	Message   string            `json:"message"`
	Retryable bool              `json:"retryable"`
	Context   map[string]string `json:"context"`
}

// pathValueName finds the {name} wildcards of a route pattern.
var pathValueName = regexp.MustCompile(`\{([^}/]+)}`)

// withErrorReporting wraps the diagnostics routes with the catch-all: a
// panic in any handler is recovered, recorded as one error report naming
// the operation (the method and route pattern) and the ids of the objects
// the request was about (the path values), logged once, and answered with
// the 500 body. A client disconnect is not a failure of this node and
// records nothing.
func withErrorReporting(next http.Handler, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer func() {
			recovered := recover()
			if recovered == nil {
				return
			}
			// A client that disconnected mid-request is not a failure of
			// this node: nothing is recorded, nothing is logged.
			if errors.Is(request.Context().Err(), context.Canceled) {
				panic(recovered)
			}
			failure, isError := recovered.(error)
			if !isError {
				failure = fmt.Errorf("%v", recovered)
			}
			operation := requestOperation(request)
			involvedObjectIDs := pathValues(request)
			errorReportID := errorreports.RecordUnexpectedException(
				request.Context(), failure, errorreports.Site{
					Domain:            errorreports.DomainInferenceNodes,
					Operation:         operation,
					InvolvedObjectIDs: involvedObjectIDs,
				})
			message := errorreports.UnexpectedExceptionMessage(failure)
			// One line only, carrying what the outer logger cannot know.
			logger.Error("Unhandled exception in " + operation + " (error report " + orNone(errorReportID) + "): " + message)
			writeJSON(writer, http.StatusInternalServerError, errorReportResponse{
				// Empty only when nothing recorded the failure — a request
				// that arrived before the node finished starting.
				ErrorReportID: errorReportID,
				OccurredAt:    time.Now().UTC().Format(time.RFC3339Nano),
				Domain:        errorreports.DomainInferenceNodes,
				Operation:     operation,
				Error: errorReportResponseError{
					Code:      errorreports.CodeUnexpectedException,
					Message:   message,
					Retryable: true,
					Context:   map[string]string{},
				},
				ExceptionClassName: errorreports.ExceptionClassName(failure),
				Detail:             message,
			})
		}()
		next.ServeHTTP(writer, request)
	})
}

// requestOperation names the failing operation from the method and the
// matched route pattern, falling back to the path when no route matched.
func requestOperation(request *http.Request) string {
	pattern := request.Pattern
	if pattern != "" {
		return fmt.Sprintf("%s %s", request.Method, pattern)
	}
	return fmt.Sprintf("%s %s", request.Method, request.URL.Path)
}

// pathValues collects the ids of the objects the request was about — the
// path values of the matched pattern. They are also what decides whether
// two failures coalesce into one error report.
func pathValues(request *http.Request) map[string]string {
	pattern := request.Pattern
	if pattern == "" {
		return nil
	}
	names := pathValueName.FindAllStringSubmatch(pattern, -1)
	if len(names) == 0 {
		return nil
	}
	values := make(map[string]string, len(names))
	for _, name := range names {
		value := request.PathValue(name[1])
		if value != "" {
			values[name[1]] = value
		}
	}
	if len(values) == 0 {
		return nil
	}
	return values
}

// orNone keeps the log line honest when nothing was recorded.
func orNone(errorReportID string) string {
	if errorReportID == "" {
		return "none"
	}
	return errorReportID
}
