// Package bot runs the trading loop: scan markets, forecast the promising
// ones, and place orders where the forecast disagrees with the price by more
// than fees and the configured margin.
package bot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"kalshi-claude-bot/internal/budget"
	"kalshi-claude-bot/internal/config"
	"kalshi-claude-bot/internal/forecaster"
	"kalshi-claude-bot/internal/kalshi"
	"kalshi-claude-bot/internal/store"
	"kalshi-claude-bot/internal/strategy"
)

const (
	orderbookDepth = 5
	// failedForecastTTL keeps a market the model could not forecast from
	// being retried on every poll.
	failedForecastTTL = time.Hour
	minForecastTTL    = 15 * time.Minute
	metadataTTL       = 6 * time.Hour
	orderTimeout      = 20 * time.Second
	transferPolls     = 15
	// Kalshi's order reads lag writes, so an order is not declared missing
	// until it has had time to appear.
	reconcileMinAge  = 30 * time.Second
	reconcileGiveUp  = 10 * time.Minute
	reconcilePageLen = 200
	// minRelatedRoomUSD is the room under the related-markets cap below
	// which a group counts as full. Less than this buys under one contract
	// at most prices.
	minRelatedRoomUSD = 1.0
)

type Bot struct {
	cfg        config.Config
	client     *kalshi.Client
	forecaster forecaster.Forecaster
	// screener, when set, is a cheaper forecaster that decides which
	// markets get a forecast from the main one.
	screener forecaster.Forecaster
	store    *store.Store
	params   strategy.Params
	log      *slog.Logger
	now      func() time.Time
	// transferPoll is how often a shard balance is re-read while a transfer
	// is in flight. Kalshi allows one balance read per second.
	transferPoll time.Duration

	outcomesCheckedAt time.Time
	weights           strategy.Weights

	events map[string]cached[kalshi.Event]
	series map[string]cached[kalshi.Series]
	// eventOf maps a market ticker to its event, for positions, which the
	// exchange reports by market only.
	eventOf map[string]string
}

type cached[T any] struct {
	value     T
	fetchedAt time.Time
}

func New(cfg config.Config, client *kalshi.Client, fc forecaster.Forecaster, st *store.Store, logger *slog.Logger) *Bot {
	return &Bot{
		cfg:        cfg,
		client:     client,
		forecaster: fc,
		store:      st,
		params: strategy.Params{
			MinEdge:         cfg.MinEdge,
			MaxEdge:         cfg.MaxEdge,
			KellyFraction:   cfg.KellyFraction,
			MaxBetPct:       cfg.MaxBetPct,
			MaxSpread:       cfg.MaxSpread,
			MinTimeToExpiry: cfg.MinTimeToExpiry,
			MaxTimeToExpiry: cfg.MaxTimeToExpiry,
			MinVolume24h:    cfg.MinVolume24h,
			MediumRiskScale: 0.5,
		},
		log:          logger,
		now:          time.Now,
		transferPoll: time.Second,
		events:       make(map[string]cached[kalshi.Event]),
		series:       make(map[string]cached[kalshi.Series]),
		eventOf:      make(map[string]string),
	}
}

// SetScreener makes fc the first pass over each new market: the main
// forecaster then runs only on markets where fc's forecast shows an edge.
func (b *Bot) SetScreener(fc forecaster.Forecaster) { b.screener = fc }

// SetClock replaces the bot's time source, for tests.
func (b *Bot) SetClock(now func() time.Time) { b.now = now }

// Preflight verifies the Kalshi credentials before the first cycle. Live
// trading cannot start without them; a dry run only warns.
func (b *Bot) Preflight(ctx context.Context) error {
	if !b.client.Authenticated() {
		b.log.Info("no Kalshi credentials configured; using public market data only")
		return nil
	}
	bal, err := b.client.GetBalance(ctx)
	if err != nil {
		if b.cfg.DryRun {
			b.log.Warn("Kalshi credential check failed; continuing because this is a dry run", "error", err)
			return nil
		}
		return fmt.Errorf("kalshi credential check: %w", err)
	}
	attrs := []any{"balance_usd", cents(bal.Balance), "portfolio_value_usd", cents(bal.PortfolioValue)}
	if len(bal.Shards) > 1 {
		attrs = append(attrs, "balance_by_shard_usd", describeShards(bal.Shards))
	}
	b.log.Info("Kalshi credentials verified", attrs...)
	return nil
}

// Run executes cycles until ctx is cancelled. A failed cycle is logged and
// the loop continues at the next interval.
func (b *Bot) Run(ctx context.Context) error {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		started := time.Now()
		if err := b.RunCycle(ctx); err != nil && ctx.Err() == nil {
			b.log.Error("cycle failed", "error", err)
		}
		timer.Reset(max(b.cfg.PollInterval-time.Since(started), 0))
	}
}

// account is the bot's view of what it can spend and what it already holds.
// It is updated in place as orders are placed within a cycle.
type account struct {
	bankroll float64
	cash     float64
	// shardCash is cash by exchange shard; nil when the split is unknown,
	// as in a dry run.
	shardCash map[int]float64
	// pooled means cash on any shard can fund any order, because the bot
	// moves it where it is needed.
	pooled   bool
	exposure float64
	// related is exposure by group of markets that tend to move together.
	related map[string]float64
	// ungrouped is exposure whose groups could not be looked up. It counts
	// against every group so the cap errs toward holding back.
	ungrouped   float64
	heldTickers map[string]bool
	heldEvents  map[string]bool
	cooldown    map[string]bool
}

func (a *account) exposureBudget(maxPct float64) float64 {
	return a.bankroll*maxPct - a.exposure
}

// cashOn is what an order on the given exchange shard can spend. Kalshi does
// not move cash between shards for API orders.
func (a *account) cashOn(shard int) float64 {
	if a.shardCash == nil || a.pooled {
		return a.cash
	}
	return math.Min(a.cash, a.shardCash[shard])
}

func (a *account) setShards(shards []kalshi.ShardBalance) {
	a.shardCash = make(map[int]float64, len(shards))
	for _, sh := range shards {
		a.shardCash[sh.ExchangeIndex] = float64(sh.Balance)
	}
}

func (a *account) spend(shard int, usd float64) {
	a.cash -= usd
	if a.shardCash != nil {
		a.shardCash[shard] -= usd
	}
}

func (a *account) relatedExposure(groups []string) float64 {
	var most float64
	for _, g := range groups {
		most = math.Max(most, a.related[g])
	}
	return most + a.ungrouped
}

func (a *account) expose(groups []string, usd float64) {
	a.exposure += usd
	for _, g := range groups {
		a.related[g] += usd
	}
}

func (a *account) hold(ticker, eventTicker string) {
	a.heldTickers[ticker] = true
	if eventTicker != "" {
		a.heldEvents[eventTicker] = true
	}
}

type cycleStats struct {
	scanned, candidates, cacheHits, forecasts, forecastErrors, orders int
	// deferred counts candidates left unforecast because of budget pacing.
	deferred int
	// noEdgePossible counts candidates skipped because no forecast, however
	// extreme, would leave an edge at the weight forecasts are given.
	noEdgePossible int
	// screens counts screening forecasts made, and screenedOut the
	// candidates a screen, new or cached, kept from a full forecast.
	screens, screenedOut int
	// excluded counts candidates in a category listed in EXCLUDE_CATEGORIES.
	excluded int
	// closed counts candidates in a category closed because the market
	// price has clearly beaten the forecasts there.
	closed int
	// relatedCapped counts candidates whose group is at MAX_RELATED_EXPOSURE_PCT.
	relatedCapped int
	// unfunded counts candidates on an exchange shard holding no cash.
	unfunded int
	costUSD  float64
}

