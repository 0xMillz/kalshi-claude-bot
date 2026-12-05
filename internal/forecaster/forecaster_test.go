package forecaster

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseForecast(t *testing.T) {
	f, err := parseForecast([]byte(`{"reasoning":" Rules require a close above 60. ","estimated_probability":0.62,"settlement_risk":"Low","confidence":"medium"}`))
	if err != nil {
		t.Fatal(err)
	}
	if f.Probability != 0.62 || f.SettlementRisk != Low || f.Confidence != Medium || f.Reasoning != "Rules require a close above 60." {
		t.Errorf("forecast = %+v", f)
	}
}

func TestParseForecastClampsToTradableRange(t *testing.T) {
	for in, want := range map[string]float64{"0": 0.01, "0.001": 0.01, "1": 0.99, "0.999": 0.99, "0.5": 0.5} {
		f, err := parseForecast([]byte(`{"reasoning":"r","estimated_probability":` + in + `,"settlement_risk":"low","confidence":"high"}`))
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if f.Probability != want {
			t.Errorf("probability %s clamped to %v, want %v", in, f.Probability, want)
		}
	}
}

func TestParseForecastRejectsInvalidOutput(t *testing.T) {
	cases := map[string]string{
		"not JSON":            `nope`,
		"missing probability": `{"reasoning":"r","settlement_risk":"low","confidence":"high"}`,
		"probability > 1":     `{"reasoning":"r","estimated_probability":62,"settlement_risk":"low","confidence":"high"}`,
		"negative":            `{"reasoning":"r","estimated_probability":-0.1,"settlement_risk":"low","confidence":"high"}`,
		"string probability":  `{"reasoning":"r","estimated_probability":"0.6","settlement_risk":"low","confidence":"high"}`,
		"bad risk":            `{"reasoning":"r","estimated_probability":0.6,"settlement_risk":"extreme","confidence":"high"}`,
		"missing confidence":  `{"reasoning":"r","estimated_probability":0.6,"settlement_risk":"low"}`,
		"empty reasoning":     `{"reasoning":"  ","estimated_probability":0.6,"settlement_risk":"low","confidence":"high"}`,
	}
	for name, raw := range cases {
		if _, err := parseForecast([]byte(raw)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

// The model must never see the market's odds. MarketContext enforces that by
// having nowhere to put them; this test fails if someone adds such a field.
func TestMarketContextHasNoPriceFields(t *testing.T) {
	banned := []string{"price", "bid", "ask", "odds", "volume", "interest", "liquidity", "last", "mid", "cost", "dollars"}
	typ := reflect.TypeFor[MarketContext]()
	for i := range typ.NumField() {
		name := strings.ToLower(typ.Field(i).Name)
		for _, word := range banned {
			if strings.Contains(name, word) {
				t.Errorf("MarketContext.%s looks like market data; the forecaster must not receive prices", typ.Field(i).Name)
			}
		}
		if kind := typ.Field(i).Type.Kind(); kind == reflect.Float64 || kind == reflect.Int64 || kind == reflect.Int {
			t.Errorf("MarketContext.%s is numeric (%s); market context should carry no quantities", typ.Field(i).Name, kind)
		}
	}
}

func sampleMarket() MarketContext {
	return MarketContext{
		Ticker:              "KXHIGHNY-26NOV30-T60",
		SeriesTitle:         "Highest temperature in NYC",
		Category:            "Climate and Weather",
		EventTitle:          "Highest temperature in NYC on Nov 30, 2026?",
		EventSubtitle:       "Nov 30",
		Title:               "Will the high temp in NYC be >60 on Nov 30, 2026?",
		YesSubTitle:         "61 or above",
		RulesPrimary:        "If the highest temperature recorded in Central Park is greater than 60, the market resolves to Yes.",
		RulesSecondary:      "Based on the NWS Daily Climate Report.",
		CloseTime:           time.Date(2026, 12, 1, 4, 59, 0, 0, time.UTC),
		ExpectedExpiration:  time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC),
		LatestExpiration:    time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC),
		CanCloseEarly:       true,
		EarlyCloseCondition: "Closes when the report is published.",
		SettlementSources:   []string{"National Weather Service (https://www.weather.gov)"},
	}
}

func TestUserPromptContents(t *testing.T) {
	now := time.Date(2026, 11, 29, 22, 10, 0, 0, time.UTC)
	prompt := UserPrompt(sampleMarket(), now)

	for _, want := range []string{
		"Current time (UTC): 2026-11-29T22:10:00Z",
		"KXHIGHNY-26NOV30-T60",
		"Highest temperature in NYC (Climate and Weather)",
		"Highest temperature in NYC on Nov 30, 2026? - Nov 30",
		"Will the high temp in NYC be >60 on Nov 30, 2026?",
		"YES outcome: 61 or above",
		"Trading closes (UTC): 2026-12-01T04:59:00Z (in 1 day 6 hours)",
		"Expected expiration (UTC): 2026-12-01T15:00:00Z (in 1 day 16 hours)",
		"Latest possible expiration (UTC): 2026-12-08T15:00:00Z (in 8 days 16 hours)",
		"May close early: yes - Closes when the report is published.",
		"National Weather Service (https://www.weather.gov)",
		"Primary resolution rules:\nIf the highest temperature",
		"Secondary resolution rules:\nBased on the NWS",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt is missing %q\n---\n%s", want, prompt)
		}
	}
	for _, banned := range []string{"yes_ask", "no_ask", "yes_bid", "no_bid", "price", "odds", "$"} {
		if strings.Contains(strings.ToLower(prompt), banned) {
			t.Errorf("prompt mentions %q", banned)
		}
	}
}

