// Package openai sends requests to an OpenAI-compatible endpoint and times
// them: streamed chat completions (when the request was sent, when its first
// output token arrived, when the stream ended, and the token counts the
// engine reported, stream_options.include_usage) and embeddings (when the
// request was sent and answered, the inputs' token count, the vectors'
// length).
//
// It speaks the protocol directly with net/http rather than through an SDK:
// a measurement needs the raw stream (an SDK's typed delta drops the fields
// engines add for reasoning output) and no hidden retry (a retried request
// would fold into the measured time while it still reports success).
package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// maxErrorBodyCharacters bounds the response body an error keeps.
const maxErrorBodyCharacters = 1000

// maxEventBytes bounds one server-sent event line.
const maxEventBytes = 1 << 20

// outputFields are the delta keys that carry model output. "content" is the
// answer; engines stream reasoning under "reasoning" (vLLM) or
// "reasoning_content" (SGLang, DeepSeek-style servers). The first token on
// any of them is the first output token.
var outputFields = []string{"content", "reasoning", "reasoning_content"}

// Client is one endpoint: its base URL (ending in /v1) and its credentials.
type Client struct {
	BaseURL string
	// APIKey is sent as a bearer token when set.
	APIKey string
	HTTP   *http.Client
}

// Request is one chat completion: a single user message, an answer of at
// most MaxTokens tokens. The message is the text Prompt; or, when ImageURL
// is set, that one image, followed by the text Prompt when there is one.
type Request struct {
	Model     string
	Prompt    string
	MaxTokens int
	// IgnoreEOS asks the engine to generate exactly MaxTokens tokens
	// (vLLM, SGLang): every answer then has the length it asked for.
	IgnoreEOS bool
	// ImageURL is the message's one image, a data URL for a page.
	ImageURL string
	// Temperature and TopP are sent when set; a request without them
	// samples at temperature 1.
	Temperature *float64
	TopP        *float64
	// CacheSalt, when set, is sent as cache_salt: vLLM and SGLang reuse no
	// cached prompt prefix of a request with another salt. An engine that
	// does not know the field ignores it.
	CacheSalt string
	// KeepContent keeps the answer's text in Result.Content: a caller that
	// scores the answer needs it; a caller that only times it does not hold
	// every answer in memory.
	KeepContent bool
}

// Result is one finished request.
type Result struct {
	StartedAt time.Time
	// FirstTokenAt is when the first output token arrived; zero when none
	// did.
	FirstTokenAt time.Time
	EndedAt      time.Time
	// PromptTokens and CompletionTokens are the engine's own counts; zero
	// unless UsageReported.
	PromptTokens     int
	CompletionTokens int
	UsageReported    bool
	// FinishReason is the last finish_reason the stream sent: "length" when
	// the answer stopped at MaxTokens; empty when the engine sent none.
	FinishReason string
	// OutputEvents is the stream events that carried output. An engine
	// streams once per decoding step, so CompletionTokens / OutputEvents is
	// the tokens one step produced: 1 without speculative decoding.
	OutputEvents int
	// CachedPromptTokens is the prompt tokens the engine answered from its
	// prefix cache (usage.prompt_tokens_details.cached_tokens); nil when the
	// engine did not report it.
	CachedPromptTokens *int
	// Content is the answer's text (the stream's "content", without any
	// reasoning); empty unless the request asked to keep it.
	Content string
}

// StatusError is an answer with an HTTP status of 400 or above, with the
// start of its body: the engine's own reason.
type StatusError struct {
	Method     string
	URL        string
	StatusCode int
	Status     string
	// Body is the response body, cropped to maxErrorBodyCharacters.
	Body          string
	BodyShortened bool
}

func (err *StatusError) Error() string {
	body := strings.TrimSpace(err.Body)
	if body == "" {
		body = "(empty response body)"
	}
	if err.BodyShortened {
		body += fmt.Sprintf(" ... (response body shortened to %d characters)", maxErrorBodyCharacters)
	}
	return fmt.Sprintf("%s %s answered HTTP %s: %s", err.Method, err.URL, err.Status, body)
}

