package forecaster

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type chatReplyStub struct {
	status int
	body   string
}

type fakeChatAPI struct {
	t        *testing.T
	replies  []chatReplyStub
	requests []map[string]any
}

func (f *fakeChatAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}
	if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
		f.t.Errorf("Authorization = %q", got)
	}
	body, _ := io.ReadAll(r.Body)
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		f.t.Errorf("request is not JSON: %v", err)
	}
	n := len(f.requests)
	f.requests = append(f.requests, req)
	if n >= len(f.replies) {
		f.t.Errorf("unexpected request #%d", n+1)
		n = len(f.replies) - 1
	}
	w.Header().Set("Content-Type", "application/json")
	if f.replies[n].status != 0 {
		w.WriteHeader(f.replies[n].status)
	}
	io.WriteString(w, f.replies[n].body)
}

func newTestOpenAI(t *testing.T, replies ...chatReplyStub) (*OpenAI, *fakeChatAPI) {
	t.Helper()
	api := &fakeChatAPI{t: t, replies: replies}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	o := NewOpenAI(OpenAIConfig{APIKey: "test-key", Model: "test-model", BaseURL: srv.URL + "/v1/", Effort: "low"})
	o.now = func() time.Time { return time.Date(2026, 11, 29, 22, 10, 0, 0, time.UTC) }
	o.backoff = time.Millisecond
	return o, api
}

const forecastArgs = `{"reasoning":"Forecast highs are near 55F.","estimated_probability":0.2,"settlement_risk":"low","confidence":"medium"}`

func chatCompletion(finish, message string) chatReplyStub {
	return chatReplyStub{body: `{"choices":[{"finish_reason":"` + finish + `","message":` + message + `}],"usage":{"prompt_tokens":900,"completion_tokens":50}}`}
}

func toolCallMessage(name, args string) string {
	quoted, _ := json.Marshal(args)
	return `{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"` + name + `","arguments":` + string(quoted) + `}}]}`
}

func TestOpenAIForecast(t *testing.T) {
	o, api := newTestOpenAI(t, chatCompletion("tool_calls", toolCallMessage(toolName, forecastArgs)))
	f, err := o.Forecast(context.Background(), sampleMarket())
	if err != nil {
		t.Fatal(err)
	}
	if f.Probability != 0.2 || f.SettlementRisk != Low || f.Confidence != Medium || f.Model != "test-model" {
		t.Errorf("forecast = %+v", f)
	}
	if f.InputTokens != 900 || f.OutputTokens != 50 || f.WebSearches != 0 {
		t.Errorf("usage = %d in, %d out, %d searches", f.InputTokens, f.OutputTokens, f.WebSearches)
	}

	req := api.requests[0]
	if req["model"] != "test-model" || req["reasoning_effort"] != "low" {
		t.Errorf("model=%v effort=%v", req["model"], req["reasoning_effort"])
	}
	messages := req["messages"].([]any)
	system := messages[0].(map[string]any)
	user := messages[1].(map[string]any)
	if system["role"] != "system" || user["role"] != "user" {
		t.Fatalf("roles = %v, %v", system["role"], user["role"])
	}
	if text := system["content"].(string); strings.Contains(text, "Use web search") || !strings.Contains(text, "The current time is") {
		t.Errorf("system prompt should have no search guidance and should state the time:\n%s", text)
	}
	if !strings.Contains(user["content"].(string), "KXHIGHNY-26NOV30-T60") {
		t.Error("user message does not describe the market")
	}
	tools := req["tools"].([]any)
	fn := tools[0].(map[string]any)["function"].(map[string]any)
	if len(tools) != 1 || fn["name"] != toolName {
		t.Errorf("tools = %v", tools)
	}
	if choice := req["tool_choice"].(map[string]any)["function"].(map[string]any)["name"]; choice != toolName {
		t.Errorf("tool_choice = %v", req["tool_choice"])
	}
	raw, _ := json.Marshal(req)
	for _, banned := range []string{"yes_ask", "yes_bid", "last_price"} {
		if strings.Contains(string(raw), banned) {
			t.Errorf("request mentions %q", banned)
		}
	}
}