// RunCycle performs one scan-forecast-trade pass.
func (b *Bot) RunCycle(ctx context.Context) error {
	started := b.now()
	now := started.UTC()

	b.updateOutcomesIfDue(ctx, now)
	if err := b.refreshWeights(ctx); err != nil {
		return err
	}
	var held positionStats
	if !b.cfg.DryRun {
		b.reconcileOrders(ctx, now)
		if b.cfg.SellAboveForecast {
			var err error
			if held, err = b.managePositions(ctx, now); err != nil {
				return err
			}
		}
	}
	acct, halted, err := b.loadAccount(ctx, now)
	if err != nil {
		return fmt.Errorf("load account: %w", err)
	}
	if halted {
		b.log.Warn("daily loss circuit breaker is tripped; no new orders until the next UTC day",
			"max_daily_loss_usd", b.cfg.MaxDailyLossUSD)
		return nil
	}

	markets, err := b.scan(ctx)
	if err != nil {
		return fmt.Errorf("scan markets: %w", err)
	}
	candidates, skipped := b.selectCandidates(markets, acct, now)
	stats := cycleStats{scanned: len(markets), candidates: len(candidates)}
	// Each market is counted under the first filter it fails.
	if len(candidates) == 0 && len(markets) > 0 {
		b.log.Info("no markets passed the filters", "skipped_by_reason", skipped)
	} else {
		b.log.Debug("markets filtered", "skipped_by_reason", skipped)
	}

	forecastsLeft, err := b.forecastBudget(ctx, now)
	if err != nil {
		return err
	}
	// Reviews of held positions count against the same per-cycle limit.
	forecastsLeft = max(forecastsLeft-held.reviews, 0)
	stats.costUSD += held.costUSD
	pace, err := b.modelPace(ctx, now)
	if err != nil {
		return err
	}
	perEvent := make(map[string]int)
	warnedShards := make(map[int]bool)

	for _, m := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		if math.Min(acct.cash, acct.exposureBudget(b.cfg.MaxTotalExposurePct)) <= 0 {
			b.log.Info("no cash or exposure budget left for new positions; ending cycle early",
				"cash_usd", round2(acct.cash), "exposure_usd", round2(acct.exposure))
			break
		}
		// An order placed earlier in this cycle can put its whole event off limits.
		if acct.heldEvents[m.EventTicker] {
			continue
		}
		if acct.cashOn(m.ExchangeIndex) <= 0 {
			if !warnedShards[m.ExchangeIndex] {
				warnedShards[m.ExchangeIndex] = true
				b.log.Warn("no cash on this exchange shard; skipping its markets. Kalshi funds API orders only from the market's own shard: set AUTO_TRANSFER=true or move cash at https://kalshi.com/account/exchange-indexes",
					"exchange_index", m.ExchangeIndex, "cash_usd", round2(acct.cash))
			}
			stats.unfunded++
			continue
		}
		if len(b.cfg.ExcludeCategories) > 0 {
			excluded, err := b.inExcludedCategory(ctx, m, now)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				// A market whose category is unknown is left alone rather
				// than risk trading one the user ruled out.
				b.log.Warn("could not look up market category; skipping", "ticker", m.Ticker, "error", err)
				continue
			}
			if excluded {
				stats.excluded++
				continue
			}
		}
		if b.inClosedCategory(ctx, m, now) {
			stats.closed++
			continue
		}

		var groups []string
		if b.cfg.MaxRelatedExposurePct > 0 {
			groups, err = b.relatedGroups(ctx, m.EventTicker, now)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				b.log.Warn("could not look up related markets; skipping", "ticker", m.Ticker, "error", err)
				continue
			}
			// Checked before forecasting: a forecast for a market the cap
			// rules out is money spent on nothing.
			if b.relatedBudget(acct, groups) < minRelatedRoomUSD {
				stats.relatedCapped++
				continue
			}
		}

		rec, fresh, err := b.cachedForecast(ctx, m, now)
		if err != nil {
			return err
		}
		if fresh {
			stats.cacheHits++
		} else {
			weight := b.forecastWeight(ctx, m, now)
			if !b.edgePossible(m, weight) {
				stats.noEdgePossible++
				continue
			}
			// A screen and a full forecast each count as one model call
			// against the per-cycle, per-event and per-day limits.
			canCall := func() bool {
				if forecastsLeft <= 0 || perEvent[m.EventTicker] >= b.cfg.MaxForecastsPerEvent {
					return false
				}
				if pace != nil && pace.Blocked() != "" {
					stats.deferred++
					return false
				}
				return true
			}
			spent := func(r store.ForecastRecord) {
				forecastsLeft--
				perEvent[m.EventTicker]++
				cost := b.pricing(r.Model, r.Stage).Cost(r.InputTokens, r.OutputTokens, r.WebSearches)
				stats.costUSD += cost
				if pace != nil {
					pace.Spend(cost)
				}
			}
			// failed reports whether err ends the cycle, having logged it
			// and counted it otherwise.
			failed := func(what string, err error) error {
				switch {
				case ctx.Err() != nil:
					return ctx.Err()
				case errors.Is(err, forecaster.ErrMisconfigured):
					return err
				case errors.Is(err, forecaster.ErrUnavailable):
					// The API is struggling; stop spending requests on it
					// this cycle and trade on cached forecasts only.
					forecastsLeft = 0
				}
				stats.forecastErrors++
				b.log.Warn(what+" failed", "ticker", m.Ticker, "error", err)
				return nil
			}

			if b.screener != nil {
				screen, cached, err := b.cachedScreen(ctx, m, now)
				if err != nil {
					return err
				}
				if !cached {
					if !canCall() {
						continue
					}
					var called bool
					screen, called, err = b.forecast(ctx, m, now, b.screener, store.StageScreen)
					if called {
						stats.screens++
						spent(screen)
					}
					if err != nil {
						if err := failed("screening forecast", err); err != nil {
							return err
						}
						continue
					}
				}
				if !b.passesScreen(m, screen, weight) {
					stats.screenedOut++
					continue
				}
			}

			if !canCall() {
				continue
			}
			var called bool
			rec, called, err = b.evaluate(ctx, m, now)
			if called {
				stats.forecasts++
				spent(rec)
			}
			if err != nil {
				if err := failed("forecast", err); err != nil {
					return err
				}
				continue
			}
		}
		if rec.Error != "" {
			continue
		}
		if b.consider(ctx, m, rec, acct, groups, now) {
			stats.orders++
		}
	}

	attrs := []any{
		"markets_scanned", stats.scanned, "candidates", stats.candidates,
		"cached_forecasts", stats.cacheHits, "new_forecasts", stats.forecasts,
		"forecast_errors", stats.forecastErrors, "orders", stats.orders,
	}
	if b.screener != nil {
		attrs = append(attrs, "screens", stats.screens, "screened_out", stats.screenedOut)
	}
	if stats.noEdgePossible > 0 {
		attrs = append(attrs, "no_edge_possible", stats.noEdgePossible)
	}
	if len(b.cfg.ExcludeCategories) > 0 {
		attrs = append(attrs, "excluded_by_category", stats.excluded)
	}
	if stats.closed > 0 {
		attrs = append(attrs, "in_closed_category", stats.closed)
	}
	if b.cfg.MaxRelatedExposurePct > 0 {
		attrs = append(attrs, "at_related_cap", stats.relatedCapped)
	}
	if b.cfg.SellAboveForecast && !b.cfg.DryRun {
		if b.cfg.ReviewPositions {
			attrs = append(attrs, "position_reviews", held.reviews)
		}
		attrs = append(attrs, "sell_orders", held.sold)
	}
	if stats.unfunded > 0 {
		attrs = append(attrs, "on_unfunded_shard", stats.unfunded)
	}
	if b.cfg.Pricing.Known() {
		attrs = append(attrs, "model_cost_usd", round4(stats.costUSD))
	}
	attrs = append(attrs, "dry_run", b.cfg.DryRun, "duration", b.now().Sub(started).Round(time.Millisecond))
	b.log.Info("cycle complete", attrs...)
	if pace != nil {
		b.logPace(*pace, stats.deferred)
	}
	return nil
}

