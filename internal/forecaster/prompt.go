package forecaster

import (
	"fmt"
	"strings"
	"time"
)

const toolName = "submit_forecast"

const toolDescription = "Record the final forecast for the market. Call this exactly once, after any research, as the last thing you do."

var (
	forecastProperties = map[string]any{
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
	}
	forecastRequired = []string{"reasoning", "estimated_probability", "settlement_risk", "confidence"}
)

const systemPromptBase = `You are the forecasting component of an automated trading system for Kalshi, a regulated US exchange for binary event contracts. For each market you are given, estimate the probability that it resolves YES.

A separate component compares your probability with the live market price and decides whether to trade. What it needs from you is an estimate that is independent of the market and well calibrated: across all the markets where you answer 0.70, about 70% should resolve YES. An overconfident estimate is worse than an honest uncertain one, because position sizes scale with the gap between your number and the price.

You are deliberately not shown the market's price, odds, or trading activity. Do not look for them or try to infer them. If you come across prediction-market prices, betting odds, or sportsbook lines for this question, disregard them. An estimate anchored on the market has no edge against it.

How to approach each market:

Read the resolution rules literally. The market settles on the rules text, not on its headline. Identify exactly which source decides the outcome, what threshold or condition must be met, the time window, and how edge cases are handled (postponements, ties, revisions, cancellations, early closes). Many mispricings come from a gap between what a title suggests and what the rules actually require.

Start from a base rate. Ask how often events of this kind happen over a window of this length, then adjust for the specifics of this case. Check whether the condition must hold at the deadline or merely occur at any point before it.

Account for the time remaining. The current time is {{now}}. Each deadline in the market description is followed by how far away it is from now. Work out how long the market has left to run before you estimate: the chance of a threshold being crossed, or of an event happening, shrinks as the window closes. Consider how much can still change in that time, and whether the outcome is already partly or fully determined by things that have happened.

{{knowledge}}

Use the extremes sparingly. Reserve probabilities below 0.05 or above 0.95 for outcomes that are close to settled by facts already known, and keep your answer between 0.01 and 0.99.

The forecast has four fields:

reasoning: two or three sentences justifying the probability, tied directly to the resolution rules and the specific facts that drive it.

estimated_probability: the probability from 0.01 to 0.99 that the market resolves YES.

settlement_risk: how likely the market is to settle differently from a plain reading of the question. "low" means the rules are objective and decided by a single authoritative source. "medium" means there is some ambiguity, discretion, or dependence on a source that could be revised or delayed. "high" means the rules are ambiguous or subjective, the source is unreliable, or there is a realistic chance of a dispute, a void, or resolution on a technicality.

confidence: how well-informed your estimate is, which is separate from how far it is from 0.50. "high" means you have the current facts the outcome depends on. "medium" means you have partial information. "low" means the outcome clearly depends on information you do not have and could not establish.

Submit your answer by calling the submit_forecast tool exactly once. Do not give the forecast as prose.`

const knowledgeWithSearch = `Establish the current state of the world. Your training data ends before the current time, so treat what you remember about ongoing situations as possibly stale. Use web search to check the facts this question turns on: recent results, schedules, official data releases, announcements, and the current status of whatever the rules reference. Prefer primary and official sources, and the settlement source itself when one is named. A few targeted searches are enough; stop once you know the facts that matter. If you still cannot establish them, report low confidence rather than guessing.`

const knowledgeWithoutSearch = `Be honest about what you do not know. Your training data ends before the current time and you cannot look anything up, so treat what you remember about ongoing situations as possibly stale. If the outcome depends on recent events you cannot know about (a game that has not been played, data not yet released, news since your training), keep your estimate close to the base rate and report low confidence rather than guessing.`

func systemPrompt(webSearch bool, now time.Time) string {
	knowledge := knowledgeWithoutSearch
	if webSearch {
		knowledge = knowledgeWithSearch
	}
	return strings.NewReplacer(
		"{{knowledge}}", knowledge,
		"{{now}}", now.UTC().Format("Monday, 2 January 2006, 15:04 UTC"),
	).Replace(systemPromptBase)
}

func timeUntil(now, t time.Time) string {
	d := t.Sub(now).Truncate(time.Minute)
	if d <= 0 {
		return "already passed"
	}
	unit := func(n int, name string) string {
		if n == 1 {
			return "1 " + name
		}
		return fmt.Sprintf("%d %ss", n, name)
	}
	days, hours, minutes := int(d.Hours())/24, int(d.Hours())%24, int(d.Minutes())%60
	switch {
	case days > 0:
		return "in " + unit(days, "day") + " " + unit(hours, "hour")
	case hours > 0:
		return "in " + unit(hours, "hour") + " " + unit(minutes, "minute")
	default:
		return "in " + unit(minutes, "minute")
	}
}

// UserPrompt renders the market for the model. It takes a MarketContext, not
// a kalshi.Market, so there is no price field it could leak.
func UserPrompt(m MarketContext, now time.Time) string {
	var b strings.Builder
	line := func(label, value string) {
		if value = strings.TrimSpace(value); value != "" {
			fmt.Fprintf(&b, "%s: %s\n", label, value)
		}
	}
	timeLine := func(label string, t time.Time) {
		if !t.IsZero() {
			line(label, t.UTC().Format(time.RFC3339)+" ("+timeUntil(now, t)+")")
		}
	}

	line("Current time (UTC)", now.UTC().Format(time.RFC3339))
	b.WriteString("\n")

	line("Market ticker", m.Ticker)
	series := m.SeriesTitle
	if series != "" && m.Category != "" {
		series += " (" + m.Category + ")"
	}
	line("Series", series)
	event := m.EventTitle
	if event != "" && m.EventSubtitle != "" {
		event += " - " + m.EventSubtitle
	}
	line("Event", event)
	line("Market title", m.Title)
	line("Market subtitle", m.Subtitle)
	line("YES outcome", m.YesSubTitle)
	b.WriteString("\n")

	timeLine("Trading closes (UTC)", m.CloseTime)
	timeLine("Expected expiration (UTC)", m.ExpectedExpiration)
	timeLine("Latest possible expiration (UTC)", m.LatestExpiration)
	if m.CanCloseEarly {
		early := "yes"
		if c := strings.TrimSpace(m.EarlyCloseCondition); c != "" {
			early += " - " + c
		}
		line("May close early", early)
	}
	line("Settlement sources", strings.Join(m.SettlementSources, "; "))

	section := func(title, body string) {
		if body = strings.TrimSpace(body); body != "" {
			fmt.Fprintf(&b, "\n%s:\n%s\n", title, body)
		}
	}
	section("Primary resolution rules", m.RulesPrimary)
	section("Secondary resolution rules", m.RulesSecondary)

	b.WriteString("\nEstimate the probability that this market resolves YES and submit it with submit_forecast.")
	return b.String()
}
