package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// maxEmbeddingsAnswerBytes bounds one embeddings answer: 32 vectors of 8192
// floats written as JSON stay far below it.
const maxEmbeddingsAnswerBytes = 64 << 20

// EmbeddingsRequest is one embeddings request: its text inputs, the model's
// full vector (no dimensions), each as a JSON list of floats.
type EmbeddingsRequest struct {
	Model  string
	Inputs []string
}

// EmbeddingsResult is one answered embeddings request.
type EmbeddingsResult struct {
	StartedAt time.Time
	EndedAt   time.Time
	// Vectors is the number of vectors answered; one per input.
	Vectors int
	// VectorDimensions is the length of the first vector.
	VectorDimensions int
	// PromptTokens is the engine's count of every input's tokens; zero
	// unless UsageReported.
	PromptTokens  int
	UsageReported bool
}

// Embed sends one embeddings request and reads its answer to its end. An
// answer with another number of vectors than inputs, or a vector of another
// length than the first, is an error: the engine did not do the work asked.
func (client *Client) Embed(ctx context.Context, request EmbeddingsRequest) (EmbeddingsResult, error) {
	payload, err := json.Marshal(map[string]any{
		"model":           request.Model,
		"input":           request.Inputs,
		"encoding_format": "float",
	})
	if err != nil {
		return EmbeddingsResult{}, fmt.Errorf("could not encode the request: %w", err)
	}
	result := EmbeddingsResult{StartedAt: time.Now()}
	response, err := client.send(ctx, http.MethodPost, "/embeddings", payload)
	if err != nil {
		return EmbeddingsResult{}, err
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxEmbeddingsAnswerBytes+1))
	if err != nil {
		return EmbeddingsResult{}, fmt.Errorf("the answer broke off: %w", err)
	}
	result.EndedAt = time.Now()
	if len(raw) > maxEmbeddingsAnswerBytes {
		return EmbeddingsResult{}, fmt.Errorf("the answer is larger than %d bytes", maxEmbeddingsAnswerBytes)
	}
	var answer struct {
		Data []struct {
			Embedding []json.RawMessage `json:"embedding"`
		} `json:"data"`
		Usage *struct {
			PromptTokens int `json:"prompt_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return EmbeddingsResult{}, fmt.Errorf("the answer is not an embeddings answer (%v): %s", err, crop(string(raw), 200))
	}
	if len(answer.Data) != len(request.Inputs) {
		return EmbeddingsResult{}, fmt.Errorf("the answer holds %d vectors for %d inputs", len(answer.Data), len(request.Inputs))
	}
	result.Vectors = len(answer.Data)
	if result.Vectors > 0 {
		result.VectorDimensions = len(answer.Data[0].Embedding)
		for index, item := range answer.Data {
			if len(item.Embedding) != result.VectorDimensions || len(item.Embedding) == 0 {
				return EmbeddingsResult{}, fmt.Errorf("vector %d has %d values, the first has %d", index, len(item.Embedding), result.VectorDimensions)
			}
		}
	}
	if answer.Usage != nil && answer.Usage.PromptTokens > 0 {
		result.UsageReported = true
		result.PromptTokens = answer.Usage.PromptTokens
	}
	return result, nil
}