const (
	// A forecast's cost is estimated from recent history once there is
	// enough of it, and from these typical figures before then.
	estimateWindow   = 7 * 24 * time.Hour
	estimateMinCalls = 5
	typicalInput     = 45_000
	typicalOutput    = 1_000
	typicalSearches  = 2
)

// modelPace loads this month's model spend for budget pacing. It returns nil
// when no monthly budget is set.
func (b *Bot) modelPace(ctx context.Context, now time.Time) (*budget.Pace, error) {
	if b.cfg.MonthlyBudgetUSD <= 0 {
		return nil, nil
	}
	monthStart, _ := budget.MonthBounds(now)
	month, _, err := b.spendSince(ctx, monthStart)
	if err != nil {
		return nil, err
	}
	day, _, err := b.spendSince(ctx, now.Add(-24*time.Hour))
	if err != nil {
		return nil, err
	}
	recent, calls, err := b.spendSince(ctx, now.Add(-estimateWindow))
	if err != nil {
		return nil, err
	}
	estimate := b.cfg.Pricing.Cost(typicalInput, typicalOutput, typicalSearches)
	if calls >= estimateMinCalls {
		estimate = recent / float64(calls)
	}
	return &budget.Pace{
		BudgetUSD:     b.cfg.MonthlyBudgetUSD,
		MonthSpentUSD: month,
		DaySpentUSD:   day,
		EstimateUSD:   estimate,
		Now:           now,
	}, nil
}

func (b *Bot) spendSince(ctx context.Context, t time.Time) (usd float64, calls int, err error) {
	usage, err := b.store.UsageSince(ctx, t)
	if err != nil {
		return 0, 0, err
	}
	for _, u := range usage {
		usd += b.pricing(u.Model, u.Stage).Cost(u.InputTokens, u.OutputTokens, u.WebSearches)
		calls += u.Calls
	}
	return usd, calls, nil
}

// pricing is what a call to model cost. History recorded under a model that
// is no longer configured keeps that model's list price where it has one.
func (b *Bot) pricing(model, stage string) budget.Pricing {
	switch {
	case stage == store.StageScreen && model == b.cfg.ScreenModel:
		return b.cfg.ScreenPricing
	case model == b.cfg.Model:
		return b.cfg.Pricing
	}
	price := b.cfg.Pricing
	if in, out, ok := budget.ListPrice(model); ok {
		price.InputPerMTok, price.OutputPerMTok = in, out
	}
	return price
}

func (b *Bot) logPace(pace budget.Pace, deferred int) {
	status := "on pace"
	switch pace.Blocked() {
	case budget.BlockedAheadOfPace:
		wait := strings.TrimSuffix(max(pace.Wait(), time.Minute).Round(time.Minute).String(), "0s")
		status = fmt.Sprintf("waiting about %s for the next forecast's allowance", wait)
	case budget.BlockedCatchUpCap:
		status = "at the 24h catch-up cap"
	}
	b.log.Info("model budget",
		"month_spent_usd", round2(pace.MonthSpentUSD), "month_budget_usd", pace.BudgetUSD,
		"allowance_to_date_usd", round2(pace.AccruedUSD()), "last_24h_usd", round2(pace.DaySpentUSD),
		"max_24h_usd", round2(pace.DayCapUSD()), "per_forecast_usd", round4(pace.EstimateUSD),
		"forecasts_deferred", deferred, "status", status)
}

func (b *Bot) loadAccount(ctx context.Context, now time.Time) (*account, bool, error) {
	acct := &account{
		heldTickers: make(map[string]bool),
		heldEvents:  make(map[string]bool),
		cooldown:    make(map[string]bool),
		related:     make(map[string]float64),
	}
	if b.cfg.OrderCooldown > 0 {
		recent, err := b.store.OrdersSince(ctx, now.Add(-b.cfg.OrderCooldown), b.cfg.DryRun)
		if err != nil {
			return nil, false, err
		}
		for _, o := range recent {
			acct.cooldown[o.Ticker] = true
		}
	}

	if b.cfg.DryRun {
		paper, err := b.store.OpenPaperOrders(ctx, now)
		if err != nil {
			return nil, false, err
		}
		for _, o := range paper {
			acct.hold(o.Ticker, o.EventTicker)
			b.exposeHeld(ctx, acct, o.Ticker, o.EventTicker, o.CostUSD+o.FeeUSD, now)
		}
		acct.bankroll = b.cfg.BankrollUSD
		acct.cash = acct.bankroll - acct.exposure
		return acct, false, nil
	}

	bal, err := b.client.GetBalance(ctx)
	if err != nil {
		return nil, false, err
	}
	// Money moved in or out today is not trading profit or loss, so the
	// day's equity is tracked with it taken out.
	deposited, err := b.netDeposits(ctx, now.Truncate(24*time.Hour))
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		b.log.Warn("could not load deposits and withdrawals; any made today will count toward the daily loss limit as profit or loss", "error", err)
	}
	day, err := b.store.ObserveEquity(ctx, now.Format(time.DateOnly), bal.EquityCents()-deposited)
	if err != nil {
		return nil, false, err
	}
	loss := cents(day.LossCents())
	if !day.Halted() && loss >= b.cfg.MaxDailyLossUSD {
		if err := b.store.HaltDay(ctx, day.Day, now); err != nil {
			return nil, false, err
		}
		b.log.Error("daily loss limit reached; halting new orders",
			"loss_usd", loss, "max_daily_loss_usd", b.cfg.MaxDailyLossUSD,
			"start_equity_usd", cents(day.StartCents), "equity_usd", cents(day.LastCents),
			"net_deposits_today_usd", cents(deposited))
		return acct, true, nil
	}
	if day.Halted() {
		return acct, true, nil
	}

	positions, err := b.client.GetOpenPositions(ctx)
	if err != nil {
		return nil, false, err
	}
	for _, p := range positions.Markets {
		if p.Position != 0 {
			acct.heldTickers[p.Ticker] = true
			b.exposeHeld(ctx, acct, p.Ticker, "", float64(p.MarketExposure), now)
		}
	}
	for _, e := range positions.Events {
		if e.EventExposure > 0 {
			acct.heldEvents[e.EventTicker] = true
		}
	}
	// An order whose outcome is still unknown may be a position already.
	unresolved, err := b.store.UnresolvedOrders(ctx)
	if err != nil {
		return nil, false, err
	}
	for _, o := range unresolved {
		acct.hold(o.Ticker, o.EventTicker)
		if o.Action != store.ActionSell {
			b.exposeHeld(ctx, acct, o.Ticker, o.EventTicker, o.Price*float64(o.Contracts), now)
		}
	}

	acct.bankroll = math.Min(b.cfg.BankrollUSD, cents(bal.EquityCents()))
	acct.cash = cents(bal.Balance)
	if len(bal.Shards) > 0 {
		acct.setShards(bal.Shards)
		acct.pooled = b.cfg.AutoTransfer
	}
	b.log.Debug("account loaded", "bankroll_usd", round2(acct.bankroll), "cash_usd", round2(acct.cash),
		"exposure_usd", round2(acct.exposure), "day_pnl_usd", -loss, "net_deposits_today_usd", cents(deposited))
	return acct, false, nil
}