func TestUserPromptOmitsEmptyFields(t *testing.T) {
	prompt := UserPrompt(MarketContext{Ticker: "T", Title: "Question?", RulesPrimary: "Rule."}, time.Unix(0, 0))
	for _, absent := range []string{"Series:", "Event:", "Market subtitle:", "May close early", "Settlement sources", "Secondary resolution rules", "Trading closes"} {
		if strings.Contains(prompt, absent) {
			t.Errorf("prompt has an empty %q line:\n%s", absent, prompt)
		}
	}
}

func TestSystemPrompt(t *testing.T) {
	for _, search := range []bool{true, false} {
		p := systemPrompt(search, time.Date(2026, 11, 29, 22, 10, 0, 0, time.UTC))
		if !strings.Contains(p, "The current time is Sunday, 29 November 2026, 22:10 UTC.") {
			t.Errorf("system prompt (search=%v) does not state the current time", search)
		}
		if strings.Contains(p, "{{") || strings.Contains(p, "%!") {
			t.Errorf("system prompt (search=%v) has an unfilled placeholder", search)
		}
		if !strings.Contains(p, "not shown the market's price") || !strings.Contains(p, toolName) {
			t.Errorf("system prompt (search=%v) lost its core instructions", search)
		}
		if strings.Contains(p, "Use web search") != search {
			t.Errorf("system prompt (search=%v) has the wrong research guidance", search)
		}
	}
}

func TestTimeUntil(t *testing.T) {
	now := time.Date(2026, 11, 29, 22, 10, 0, 0, time.UTC)
	for _, tc := range []struct {
		after time.Duration
		want  string
	}{
		{-time.Hour, "already passed"},
		{0, "already passed"},
		{45 * time.Minute, "in 45 minutes"},
		{61 * time.Minute, "in 1 hour 1 minute"},
		{25 * time.Hour, "in 1 day 1 hour"},
		{72*time.Hour + 30*time.Minute, "in 3 days 0 hours"},
	} {
		if got := timeUntil(now, now.Add(tc.after)); got != tc.want {
			t.Errorf("timeUntil(+%s) = %q, want %q", tc.after, got, tc.want)
		}
	}
}

