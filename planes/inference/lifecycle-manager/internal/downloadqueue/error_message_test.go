package downloadqueue

import (
	"strings"
	"testing"
)

// A download's message is stored whole up to the operator message length:
// the cause at its end was once cut at 500 characters on a retrying job and
// in the error history, while a failed job kept 1000.
func TestARetryingJobKeepsItsWholeMessage(t *testing.T) {
	store := openTestStore(t)
	job, err := store.Enqueue(onpremAiSource("___probe___model"), "/weights/onprem-ai/___probe___model")
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := store.Claim("___probe___worker", 120)
	if err != nil {
		t.Fatal(err)
	}
	message := "Download of ___probe___model from the model storage failed; the inference node retries it on its own.\nCause: " +
		strings.Repeat("x", 800) + " the actionable end"
	if len(message) > errorMessageLimit {
		t.Fatalf("the test message is %d characters, want at most %d", len(message), errorMessageLimit)
	}
	if err := store.RecordError(job.ID, token, nil, nil, "DownloadError", message, true, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.ScheduleRetry(job.ID, token, 0, "download-failed", message); err != nil {
		t.Fatal(err)
	}
	retrying, err := store.Get(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if retrying.ErrorMessage == nil || *retrying.ErrorMessage != message {
		t.Fatalf("the retrying job's message = %v, want the whole message", retrying.ErrorMessage)
	}
	history, err := store.Errors(job.ID)
	if err != nil || len(history) != 1 {
		t.Fatalf("the error history = %v (%v), want the one error", history, err)
	}
	if history[0].Message != message {
		t.Fatalf("the error history's message = %q, want the whole message", history[0].Message)
	}
}