// netDeposits is the cash, in cents, that deposits added to the balance
// since the given time, less what withdrawals took out.
func (b *Bot) netDeposits(ctx context.Context, since time.Time) (int64, error) {
	deposits, err := b.client.GetDeposits(ctx)
	if err != nil {
		return 0, err
	}
	withdrawals, err := b.client.GetWithdrawals(ctx)
	if err != nil {
		return 0, err
	}
	var net int64
	for _, d := range deposits {
		// A deposit reaches the balance when it is applied, which can be
		// days after it was created.
		at := d.CreatedTS
		if d.FinalizedTS != nil {
			at = *d.FinalizedTS
		}
		if d.Status == kalshi.MovementApplied && at >= since.Unix() {
			net += d.AmountCents
		}
	}
	for _, w := range withdrawals {
		// A withdrawal is assumed to leave the balance when it is requested.
		// Counting one that has not left yet only delays the loss limit;
		// missing one that has would trip it on money that was not lost.
		if (w.Status == kalshi.MovementPending || w.Status == kalshi.MovementApplied) && w.CreatedTS >= since.Unix() {
			net -= w.AmountCents
		}
	}
	return net, nil
}

func (b *Bot) scan(ctx context.Context) ([]kalshi.Market, error) {
	params := kalshi.ListMarketsParams{Status: "open", ExcludeMultivariate: true}
	if len(b.cfg.SeriesTickers) == 0 {
		markets, truncated, err := b.client.AllMarkets(ctx, params, b.cfg.MaxMarketsPerScan)
		if truncated {
			b.log.Warn("market scan hit MAX_MARKETS_PER_SCAN; older markets were not considered. Set SERIES_TICKERS to focus the scan",
				"limit", b.cfg.MaxMarketsPerScan)
		}
		return markets, err
	}
	var all []kalshi.Market
	for _, s := range b.cfg.SeriesTickers {
		remaining := b.cfg.MaxMarketsPerScan - len(all)
		if remaining <= 0 {
			break
		}
		params.SeriesTicker = s
		markets, _, err := b.client.AllMarkets(ctx, params, remaining)
		if err != nil {
			return nil, fmt.Errorf("series %s: %w", s, err)
		}
		all = append(all, markets...)
	}
	return all, nil
}

// expiry is the earliest time a market is expected to resolve. Markets that
// can close early often report a close time days after the actual event.
func expiry(m kalshi.Market) time.Time {
	t := m.CloseTime.Time
	if e := m.ExpectedExpirationTime.Time; !e.IsZero() && (t.IsZero() || e.Before(t)) {
		t = e
	}
	return t
}

func yesMid(m kalshi.Market) float64 { return (m.YesBid.Float() + m.YesAsk.Float()) / 2 }

// selectCandidates drops markets the bot cannot or should not trade and
// orders the rest by 24h volume, so a limited forecast budget goes to the
// most liquid markets first.
func (b *Bot) selectCandidates(markets []kalshi.Market, acct *account, now time.Time) ([]kalshi.Market, map[string]int) {
	skipped := make(map[string]int)
	var out []kalshi.Market
	for _, m := range markets {
		var reason string
		switch {
		case acct.heldTickers[m.Ticker]:
			reason = "already_held"
		case acct.heldEvents[m.EventTicker]:
			reason = "event_already_held"
		case acct.cooldown[m.Ticker]:
			reason = "order_cooldown"
		default:
			reason = b.params.Prefilter(strategy.MarketSnapshot{
				Binary:    m.MarketType == kalshi.MarketTypeBinary,
				Active:    m.Status == kalshi.MarketStatusActive,
				ExpiresAt: expiry(m),
				YesBid:    m.YesBid.Float(),
				YesAsk:    m.YesAsk.Float(),
				Volume24h: m.Volume24h.Float(),
			}, now)
		}
		if reason != "" {
			skipped[reason]++
			continue
		}
		out = append(out, m)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Volume24h > out[j].Volume24h })
	return out, skipped
}

func (b *Bot) forecastBudget(ctx context.Context, now time.Time) (int, error) {
	dayStart := now.Truncate(24 * time.Hour)
	used, err := b.store.CountModelCallsSince(ctx, dayStart)
	if err != nil {
		return 0, err
	}
	left := min(b.cfg.MaxForecastsPerCycle, b.cfg.MaxForecastsPerDay-used)
	if left <= 0 {
		b.log.Info("daily forecast budget is spent; trading on cached forecasts only",
			"used_today", used, "max_per_day", b.cfg.MaxForecastsPerDay)
		return 0, nil
	}
	return left, nil
}

// cachedForecast returns the latest stored evaluation and whether it can
// still be used. Beyond the rules in stillFresh, a forecast older than the
// re-evaluation interval is not traded on: if it would now produce an order
// it is refreshed first.
func (b *Bot) cachedForecast(ctx context.Context, m kalshi.Market, now time.Time) (store.ForecastRecord, bool, error) {
	rec, found, err := b.store.LatestForecast(ctx, m.Ticker)
	if err != nil || !found {
		return rec, false, err
	}
	if !b.stillFresh(rec, m, now) {
		return rec, false, nil
	}
	if rec.Error == "" && now.Sub(rec.EvaluatedAt) >= b.cfg.ReevalInterval {
		blended := strategy.Blend(rec.Probability, yesMid(m), b.forecastWeight(ctx, m, now))
		if strategy.BestEdge(blended, listingQuote(m), rec.FeeRate) >= b.cfg.MinEdge {
			b.log.Debug("old forecast would now trade; re-evaluating first", "ticker", m.Ticker,
				"forecast_age", now.Sub(rec.EvaluatedAt).Round(time.Minute))
			return rec, false, nil
		}
	}
	return rec, true, nil
}

// cachedScreen returns the latest screening forecast and whether it can
// still be used.
func (b *Bot) cachedScreen(ctx context.Context, m kalshi.Market, now time.Time) (store.ForecastRecord, bool, error) {
	rec, found, err := b.store.LatestScreen(ctx, m.Ticker)
	if err != nil || !found {
		return rec, false, err
	}
	return rec, b.stillFresh(rec, m, now), nil
}

