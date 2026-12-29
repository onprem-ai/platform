package controlplane

import (
	"errors"
	"fmt"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// Failure is a refusal with its operator wording. Expected failures are ones a
// retry, a setting or a wait resolves: their message names the next step.
// Unexpected ones are defects or broken promises (a release that does not
// match its record). Both write an error report, and the message names its
// file: the person who cannot get past a refusal sends that file, and support
// sees what the machine saw.
type Failure struct {
	Code       string
	Message    string
	IsExpected bool
	// layout is the message in the project's operator-message layout, set by
	// the constructors that take one: the command that answers the failure
	// and writes its error report re-renders the message with the report's
	// id as its Report line, instead of a line after the message. Nil when
	// the message was given as a plain string.
	layout *OperatorMessage
	// Diagnostics is what the services said when a start did not become
	// healthy; the failure's error report keeps them as files.
	Diagnostics []engine.DiagnosticFile
}

// notHealthyFailure is a start that did not become healthy: an expected
// failure, whose message names the next step and whose error report keeps
// what each service said even after its container is replaced. A start the engine said nothing more about keeps a note in its
// report saying why it holds no service logs.
func notHealthyFailure(message string, err error) *Failure {
	return &Failure{
		Code: "control-plane-not-healthy", Message: message, IsExpected: true,
		Diagnostics: notHealthyDiagnostics(err),
	}
}

func notHealthyDiagnostics(err error) []engine.DiagnosticFile {
	if diagnostics := startDiagnostics(err); len(diagnostics) > 0 {
		return diagnostics
	}
	return []engine.DiagnosticFile{{
		Name:        "services-not-read.txt",
		Description: "Why this report holds no service logs.",
		Text: fmt.Sprintf("The services' logs were not read: the container engine did not say which service is not healthy.\nThe start's error: %v\n",
			err),
	}}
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

// Unexpected is a failure nothing the operator does resolves.
func Unexpected(code, message string) *Failure {
	return &Failure{Code: code, Message: message}
}
