package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAnEmbeddingsRequestAsksForTheFullVectorAsFloatsAndCountsTheAnswer(t *testing.T) {
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/v1/embeddings" || request.Header.Get("Authorization") != "Bearer ___probe___-key" {
			http.Error(writer, "wrong request", http.StatusBadRequest)
			return
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		_, _ = fmt.Fprint(writer, `{"data":[{"embedding":[0.1,0.2,0.3]},{"embedding":[0.4,0.5,0.6]}],"usage":{"prompt_tokens":17,"total_tokens":17}}`)
	}))
	defer server.Close()
	client := &Client{BaseURL: server.URL + "/v1", APIKey: "___probe___-key"}
	result, err := client.Embed(context.Background(), EmbeddingsRequest{Model: "m", Inputs: []string{"a b", "c d"}})
	if err != nil {
		t.Fatal(err)
	}
	if result.Vectors != 2 || result.VectorDimensions != 3 || !result.UsageReported || result.PromptTokens != 17 {
		t.Fatalf("result %+v", result)
	}
	if result.EndedAt.Before(result.StartedAt) {
		t.Fatalf("times %+v", result)
	}
	if body["model"] != "m" || body["encoding_format"] != "float" || len(body["input"].([]any)) != 2 {
		t.Fatalf("body %v", body)
	}
	if _, asked := body["dimensions"]; asked {
		t.Fatalf("the request asked for a shortened vector: %v", body)
	}
}

func TestAnEmbeddingsAnswerThatDidNotDoTheWorkIsAnError(t *testing.T) {
	cases := map[string]struct {
		answer string
		reason string
	}{
		"too few vectors":   {`{"data":[{"embedding":[0.1]}]}`, "1 vectors for 2 inputs"},
		"unequal vectors":   {`{"data":[{"embedding":[0.1,0.2]},{"embedding":[0.1]}]}`, "vector 1 has 1 values"},
		"not an embeddings": {`<html>`, "not an embeddings answer"},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(writer, testCase.answer)
			}))
			defer server.Close()
			_, err := (&Client{BaseURL: server.URL + "/v1"}).Embed(context.Background(), EmbeddingsRequest{Model: "m", Inputs: []string{"a", "b"}})
			if err == nil || !strings.Contains(err.Error(), testCase.reason) {
				t.Fatalf("err %v, want %q", err, testCase.reason)
			}
		})
	}
}

func TestAnEmbeddingsErrorAnswerKeepsItsStatusAndBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, `{"error":{"message":"This model's maximum context length is 512 tokens"}}`, http.StatusBadRequest)
	}))
	defer server.Close()
	_, err := (&Client{BaseURL: server.URL + "/v1"}).Embed(context.Background(), EmbeddingsRequest{Model: "m", Inputs: []string{"a"}})
	var status *StatusError
	if !errors.As(err, &status) || status.StatusCode != http.StatusBadRequest || !strings.Contains(err.Error(), "maximum context length is 512 tokens") {
		t.Fatalf("err %v", err)
	}
}