// stillFresh reports whether a stored evaluation of a market the bot does
// not hold can stand. It expires after the re-evaluation interval, or after
// a share of the time left to expiry when that is longer, since little
// changes from one day to the next in a market weeks from settling. It
// expires sooner near expiry, and at once if the price has moved enough to
// suggest the market has learned something the forecast has not.
func (b *Bot) stillFresh(rec store.ForecastRecord, m kalshi.Market, now time.Time) bool {
	age := now.Sub(rec.EvaluatedAt)
	if rec.Error != "" {
		return age < min(failedForecastTTL, b.cfg.ReevalInterval)
	}
	left := expiry(m).Sub(rec.EvaluatedAt)
	ttl := b.cfg.ReevalInterval
	if long := time.Duration(float64(left) * b.cfg.ReevalShare); long > ttl {
		ttl = min(long, max(b.cfg.ReviewMaxInterval, ttl))
	}
	if nearExpiry := left / 4; nearExpiry < ttl {
		ttl = max(nearExpiry, minForecastTTL)
	}
	if age >= ttl {
		return false
	}
	if b.cfg.StalePriceMove > 0 && math.Abs(yesMid(m)-rec.YesMid) > b.cfg.StalePriceMove {
		b.log.Debug("price moved since forecast; re-evaluating", "ticker", m.Ticker,
			"mid_then", rec.YesMid, "mid_now", yesMid(m))
		return false
	}
	return true
}

// edgePossible reports whether any forecast at all could leave the minimum
// edge on this market at the weight forecasts are given. When the weight is
// low and the price is not near an extreme, none can, and a forecast would
// be paid for with no trade able to follow. Fees are left out because the
// series' rate is not known yet, so a market is only skipped when it would
// fail even with no fee.
func (b *Bot) edgePossible(m kalshi.Market, weight float64) bool {
	q := listingQuote(m)
	best := math.Inf(-1)
	for _, p := range []float64{forecaster.MinProbability, forecaster.MaxProbability} {
		best = math.Max(best, strategy.BestEdge(strategy.Blend(p, q.YesMid(), weight), q, 0))
	}
	return best >= b.cfg.MinEdge
}

// passesScreen reports whether a screening forecast shows enough of an edge
// for the market to be worth a full forecast.
func (b *Bot) passesScreen(m kalshi.Market, screen store.ForecastRecord, weight float64) bool {
	if screen.Error != "" {
		return false
	}
	q := listingQuote(m)
	blended := strategy.Blend(screen.Probability, q.YesMid(), weight)
	return strategy.BestEdge(blended, q, screen.FeeRate) >= b.cfg.MinEdge*b.cfg.ScreenEdgeShare
}

type marketMeta struct {
	event   kalshi.Event
	series  kalshi.Series
	feeType string
	feeRate float64
}

func (b *Bot) metadata(ctx context.Context, m kalshi.Market, now time.Time) (marketMeta, error) {
	ev, ok := b.events[m.EventTicker]
	if !ok || now.Sub(ev.fetchedAt) > metadataTTL {
		event, err := b.client.GetEvent(ctx, m.EventTicker)
		if err != nil {
			return marketMeta{}, fmt.Errorf("get event %s: %w", m.EventTicker, err)
		}
		ev = cached[kalshi.Event]{event, now}
		b.events[m.EventTicker] = ev
	}
	se, ok := b.series[ev.value.SeriesTicker]
	if !ok || now.Sub(se.fetchedAt) > metadataTTL {
		series, err := b.client.GetSeries(ctx, ev.value.SeriesTicker)
		if err != nil {
			return marketMeta{}, fmt.Errorf("get series %s: %w", ev.value.SeriesTicker, err)
		}
		se = cached[kalshi.Series]{series, now}
		b.series[ev.value.SeriesTicker] = se
	}

	meta := marketMeta{event: ev.value, series: se.value, feeType: se.value.FeeType}
	multiplier := se.value.FeeMultiplier
	if ev.value.FeeTypeOverride != "" {
		meta.feeType = ev.value.FeeTypeOverride
		if ev.value.FeeMultiplierOverride != nil {
			multiplier = *ev.value.FeeMultiplierOverride
		}
	}
	// A missing multiplier is treated as the standard fee rather than as free
	// trading; overestimating fees only makes the bot more selective.
	if multiplier <= 0 {
		multiplier = 1
	}
	meta.feeRate = b.cfg.TakerFeeRate * multiplier
	return meta, nil
}

// relatedGroups names the sets of markets likely to move with this event's:
// its own series, and every series sharing one of that series' tags. Kalshi
// tags the daily, yearly and barrier bitcoin series alike with "BTC", for
// example, though each is a separate series and event.
func (b *Bot) relatedGroups(ctx context.Context, eventTicker string, now time.Time) ([]string, error) {
	meta, err := b.metadata(ctx, kalshi.Market{EventTicker: eventTicker}, now)
	if err != nil {
		return nil, err
	}
	groups := []string{"series:" + meta.series.Ticker}
	for _, tag := range meta.series.Tags {
		groups = append(groups, "tag:"+strings.ToLower(tag))
	}
	return groups, nil
}

// relatedBudget is what a new position in these groups may cost.
func (b *Bot) relatedBudget(acct *account, groups []string) float64 {
	if b.cfg.MaxRelatedExposurePct <= 0 {
		return math.Inf(1)
	}
	return acct.bankroll*b.cfg.MaxRelatedExposurePct - acct.relatedExposure(groups)
}

// exposeHeld adds an existing position's cost to the account. eventTicker
// may be empty, in which case it is looked up from the market.
func (b *Bot) exposeHeld(ctx context.Context, acct *account, ticker, eventTicker string, usd float64, now time.Time) {
	if b.cfg.MaxRelatedExposurePct <= 0 {
		acct.exposure += usd
		return
	}
	groups, err := b.heldGroups(ctx, ticker, eventTicker, now)
	if err != nil {
		b.log.Warn("could not look up a held position's related markets; counting it against every group", "ticker", ticker, "error", err)
		acct.exposure += usd
		acct.ungrouped += usd
		return
	}
	acct.expose(groups, usd)
}

func (b *Bot) heldGroups(ctx context.Context, ticker, eventTicker string, now time.Time) ([]string, error) {
	if eventTicker == "" {
		eventTicker = b.eventOf[ticker]
	}
	if eventTicker == "" {
		m, err := b.client.GetMarket(ctx, ticker)
		if err != nil {
			return nil, fmt.Errorf("get market %s: %w", ticker, err)
		}
		eventTicker = m.EventTicker
		b.eventOf[ticker] = eventTicker
	}
	return b.relatedGroups(ctx, eventTicker, now)
}

// eventFor returns a held market's event ticker, looking it up when the
// order history does not have it. It returns "" if the lookup fails.
func (b *Bot) eventFor(ctx context.Context, ticker, eventTicker string) string {
	if eventTicker != "" {
		return eventTicker
	}
	if known := b.eventOf[ticker]; known != "" {
		return known
	}
	m, err := b.client.GetMarket(ctx, ticker)
	if err != nil {
		return ""
	}
	b.eventOf[ticker] = m.EventTicker
	return m.EventTicker
}

