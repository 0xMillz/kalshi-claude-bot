package forecaster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	DefaultOpenAIBaseURL = "https://api.openai.com/v1"

	// openAIMaxTurns allows one reminder if the model answers without
	// calling the tool.
	openAIMaxTurns    = 2
	openAIMaxAttempts = 3
	openAIMaxBody     = 8 << 20
)

type OpenAIConfig struct {
	APIKey string
	Model  string
	// BaseURL is the API root that /chat/completions is appended to.
	BaseURL string
	// Effort is passed as reasoning_effort when set.
	Effort  string
	Timeout time.Duration
}

// OpenAI forecasts through the chat completions API, which OpenAI and many
// other services and local servers implement. It has no web search: the API
// defines none, so the model works from what it already knows.
type OpenAI struct {
	http    *http.Client
	baseURL string
	apiKey  string
	model   string
	effort  string
	timeout time.Duration
	now     func() time.Time
	backoff time.Duration
}

func NewOpenAI(cfg OpenAIConfig) *OpenAI {
	o := &OpenAI{
		http:    &http.Client{},
		baseURL: strings.TrimRight(cfg.BaseURL, "/"),
		apiKey:  cfg.APIKey,
		model:   cfg.Model,
		effort:  cfg.Effort,
		timeout: cfg.Timeout,
		now:     time.Now,
		backoff: 2 * time.Second,
	}
	if o.baseURL == "" {
		o.baseURL = DefaultOpenAIBaseURL
	}
	if o.timeout <= 0 {
		o.timeout = defaultTimeout
	}
	return o
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatResponse struct {
	Choices []struct {
		FinishReason string          `json:"finish_reason"`
		Message      json.RawMessage `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
	} `json:"usage"`
}

type chatReply struct {
	Content   *string `json:"content"`
	Refusal   string  `json:"refusal"`
	ToolCalls []struct {
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

func (o *OpenAI) Forecast(ctx context.Context, market MarketContext) (Forecast, error) {
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()

	now := o.now().UTC()
	messages := []any{
		chatMessage{Role: "system", Content: systemPrompt(false, now)},
		chatMessage{Role: "user", Content: UserPrompt(market, now)},
	}
	request := map[string]any{
		"model": o.model,
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        toolName,
				"description": toolDescription,
				"parameters": map[string]any{
					"type":       "object",
					"properties": forecastProperties,
					"required":   forecastRequired,
				},
			},
		}},
		"tool_choice": map[string]any{"type": "function", "function": map[string]any{"name": toolName}},
	}
	if o.effort != "" {
		request["reasoning_effort"] = o.effort
	}

	var usage struct{ in, out int64 }
	billed := func() Forecast {
		return Forecast{Model: o.model, InputTokens: usage.in, OutputTokens: usage.out}
	}
	for range openAIMaxTurns {
		request["messages"] = messages
		resp, err := o.complete(ctx, request)
		if err != nil {
			return billed(), err
		}
		usage.in += resp.Usage.PromptTokens
		usage.out += resp.Usage.CompletionTokens
		if len(resp.Choices) == 0 {
			return billed(), errors.New("forecaster: response has no choices")
		}
		choice := resp.Choices[0]
		var reply chatReply
		if err := json.Unmarshal(choice.Message, &reply); err != nil {
			return billed(), fmt.Errorf("forecaster: decode response message: %w", err)
		}
		if reply.Refusal != "" || choice.FinishReason == "content_filter" {
			return billed(), ErrRefused
		}

		answer := ""
		for _, call := range reply.ToolCalls {
			if call.Function.Name == toolName {
				answer = call.Function.Arguments
				break
			}
		}
		// Servers that ignore tool_choice return the fields as a JSON
		// message instead.
		if answer == "" && reply.Content != nil {
			answer = jsonObject(*reply.Content)
		}
		if answer != "" {
			f, err := parseForecast([]byte(answer))
			if err != nil {
				return billed(), err
			}
			f.Model = o.model
			f.EvaluatedAt = now
			f.InputTokens, f.OutputTokens = usage.in, usage.out
			return f, nil
		}
		if choice.FinishReason == "length" {
			return billed(), errors.New("forecaster: response hit the model's output limit before a forecast was submitted")
		}
		// The assistant turn is echoed without its tool calls, which
		// would each need a matching tool message.
		said := ""
		if reply.Content != nil {
			said = *reply.Content
		}
		messages = append(messages,
			chatMessage{Role: "assistant", Content: said},
			chatMessage{Role: "user", Content: "Call " + toolName + " now with your final forecast."})
	}
	return billed(), errors.New("forecaster: model did not call " + toolName)
}

// jsonObject returns the outermost {...} in s, or "" if there is none.
func jsonObject(s string) string {
	start, end := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if start < 0 || end < start {
		return ""
	}
	return s[start : end+1]
}

func (o *OpenAI) complete(ctx context.Context, request map[string]any) (chatResponse, error) {
	payload, err := json.Marshal(request)
	if err != nil {
		return chatResponse{}, fmt.Errorf("forecaster: encode request: %w", err)
	}
	var lastErr error
	for attempt := range openAIMaxAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return chatResponse{}, fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
			case <-time.After(o.backoff << (attempt - 1)):
			}
		}
		resp, retry, err := o.post(ctx, payload)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !retry {
			break
		}
	}
	return chatResponse{}, lastErr
}

func (o *OpenAI) post(ctx context.Context, payload []byte) (out chatResponse, retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.baseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return out, false, fmt.Errorf("%w: AI_BASE_URL %q is not a usable URL: %w", ErrMisconfigured, o.baseURL, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if o.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+o.apiKey)
	}
	resp, err := o.http.Do(req)
	if err != nil {
		return out, true, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, openAIMaxBody))
	if err != nil {
		return out, true, fmt.Errorf("%w: read response: %w", ErrUnavailable, err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := json.Unmarshal(body, &out); err != nil {
			return out, false, fmt.Errorf("%w: AI_BASE_URL %q did not return a chat completion: %w", ErrMisconfigured, o.baseURL, err)
		}
		return out, false, nil
	}

	detail := apiErrorMessage(body)
	switch resp.StatusCode {
	case 401, 403:
		return out, false, fmt.Errorf("%w (HTTP %d); check AI_API_KEY: %s", ErrMisconfigured, resp.StatusCode, detail)
	case 404:
		return out, false, fmt.Errorf("%w (HTTP 404); check AI_MODEL and AI_BASE_URL: %s", ErrMisconfigured, detail)
	case 400, 422:
		return out, false, fmt.Errorf("%w (HTTP %d); AI_MODEL may not support tool calling or AI_EFFORT: %s", ErrMisconfigured, resp.StatusCode, detail)
	}
	retry = resp.StatusCode == 429 || resp.StatusCode >= 500
	return out, retry, fmt.Errorf("%w (HTTP %d): %s", ErrUnavailable, resp.StatusCode, detail)
}

// apiErrorMessage reads error.message, falling back to the start of the
// body for servers that report errors as a bare string or as plain text.
func apiErrorMessage(body []byte) string {
	var parsed struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &parsed) == nil && len(parsed.Error) > 0 {
		var obj struct {
			Message string `json:"message"`
		}
		var text string
		switch {
		case json.Unmarshal(parsed.Error, &obj) == nil && obj.Message != "":
			return obj.Message
		case json.Unmarshal(parsed.Error, &text) == nil && text != "":
			return text
		}
	}
	return strings.TrimSpace(string(body[:min(len(body), maxToolErrorDetail)]))
}
