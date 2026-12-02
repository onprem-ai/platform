package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// maxDecisionAnswerBytes bounds one decisions answer: one answer with the
// probability of every option stays far below it.
const maxDecisionAnswerBytes = 4 << 20

// The answer types of the Decisions API.
const (
	DecisionAnswerPredicate = "predicate"
	DecisionAnswerChoice    = "choice"
	DecisionAnswerScore     = "score"
	DecisionAnswerRefusal   = "refusal"
)

// DecisionRequest is one request of the OpenAI Decisions API
// (POST /v1/decisions) with one question: the input the question is about
// (its text and, when ImageURL is set, one image after it) and the question
// as the API takes it (a predicate or a choice object).
type DecisionRequest struct {
	Model string
	Input string
	// ImageURL is the input's one image, a data URL.
	ImageURL string
	// Question is the question object, sent as it is.
	Question json.RawMessage
}

// DecisionResult is one answered decision.
type DecisionResult struct {
	StartedAt time.Time
	EndedAt   time.Time
	// AnswerType is the answer's type: predicate, choice, score or refusal.
	AnswerType string
	// Probability is a predicate's probability that its statement is true.
	Probability float64
	// Choice is a choice's selected value; ChoiceIsString is false when the
	// selected value is a boolean (Choice is then "true" or "false").
	Choice         string
	ChoiceIsString bool
	// ChoiceProbability is the probability of the selected value, read from
	// the answer's probabilities; false when the answer does not list it.
	ChoiceProbability      float64
	ChoiceProbabilityKnown bool
	// InputTokens is the engine's count of the request's tokens; zero
	// unless UsageReported.
	InputTokens   int
	UsageReported bool
}

// Decide sends one decision request and reads its answer to its end. An
// answer that does not hold exactly one answer, or whose answer lacks what
// its type promises, is an error: the engine did not do the work asked. A
// refusal is an answer, not an error.
func (client *Client) Decide(ctx context.Context, request DecisionRequest) (DecisionResult, error) {
	var input any = request.Input
	if request.ImageURL != "" {
		input = []map[string]any{{
			"role": "user",
			"content": []map[string]any{
				{"type": "input_text", "text": request.Input},
				{"type": "input_image", "image_url": request.ImageURL},
			},
		}}
	}
	payload, err := json.Marshal(map[string]any{
		"model":     request.Model,
		"input":     input,
		"questions": []json.RawMessage{request.Question},
	})
	if err != nil {
		return DecisionResult{}, fmt.Errorf("could not encode the request: %w", err)
	}
	result := DecisionResult{StartedAt: time.Now()}
	response, err := client.send(ctx, http.MethodPost, "/decisions", payload)
	if err != nil {
		return DecisionResult{}, err
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxDecisionAnswerBytes+1))
	if err != nil {
		return DecisionResult{}, fmt.Errorf("the answer broke off: %w", err)
	}
	result.EndedAt = time.Now()
	if len(raw) > maxDecisionAnswerBytes {
		return DecisionResult{}, fmt.Errorf("the answer is larger than %d bytes", maxDecisionAnswerBytes)
	}
	var answer struct {
		Answers []struct {
			Type          string          `json:"type"`
			Probability   *float64        `json:"probability"`
			Choice        json.RawMessage `json:"choice"`
			Probabilities []struct {
				Value       json.RawMessage `json:"value"`
				Probability *float64        `json:"probability"`
			} `json:"probabilities"`
		} `json:"answers"`
		Usage *struct {
			InputTokens int `json:"input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return DecisionResult{}, fmt.Errorf("the answer is not a decisions answer (%v): %s", err, crop(string(raw), 200))
	}
	if len(answer.Answers) != 1 {
		return DecisionResult{}, fmt.Errorf("the answer holds %d answers for 1 question: %s", len(answer.Answers), crop(string(raw), 200))
	}
	first := answer.Answers[0]
	result.AnswerType = first.Type
	switch first.Type {
	case DecisionAnswerPredicate:
		if first.Probability == nil || *first.Probability < 0 || *first.Probability > 1 {
			return DecisionResult{}, fmt.Errorf("the predicate answer has no probability from 0 to 1: %s", crop(string(raw), 200))
		}
		result.Probability = *first.Probability
	case DecisionAnswerChoice:
		choice, isString, err := choiceValue(first.Choice)
		if err != nil {
			return DecisionResult{}, fmt.Errorf("the choice answer has no selected value (%v): %s", err, crop(string(raw), 200))
		}
		result.Choice, result.ChoiceIsString = choice, isString
		for _, option := range first.Probabilities {
			value, optionIsString, err := choiceValue(option.Value)
			if err != nil || option.Probability == nil {
				continue
			}
			if value == choice && optionIsString == isString {
				result.ChoiceProbability, result.ChoiceProbabilityKnown = *option.Probability, true
				break
			}
		}
	case DecisionAnswerScore, DecisionAnswerRefusal:
	default:
		return DecisionResult{}, fmt.Errorf("the answer has the unknown type %q: %s", first.Type, crop(string(raw), 200))
	}
	if answer.Usage != nil && answer.Usage.InputTokens > 0 {
		result.UsageReported = true
		result.InputTokens = answer.Usage.InputTokens
	}
	return result, nil
}

// choiceValue reads a choice value: a JSON string, or a JSON boolean written
// as "true" or "false" with isString false (the API keeps the two apart).
func choiceValue(raw json.RawMessage) (value string, isString bool, err error) {
	if len(raw) == 0 {
		return "", false, fmt.Errorf("it is absent")
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text, true, nil
	}
	var flag bool
	if err := json.Unmarshal(raw, &flag); err == nil {
		if flag {
			return "true", false, nil
		}
		return "false", false, nil
	}
	return "", false, fmt.Errorf("%s is neither a string nor a boolean", crop(string(raw), 80))
}
