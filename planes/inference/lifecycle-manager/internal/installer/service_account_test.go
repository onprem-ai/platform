package installer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestAStepFailureKeepsItsClassificationAndItsCompleteReason(t *testing.T) {
	handlers := map[string]StepHandler{
		"refuse": func(context.Context, []byte, io.Writer) (any, error) {
			return nil, expected("join-token-unknown", "the control plane does not know this join token. Copy a fresh command.")
		},
	}
	classify := func(err error) *StepFailure {
		var failure *Failure
		if errors.As(err, &failure) {
			return &StepFailure{Kind: StepFailureKindInstaller, Code: failure.Code, Message: failure.Message, Expected: failure.Expected}
		}
		return nil
	}
	envelope := ExecuteStep(context.Background(), "refuse", nil, io.Discard, handlers, classify)
	_, err := envelope.Answer()
	var failure *StepFailure
	if !errors.As(err, &failure) || failure.Step != "refuse" || !failure.Expected || failure.Code != "join-token-unknown" ||
		failure.Message != "the control plane does not know this join token. Copy a fresh command." {
		t.Fatalf("the failure = %+v, want the step's own classification and words", failure)
	}
	envelope = ExecuteStep(context.Background(), "no-such-step", nil, io.Discard, handlers, classify)
	if _, err := envelope.Answer(); err == nil || !strings.Contains(err.Error(), `no step named "no-such-step"`) {
		t.Fatalf("an unknown step = %v", err)
	}
}

func TestAStepThatDiesWithoutAResultIsADefectCarryingWhatItPrinted(t *testing.T) {
	_, err := decodeStepEnvelope("install-release", "onprem-ai", nil, nil, errors.New("signal: killed"), "fatal error: out of memory\n")
	if err == nil || !strings.Contains(err.Error(), "install-release") || !strings.Contains(err.Error(), "signal: killed") ||
		!strings.Contains(err.Error(), "out of memory") {
		t.Fatalf("err = %v", err)
	}
	var failure *StepFailure
	if errors.As(err, &failure) {
		t.Fatal("a step that died is not one of its own classified failures")
	}
	result, err := decodeStepEnvelope("join", "onprem-ai", []byte(`{"result":{"inference_node_id":"x"}}`), nil, nil, "")
	if err != nil || string(result) != `{"inference_node_id":"x"}` {
		t.Fatalf("result = %s, %v", result, err)
	}
}

func TestTheStepEnvironmentKeepsOnlyWhatAStepNeeds(t *testing.T) {
	environment := trimmedEnvironment(func(name string) string {
		return map[string]string{"HTTPS_PROXY": "http://proxy.example:3128", "JOIN_TOKEN": "___probe___secret", "LD_PRELOAD": "/tmp/x.so"}[name]
	}, "/")
	joined := strings.Join(environment, "\n")
	if !strings.Contains(joined, "HTTPS_PROXY=http://proxy.example:3128") || strings.Contains(joined, "___probe___secret") ||
		strings.Contains(joined, "LD_PRELOAD") || !strings.Contains(joined, "HOME=/") {
		t.Fatalf("environment = %v", environment)
	}
}

// recordingAccount answers one step and records what it was given.
type recordingAccount struct {
	step  string
	input []byte
}

func (r *recordingAccount) RunStep(_ context.Context, step string, input []byte, _, _ io.Writer) ([]byte, error) {
	r.step, r.input = step, input
	return []byte(`{"inference_node_id":"___probe___node"}`), nil
}

func TestAsServiceAccountPassesTheInputOnStdinAndDecodesTheResult(t *testing.T) {
	account := &recordingAccount{}
	layout, _ := LayoutFor("linux")
	install, err := New(layout, Dependencies{Runner: newFakeRunner(), ServiceAccount: account})
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		InferenceNodeID string `json:"inference_node_id"`
	}
	if err := install.AsServiceAccount(context.Background(), "join", map[string]string{"join_token": "___probe___token"}, &result, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if account.step != "join" || !strings.Contains(string(account.input), "___probe___token") || result.InferenceNodeID != "___probe___node" {
		t.Fatalf("step %q input %s result %+v", account.step, account.input, result)
	}
}
