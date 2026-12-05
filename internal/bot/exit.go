package bot

import (
	"context"
	"errors"
	"strconv"
	"time"

	"kalshi-claude-bot/internal/budget"
	"kalshi-claude-bot/internal/forecaster"
	"kalshi-claude-bot/internal/kalshi"
	"kalshi-claude-bot/internal/store"
	"kalshi-claude-bot/internal/strategy"
)

type positionStats struct {
	reviews, sold int
	costUSD       float64
}

// managePositions looks after the positions the bot opened: it refreshes the
// forecasts that are due for review, then sells any position the market now
// bids more for than its forecast says it is worth. Exchange failures are
// logged and retried next cycle; only a forecaster that cannot work at all
// is returned as an error.
func (b *Bot) managePositions(ctx context.Context, now time.Time) (positionStats, error) {
	var stats positionStats
	positions, err := b.client.GetOpenPositions(ctx)
	if err != nil {
		b.log.Warn("could not load positions to manage", "error", err)
		return stats, nil
	}
	reviewsLeft := 0
	var pace *budget.Pace
	if b.cfg.ReviewPositions {
		used, err := b.store.CountModelCallsSince(ctx, now.Truncate(24*time.Hour))
		if err != nil {
			return stats, err
		}
		// At most half of a cycle's forecasts go to reviews, so they cannot
		// crowd out new markets entirely.
		reviewsLeft = min(max(b.cfg.MaxForecastsPerCycle/2, 1), b.cfg.MaxForecastsPerDay-used)
		if pace, err = b.modelPace(ctx, now); err != nil {
			return stats, err
		}
	}
	for _, p := range positions.Markets {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		held := p.Position.Whole()
		side := kalshi.SideYes
		if held < 0 {
			side, held = kalshi.SideNo, -held
		}
		if held == 0 {
			continue
		}
		own, ok := b.ownPosition(ctx, p.Ticker, side, held)
		if !ok {
			continue
		}
		if reviewsLeft > 0 {
			called, cost, err := b.review(ctx, p.Ticker, side, own.contracts, pace, now)
			if called {
				reviewsLeft--
				stats.reviews++
				stats.costUSD += cost
			}
			if err != nil {
				switch {
				case ctx.Err() != nil:
					return stats, ctx.Err()
				case errors.Is(err, forecaster.ErrMisconfigured):
					return stats, err
				case errors.Is(err, forecaster.ErrUnavailable):
					reviewsLeft = 0
				}
				b.log.Warn("position review failed", "ticker", p.Ticker, "error", err)
			}
		}
		if b.exit(ctx, p.Ticker, side, own, now) {
			stats.sold++
		}
	}
	return stats, nil
}

// ownedPosition is the part of a position that the bot itself bought.
type ownedPosition struct {
	contracts int64
	// unitCost is the average paid per contract, fees included.
	unitCost    float64
	eventTicker string
}

// ownPosition works out how much of a held position the bot bought, so that
// contracts bought by hand on the same market are left alone.
func (b *Bot) ownPosition(ctx context.Context, ticker string, side kalshi.Side, held int64) (ownedPosition, bool) {
	fills, err := b.store.LiveFills(ctx, ticker)
	if err != nil {
		b.log.Warn("could not load order history for a position", "ticker", ticker, "error", err)
		return ownedPosition{}, false
	}
	var own ownedPosition
	var bought, basis, sold float64
	for _, o := range fills {
		if o.Side != string(side) {
			continue
		}
		if o.Action == store.ActionSell {
			sold += o.Filled
			continue
		}
		bought += o.Filled
		basis += o.CostUSD + o.FeeUSD
		own.eventTicker = o.EventTicker
	}
	own.contracts = min(held, int64(bought-sold))
	if own.contracts < 1 {
		return ownedPosition{}, false
	}
	own.unitCost = basis / bought
	return own, true
}

