package controlplane

import (
	"fmt"
	"strings"
	"testing"
)

// TestOperatorMessageRenderLaysTheMessageOutInKeywordLines pins the one
// layout every operator message uses, through the one builder that renders
// it (DEVELOPMENT.md, "Error messages: layout, length and cropping"): a
// first line saying what failed, Cause: with the reason in keywords and its
// continuation lines indented to the same column, Fix: with the steps
// numbered from 1, and Report: with the error report's id and the lines
// under it that say where the report is and how to send it.
func TestOperatorMessageRenderLaysTheMessageOutInKeywordLines(t *testing.T) {
	for name, scenario := range map[string]struct {
		message OperatorMessage
		want    string
	}{
		"one cause line and one fix step, no report": {
			OperatorMessage{
				What:  "Docker could not reach platform.registry.onprem.ai.",
				Cause: []string{"connection reset by peer"},
				Fix:   []string{"Run the install again."},
			},
			"Docker could not reach platform.registry.onprem.ai.\n" +
				"Cause:   connection reset by peer\n" +
				"Fix:     1. Run the install again.",
		},
		"several cause lines and fix steps, with the report and the lines under it": {
			OperatorMessage{
				What: "The control plane could not reach its proxy server at http://[REDACTED]@10.0.0.9:3128 on the way to get.onprem.ai.",
				Cause: []string{
					"dial tcp 10.0.0.9:3128: connect: connection refused",
					"Nothing was changed and nothing was saved.",
				},
				Fix: []string{
					"Check that the setting HTTPS_PROXY names the proxy this network uses and that the proxy is running",
					"Run sudo onprem-ai-ctl install again",
				},
				Report: []string{
					"/root/.local/state/onprem-ai/error-reports/error-report-er-7f3a21.zip",
					"send this file to support",
				},
				Context: "proxy-not-reachable, 2026-12-29 09:00:12 UTC, onprem-ai-ctl 5.10.9-rc.2, Rocky Linux 10.1 x86_64, podman 5.4.0, SELinux enforcing, as root",
			},
			"The control plane could not reach its proxy server at http://[REDACTED]@10.0.0.9:3128 on the way to get.onprem.ai.\n" +
				"Cause:   dial tcp 10.0.0.9:3128: connect: connection refused\n" +
				"         Nothing was changed and nothing was saved.\n" +
				"Fix:     1. Check that the setting HTTPS_PROXY names the proxy this network uses and that the proxy is running\n" +
				"         2. Run sudo onprem-ai-ctl install again\n" +
				"Report:  /root/.local/state/onprem-ai/error-reports/error-report-er-7f3a21.zip\n" +
				"         send this file to support\n" +
				"Context: proxy-not-reachable, 2026-12-29 09:00:12 UTC, onprem-ai-ctl 5.10.9-rc.2, Rocky Linux 10.1 x86_64, podman 5.4.0, SELinux enforcing, as root",
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := scenario.message.Render(); got != scenario.want {
				t.Errorf("Render laid out:\n%s\nwant:\n%s", got, scenario.want)
			}
		})
	}
}

// TestOperatorMessageRenderPrintsTheReportLineOnlyWhenAReportWasWritten pins
// the layout's one conditional line: the Report line appears with the error
// report's id when the failure kept one, and not at all when it kept none.
func TestOperatorMessageRenderPrintsTheReportLineOnlyWhenAReportWasWritten(t *testing.T) {
	message := OperatorMessage{
		What:   "The install could not read the release manifest.",
		Cause:  []string{"connection refused"},
		Fix:    []string{"Run sudo onprem-ai-ctl install again"},
		Report: []string{"er-7f3a21"},
	}
	if got := message.Render(); !strings.Contains(got, "Report:  er-7f3a21") {
		t.Errorf("a written report is not named on the message's Report line:\n%s", got)
	}
	withoutReport := message
	withoutReport.Report = nil
	if got := withoutReport.Render(); strings.Contains(got, "Report:") {
		t.Errorf("no report was written, the message still carries a Report line:\n%s", got)
	}
}

// assertOperatorMessageLayout pins the project's message layout on one
// message (DEVELOPMENT.md, "Error messages: layout, length and cropping"):
// a first line that says what failed, Cause: with the reason, Fix: with the
// steps numbered in order, Report: only when a report was written, nothing
// beyond them, and the whole message within the 1000 characters an operator
// message is written for. It answers whether the message names a report.
func assertOperatorMessageLayout(t *testing.T, message string) (reports bool) {
	t.Helper()
	if len(message) > 1000 {
		t.Errorf("the message is %d characters, over the 1000 an operator message is written for:\n%s", len(message), message)
	}
	lines := strings.Split(message, "\n")
	if len(lines) < 3 || lines[0] == "" || strings.TrimSpace(lines[0]) != lines[0] {
		t.Fatalf("the first line must say what failed in one short sentence:\n%s", message)
	}
	cause, rest := messageKeywordBlock(lines[1:], "Cause:")
	if len(cause) == 0 {
		t.Fatalf("the message has no Cause line:\n%s", message)
	}
	fix, rest := messageKeywordBlock(rest, "Fix:")
	if len(fix) == 0 {
		t.Fatalf("the message has no Fix steps:\n%s", message)
	}
	for index, step := range fix {
		if !strings.HasPrefix(step, fmt.Sprintf("%d. ", index+1)) {
			t.Errorf("the Fix steps are not numbered in order; step %d is %q", index+1, step)
		}
	}
	report, rest := messageKeywordBlock(rest, "Report:")
	if len(rest) != 0 {
		t.Errorf("the message holds lines beyond the layout: %v", rest)
	}
	return len(report) > 0
}

// messageKeywordBlock reads one keyword's lines off the front of a message's
// lines: the keyword's own line, then the lines indented to the text column.
// It answers the block's text lines and the lines beyond it; no block is
// found when the first line does not carry the keyword.
func messageKeywordBlock(lines []string, keyword string) (text, rest []string) {
	if len(lines) == 0 || !strings.HasPrefix(lines[0], keywordLine(keyword, "")) {
		return nil, lines
	}
	text = append(text, strings.TrimPrefix(lines[0], keywordLine(keyword, "")))
	for _, line := range lines[1:] {
		if !strings.HasPrefix(line, continuationLine("")) {
			return text, lines[len(text):]
		}
		text = append(text, strings.TrimPrefix(line, continuationLine("")))
	}
	return text, nil
}