// refreshWeights refits how far forecasts are trusted against prices from
// the markets that have resolved so far.
func (b *Bot) refreshWeights(ctx context.Context) error {
	if !b.cfg.ForecastWeightAuto {
		return nil
	}
	weights, err := b.fitWeights(ctx)
	if err != nil {
		return err
	}
	if weights.N != b.weights.N || weights.Overall != b.weights.Overall {
		b.log.Info("forecast weight fitted from resolved markets", "markets", weights.N,
			"overall_weight", round4(weights.Overall))
		// Before fees and the spread, a blended edge of MinEdge takes a
		// forecast MinEdge/weight from the price.
		if needed := b.cfg.MinEdge / weights.Overall; b.cfg.MaxEdge > 0 && needed > b.cfg.MaxEdge {
			b.log.Warn("no order can pass at the overall forecast weight: MIN_EDGE needs a forecast further from the price than MAX_EDGE allows. Forecasts are still made and scored, and orders resume if the weight rises",
				"overall_weight", round4(weights.Overall), "gap_needed", round4(needed), "max_edge", b.cfg.MaxEdge)
		}
	}
	for _, c := range weights.Categories {
		if c.Closed && !b.weights.Closed(c.Category) {
			b.log.Warn("category closed to new forecasts and positions: the market price has clearly beaten the forecasts there. CLOSE_CATEGORY_MIN_MARKETS=0 reopens it",
				"category", c.Category, "resolved_markets", c.N)
		}
	}
	b.weights = weights
	return nil
}

func (b *Bot) fitWeights(ctx context.Context) (strategy.Weights, error) {
	resolved, err := b.store.ResolvedForecasts(ctx)
	if err != nil {
		return strategy.Weights{}, err
	}
	// Each market counts once, on its first forecast, as in the report.
	seen := make(map[string]bool)
	var samples []strategy.Sample
	for _, f := range resolved {
		if seen[f.Ticker] {
			continue
		}
		seen[f.Ticker] = true
		samples = append(samples, strategy.Sample{
			Category: f.Outcome.Category, Model: f.Probability, Market: f.YesMid,
			Yes: f.Outcome.Result == store.ResultYes,
		})
	}
	closeAfter := b.cfg.CloseCategoryMinMarkets
	if !b.cfg.ForecastWeightAuto {
		closeAfter = 0
	}
	return strategy.FitWeights(samples, b.cfg.ForecastWeightPrior, b.cfg.ForecastWeightPriorMarkets, closeAfter,
		b.cfg.NeverCloseCategories...), nil
}

// inClosedCategory reports whether the market's category has been closed
// on its record. A market whose category cannot be looked up is not treated
// as closed; it gets the overall weight like any other.
func (b *Bot) inClosedCategory(ctx context.Context, m kalshi.Market, now time.Time) bool {
	if !b.cfg.ForecastWeightAuto || len(b.weights.Categories) == 0 {
		return false
	}
	meta, err := b.metadata(ctx, m, now)
	return err == nil && b.weights.Closed(meta.series.Category)
}

// forecastWeight is the trust placed in the forecast for this market
// against its price. A market whose category cannot be looked up gets the
// overall weight.
func (b *Bot) forecastWeight(ctx context.Context, m kalshi.Market, now time.Time) float64 {
	if !b.cfg.ForecastWeightAuto {
		return b.cfg.ForecastWeight
	}
	meta, err := b.metadata(ctx, m, now)
	if err != nil {
		b.log.Debug("could not look up market category for its forecast weight; using the overall weight",
			"ticker", m.Ticker, "error", err)
		return b.weights.Overall
	}
	return b.weights.For(meta.series.Category)
}

// inExcludedCategory checks the market's series against EXCLUDE_CATEGORIES.
// The market listing carries no category, so this costs an event and a series
// lookup the first time each is seen.
func (b *Bot) inExcludedCategory(ctx context.Context, m kalshi.Market, now time.Time) (bool, error) {
	meta, err := b.metadata(ctx, m, now)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(b.cfg.ExcludeCategories, func(c string) bool {
		return strings.EqualFold(c, meta.series.Category)
	}), nil
}

func marketContext(m kalshi.Market, meta marketMeta) forecaster.MarketContext {
	sources := meta.event.SettlementSources
	if len(sources) == 0 {
		sources = meta.series.SettlementSources
	}
	var names []string
	for _, s := range sources {
		switch {
		case s.Name != "" && s.URL != "":
			names = append(names, s.Name+" ("+s.URL+")")
		case s.Name != "":
			names = append(names, s.Name)
		case s.URL != "":
			names = append(names, s.URL)
		}
	}
	return forecaster.MarketContext{
		Ticker:              m.Ticker,
		SeriesTitle:         meta.series.Title,
		Category:            meta.series.Category,
		EventTitle:          meta.event.Title,
		EventSubtitle:       meta.event.SubTitle,
		Title:               m.Title,
		Subtitle:            m.Subtitle,
		YesSubTitle:         m.YesSubTitle,
		RulesPrimary:        m.RulesPrimary,
		RulesSecondary:      m.RulesSecondary,
		CloseTime:           m.CloseTime.Time,
		ExpectedExpiration:  m.ExpectedExpirationTime.Time,
		LatestExpiration:    m.LatestExpirationTime.Time,
		CanCloseEarly:       m.CanCloseEarly,
		EarlyCloseCondition: m.EarlyCloseCondition,
		SettlementSources:   names,
	}
}

// evaluate asks the model for a fresh forecast and stores the result,
// including failures. called reports whether the model was actually invoked,
// which is what the forecast budget counts.
func (b *Bot) evaluate(ctx context.Context, m kalshi.Market, now time.Time) (rec store.ForecastRecord, called bool, err error) {
	return b.forecast(ctx, m, now, b.forecaster, "")
}

// forecast asks fc about a market and stores the result under stage.
func (b *Bot) forecast(ctx context.Context, m kalshi.Market, now time.Time, fcr forecaster.Forecaster, stage string) (rec store.ForecastRecord, called bool, err error) {
	meta, err := b.metadata(ctx, m, now)
	if err != nil {
		return rec, false, err
	}
	model, what := b.cfg.Model, "forecast"
	if stage == store.StageScreen {
		model, what = b.cfg.ScreenModel, "screening forecast"
	}
	rec = store.ForecastRecord{
		Stage:       stage,
		Ticker:      m.Ticker,
		EventTicker: m.EventTicker,
		FeeRate:     meta.feeRate,
		YesMid:      yesMid(m),
		EvaluatedAt: now,
	}
	if meta.feeType == kalshi.FeeTypeFlat {
		// The flat fee schedule is not modelled, so edge cannot be computed.
		rec.Error = "unsupported fee type: " + meta.feeType
		return rec, false, b.store.SaveForecast(ctx, rec)
	}

	fc, ferr := fcr.Forecast(ctx, marketContext(m, meta))
	// Failed forecasts report the usage they were billed for.
	rec.InputTokens, rec.OutputTokens, rec.WebSearches = fc.InputTokens, fc.OutputTokens, fc.WebSearches
	if ferr != nil {
		if ctx.Err() != nil {
			return rec, true, ctx.Err()
		}
		// Only failures that are about this market are cached. An API outage
		// or a bad key would otherwise blacklist every market it touched.
		if errors.Is(ferr, forecaster.ErrMisconfigured) || errors.Is(ferr, forecaster.ErrUnavailable) {
			return rec, true, ferr
		}
		rec.Model = model
		rec.Error = ferr.Error()
		if err := b.store.SaveForecast(ctx, rec); err != nil {
			return rec, true, err
		}
		return rec, true, ferr
	}

	rec.Model = fc.Model
	rec.Probability = fc.Probability
	rec.SettlementRisk = string(fc.SettlementRisk)
	rec.Confidence = string(fc.Confidence)
	rec.Reasoning = fc.Reasoning
	if err := b.store.SaveForecast(ctx, rec); err != nil {
		return rec, true, err
	}
	attrs := []any{
		"ticker", m.Ticker, "probability", rec.Probability, "settlement_risk", rec.SettlementRisk,
		"confidence", rec.Confidence, "reasoning", rec.Reasoning, "model", rec.Model,
		"input_tokens", rec.InputTokens, "output_tokens", rec.OutputTokens, "web_searches", rec.WebSearches,
	}
	if b.cfg.Pricing.Known() {
		attrs = append(attrs, "cost_usd", round4(b.pricing(rec.Model, stage).Cost(rec.InputTokens, rec.OutputTokens, rec.WebSearches)))
	}
	if len(fc.ToolErrors) > 0 {
		attrs = append(attrs, "tool_errors", strings.Join(fc.ToolErrors, "; "))
	}
	b.log.Info(what, attrs...)
	return rec, true, nil
}