type fakeAPI struct {
	t         *testing.T
	responses []string
	requests  []map[string]any
	calls     atomic.Int32
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}
	// Current SDK releases send API keys as a bearer token.
	if r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("Anthropic-Version") == "" {
		f.t.Errorf("missing auth headers: %v", r.Header)
	}
	body, _ := io.ReadAll(r.Body)
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		f.t.Errorf("request is not JSON: %v", err)
	}
	f.requests = append(f.requests, req)
	n := int(f.calls.Add(1)) - 1
	if n >= len(f.responses) {
		f.t.Errorf("unexpected request #%d", n+1)
		n = len(f.responses) - 1
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, f.responses[n])
}

func message(stopReason, content string) string {
	return `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[` + content +
		`],"stop_reason":"` + stopReason + `","stop_sequence":null,"usage":{"input_tokens":100,"output_tokens":20,"server_tool_use":{"web_search_requests":2}}}`
}

const forecastCall = `{"type":"tool_use","id":"toolu_1","name":"submit_forecast","input":{"reasoning":"Forecast highs are near 55.","estimated_probability":0.2,"settlement_risk":"low","confidence":"high"}}`

func newTestClaude(t *testing.T, webSearch bool, responses ...string) (*Claude, *fakeAPI) {
	t.Helper()
	api := &fakeAPI{t: t, responses: responses}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	c := NewClaude(ClaudeConfig{APIKey: "test-key", Model: "claude-sonnet-4-6", Effort: "medium", WebSearch: webSearch, MaxSearches: 4, BaseURL: srv.URL})
	c.now = func() time.Time { return time.Date(2026, 11, 29, 22, 10, 0, 0, time.UTC) }
	return c, api
}

func TestClaudeForecastRequestAndResult(t *testing.T) {
	c, api := newTestClaude(t, true, message("tool_use", forecastCall))

	f, err := c.Forecast(context.Background(), sampleMarket())
	if err != nil {
		t.Fatal(err)
	}
	if f.Probability != 0.2 || f.SettlementRisk != Low || f.Confidence != High || f.Model != "claude-sonnet-4-6" {
		t.Errorf("forecast = %+v", f)
	}
	if f.InputTokens != 100 || f.OutputTokens != 20 || f.WebSearches != 2 || f.EvaluatedAt.IsZero() {
		t.Errorf("usage not recorded: %+v", f)
	}

	req := api.requests[0]
	if req["model"] != "claude-sonnet-4-6" {
		t.Errorf("model = %v", req["model"])
	}
	if thinking, _ := req["thinking"].(map[string]any); thinking["type"] != "adaptive" {
		t.Errorf("thinking = %v", req["thinking"])
	}
	if oc, _ := req["output_config"].(map[string]any); oc["effort"] != "medium" {
		t.Errorf("output_config = %v", req["output_config"])
	}
	if _, forced := req["tool_choice"]; forced {
		t.Error("tool_choice is set; forced tool use is rejected by newer models")
	}
	for _, sampling := range []string{"temperature", "top_p", "top_k"} {
		if _, set := req[sampling]; set {
			t.Errorf("%s is set; newer models reject sampling parameters", sampling)
		}
	}

	tools, _ := req["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("tools = %v", req["tools"])
	}
	submit, _ := tools[0].(map[string]any)
	if submit["name"] != toolName {
		t.Errorf("first tool = %v", submit)
	}
	search, _ := tools[1].(map[string]any)
	if search["type"] != "web_search_20260209" || search["max_uses"] != float64(4) {
		t.Errorf("web search tool = %v", search)
	}
	if callers, _ := json.Marshal(search["allowed_callers"]); string(callers) != `["direct"]` {
		t.Errorf("web search allowed_callers = %s, want direct calls only", callers)
	}
	blocked, _ := json.Marshal(search["blocked_domains"])
	if !strings.Contains(string(blocked), "kalshi.com") || !strings.Contains(string(blocked), "polymarket.com") {
		t.Errorf("prediction-market sites are not blocked from search: %s", blocked)
	}

	raw, _ := json.Marshal(req["messages"])
	if !strings.Contains(string(raw), "KXHIGHNY-26NOV30-T60") || !strings.Contains(string(raw), "2026-11-29T22:10:00Z") {
		t.Errorf("user message is missing the market or the current time: %s", raw)
	}
}

