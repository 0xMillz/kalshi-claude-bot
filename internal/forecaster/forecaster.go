// Package forecaster estimates the probability that a market resolves YES,
// independently of the market's own price.
package forecaster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

type Level string

const (
	Low    Level = "low"
	Medium Level = "medium"
	High   Level = "high"
)

func (l Level) valid() bool { return l == Low || l == Medium || l == High }

const (
	MinProbability = 0.01
	MaxProbability = 0.99
)

// MarketContext is everything the model is told about a market. It has no
// price, size, or volume fields on purpose: a forecast anchored on the
// market's odds has no edge against them, so quotes are kept out at the type
// level rather than by remembering not to print them.
type MarketContext struct {
	Ticker              string
	SeriesTitle         string
	Category            string
	EventTitle          string
	EventSubtitle       string
	Title               string
	Subtitle            string
	YesSubTitle         string
	RulesPrimary        string
	RulesSecondary      string
	CloseTime           time.Time
	ExpectedExpiration  time.Time
	LatestExpiration    time.Time
	CanCloseEarly       bool
	EarlyCloseCondition string
	SettlementSources   []string
}

type Forecast struct {
	Probability    float64
	SettlementRisk Level
	// Confidence is how well-informed the estimate is, as opposed to how far
	// the probability is from 50%.
	Confidence  Level
	Reasoning   string
	Model       string
	EvaluatedAt time.Time

	InputTokens  int64
	OutputTokens int64
	WebSearches  int64
	// ToolErrors are failures of the model's own tools (web search and the
	// code it runs to filter results), which the API reports inside an
	// otherwise successful response.
	ToolErrors []string
}

type Forecaster interface {
	Forecast(ctx context.Context, market MarketContext) (Forecast, error)
}

var (
	// ErrRefused is returned when the model declines to forecast a market.
	ErrRefused = errors.New("forecaster: model declined to forecast this market")
	// ErrMisconfigured means the API rejected the credentials, model, or
	// request shape. Every market would fail the same way, so callers should
	// stop rather than move on to the next one.
	ErrMisconfigured = errors.New("forecaster: Claude API rejected the request configuration")
	// ErrUnavailable means the API could not be reached or failed
	// transiently. It says nothing about the market being forecast.
	ErrUnavailable = errors.New("forecaster: Claude API unavailable")
)

type forecastPayload struct {
	Reasoning            string   `json:"reasoning"`
	EstimatedProbability *float64 `json:"estimated_probability"`
	SettlementRisk       string   `json:"settlement_risk"`
	Confidence           string   `json:"confidence"`
}

// parseForecast validates the model's tool input. The tool schema is not
// enforced server-side on every model, so nothing here is assumed well-formed.
func parseForecast(raw []byte) (Forecast, error) {
	var p forecastPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return Forecast{}, fmt.Errorf("forecaster: decode forecast: %w", err)
	}
	if p.EstimatedProbability == nil {
		return Forecast{}, errors.New("forecaster: forecast has no estimated_probability")
	}
	prob := *p.EstimatedProbability
	if math.IsNaN(prob) || prob < 0 || prob > 1 {
		return Forecast{}, fmt.Errorf("forecaster: estimated_probability %v is not in [0, 1]", prob)
	}
	f := Forecast{
		Probability:    min(max(prob, MinProbability), MaxProbability),
		SettlementRisk: Level(strings.ToLower(strings.TrimSpace(p.SettlementRisk))),
		Confidence:     Level(strings.ToLower(strings.TrimSpace(p.Confidence))),
		Reasoning:      strings.TrimSpace(p.Reasoning),
	}
	if !f.SettlementRisk.valid() {
		return Forecast{}, fmt.Errorf("forecaster: settlement_risk %q is not low, medium, or high", p.SettlementRisk)
	}
	if !f.Confidence.valid() {
		return Forecast{}, fmt.Errorf("forecaster: confidence %q is not low, medium, or high", p.Confidence)
	}
	if f.Reasoning == "" {
		return Forecast{}, errors.New("forecaster: forecast has no reasoning")
	}
	return f, nil
}