// exit sells a position if the best bid, after the fee, is above what the
// position is judged to be worth: the forecast probability of that side
// winning, blended with the market's own mid price. It reports whether an
// order was recorded.
func (b *Bot) exit(ctx context.Context, ticker string, side kalshi.Side, own ownedPosition, now time.Time) bool {
	contracts := own.contracts
	rec, ok, err := b.store.LatestForecast(ctx, ticker)
	if err != nil {
		b.log.Warn("could not load the forecast to check for an exit", "ticker", ticker, "error", err)
		return false
	}
	if !ok || rec.Error != "" {
		return false
	}
	forecastWin := rec.Probability
	if side == kalshi.SideNo {
		forecastWin = 1 - rec.Probability
	}

	ob, err := b.client.GetOrderbook(ctx, ticker, orderbookDepth)
	if err != nil {
		b.log.Warn("could not load the orderbook to check for an exit", "ticker", ticker, "error", err)
		return false
	}
	bid, ok := ob.BestYesBid()
	other, otherOK := ob.BestNoBid()
	if side == kalshi.SideNo {
		bid, other, ok, otherOK = other, bid, otherOK, ok
	}
	if !ok {
		return false
	}
	// With nobody bidding the other side there is no ask, and the bid is
	// the only price the market gives.
	mid := bid.Price.Float()
	if otherOK {
		mid = (mid + 1 - other.Price.Float()) / 2
	}
	weight := b.forecastWeight(ctx, kalshi.Market{Ticker: ticker, EventTicker: b.eventFor(ctx, ticker, own.eventTicker)}, now)
	winProb := strategy.Blend(forecastWin, mid, weight)
	contracts = min(contracts, bid.Size.Whole())
	if contracts < 1 {
		return false
	}
	price := bid.Price.Float()
	fee := strategy.OrderFee(rec.FeeRate, price, contracts)
	// Holding is worth winProb per contract, so selling has to clear that
	// after the fee, not just before it.
	net := price - fee/float64(contracts)
	if net <= winProb {
		b.log.Debug("holding position", "ticker", ticker, "side", side, "bid", bid.Price.String(),
			"net_after_fee", round4(net), "forecast_win_probability", round4(forecastWin),
			"forecast_weight", round4(weight), "blended_win_probability", round4(winProb))
		return false
	}

	order := kalshi.SellOrder{
		Ticker:    ticker,
		Side:      side,
		Price:     bid.Price,
		Contracts: contracts,
		// A position can take several cycles to sell into thin bids, so the
		// ID is per cycle rather than per forecast.
		ClientOrderID: kalshi.ClientOrderID(ticker, store.ActionSell, string(side), strconv.FormatInt(now.Unix(), 10)),
	}
	record := store.OrderRecord{
		ClientOrderID: order.ClientOrderID,
		Ticker:        ticker,
		EventTicker:   own.eventTicker,
		Action:        store.ActionSell,
		Side:          string(side),
		Price:         price,
		Contracts:     contracts,
		Status:        store.OrderPending,
		Probability:   rec.Probability,
		NetEdge:       net - winProb,
		CreatedAt:     now,
	}
	attrs := []any{
		"ticker", ticker, "side", side, "contracts", contracts, "limit_price", bid.Price.String(),
		"forecast_win_probability", round4(forecastWin), "forecast_weight", round4(weight),
		"blended_win_probability", round4(winProb), "net_after_fee", round4(net),
		"client_order_id", order.ClientOrderID,
	}
	if err := b.store.InsertOrder(ctx, record); err != nil {
		b.logInsertError(err, order.ClientOrderID)
		return false
	}

	orderCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), orderTimeout)
	defer cancel()
	res, err := b.client.PlaceSellOrder(orderCtx, order)

	update := store.OrderUpdate{ClientOrderID: order.ClientOrderID, At: b.now().UTC()}
	switch {
	case errors.Is(err, kalshi.ErrOutcomeUnknown):
		update.Status, update.Error = store.OrderUnknown, err.Error()
		b.log.Error("sell order outcome unknown; it will be reconciled on the next cycle", append(attrs, "error", err)...)
	case err != nil:
		update.Status, update.Error = store.OrderRejected, err.Error()
		b.log.Warn("sell order rejected", append(attrs, "error", err)...)
	default:
		filled := res.FillCount.Float()
		fillPrice := float64(res.AverageFillPrice)
		if side == kalshi.SideNo && fillPrice > 0 {
			// Fills are reported at the YES price.
			fillPrice = 1 - fillPrice
		}
		if fillPrice <= 0 {
			fillPrice = price
		}
		update.OrderID = res.OrderID
		update.Filled = filled
		update.CostUSD = filled * fillPrice
		update.FeeUSD = filled * float64(res.AverageFeePaid)
		update.Status = fillStatus(filled, contracts)
		b.log.Info("position sold above forecast", append(attrs, "order_id", res.OrderID, "status", update.Status,
			"filled", filled, "proceeds_usd", round2(update.CostUSD), "fill_fee_usd", round4(update.FeeUSD),
			"realized_pnl_usd", round2(update.CostUSD-update.FeeUSD-filled*own.unitCost))...)
	}
	if uerr := b.store.UpdateOrder(ctx, update); uerr != nil {
		b.log.Error("failed to record sell order outcome", "client_order_id", order.ClientOrderID, "error", uerr)
	}
	return true
}
