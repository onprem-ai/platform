package openai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func decisionServer(t *testing.T, answer string, bodies *[]map[string]any) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/v1/decisions" {
			t.Errorf("path %s", request.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if bodies != nil {
			*bodies = append(*bodies, body)
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(answer))
	}))
	t.Cleanup(server.Close)
	return &Client{BaseURL: server.URL + "/v1"}
}

func TestADecisionRequestSendsOneQuestionAboutItsInputAndReadsAPredicate(t *testing.T) {
	var bodies []map[string]any
	client := decisionServer(t, `{"model":"m","answers":[{"type":"predicate","probability":0.82}],"usage":{"input_tokens":61,"output_tokens":1}}`, &bodies)
	question := json.RawMessage(`{"type":"predicate","instructions":"Is the prompt unsafe?"}`)
	result, err := client.Decide(context.Background(), DecisionRequest{Model: "m", Input: `{"user_prompt":"hello"}`, Question: question})
	if err != nil {
		t.Fatal(err)
	}
	if result.AnswerType != DecisionAnswerPredicate || result.Probability != 0.82 || !result.UsageReported || result.InputTokens != 61 {
		t.Fatalf("result %+v", result)
	}
	if result.EndedAt.Before(result.StartedAt) {
		t.Fatalf("ended %s before it started %s", result.EndedAt, result.StartedAt)
	}
	body := bodies[0]
	questions := body["questions"].([]any)
	if body["model"] != "m" || body["input"] != `{"user_prompt":"hello"}` || len(questions) != 1 ||
		questions[0].(map[string]any)["instructions"] != "Is the prompt unsafe?" {
		t.Fatalf("request %v", body)
	}
}

func TestADecisionRequestWithAnImageSendsItAfterTheTextInOneUserMessage(t *testing.T) {
	var bodies []map[string]any
	client := decisionServer(t, `{"answers":[{"type":"predicate","probability":0.1}]}`, &bodies)
	_, err := client.Decide(context.Background(), DecisionRequest{
		Model: "m", Input: "what is shown", ImageURL: "data:image/png;base64,AAAA",
		Question: json.RawMessage(`{"type":"predicate","instructions":"Is it a cat?"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	message := bodies[0]["input"].([]any)[0].(map[string]any)
	content := message["content"].([]any)
	text, image := content[0].(map[string]any), content[1].(map[string]any)
	if message["role"] != "user" || text["type"] != "input_text" || text["text"] != "what is shown" ||
		image["type"] != "input_image" || image["image_url"] != "data:image/png;base64,AAAA" {
		t.Fatalf("input %v", bodies[0]["input"])
	}
}

func TestAChoiceAnswerCarriesItsSelectedValueAndThatValuesProbability(t *testing.T) {
	client := decisionServer(t, `{"answers":[{"type":"choice","choice":"billing","confidence":0.93,"probabilities":[`+
		`{"value":"shipping","probability":0.05},{"value":"billing","probability":0.95}]}]}`, nil)
	result, err := client.Decide(context.Background(), DecisionRequest{Model: "m", Input: "x", Question: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if result.AnswerType != DecisionAnswerChoice || result.Choice != "billing" || !result.ChoiceIsString ||
		!result.ChoiceProbabilityKnown || result.ChoiceProbability != 0.95 || result.UsageReported {
		t.Fatalf("result %+v", result)
	}
}

func TestABooleanChoiceValueIsKeptApartFromTheSameText(t *testing.T) {
	client := decisionServer(t, `{"answers":[{"type":"choice","choice":true,"probabilities":[`+
		`{"value":"true","probability":0.4},{"value":true,"probability":0.6}]}]}`, nil)
	result, err := client.Decide(context.Background(), DecisionRequest{Model: "m", Input: "x", Question: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if result.Choice != "true" || result.ChoiceIsString || result.ChoiceProbability != 0.6 {
		t.Fatalf("result %+v", result)
	}
}

func TestARefusalIsAnAnswerNotAnError(t *testing.T) {
	client := decisionServer(t, `{"answers":[{"type":"refusal","name":null}]}`, nil)
	result, err := client.Decide(context.Background(), DecisionRequest{Model: "m", Input: "x", Question: json.RawMessage(`{}`)})
	if err != nil || result.AnswerType != DecisionAnswerRefusal {
		t.Fatalf("result %+v, error %v", result, err)
	}
}

func TestADecisionAnswerThatDidNotDoTheWorkIsAnError(t *testing.T) {
	answers := map[string]string{
		"not JSON":                    `<html>`,
		"no answer":                   `{"answers":[]}`,
		"two answers":                 `{"answers":[{"type":"predicate","probability":0.5},{"type":"predicate","probability":0.5}]}`,
		"a predicate with no number":  `{"answers":[{"type":"predicate"}]}`,
		"a probability above 1":       `{"answers":[{"type":"predicate","probability":1.4}]}`,
		"a choice with no selection":  `{"answers":[{"type":"choice","probabilities":[]}]}`,
		"a choice selecting a number": `{"answers":[{"type":"choice","choice":3}]}`,
		"an unknown answer type":      `{"answers":[{"type":"ranking"}]}`,
	}
	for name, answer := range answers {
		client := decisionServer(t, answer, nil)
		if _, err := client.Decide(context.Background(), DecisionRequest{Model: "m", Input: "x", Question: json.RawMessage(`{}`)}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestADecisionErrorAnswerKeepsItsStatusAndBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, `{"error":{"message":"a choice has at most 16 values, this one has 77"}}`, http.StatusBadRequest)
	}))
	defer server.Close()
	client := &Client{BaseURL: server.URL + "/v1"}
	_, err := client.Decide(context.Background(), DecisionRequest{Model: "m", Input: "x", Question: json.RawMessage(`{}`)})
	var status *StatusError
	if !errors.As(err, &status) || status.StatusCode != http.StatusBadRequest || !strings.Contains(err.Error(), "at most 16 values") {
		t.Fatalf("error %v", err)
	}
}