func TestClaudeForecastWithoutWebSearch(t *testing.T) {
	c, api := newTestClaude(t, false, message("tool_use", forecastCall))
	if _, err := c.Forecast(context.Background(), sampleMarket()); err != nil {
		t.Fatal(err)
	}
	if tools, _ := api.requests[0]["tools"].([]any); len(tools) != 1 {
		t.Errorf("tools = %v, want only submit_forecast", tools)
	}
}

func TestClaudeForecastResumesPausedTurn(t *testing.T) {
	paused := message("pause_turn", `{"type":"text","text":"Searching."}`)
	c, api := newTestClaude(t, true, paused, message("tool_use", forecastCall))

	f, err := c.Forecast(context.Background(), sampleMarket())
	if err != nil {
		t.Fatal(err)
	}
	if f.InputTokens != 200 || f.WebSearches != 4 {
		t.Errorf("usage across turns not summed: %+v", f)
	}
	msgs, _ := api.requests[1]["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("resume request has %d messages, want the user turn plus the paused assistant turn", len(msgs))
	}
	if last, _ := msgs[1].(map[string]any); last["role"] != "assistant" {
		t.Errorf("resume request ends with role %v", last["role"])
	}
}

func TestClaudeForecastRemindsOnceWhenModelAnswersInProse(t *testing.T) {
	prose := message("end_turn", `{"type":"text","text":"About 20%."}`)

	c, api := newTestClaude(t, false, prose, message("tool_use", forecastCall))
	if _, err := c.Forecast(context.Background(), sampleMarket()); err != nil {
		t.Fatal(err)
	}
	msgs, _ := api.requests[1]["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("reminder request has %d messages, want 3", len(msgs))
	}

	c, api = newTestClaude(t, false, prose, prose)
	if _, err := c.Forecast(context.Background(), sampleMarket()); err == nil {
		t.Error("expected an error when the model never calls the tool")
	}
	if api.calls.Load() != 2 {
		t.Errorf("made %d requests, want 2", api.calls.Load())
	}
}