func listingQuote(m kalshi.Market) strategy.Quote {
	return strategy.Quote{
		YesAsk:     m.YesAsk.Float(),
		YesAskSize: m.YesAskSize.Whole(),
		NoAsk:      m.NoAsk.Float(),
		// Buying NO lifts the resting YES bids.
		NoAskSize: m.YesBidSize.Whole(),
	}
}

func bookQuote(ob kalshi.Orderbook) (q strategy.Quote, yesAsk, noAsk kalshi.Level) {
	if l, ok := ob.BestYesAsk(); ok {
		yesAsk = l
		q.YesAsk, q.YesAskSize = l.Price.Float(), l.Size.Whole()
	}
	if l, ok := ob.BestNoAsk(); ok {
		noAsk = l
		q.NoAsk, q.NoAskSize = l.Price.Float(), l.Size.Whole()
	}
	return q, yesAsk, noAsk
}

// consider decides whether to trade a market given its forecast, and places
// the order if so. It reports whether an order was recorded.
func (b *Bot) consider(ctx context.Context, m kalshi.Market, rec store.ForecastRecord, acct *account, groups []string, now time.Time) bool {
	in := strategy.Input{
		Probability:    rec.Probability,
		Forecast:       rec.Probability,
		HighRisk:       rec.SettlementRisk == string(forecaster.High),
		MediumRisk:     rec.SettlementRisk == string(forecaster.Medium),
		LowConfidence:  rec.Confidence == string(forecaster.Low),
		FeeRate:        rec.FeeRate,
		Bankroll:       acct.bankroll,
		AvailableCash:  acct.cashOn(m.ExchangeIndex),
		ExposureBudget: math.Min(acct.exposureBudget(b.cfg.MaxTotalExposurePct), b.relatedBudget(acct, groups)),
	}

	weight := b.forecastWeight(ctx, m, now)

	// The listing quote can lag by seconds but costs nothing, so it screens
	// out the common no-edge case before an orderbook request is spent.
	in.Quote = listingQuote(m)
	in.Probability = strategy.Blend(rec.Probability, in.Quote.YesMid(), weight)
	if d := b.params.Decide(in); !d.Trade {
		b.log.Debug("no trade", "ticker", m.Ticker, "reason", d.Reason, "probability", rec.Probability,
			"forecast_weight", round4(weight), "blended_probability", round4(in.Probability))
		return false
	}

	ob, err := b.client.GetOrderbook(ctx, m.Ticker, orderbookDepth)
	if err != nil {
		b.log.Warn("orderbook unavailable; skipping market", "ticker", m.Ticker, "error", err)
		return false
	}
	quote, yesAsk, noAsk := bookQuote(ob)
	in.Quote = quote
	in.Probability = strategy.Blend(rec.Probability, quote.YesMid(), weight)
	d := b.params.Decide(in)
	if !d.Trade {
		b.log.Info("no trade after checking the live orderbook", "ticker", m.Ticker, "reason", d.Reason,
			"probability", rec.Probability, "forecast_weight", round4(weight),
			"blended_probability", round4(in.Probability), "yes_ask", quote.YesAsk, "no_ask", quote.NoAsk)
		return false
	}
	price := yesAsk.Price
	if d.Side == strategy.No {
		price = noAsk.Price
	}
	return b.execute(ctx, m, rec, d, price, acct, groups, now)
}

func (b *Bot) execute(ctx context.Context, m kalshi.Market, rec store.ForecastRecord, d strategy.Decision, price kalshi.Price, acct *account, groups []string, now time.Time) bool {
	order := kalshi.BuyOrder{
		Ticker:    m.Ticker,
		Side:      kalshi.Side(d.Side),
		Price:     price,
		Contracts: d.Contracts,
		// Keyed on the forecast that justified the trade: one forecast can
		// produce at most one order per side, however often it is retried.
		ClientOrderID: kalshi.ClientOrderID(m.Ticker, string(d.Side), strconv.FormatInt(rec.EvaluatedAt.Unix(), 10)),
	}
	record := store.OrderRecord{
		ClientOrderID: order.ClientOrderID,
		Ticker:        m.Ticker,
		EventTicker:   m.EventTicker,
		Side:          string(d.Side),
		Price:         price.Float(),
		Contracts:     d.Contracts,
		Status:        store.OrderPending,
		DryRun:        b.cfg.DryRun,
		Probability:   rec.Probability,
		NetEdge:       d.NetEdge,
		ClosesAt:      expiry(m),
		CreatedAt:     now,
	}
	attrs := []any{
		"ticker", m.Ticker, "side", d.Side, "contracts", d.Contracts, "limit_price", price.String(),
		"cost_usd", round2(d.Cost()), "fee_usd", d.Fee, "probability_yes", rec.Probability,
		"blended_win_probability", round4(d.WinProb),
		"net_edge", round4(d.NetEdge), "kelly_full", round4(d.KellyFull), "stake_fraction", round4(d.StakeFraction),
		"client_order_id", order.ClientOrderID,
	}

	if b.cfg.DryRun {
		record.Status = store.OrderDryRun
		record.Filled = float64(d.Contracts)
		record.CostUSD = float64(d.Contracts) * d.Price
		record.FeeUSD = d.Fee
		if err := b.store.InsertOrder(ctx, record); err != nil {
			b.logInsertError(err, order.ClientOrderID)
			return false
		}
		b.log.Info("DRY RUN: would place order", attrs...)
		acct.hold(m.Ticker, m.EventTicker)
		acct.spend(m.ExchangeIndex, d.Cost())
		acct.expose(groups, d.Cost())
		return true
	}

	if !b.fund(ctx, m.ExchangeIndex, d.Cost(), acct) {
		return false
	}
	if err := b.store.InsertOrder(ctx, record); err != nil {
		b.logInsertError(err, order.ClientOrderID)
		return false
	}
	// Whatever the outcome, this market and event are off limits for the rest
	// of the cycle.
	acct.hold(m.Ticker, m.EventTicker)

	// Shutdown must not abandon an order mid-flight: the request is allowed
	// to finish so its outcome can be recorded.
	orderCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), orderTimeout)
	defer cancel()
	res, err := b.client.PlaceBuyOrder(orderCtx, order)

	update := store.OrderUpdate{ClientOrderID: order.ClientOrderID, At: b.now().UTC()}
	switch {
	case errors.Is(err, kalshi.ErrOutcomeUnknown):
		update.Status, update.Error = store.OrderUnknown, err.Error()
		acct.expose(groups, d.Cost())
		b.log.Error("order outcome unknown; it will be reconciled on the next cycle", append(attrs, "error", err)...)
	case err != nil:
		update.Status, update.Error = store.OrderRejected, err.Error()
		b.log.Warn("order rejected", append(attrs, "error", err)...)
	default:
		filled := res.FillCount.Float()
		fillPrice := float64(res.AverageFillPrice)
		if d.Side == strategy.No && fillPrice > 0 {
			// Fills are reported at the YES price.
			fillPrice = 1 - fillPrice
		}
		if fillPrice <= 0 {
			fillPrice = price.Float()
		}
		update.OrderID = res.OrderID
		update.Filled = filled
		update.CostUSD = filled * fillPrice
		update.FeeUSD = filled * float64(res.AverageFeePaid)
		update.Status = fillStatus(filled, d.Contracts)
		acct.spend(m.ExchangeIndex, update.CostUSD+update.FeeUSD)
		acct.expose(groups, update.CostUSD)
		b.log.Info("order placed", append(attrs, "order_id", res.OrderID, "status", update.Status,
			"filled", filled, "fill_cost_usd", round2(update.CostUSD), "fill_fee_usd", round4(update.FeeUSD))...)
	}
	if uerr := b.store.UpdateOrder(ctx, update); uerr != nil {
		b.log.Error("failed to record order outcome", "client_order_id", order.ClientOrderID, "error", uerr)
	}
	return true
}

