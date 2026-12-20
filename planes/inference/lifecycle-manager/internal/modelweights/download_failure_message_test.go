package modelweights

import (
	"fmt"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/providers"
)

// operatorMessageFailure is a source's refusal that is its own operator
// message, as the Hugging Face source's access refusals are.
type operatorMessageFailure struct{ message string }

func (e *operatorMessageFailure) Error() string           { return e.message }
func (e *operatorMessageFailure) Retryable() bool         { return false }
func (e *operatorMessageFailure) OperatorMessage() string { return e.message }

func huggingFaceJob() Job {
	return Job{Source: JobSource{
		Provider: providers.HuggingFace, Repository: "org/repo", Revision: "0123456789abcdef0123456789abcdef01234567",
	}}
}

// A failure that carries its own operator message is shown as it is: not
// as a second message inside the Cause of "Download of ... failed", and
// through every wrapper the transfer puts around it.
func TestAFailureWithItsOwnOperatorMessageIsTheDownloadsMessage(t *testing.T) {
	const own = "Hugging Face refused repository org/repo at commit 0123456.\n" +
		"Cause:   HTTP 401 (restricted)\n" +
		"Fix:     1. On the control plane, enter the token under Configuration → Providers → Hugging Face → Access token.\n" +
		"         2. Retry the download under Downloads."
	wrapped := fmt.Errorf("fetching the Hugging Face snapshot: %w",
		WithFailureEvidence(&operatorMessageFailure{message: own}, map[string]string{"download_source": "hub.example.test"}))

	if got := downloadFailedMessage(huggingFaceJob(), wrapped); got != own {
		t.Fatalf("downloadFailedMessage() =\n%s\nwant the failure's own operator message:\n%s", got, own)
	}
	if isRetryable(wrapped) {
		t.Fatal("the refusal is retried, want it to wait for the operator")
	}
}

func TestAFailuresOwnOperatorMessageIsRedactedAndBounded(t *testing.T) {
	const secret = "hf_probeNotARealToken0123456789abcdef"
	message := downloadFailedMessage(huggingFaceJob(), &operatorMessageFailure{
		message: "Hugging Face refused the file.\nCause:   the hub repeated " + secret + "\nFix:     1. " + strings.Repeat("Read the terms. ", 100),
	})
	if strings.Contains(message, secret) {
		t.Fatalf("message = %q, want the access token redacted", message)
	}
	if len(message) > operatorMessageMaximum || !strings.HasSuffix(message, "...") {
		t.Fatalf("message is %d bytes ending %q, want at most %d and marked as shortened",
			len(message), message[len(message)-10:], operatorMessageMaximum)
	}
}

// Every other failure keeps the download's own sentence with the failure
// as its cause.
func TestAFailureWithoutAnOperatorMessageIsTheCauseOfTheDownloadsMessage(t *testing.T) {
	got := downloadFailedMessage(huggingFaceJob(), &transferError{Message: "storage returned HTTP 404", HTTPStatus: 404})
	want := "Download of org/repo from the Hugging Face repository org/repo failed.\nCause: storage returned HTTP 404"
	if got != want {
		t.Fatalf("downloadFailedMessage() = %q, want %q", got, want)
	}
}