func TestOpenAIAcceptsAJSONMessage(t *testing.T) {
	content, _ := json.Marshal("```json\n" + forecastArgs + "\n```")
	o, _ := newTestOpenAI(t, chatCompletion("stop", `{"role":"assistant","content":`+string(content)+`}`))
	f, err := o.Forecast(context.Background(), sampleMarket())
	if err != nil || f.Probability != 0.2 {
		t.Errorf("forecast = %+v, err = %v", f, err)
	}
}

func TestOpenAIRemindsOnce(t *testing.T) {
	prose := `{"role":"assistant","content":"I think it is unlikely."}`
	o, api := newTestOpenAI(t, chatCompletion("stop", prose), chatCompletion("tool_calls", toolCallMessage(toolName, forecastArgs)))
	f, err := o.Forecast(context.Background(), sampleMarket())
	if err != nil {
		t.Fatal(err)
	}
	if f.InputTokens != 1800 || f.OutputTokens != 100 {
		t.Errorf("usage across turns = %d in, %d out", f.InputTokens, f.OutputTokens)
	}
	messages := api.requests[1]["messages"].([]any)
	if len(messages) != 4 || messages[2].(map[string]any)["content"] != "I think it is unlikely." ||
		!strings.Contains(messages[3].(map[string]any)["content"].(string), toolName) {
		t.Errorf("second request messages = %v", messages[2:])
	}

	o, _ = newTestOpenAI(t, chatCompletion("stop", prose), chatCompletion("stop", prose))
	if f, err = o.Forecast(context.Background(), sampleMarket()); err == nil || f.InputTokens != 1800 {
		t.Errorf("err = %v, billed input = %d; want an error that still reports usage", err, f.InputTokens)
	}
}

func TestOpenAIFailures(t *testing.T) {
	cases := []struct {
		name    string
		replies []chatReplyStub
		want    error
		mention string
	}{
		{"refusal", []chatReplyStub{chatCompletion("stop", `{"role":"assistant","content":null,"refusal":"I can't help with that."}`)}, ErrRefused, ""},
		{"content filter", []chatReplyStub{chatCompletion("content_filter", `{"role":"assistant","content":""}`)}, ErrRefused, ""},
		{"bad key", []chatReplyStub{{401, `{"error":{"message":"Incorrect API key provided"}}`}}, ErrMisconfigured, "AI_API_KEY"},
		{"unknown model", []chatReplyStub{{404, `{"error":"model 'x' not found"}`}}, ErrMisconfigured, "model 'x' not found"},
		{"no tool support", []chatReplyStub{{400, `{"error":{"message":"tools are not supported"}}`}}, ErrMisconfigured, "tool calling"},
		{"not an API", []chatReplyStub{{200, `<html>welcome</html>`}}, ErrMisconfigured, "AI_BASE_URL"},
		{"still overloaded", []chatReplyStub{{503, `busy`}, {503, `busy`}, {503, `busy`}}, ErrUnavailable, "busy"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o, api := newTestOpenAI(t, tc.replies...)
			_, err := o.Forecast(context.Background(), sampleMarket())
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.mention) {
				t.Errorf("err = %v, want %v mentioning %q", err, tc.want, tc.mention)
			}
			if len(api.requests) != len(tc.replies) {
				t.Errorf("made %d requests, want %d", len(api.requests), len(tc.replies))
			}
		})
	}

	t.Run("invalid arguments", func(t *testing.T) {
		o, _ := newTestOpenAI(t, chatCompletion("tool_calls", toolCallMessage(toolName, `{"estimated_probability":7}`)))
		if _, err := o.Forecast(context.Background(), sampleMarket()); err == nil {
			t.Error("expected a validation error")
		}
	})
}

func TestOpenAIRetriesRateLimits(t *testing.T) {
	o, api := newTestOpenAI(t, chatReplyStub{429, `{"error":{"message":"slow down"}}`},
		chatCompletion("tool_calls", toolCallMessage(toolName, forecastArgs)))
	if _, err := o.Forecast(context.Background(), sampleMarket()); err != nil {
		t.Fatal(err)
	}
	if len(api.requests) != 2 {
		t.Errorf("made %d requests, want 2", len(api.requests))
	}
}
