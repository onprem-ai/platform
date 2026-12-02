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

func TestAStreamIsTimedAndCountedFromTheEnginesUsage(t *testing.T) {
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/v1/chat/completions" || request.Header.Get("Authorization") != "Bearer ___probe___-key" {
			http.Error(writer, "wrong request", http.StatusBadRequest)
			return
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		// A role-only delta and an empty one carry no output token.
		_, _ = fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		_, _ = fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"\"}}]}\n\n")
		_, _ = fmt.Fprint(writer, ": a comment line\n\n")
		_, _ = fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"reasoning\":\"thinking\"}}]}\n\n")
		_, _ = fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
		_, _ = fmt.Fprint(writer, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":2}}\n\n")
		_, _ = fmt.Fprint(writer, "data: [DONE]\n\n")
	}))
	defer server.Close()
	client := &Client{BaseURL: server.URL + "/v1/", APIKey: "___probe___-key"}
	result, err := client.Stream(context.Background(), Request{Model: "m", Prompt: "hello", MaxTokens: 2, IgnoreEOS: true})
	if err != nil {
		t.Fatal(err)
	}
	if !result.UsageReported || result.PromptTokens != 7 || result.CompletionTokens != 2 {
		t.Fatalf("result %+v", result)
	}
	if result.FirstTokenAt.IsZero() || result.FirstTokenAt.Before(result.StartedAt) || result.EndedAt.Before(result.FirstTokenAt) {
		t.Fatalf("times %+v", result)
	}
	for key, want := range map[string]any{
		"model": "m", "max_tokens": float64(2), "max_completion_tokens": float64(2),
		"stream": true, "ignore_eos": true,
	} {
		if body[key] != want {
			t.Errorf("the request sent %s = %v, want %v", key, body[key], want)
		}
	}
	if options, _ := body["stream_options"].(map[string]any); options["include_usage"] != true {
		t.Errorf("the request did not ask for usage: %v", body["stream_options"])
	}
}

func TestAnErrorAnswerKeepsItsStatusAndBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, `{"error":{"message":"maximum context length is 4096 tokens"}}`+strings.Repeat("y", 3000), http.StatusBadRequest)
	}))
	defer server.Close()
	_, err := (&Client{BaseURL: server.URL + "/v1"}).Stream(context.Background(), Request{Model: "m", Prompt: "p", MaxTokens: 1})
	var status *StatusError
	if !errors.As(err, &status) || status.StatusCode != http.StatusBadRequest || !status.BodyShortened ||
		!strings.Contains(err.Error(), "maximum context length is 4096 tokens") ||
		!strings.Contains(err.Error(), "answered HTTP 400 Bad Request") {
		t.Fatalf("err %v", err)
	}
}

func TestAnErrorInsideTheStreamFailsTheRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(writer, "data: {\"error\":{\"message\":\"engine stopped\"}}\n\n")
	}))
	defer server.Close()
	_, err := (&Client{BaseURL: server.URL + "/v1"}).Stream(context.Background(), Request{Model: "m", Prompt: "p", MaxTokens: 1})
	if err == nil || !strings.Contains(err.Error(), "engine stopped") {
		t.Fatalf("err %v", err)
	}
}

func TestTheFirstListedModelIsTheModel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(writer, `{"data":[{"id":"qwen3.8-27b"},{"id":"other"}]}`)
	}))
	defer server.Close()
	model, err := (&Client{BaseURL: server.URL + "/v1"}).FirstModel(context.Background())
	if err != nil || model != "qwen3.8-27b" {
		t.Fatalf("model %q, err %v", model, err)
	}
}

func TestAStreamCountsItsOutputEventsAndTheCachedPromptTokens(t *testing.T) {
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		// Two decoding steps of three and two tokens, as a speculating engine streams them.
		_, _ = fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		_, _ = fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"abc\"}}]}\n\n")
		_, _ = fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"de\"},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = fmt.Fprint(writer, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":40,\"completion_tokens\":5,\"prompt_tokens_details\":{\"cached_tokens\":16}}}\n\n")
		_, _ = fmt.Fprint(writer, "data: [DONE]\n\n")
	}))
	defer server.Close()
	result, err := (&Client{BaseURL: server.URL + "/v1"}).Stream(context.Background(), Request{
		Model: "m", Prompt: "p", MaxTokens: 8, CacheSalt: "___probe___-salt",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.OutputEvents != 2 || result.CompletionTokens != 5 || result.FinishReason != "stop" {
		t.Fatalf("result %+v", result)
	}
	if result.CachedPromptTokens == nil || *result.CachedPromptTokens != 16 {
		t.Fatalf("cached prompt tokens %v", result.CachedPromptTokens)
	}
	if body["cache_salt"] != "___probe___-salt" {
		t.Fatalf("the request sent cache_salt %v", body["cache_salt"])
	}
	if _, sent := body["ignore_eos"]; sent {
		t.Fatalf("a request without IgnoreEOS sent ignore_eos")
	}
}

func TestAStreamWithoutCachedTokensReportsNone(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
		_, _ = fmt.Fprint(writer, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1}}\n\n")
		_, _ = fmt.Fprint(writer, "data: [DONE]\n\n")
	}))
	defer server.Close()
	result, err := (&Client{BaseURL: server.URL + "/v1"}).Stream(context.Background(), Request{Model: "m", Prompt: "p", MaxTokens: 1})
	if err != nil || result.CachedPromptTokens != nil {
		t.Fatalf("cached prompt tokens %v, err %v", result.CachedPromptTokens, err)
	}
}
