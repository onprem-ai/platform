// The one builder of every operator message this package answers a failure
// with, so the project's message layout cannot drift between the failures
// that use it (the rule: DEVELOPMENT.md, "Error messages: layout, length and
// cropping"): one line saying what failed, Cause: with the reason in
// keywords, Fix: with numbered steps, and Report: with the error report's id
// when one was written.
package controlplane

import (
	"fmt"
	"strings"
)

// messageTextColumn is the column every keyword line's text starts at: the
// Cause:, Fix: and Report: keywords are padded to it and the lines under
// them are indented to it, so an operator scans one block (DEVELOPMENT.md,
// "Error messages: layout, length and cropping").
const messageTextColumn = 9

// keywordLine is one keyword line of the message layout: the keyword padded
// to the text column, then the text.
func keywordLine(keyword, text string) string {
	return fmt.Sprintf("%-*s%s", messageTextColumn, keyword, text)
}

// continuationLine is a line under a keyword line, its text at the same
// column.
func continuationLine(text string) string {
	return strings.Repeat(" ", messageTextColumn) + text
}

// keywordLines lays one keyword's lines out: the first on the keyword's own
// line, the rest indented under it. No lines answer no lines, which is how
// the Report block is left out when no report was written.
func keywordLines(keyword string, lines []string) []string {
	if len(lines) == 0 {
		return nil
	}
	laid := make([]string, len(lines))
	laid[0] = keywordLine(keyword, lines[0])
	for index := 1; index < len(lines); index++ {
		laid[index] = continuationLine(lines[index])
	}
	return laid
}

// ReportBlock lays out the Report lines and the Context line of a message
// that is not in the layout, printed under it: the same keywords and column,
// so every surface names its report the same way.
func ReportBlock(lines []string, context string) string {
	return strings.Join(append(keywordLines("Report:", lines), contextLines(context)...), "\n")
}

// contextLines is the Context line, or none when the message has none.
func contextLines(context string) []string {
	if context == "" {
		return nil
	}
	return []string{keywordLine("Context:", context)}
}

// OperatorMessage is one operator message in the project's layout: What, one
// short sentence saying what failed; Cause, the reason in keywords with the
// original error text kept (its secrets redacted before they enter); Fix,
// the numbered steps, one exact command, path or UI location each, in the
// order the operator takes them; and Report, the error report the failure
// wrote: the path of its file first, then what to do with it, so the surface
// that shows the message also shows the file to send. What, Cause and Fix are always set; Report is
// set only by the command that wrote the report, which re-renders the
// message with it.
type OperatorMessage struct {
	What  string
	Cause []string
	Fix   []string
	// Report holds the path of the error report's file on its first line and
	// what to do with it under it; or, when none could be written, why.
	// Empty until the command that wrote the report fills it.
	Report []string
	// Context is the failure's code, its moment and the machine it happened
	// on, in one line under Report: the text a person copies from the
	// terminal is often all support gets. Set by the same command as Report.
	Context string
}

// Render lays the message out as the lines an operator scans: What on the
// first line, every keyword padded to the text column, every continuation
// line indented to it, the Fix steps numbered from 1, and the Report lines
// only when a report was written. The message is written to stay within the
// 1000 characters an operator message is designed for.
func (m OperatorMessage) Render() string {
	lines := make([]string, 0, len(m.Cause)+len(m.Fix)+len(m.Report)+1)
	lines = append(lines, m.What)
	lines = append(lines, keywordLines("Cause:", m.Cause)...)
	numbered := make([]string, len(m.Fix))
	for index, step := range m.Fix {
		numbered[index] = fmt.Sprintf("%d. %s", index+1, step)
	}
	lines = append(lines, keywordLines("Fix:", numbered)...)
	lines = append(lines, keywordLines("Report:", m.Report)...)
	lines = append(lines, contextLines(m.Context)...)
	return strings.Join(lines, "\n")
}
