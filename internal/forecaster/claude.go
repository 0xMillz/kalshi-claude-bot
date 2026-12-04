package forecaster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

const (
	DefaultModel = "claude-sonnet-4-6"

	maxTokens = 16000
	// maxTurns bounds continuation requests: resumed server-tool turns plus
	// one reminder if the model answers in prose instead of calling the tool.
	maxTurns       = 6
	defaultTimeout = 5 * time.Minute
)

// marketOddsDomains are kept out of web search so the model cannot read the
// price of the market it is forecasting, or a close proxy for it.
var marketOddsDomains = []string{
	"kalshi.com",
	"polymarket.com",
	"predictit.org",
	"metaculus.com",
	"manifold.markets",
	"smarkets.com",
	"betfair.com",
	"oddschecker.com",
	"electionbettingodds.com",
}

type ClaudeConfig struct {
	APIKey string
	Model  string
	// Effort is passed as output_config.effort when set; empty leaves the
	// model's default.
	Effort      string
	WebSearch   bool
	MaxSearches int
	Timeout     time.Duration
	// BaseURL overrides the API endpoint, for tests.
	BaseURL string
}

type Claude struct {
	client      anthropic.Client
	model       string
	effort      string
	webSearch   bool
	maxSearches int
	timeout     time.Duration
	now         func() time.Time
}

func NewClaude(cfg ClaudeConfig) *Claude {
	opts := []option.RequestOption{}
	if cfg.APIKey != "" {
		opts = append(opts, option.WithAPIKey(cfg.APIKey))
	}
	if cfg.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(cfg.BaseURL))
	}
	c := &Claude{
		client:      anthropic.NewClient(opts...),
		model:       cfg.Model,
		effort:      cfg.Effort,
		webSearch:   cfg.WebSearch,
		maxSearches: cfg.MaxSearches,
		timeout:     cfg.Timeout,
		now:         time.Now,
	}
	if c.model == "" {
		c.model = DefaultModel
	}
	if c.timeout <= 0 {
		c.timeout = defaultTimeout
	}
	if c.maxSearches <= 0 {
		c.maxSearches = 3
	}
	return c
}

func (c *Claude) tools() []anthropic.ToolUnionParam {
	submit := anthropic.ToolParam{
		Name:        toolName,
		Description: anthropic.String(toolDescription),
		InputSchema: anthropic.ToolInputSchemaParam{
			Properties: map[string]any{
				"reasoning": map[string]any{
					"type":        "string",
					"description": "Two or three sentences justifying the probability, tied to the resolution rules.",
				},
				"estimated_probability": map[string]any{
					"type":        "number",
					"description": "Probability from 0.01 to 0.99 that the market resolves YES.",
				},
				"settlement_risk": map[string]any{
					"type":        "string",
					"enum":        []string{string(Low), string(Medium), string(High)},
					"description": "Risk that the market settles differently from a plain reading of the question.",
				},
				"confidence": map[string]any{
					"type":        "string",
					"enum":        []string{string(Low), string(Medium), string(High)},
					"description": "How well-informed the estimate is.",
				},
			},
			Required: []string{"reasoning", "estimated_probability", "settlement_risk", "confidence"},
		},
	}
	tools := []anthropic.ToolUnionParam{{OfTool: &submit}}
	if c.webSearch {
		tools = append(tools, anthropic.ToolUnionParam{OfWebSearchTool20260209: &anthropic.WebSearchTool20260209Param{
			MaxUses:        anthropic.Int(int64(c.maxSearches)),
			BlockedDomains: marketOddsDomains,
			// By default this tool version is called from scripts the model
			// writes to filter results. Those scripts crashed on the result
			// format in most forecasts, and each crash used up one of the
			// MaxUses searches.
			AllowedCallers: []string{"direct"},
		}})
	}
	return tools
}