func TestClaudeForecastErrors(t *testing.T) {
	t.Run("refusal", func(t *testing.T) {
		c, _ := newTestClaude(t, false, message("refusal", ``))
		if _, err := c.Forecast(context.Background(), sampleMarket()); !errors.Is(err, ErrRefused) {
			t.Errorf("err = %v, want ErrRefused", err)
		}
	})
	t.Run("truncated", func(t *testing.T) {
		c, _ := newTestClaude(t, false, message("max_tokens", `{"type":"text","text":"..."}`))
		if _, err := c.Forecast(context.Background(), sampleMarket()); err == nil || !strings.Contains(err.Error(), "max_tokens") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("invalid tool input", func(t *testing.T) {
		bad := `{"type":"tool_use","id":"toolu_1","name":"submit_forecast","input":{"reasoning":"r","estimated_probability":7,"settlement_risk":"low","confidence":"high"}}`
		c, _ := newTestClaude(t, false, message("tool_use", bad))
		if _, err := c.Forecast(context.Background(), sampleMarket()); err == nil {
			t.Error("expected a validation error")
		}
	})
	t.Run("bad credentials", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
		}))
		defer srv.Close()
		c := NewClaude(ClaudeConfig{APIKey: "bad", BaseURL: srv.URL})
		_, err := c.Forecast(context.Background(), sampleMarket())
		if !errors.Is(err, ErrMisconfigured) || !strings.Contains(err.Error(), "AI_API_KEY") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("overloaded", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Should-Retry", "false")
			w.WriteHeader(529)
			io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}`)
		}))
		defer srv.Close()
		c := NewClaude(ClaudeConfig{APIKey: "k", BaseURL: srv.URL})
		if _, err := c.Forecast(context.Background(), sampleMarket()); !errors.Is(err, ErrUnavailable) {
			t.Errorf("err = %v, want ErrUnavailable", err)
		}
	})
}

func TestClaudeForecastReportsToolErrors(t *testing.T) {
	searchErr := `{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","caller":{"type":"direct"},"content":{"type":"web_search_tool_result_error","error_code":"too_many_requests"}}`
	searchOK := `{"type":"web_search_tool_result","tool_use_id":"srvtoolu_2","caller":{"type":"direct"},"content":[{"type":"web_search_result","title":"Forecast","url":"https://example.com","encrypted_content":"x","page_age":null}]}`
	codeOK := `{"type":"code_execution_tool_result","tool_use_id":"srvtoolu_3","content":{"type":"code_execution_result","return_code":0,"stdout":"ok","stderr":"","content":[]}}`
	codeErr := `{"type":"code_execution_tool_result","tool_use_id":"srvtoolu_4","content":{"type":"code_execution_result","return_code":1,"stdout":"","stderr":"Traceback (most recent call last):\n  File \"main.py\", line 3\nRuntimeError: search limit reached\n","content":[]}}`
	c, _ := newTestClaude(t, true,
		message("pause_turn", searchErr),
		message("tool_use", searchOK+","+codeOK+","+codeErr+","+forecastCall))

	f, err := c.Forecast(context.Background(), sampleMarket())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"web_search: too_many_requests", "code_execution: exit 1: RuntimeError: search limit reached"}
	if !slices.Equal(f.ToolErrors, want) {
		t.Errorf("ToolErrors = %q, want %q", f.ToolErrors, want)
	}
}

func TestClaudeForecastRecoversFromUnknownToolCall(t *testing.T) {
	stray := message("tool_use", `{"type":"tool_use","id":"toolu_9","name":"web_fetch","input":{"url":"https://example.com"}}`)

	c, api := newTestClaude(t, true, stray, message("tool_use", forecastCall))
	f, err := c.Forecast(context.Background(), sampleMarket())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(api.requests[1]["messages"])
	if !strings.Contains(string(raw), `"tool_use_id":"toolu_9"`) || !strings.Contains(string(raw), `"is_error":true`) {
		t.Errorf("follow-up request does not answer the stray call with an error result: %s", raw)
	}
	if len(f.ToolErrors) != 1 || !strings.Contains(f.ToolErrors[0], "web_fetch") {
		t.Errorf("ToolErrors = %q, want the stray call recorded", f.ToolErrors)
	}

	c, _ = newTestClaude(t, true, message("tool_use", `{"type":"text","text":"Searching."}`))
	if _, err := c.Forecast(context.Background(), sampleMarket()); err == nil || !strings.Contains(err.Error(), "content: text") {
		t.Errorf("error = %v, want one that lists the response content", err)
	}
}

func TestClaudeHaikuGetsTheBasicSearchTool(t *testing.T) {
	api := &fakeAPI{t: t, responses: []string{message("tool_use", forecastCall)}}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	c := NewClaude(ClaudeConfig{APIKey: "test-key", Model: "claude-haiku-5-5", WebSearch: true, MaxSearches: 1, BaseURL: srv.URL})
	if _, err := c.Forecast(context.Background(), sampleMarket()); err != nil {
		t.Fatal(err)
	}
	tools, _ := api.requests[0]["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("tools = %v", tools)
	}
	search, _ := tools[1].(map[string]any)
	if search["type"] != "web_search_20250305" || search["max_uses"] != float64(1) {
		t.Errorf("web search tool = %v", search)
	}
	if blocked, _ := json.Marshal(search["blocked_domains"]); !strings.Contains(string(blocked), "kalshi.com") {
		t.Errorf("prediction-market sites are not blocked from search: %s", blocked)
	}
}
