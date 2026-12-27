// Package operatormessage lays an operator message out in its keyword lines
// (DEVELOPMENT.md, "Error messages: layout, length and cropping"): one line
// saying what failed, then Cause:, any further keyword lines, the numbered
// Fix: steps and Report:, each keyword in a column of its own and the text
// aligned after it:
//
//	Docker could not reach platform.registry.onprem.ai.
//	Cause:   connection reset by peer
//	         Docker has no proxy.
//	Fix:     1. Set Docker's proxy in /etc/systemd/system/docker.service.d/http-proxy.conf
//	         2. systemctl restart docker
//	Report:  er-7f3a21
//
// It is the inference node's one renderer of that layout: the CLI, the
// installer, error report messages and the node's refusals all build a
// Message and render it here.
package operatormessage

import (
	"strconv"
	"strings"
)

// keywordColumn is the width of the keyword column: "Report:" and one
// space more than the longest of the fixed keywords, so their text aligns.
const keywordColumn = 9

// ConfigApplyCommand is the command that applies an edit of the inference
// node's configuration file: every message that asks for an edit ends with it.
const ConfigApplyCommand = "sudo onprem-ai-node config apply"

// Message is one operator message in the layout's parts.
type Message struct {
	// What says what failed, in one short sentence.
	What string `json:"what"`
	// Cause is the reason in keywords, one line each.
	Cause []string `json:"cause"`
	// details are further keyword lines between Cause: and Fix:, in order,
	// added with WithDetail.
	details []detail
	// Fix is the steps, numbered when rendered: one action or one exact
	// command each.
	Fix []string `json:"fix"`
	// Report is the error report id, when a report was written.
	Report string `json:"report,omitempty"`
}

// detail is one further keyword line: "Setting: vm.panic_on_oom = 1".
type detail struct {
	keyword string
	text    string
}

// WithDetail adds a keyword line, when it has text.
func (m Message) WithDetail(keyword, text string) Message {
	if text == "" {
		return m
	}
	m.details = append(append([]detail{}, m.details...), detail{keyword: keyword, text: text})
	return m
}

// WithFix adds fix steps after the ones the message has.
func (m Message) WithFix(steps ...string) Message {
	m.Fix = append(append([]string{}, m.Fix...), steps...)
	return m
}

// String is the message in its lines.
func (m Message) String() string {
	return strings.Join(m.Lines(""), "\n")
}

// Lines is the message in its lines, the first one after prefix and every
// further one indented by prefix's width, so a message nests under a label
// ("Config file: ...").
func (m Message) Lines(prefix string) []string {
	indent := strings.Repeat(" ", len(prefix))
	lines := []string{prefix + m.What}
	add := func(keyword string, texts []string) {
		for index, text := range texts {
			label := strings.Repeat(" ", keywordColumn)
			if index == 0 {
				label = keywordLabel(keyword)
			}
			lines = append(lines, indent+label+text)
		}
	}
	add("Cause", m.Cause)
	for _, line := range m.details {
		add(line.keyword, []string{line.text})
	}
	steps := make([]string, 0, len(m.Fix))
	for index, step := range m.Fix {
		steps = append(steps, strconv.Itoa(index+1)+". "+step)
	}
	add("Fix", steps)
	if m.Report != "" {
		add("Report", []string{m.Report})
	}
	return lines
}

// keywordLabel is "Keyword:" padded to the keyword column; a keyword too
// long for the column is followed by one space.
func keywordLabel(keyword string) string {
	label := keyword + ":"
	if len(label) >= keywordColumn {
		return label + " "
	}
	return label + strings.Repeat(" ", keywordColumn-len(label))
}
