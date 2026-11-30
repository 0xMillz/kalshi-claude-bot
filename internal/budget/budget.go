// Package budget prices model calls and paces them against a monthly spend
// limit.
package budget

import (
	"strings"
	"time"
)

// Pricing is what the forecasting model costs. Token prices are USD per
// million tokens.
type Pricing struct {
	InputPerMTok  float64
	OutputPerMTok float64
	PerSearch     float64
}

func (p Pricing) Known() bool { return p.InputPerMTok > 0 || p.OutputPerMTok > 0 }

func (p Pricing) Cost(inputTokens, outputTokens, searches int64) float64 {
	return float64(inputTokens)*p.InputPerMTok/1e6 +
		float64(outputTokens)*p.OutputPerMTok/1e6 +
		float64(searches)*p.PerSearch
}

// listPrices are Anthropic's published input and output prices in USD per
// million tokens, as of November 2026. Claude Haiku 5.5 charges more for
// prompts over 100,000 tokens; that tier is not modelled.
var listPrices = map[string][2]float64{
	"claude-fable-5-2":  {8, 40},
	"claude-fable-5-1":  {10, 50},
	"claude-fable-5":    {10, 50},
	"claude-opus-5-5":   {4, 20},
	"claude-opus-5":     {5, 25},
	"claude-opus-4-8":   {5, 25},
	"claude-opus-4-7":   {5, 25},
	"claude-opus-4-6":   {5, 25},
	"claude-sonnet-5-5": {2, 10},
	"claude-sonnet-5":   {2, 10},
	"claude-sonnet-4-6": {3, 15},
	"claude-haiku-5-5":  {0.10, 0.50},
	"claude-haiku-4-5":  {1, 5},
}

// ListPrice returns the published price for a model ID, with or without a
// date suffix.
func ListPrice(model string) (inputPerMTok, outputPerMTok float64, ok bool) {
	if p, found := listPrices[model]; found {
		return p[0], p[1], true
	}
	// Longest match first, so claude-sonnet-5-5-20261001 is not priced as
	// claude-sonnet-5.
	best := ""
	for alias := range listPrices {
		if strings.HasPrefix(model, alias+"-") && len(alias) > len(best) {
			best = alias
		}
	}
	if best == "" {
		return 0, 0, false
	}
	return listPrices[best][0], listPrices[best][1], true
}

// catchUpFactor bounds how fast allowance left unspent is recovered, for
// example after the bot has been off for a week: at most this multiple of the
// even daily rate in any 24 hours. Without it the backlog would be spent in
// one burst.
const catchUpFactor = 2.0

const (
	BlockedAheadOfPace = "ahead_of_pace"
	BlockedCatchUpCap  = "catch_up_cap"
)

// Pace decides whether another model call fits a monthly budget that should
// be spent evenly and fully. The allowance accrues linearly from the start of
// the UTC calendar month, and a call is allowed only once the allowance
// covers it, so the budget cannot run out before the month does.
type Pace struct {
	BudgetUSD float64
	// MonthSpentUSD is spend since the start of the current UTC month.
	MonthSpentUSD float64
	// DaySpentUSD is spend in the trailing 24 hours.
	DaySpentUSD float64
	// EstimateUSD is the expected cost of the next call.
	EstimateUSD float64
	Now         time.Time
}

// MonthBounds returns the UTC calendar month containing now.
func MonthBounds(now time.Time) (start, end time.Time) {
	now = now.UTC()
	start = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 1, 0)
}

// AccruedUSD is the share of the budget earned so far this month.
func (p Pace) AccruedUSD() float64 {
	start, end := MonthBounds(p.Now)
	return p.BudgetUSD * float64(p.Now.Sub(start)) / float64(end.Sub(start))
}

// DayCapUSD is the most that may be spent in any 24 hours.
func (p Pace) DayCapUSD() float64 {
	start, end := MonthBounds(p.Now)
	return catchUpFactor * p.BudgetUSD * float64(24*time.Hour) / float64(end.Sub(start))
}

// Blocked returns why the next call must wait, or "" if it may go ahead.
func (p Pace) Blocked() string {
	switch {
	case p.MonthSpentUSD+p.EstimateUSD > p.AccruedUSD():
		return BlockedAheadOfPace
	case p.DaySpentUSD+p.EstimateUSD > p.DayCapUSD():
		return BlockedCatchUpCap
	}
	return ""
}

// Wait is how long until the allowance covers the next call. It is zero when
// the call is not held back by the accrual rule.
func (p Pace) Wait() time.Duration {
	short := p.MonthSpentUSD + p.EstimateUSD - p.AccruedUSD()
	if short <= 0 || p.BudgetUSD <= 0 {
		return 0
	}
	start, end := MonthBounds(p.Now)
	return time.Duration(short / p.BudgetUSD * float64(end.Sub(start)))
}

func (p *Pace) Spend(usd float64) {
	p.MonthSpentUSD += usd
	p.DaySpentUSD += usd
}
