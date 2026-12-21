package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/telemetry"
)

// newMetricsAnswerWatch makes the node say when its metrics are prepared too
// late for the scrape that asked for them: one log line and one error report
// when a streak of late answers starts, one log line when it ends. The
// samples of a late answer are lost, so the control plane's charts and
// alerts hold a gap for as long as the streak lasts.
func newMetricsAnswerWatch(logger *slog.Logger) *telemetry.LateAnswerWatch {
	return telemetry.NewLateAnswerWatch(telemetry.ScrapeInterval,
		func(limit time.Duration) {
			failure := fmt.Errorf(
				"this inference node did not prepare its metrics within the %s its metrics collection waits for them; "+
					"every metric of this node is missing in the control plane while this lasts, and the node says "+
					"when its metrics are in time again", limit)
			errorReportID := errorreports.RecordUnexpectedException(context.Background(), failure, errorreports.Site{
				Domain:    errorreports.DomainInferenceNodes,
				Operation: "metrics exposition",
			})
			logger.Error("this inference node's metrics are late; an error report has been generated",
				"error", failure.Error(), "error_report_id", errorReportID)
		},
		func(lateAnswers int, lasted time.Duration) {
			logger.Info("this inference node's metrics are in time again",
				"late_answers", lateAnswers, "lasted_seconds", lasted.Seconds())
		})
}
