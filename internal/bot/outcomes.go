package bot

import (
	"context"
	"io"
	"time"

	"kalshi-claude-bot/internal/report"
	"kalshi-claude-bot/internal/store"
)

// outcomeCheckInterval limits how often a running bot asks Kalshi whether
// its forecast markets have resolved.
const outcomeCheckInterval = time.Hour

// UpdateOutcomes records the result of every market the bot forecast or
// traded that has resolved since the last check, and returns how many were
// new. Markets are asked about for as long as they have no result, because
// Kalshi moves old markets out of the data set this reads.
func (b *Bot) UpdateOutcomes(ctx context.Context) (int, error) {
	now := b.now().UTC()
	pending, err := b.store.UnresolvedMarkets(ctx)
	if err != nil || len(pending) == 0 {
		return 0, err
	}
	tickers := make([]string, len(pending))
	wanted := make(map[string]bool, len(pending))
	for i, m := range pending {
		tickers[i] = m.Ticker
		wanted[m.Ticker] = true
	}
	markets, err := b.client.MarketsByTicker(ctx, tickers)
	if err != nil {
		return 0, err
	}
	recorded := 0
	for _, m := range markets {
		if !wanted[m.Ticker] || !m.Resolved() {
			continue
		}
		o := store.Outcome{
			Ticker: m.Ticker, Result: m.Result, Title: m.Title,
			SettledAt: m.SettlementTS.Time, RecordedAt: now,
		}
		// The category is a convenience for the report; a market without
		// one is still scored.
		if meta, err := b.metadata(ctx, m, now); err == nil {
			o.Category = meta.series.Category
		} else if ctx.Err() != nil {
			return recorded, ctx.Err()
		}
		if err := b.store.SaveOutcome(ctx, o); err != nil {
			return recorded, err
		}
		recorded++
	}
	return recorded, nil
}

// updateOutcomesIfDue keeps outcomes current while the bot runs, so the
// record does not depend on the report being run before markets are archived.
func (b *Bot) updateOutcomesIfDue(ctx context.Context, now time.Time) {
	if now.Sub(b.outcomesCheckedAt) < outcomeCheckInterval {
		return
	}
	b.outcomesCheckedAt = now
	n, err := b.UpdateOutcomes(ctx)
	if err != nil {
		b.log.Warn("could not update market outcomes", "error", err)
		return
	}
	if n > 0 {
		b.log.Info("recorded market outcomes", "markets", n)
	}
}

// Report brings outcomes up to date and writes the forecast report.
func (b *Bot) Report(ctx context.Context, w io.Writer) error {
	if n, err := b.UpdateOutcomes(ctx); err != nil {
		b.log.Warn("could not update market outcomes; reporting on those already recorded", "error", err)
	} else {
		b.log.Debug("market outcomes updated", "new", n)
	}

	forecasts, err := b.store.ResolvedForecasts(ctx)
	if err != nil {
		return err
	}
	orders, err := b.store.ResolvedOrders(ctx)
	if err != nil {
		return err
	}
	totals, err := b.store.Totals(ctx)
	if err != nil {
		return err
	}
	in := report.Input{
		GeneratedAt:    b.now(),
		TotalForecasts: totals.Forecasts,
		TotalMarkets:   totals.ForecastMarkets,
		FirstForecast:  totals.FirstForecast,
		LastForecast:   totals.LastForecast,
		ModelCostUSD:   -1,
	}
	if b.cfg.Pricing.Known() {
		if in.ModelCostUSD, _, err = b.spendSince(ctx, time.Unix(0, 0)); err != nil {
			return err
		}
	}
	for _, f := range forecasts {
		in.Forecasts = append(in.Forecasts, report.Forecast{
			Ticker: f.Ticker, Category: f.Outcome.Category,
			Probability: f.Probability, MarketMid: f.YesMid,
			Yes: f.Outcome.Result == store.ResultYes, At: f.EvaluatedAt,
		})
	}
	for _, o := range orders {
		in.Trades = append(in.Trades, report.Trade{
			Ticker: o.Ticker, Paper: o.DryRun, Sell: o.Action == store.ActionSell, Side: o.Side,
			Contracts: o.Filled, USD: o.CostUSD, FeeUSD: o.FeeUSD,
			Won: o.Side == o.Result,
		})
	}
	weights, err := b.fitWeights(ctx)
	if err != nil {
		return err
	}
	in.Trust = &report.Trust{
		Fixed: !b.cfg.ForecastWeightAuto, FixedWeight: b.cfg.ForecastWeight,
		Prior: b.cfg.ForecastWeightPrior, PriorMarkets: b.cfg.ForecastWeightPriorMarkets,
		Overall: report.Weight{N: weights.N, Fitted: weights.Fitted, Used: weights.Overall},
	}
	for _, c := range weights.Categories {
		in.Trust.Categories = append(in.Trust.Categories,
			report.Weight{Category: c.Category, N: c.N, Fitted: c.Fitted, Used: c.Weight, Closed: c.Closed, KeptOpen: c.KeptOpen})
	}
	return report.Render(w, report.Build(in))
}