// Stream sends one streamed chat completion and reads it to its end.
func (client *Client) Stream(ctx context.Context, request Request) (Result, error) {
	var content any = request.Prompt
	if request.ImageURL != "" {
		parts := []map[string]any{{"type": "image_url", "image_url": map[string]string{"url": request.ImageURL}}}
		if request.Prompt != "" {
			parts = append(parts, map[string]any{"type": "text", "text": request.Prompt})
		}
		content = parts
	}
	temperature := 1.0
	if request.Temperature != nil {
		temperature = *request.Temperature
	}
	body := map[string]any{
		"model":    request.Model,
		"messages": []map[string]any{{"role": "user", "content": content}},
		// Both names: max_tokens for engines that know only the older one.
		"max_tokens":            request.MaxTokens,
		"max_completion_tokens": request.MaxTokens,
		"temperature":           temperature,
		"stream":                true,
		"stream_options":        map[string]bool{"include_usage": true},
	}
	if request.IgnoreEOS {
		body["ignore_eos"] = true
	}
	if request.TopP != nil {
		body["top_p"] = *request.TopP
	}
	if request.CacheSalt != "" {
		body["cache_salt"] = request.CacheSalt
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return Result{}, fmt.Errorf("could not encode the request: %w", err)
	}
	result := Result{StartedAt: time.Now()}
	response, err := client.send(ctx, http.MethodPost, "/chat/completions", payload)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = response.Body.Close() }()

	var answerText strings.Builder
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 64*1024), maxEventBytes)
	for scanner.Scan() {
		data, isData := strings.CutPrefix(scanner.Text(), "data:")
		if !isData {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			break
		}
		var chunk struct {
			Choices []struct {
				Delta        map[string]json.RawMessage `json:"delta"`
				FinishReason *string                    `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens        int `json:"prompt_tokens"`
				CompletionTokens    int `json:"completion_tokens"`
				PromptTokensDetails *struct {
					CachedTokens *int `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			} `json:"usage"`
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return Result{}, fmt.Errorf("the stream sent an event that is not JSON (%v): %s", err, crop(data, 200))
		}
		if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
			return Result{}, fmt.Errorf("the stream sent an error: %s", crop(string(chunk.Error), maxErrorBodyCharacters))
		}
		if chunk.Usage != nil && (chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0) {
			result.UsageReported = true
			result.PromptTokens = chunk.Usage.PromptTokens
			result.CompletionTokens = chunk.Usage.CompletionTokens
			if details := chunk.Usage.PromptTokensDetails; details != nil && details.CachedTokens != nil {
				result.CachedPromptTokens = details.CachedTokens
			}
		}
		if len(chunk.Choices) > 0 && chunk.Choices[0].FinishReason != nil && *chunk.Choices[0].FinishReason != "" {
			result.FinishReason = *chunk.Choices[0].FinishReason
		}
		if len(chunk.Choices) > 0 && carriesOutput(chunk.Choices[0].Delta) {
			if result.FirstTokenAt.IsZero() {
				result.FirstTokenAt = time.Now()
			}
			result.OutputEvents++
		}
		if request.KeepContent && len(chunk.Choices) > 0 {
			var text string
			if raw, ok := chunk.Choices[0].Delta["content"]; ok && json.Unmarshal(raw, &text) == nil {
				answerText.WriteString(text)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return Result{}, fmt.Errorf("the stream broke off: %w", err)
	}
	result.EndedAt = time.Now()
	result.Content = answerText.String()
	return result, nil
}

// FirstModel is the first model the endpoint lists.
func (client *Client) FirstModel(ctx context.Context) (string, error) {
	response, err := client.send(ctx, http.MethodGet, "/models", nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = response.Body.Close() }()
	var models struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(response.Body).Decode(&models); err != nil {
		return "", fmt.Errorf("the model list is not JSON: %w", err)
	}
	if len(models.Data) == 0 || models.Data[0].ID == "" {
		return "", errors.New("the endpoint lists no model")
	}
	return models.Data[0].ID, nil
}

// send makes one request; an answer of 400 or above is a *StatusError.
func (client *Client) send(ctx context.Context, method, path string, payload []byte) (*http.Response, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	request, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(client.BaseURL, "/")+path, body)
	if err != nil {
		return nil, fmt.Errorf("could not build the request: %w", err)
	}
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("Accept", "application/json, text/event-stream")
	if client.APIKey != "" {
		request.Header.Set("Authorization", "Bearer "+client.APIKey)
	}
	httpClient := client.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < http.StatusBadRequest {
		return response, nil
	}
	defer func() { _ = response.Body.Close() }()
	// UTF-8 needs at most 4 bytes per character.
	raw, readErr := io.ReadAll(io.LimitReader(response.Body, maxErrorBodyCharacters*4+1))
	text, shortened := cropped(string(raw), maxErrorBodyCharacters)
	if len(raw) > maxErrorBodyCharacters*4 {
		shortened = true
	}
	if readErr != nil {
		text += fmt.Sprintf(" (reading the rest of the response body failed: %v)", readErr)
	}
	return nil, &StatusError{
		Method:        method,
		URL:           request.URL.Redacted(),
		StatusCode:    response.StatusCode,
		Status:        response.Status,
		Body:          text,
		BodyShortened: shortened,
	}
}

// carriesOutput reports whether a delta holds a non-empty output token.
func carriesOutput(delta map[string]json.RawMessage) bool {
	for _, field := range outputFields {
		raw, present := delta[field]
		if !present {
			continue
		}
		var text string
		if json.Unmarshal(raw, &text) == nil && text != "" {
			return true
		}
	}
	return false
}

func cropped(text string, limit int) (string, bool) {
	if utf8.RuneCountInString(text) <= limit {
		return text, false
	}
	return string([]rune(text)[:limit]), true
}

func crop(text string, limit int) string {
	result, shortened := cropped(text, limit)
	if shortened {
		result += "..."
	}
	return result
}
