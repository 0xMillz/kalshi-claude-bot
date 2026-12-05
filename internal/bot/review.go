package bot

import (
	"context"
	"math"
	"time"

	"kalshi-claude-bot/internal/budget"
	"kalshi-claude-bot/internal/forecaster"
	"kalshi-claude-bot/internal/kalshi"
	"kalshi-claude-bot/internal/store"
	"kalshi-claude-bot/internal/strategy"
)

const (
	// reviewMinGap keeps a market whose price swings back and forth from
	// being re-forecast every cycle.
	reviewMinGap = time.Hour

	reviewScheduled  = "scheduled"
	reviewPriceMoved = "price_moved"
	reviewRetry      = "last_forecast_failed"
)

type reviewInput struct {
	now        time.Time
	forecastAt time.Time
	// failed means the latest forecast attempt recorded an error.
	failed  bool
	expires time.Time
	// midThen and midNow are the YES mid at the last forecast and now.
	midThen, midNow float64
}

// reviewReason says why a held position's forecast should be refreshed, or
// returns "" when it should not be. Scheduled reviews come at a fixed share
// of the time left, so they are rare while settlement is far off and
// frequent as it approaches.
func (b *Bot) reviewReason(in reviewInput) string {
	left := in.expires.Sub(in.now)
	if !in.expires.IsZero() && left < b.cfg.MinTimeToExpiry {
		// The same cutoff as for buying: this close to settlement a
		// forecast lags what the price already shows.
		return ""
	}
	age := in.now.Sub(in.forecastAt)
	if age < reviewMinGap {
		return ""
	}
	if in.failed {
		return reviewRetry
	}
	if b.cfg.StalePriceMove > 0 && math.Abs(in.midNow-in.midThen) > b.cfg.StalePriceMove {
		return reviewPriceMoved
	}
	interval := b.cfg.ReviewMaxInterval
	if !in.expires.IsZero() {
		interval = min(interval, time.Duration(float64(left)*b.cfg.ReviewIntervalShare))
	}
	if age >= max(interval, reviewMinGap) {
		return reviewScheduled
	}
	return ""
}

// review refreshes the forecast behind one position if it is due. called
// reports whether the model was invoked, and costUSD what that cost.
func (b *Bot) review(ctx context.Context, ticker string, side kalshi.Side, contracts int64, pace *budget.Pace, now time.Time) (called bool, costUSD float64, err error) {
	last, found, err := b.store.LatestForecast(ctx, ticker)
	if err != nil || !found {
		return false, 0, err
	}
	m, err := b.client.GetMarket(ctx, ticker)
	if err != nil {
		b.log.Warn("could not load the market to review a position", "ticker", ticker, "error", err)
		return false, 0, nil
	}
	if m.Status != kalshi.MarketStatusActive {
		return false, 0, nil
	}
	reason := b.reviewReason(reviewInput{
		now: now, forecastAt: last.EvaluatedAt, failed: last.Error != "",
		expires: expiry(m), midThen: last.YesMid, midNow: yesMid(m),
	})
	if reason == "" {
		return false, 0, nil
	}

	estimate := b.cfg.Pricing.Cost(typicalInput, typicalOutput, typicalSearches)
	if pace != nil {
		estimate = pace.EstimateUSD
	}
	bid := m.YesBid
	if side == kalshi.SideNo {
		bid = m.NoBid
	}
	value := float64(contracts) * bid.Float()
	if value < b.cfg.ReviewMinValueMultiple*estimate {
		// A review can only lead to a sale, and a sale recovers at most the
		// position's value at the bid, whatever prompted the review.
		b.log.Debug("position too small to review", "ticker", ticker, "reason", reason,
			"value_usd", round2(value), "review_cost_usd", round4(estimate))
		return false, 0, nil
	}
	sideMid := yesMid(m)
	if side == kalshi.SideNo {
		sideMid = 1 - sideMid
	}
	weight := b.forecastWeight(ctx, m, now)
	net := bid.Float() - strategy.FeePerContract(last.FeeRate, bid.Float())
	if net <= strategy.Blend(forecaster.MinProbability, sideMid, weight) {
		// The exit rule sells only above the blended value, and with this
		// little weight on the forecast not even the lowest one gets there.
		b.log.Debug("no forecast could lead to a sale; not reviewing", "ticker", ticker, "reason", reason,
			"forecast_weight", round4(weight))
		return false, 0, nil
	}
	if pace != nil && pace.Blocked() != "" {
		b.log.Debug("position review deferred by the model budget", "ticker", ticker, "reason", reason)
		return false, 0, nil
	}

	b.log.Info("reviewing position", "ticker", ticker, "side", side, "contracts", contracts, "reason", reason,
		"last_probability", last.Probability, "last_forecast_age", now.Sub(last.EvaluatedAt).Round(time.Minute),
		"position_value_usd", round2(value))
	var rec store.ForecastRecord
	rec, called, err = b.evaluate(ctx, m, now)
	if called {
		costUSD = b.cfg.Pricing.Cost(rec.InputTokens, rec.OutputTokens, rec.WebSearches)
		if pace != nil {
			pace.Spend(costUSD)
		}
	}
	return called, costUSD, err
}