func (c *Claude) Forecast(ctx context.Context, market MarketContext) (Forecast, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	now := c.now().UTC()
	params := anthropic.MessageNewParams{
		Model:     anthropic.Model(c.model),
		MaxTokens: maxTokens,
		System:    []anthropic.TextBlockParam{{Text: systemPrompt(c.webSearch, now)}},
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(UserPrompt(market, now))),
		},
		Tools:    c.tools(),
		Thinking: anthropic.ThinkingConfigParamUnion{OfAdaptive: &anthropic.ThinkingConfigAdaptiveParam{}},
	}
	if c.effort != "" {
		params.OutputConfig = anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffort(c.effort)}
	}

	var usage struct{ in, out, searches int64 }
	var toolErrs []string
	// A failed forecast is still billed for the turns that completed.
	billed := func() Forecast {
		return Forecast{Model: c.model, InputTokens: usage.in, OutputTokens: usage.out, WebSearches: usage.searches, ToolErrors: toolErrs}
	}
	reminded := false
	for range maxTurns {
		resp, err := c.client.Messages.New(ctx, params)
		if err != nil {
			return billed(), describeAPIError(err)
		}
		usage.in += resp.Usage.InputTokens
		usage.out += resp.Usage.OutputTokens
		usage.searches += resp.Usage.ServerToolUse.WebSearchRequests
		toolErrs = append(toolErrs, toolErrors(resp.Content)...)

		for _, block := range resp.Content {
			call, ok := block.AsAny().(anthropic.ToolUseBlock)
			if !ok || call.Name != toolName {
				continue
			}
			f, err := parseForecast([]byte(call.JSON.Input.Raw()))
			if err != nil {
				return billed(), err
			}
			f.Model = c.model
			f.EvaluatedAt = now
			f.InputTokens, f.OutputTokens, f.WebSearches = usage.in, usage.out, usage.searches
			f.ToolErrors = toolErrs
			return f, nil
		}

		switch resp.StopReason {
		case anthropic.StopReasonPauseTurn:
			// A long server-side search loop paused; resending the assistant
			// turn as-is resumes it.
			params.Messages = append(params.Messages, resp.ToParam())
		case anthropic.StopReasonEndTurn:
			if reminded {
				return billed(), errors.New("forecaster: model did not call submit_forecast")
			}
			reminded = true
			params.Messages = append(params.Messages, resp.ToParam(),
				anthropic.NewUserMessage(anthropic.NewTextBlock("Call submit_forecast now with your final forecast.")))
		case anthropic.StopReasonToolUse:
			// The model called a tool that was not offered. Saying so lets
			// it recover instead of losing the searches already paid for.
			var results []anthropic.ContentBlockParamUnion
			for _, block := range resp.Content {
				if block.Type == "tool_use" {
					results = append(results, anthropic.NewToolResultBlock(block.ID,
						"There is no tool named "+block.Name+". Use web_search to research and "+toolName+" to answer.", true))
				}
			}
			if len(results) == 0 {
				return billed(), fmt.Errorf("forecaster: response ended with stop_reason %q before a forecast was submitted (content: %s)",
					resp.StopReason, describeContent(resp.Content))
			}
			toolErrs = append(toolErrs, "unknown tool call: "+describeContent(resp.Content))
			params.Messages = append(params.Messages, resp.ToParam(), anthropic.NewUserMessage(results...))
		case anthropic.StopReasonRefusal:
			return billed(), fmt.Errorf("%w (category %q)", ErrRefused, resp.StopDetails.Category)
		default:
			return billed(), fmt.Errorf("forecaster: response ended with stop_reason %q before a forecast was submitted (content: %s)",
				resp.StopReason, describeContent(resp.Content))
		}
	}
	return billed(), fmt.Errorf("forecaster: no forecast after %d turns", maxTurns)
}

const maxToolErrorDetail = 200

// toolErrors describes each server-tool result in a response that failed.
// Results are read as generic JSON so that tool versions the SDK has no type
// for are still covered.
func toolErrors(content []anthropic.ContentBlockUnion) []string {
	var out []string
	for _, block := range content {
		tool, isResult := strings.CutSuffix(block.Type, "_tool_result")
		if !isResult {
			continue
		}
		var result struct {
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal([]byte(block.RawJSON()), &result) != nil {
			continue
		}
		// A successful search carries a list here, which does not decode
		// into an object and is skipped.
		var body struct {
			ErrorCode  string `json:"error_code"`
			ReturnCode int    `json:"return_code"`
			Stderr     string `json:"stderr"`
		}
		if json.Unmarshal(result.Content, &body) != nil {
			continue
		}
		switch {
		case body.ErrorCode != "":
			out = append(out, tool+": "+body.ErrorCode)
		case body.ReturnCode != 0:
			msg := fmt.Sprintf("%s: exit %d", tool, body.ReturnCode)
			if detail := lastLine(body.Stderr); detail != "" {
				msg += ": " + detail
			}
			out = append(out, msg)
		}
	}
	return out
}

// lastLine returns the final non-empty line of s, which for a Python
// traceback is the exception itself.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	line := strings.TrimSpace(lines[len(lines)-1])
	if r := []rune(line); len(r) > maxToolErrorDetail {
		line = string(r[:maxToolErrorDetail]) + "…"
	}
	return line
}

// describeContent lists a response's blocks by type, naming any tool called
// and showing a client tool call's input, for errors about a response the
// loop could not act on.
func describeContent(content []anthropic.ContentBlockUnion) string {
	parts := make([]string, 0, len(content))
	for _, block := range content {
		part := block.Type
		switch block.Type {
		case "server_tool_use":
			part += "(" + block.Name + ")"
		case "tool_use":
			input := []rune(string(block.Input))
			if len(input) > maxToolErrorDetail {
				input = append(input[:maxToolErrorDetail], '…')
			}
			part += "(" + block.Name + " " + string(input) + ")"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ", ")
}

func describeAPIError(err error) error {
	var apiErr *anthropic.Error
	if !errors.As(err, &apiErr) {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	switch apiErr.StatusCode {
	case 401, 403:
		return fmt.Errorf("%w (HTTP %d); check ANTHROPIC_API_KEY: %w", ErrMisconfigured, apiErr.StatusCode, err)
	case 404:
		return fmt.Errorf("%w (HTTP 404); check that CLAUDE_MODEL is a valid model ID: %w", ErrMisconfigured, err)
	case 400:
		return fmt.Errorf("%w (HTTP 400); CLAUDE_MODEL may not support adaptive thinking, CLAUDE_EFFORT, or web search: %w", ErrMisconfigured, err)
	}
	return fmt.Errorf("%w (HTTP %d): %w", ErrUnavailable, apiErr.StatusCode, err)
}
