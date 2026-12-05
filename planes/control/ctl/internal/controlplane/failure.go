package controlplane

import (
	"errors"
	"fmt"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// Failure is a refusal with its operator wording. Expected failures are ones a
// retry, a setting or a wait resolves: their message names the next step, and
// most write no error report. One that also writes one (AlsoReported) keeps
// what the machine itself saw beside the operator's next step, because a
// person cannot tell from the message whether that step worked: the report of
// a proxy the install refused to save holds what the proxy answered, word for
// word. Unexpected ones are defects or broken promises (a release that does
// not match its record): the program writes an error report for them, and the
// message says to send it.
type Failure struct {
	Code       string
	Message    string
	IsExpected bool
	// AlsoReported marks an expected failure whose reason also becomes an
	// error report: the message names the operator's next step, the report
	// what the machine saw, so support can read the one when the other does
	// not work.
	AlsoReported bool
	// layout is the message in the project's operator-message layout, set by
	// the constructors that take one: the command that answers the failure
	// and writes its error report re-renders the message with the report's
	// id as its Report line, instead of a line after the message. Nil when
	// the message was given as a plain string.
	layout *OperatorMessage
	// Detail is the failure's complete text for support, which the operator
	// message crops: the update job writes it into the update's status
	// (UpdateStatus.Detail), the control plane's error report keeps it. Empty
	// for a failure whose message holds everything.
	Detail string
	// Diagnostics is what the services said when a start did not become
	// healthy; the failure's error report keeps them as files.
	Diagnostics []engine.DiagnosticFile
}

// notHealthyFailure is a start that did not become healthy: an expected
// failure, whose message names the next step, that also writes an error
// report, so that what each service said is kept even after its container is
// replaced. A start the engine said nothing more about keeps a note in its
// report saying why it holds no service logs.
func notHealthyFailure(message string, err error) *Failure {
	diagnostics := startDiagnostics(err)
	if len(diagnostics) == 0 {
		diagnostics = []engine.DiagnosticFile{{
			Name:        "services-not-read.txt",
			Description: "Why this report holds no service logs.",
			Text: fmt.Sprintf("The services' logs were not read: the container engine did not say which service is not healthy.\nThe start's error: %v\n",
				err),
		}}
	}
	return &Failure{
		Code: "control-plane-not-healthy", Message: message, IsExpected: true,
		AlsoReported: true, Diagnostics: diagnostics,
	}
}

// startDiagnostics are the diagnostics a failed start's error carries, nil
// when it carries none.
func startDiagnostics(err error) []engine.DiagnosticFile {
	var notHealthy *engine.NotHealthyError
	if errors.As(err, &notHealthy) {
		return notHealthy.Diagnostics
	}
	return nil
}

func (f *Failure) Error() string { return f.Message }

// Layout answers the failure's message in the project's operator-message
// layout, nil when it was given as a plain string: the command that answers
// the failure re-renders it with the error report's id as its Report line,
// and a message that names this failure inside another message's line takes
// its What line, never its whole layout.
func (f *Failure) Layout() *OperatorMessage { return f.layout }

// Expected is a failure an operator action or a wait resolves.
func Expected(code, message string) *Failure {
	return &Failure{Code: code, Message: message, IsExpected: true}
}

// ExpectedLayout is a failure an operator action or a wait resolves, whose
// message is built in the project's operator-message layout.
func ExpectedLayout(code string, message OperatorMessage) *Failure {
	return &Failure{Code: code, Message: message.Render(), IsExpected: true, layout: &message}
}

// ExpectedAndReported is a failure an operator action or a wait resolves whose
// reason also becomes an error report: the message names the next step, the
// report what the machine saw (issue #348, E2).
func ExpectedAndReported(code, message string) *Failure {
	return &Failure{Code: code, Message: message, IsExpected: true, AlsoReported: true}
}

// ExpectedAndReportedLayout is a failure an operator action or a wait resolves
// whose reason also becomes an error report and whose message is built in the
// project's operator-message layout: the command that answers it writes the
// report first and puts its id into the message's Report line, with the
// report's whereabouts and the command that writes it into a file as the
// lines under it, instead of a line after the message.
func ExpectedAndReportedLayout(code string, message OperatorMessage) *Failure {
	return &Failure{Code: code, Message: message.Render(), IsExpected: true, AlsoReported: true, layout: &message}
}

// Unexpected is a failure nothing the operator does resolves.
func Unexpected(code, message string) *Failure {
	return &Failure{Code: code, Message: message}
}

// UnexpectedLayout is a failure nothing the operator does resolves, whose
// message is built in the project's operator-message layout. detail is the
// complete text the message crops: the update's status carries it to the
// control plane, whose error report keeps it for support.
func UnexpectedLayout(code string, message OperatorMessage, detail string) *Failure {
	return &Failure{Code: code, Message: message.Render(), layout: &message, Detail: detail}
}