// fund makes sure an exchange shard holds needUSD before an order is sent
// there, moving the shortfall from the shards with the most cash. It reports
// whether the order can go ahead.
func (b *Bot) fund(ctx context.Context, shard int, needUSD float64, acct *account) bool {
	if !acct.pooled {
		return true
	}
	// Whole cents, rounded up, in centicents.
	short := int64(math.Ceil((needUSD-acct.shardCash[shard])*100-1e-9)) * 100
	if short <= 0 {
		return true
	}
	sources := make([]int, 0, len(acct.shardCash))
	for i := range acct.shardCash {
		if i != shard {
			sources = append(sources, i)
		}
	}
	slices.SortFunc(sources, func(x, y int) int {
		return cmp.Or(cmp.Compare(acct.shardCash[y], acct.shardCash[x]), cmp.Compare(x, y))
	})
	for _, from := range sources {
		if short <= 0 {
			break
		}
		amount := min(short, int64(math.Floor(acct.shardCash[from]*100+1e-9))*100)
		if amount <= 0 {
			continue
		}
		id, err := b.client.TransferBetweenShards(ctx, from, shard, amount)
		if err != nil {
			// Later orders this cycle are sized from their own shard's cash
			// instead of repeating a transfer that does not work.
			acct.pooled = false
			attrs := []any{"from_exchange", from, "to_exchange", shard, "amount_usd", float64(amount) / 10000, "error", err}
			var apiErr *kalshi.APIError
			if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden {
				attrs = append(attrs, "hint", "the Kalshi API key needs the Transfers scope")
			}
			b.log.Warn("could not move cash between exchange shards; order not placed", attrs...)
			return false
		}
		b.log.Info("moving cash between exchange shards",
			"from_exchange", from, "to_exchange", shard, "amount_usd", float64(amount)/10000, "transfer_id", id)
		short -= amount
	}
	if short > 0 {
		b.log.Warn("not enough cash across exchange shards for this order; order not placed",
			"exchange", shard, "needed_usd", round2(needUSD))
		return false
	}

	// Transfers are applied asynchronously, and an order sent before the cash
	// lands is rejected.
	for range transferPolls {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(b.transferPoll):
		}
		bal, err := b.client.GetBalance(ctx)
		if err != nil {
			b.log.Warn("could not read the balance after a transfer", "error", err)
			continue
		}
		acct.cash = cents(bal.Balance)
		acct.setShards(bal.Shards)
		if acct.shardCash[shard] >= needUSD-1e-9 {
			return true
		}
	}
	b.log.Warn("transferred cash has not arrived on the exchange shard; order not placed",
		"exchange", shard, "needed_usd", round2(needUSD), "cash_on_exchange_usd", round2(acct.shardCash[shard]))
	return false
}

func describeShards(shards []kalshi.ShardBalance) string {
	parts := make([]string, len(shards))
	for i, sh := range shards {
		parts[i] = fmt.Sprintf("%d: %.2f", sh.ExchangeIndex, float64(sh.Balance))
	}
	return strings.Join(parts, ", ")
}

func (b *Bot) logInsertError(err error, clientOrderID string) {
	if errors.Is(err, store.ErrDuplicateOrder) {
		b.log.Debug("order already recorded for this forecast; not resubmitting", "client_order_id", clientOrderID)
		return
	}
	b.log.Error("failed to record order; not submitting", "client_order_id", clientOrderID, "error", err)
}

func fillStatus(filled float64, requested int64) store.OrderStatus {
	switch {
	case filled <= 0:
		return store.OrderUnfilled
	case filled < float64(requested):
		return store.OrderPartiallyFilled
	default:
		return store.OrderFilled
	}
}

// reconcileOrders resolves orders whose outcome was never confirmed by
// reading them back from the exchange. Failures here are logged and retried
// next cycle; unresolved orders keep blocking their market in the meantime.
func (b *Bot) reconcileOrders(ctx context.Context, now time.Time) {
	unresolved, err := b.store.UnresolvedOrders(ctx)
	if err != nil {
		b.log.Error("failed to load unresolved orders", "error", err)
		return
	}
	for _, o := range unresolved {
		age := now.Sub(o.CreatedAt)
		if age < reconcileMinAge {
			continue
		}
		orders, err := b.client.GetOrders(ctx, o.Ticker, reconcilePageLen)
		if err != nil {
			b.log.Warn("failed to reconcile order", "client_order_id", o.ClientOrderID, "ticker", o.Ticker, "error", err)
			continue
		}
		update := store.OrderUpdate{ClientOrderID: o.ClientOrderID, At: now}
		found := false
		for _, remote := range orders {
			if remote.ClientOrderID != o.ClientOrderID {
				continue
			}
			found = true
			update.OrderID = remote.OrderID
			update.Filled = remote.FillCount.Float()
			update.CostUSD = float64(remote.TakerFillCost + remote.MakerFillCost)
			update.FeeUSD = float64(remote.TakerFees + remote.MakerFees)
			update.Status = fillStatus(update.Filled, o.Contracts)
			break
		}
		if !found {
			if age < reconcileGiveUp {
				continue
			}
			update.Status = store.OrderNotFound
			update.Error = "order never appeared on the exchange"
		}
		if err := b.store.UpdateOrder(ctx, update); err != nil {
			b.log.Error("failed to record reconciled order", "client_order_id", o.ClientOrderID, "error", err)
			continue
		}
		b.log.Info("order reconciled", "client_order_id", o.ClientOrderID, "ticker", o.Ticker,
			"status", update.Status, "filled", update.Filled)
	}
}

func cents(c int64) float64 { return float64(c) / 100 }

func round2(v float64) float64 { return math.Round(v*100) / 100 }

func round4(v float64) float64 { return math.Round(v*10000) / 10000 }
