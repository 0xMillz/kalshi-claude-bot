package kalshi

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
)

// Balance amounts are in cents.
type Balance struct {
	Balance        int64 `json:"balance"`
	PortfolioValue int64 `json:"portfolio_value"`
}

// EquityCents is cash plus the current value of open positions.
func (b Balance) EquityCents() int64 { return b.Balance + b.PortfolioValue }

type MarketPosition struct {
	Ticker string `json:"ticker"`
	// Position is signed: positive for YES contracts, negative for NO.
	Position       Count   `json:"position_fp"`
	MarketExposure Dollars `json:"market_exposure_dollars"`
	RealizedPnL    Dollars `json:"realized_pnl_dollars"`
	FeesPaid       Dollars `json:"fees_paid_dollars"`
}

type EventPosition struct {
	EventTicker   string  `json:"event_ticker"`
	EventExposure Dollars `json:"event_exposure_dollars"`
}

type Positions struct {
	Markets []MarketPosition
	Events  []EventPosition
}

func (c *Client) GetBalance(ctx context.Context) (Balance, error) {
	var out Balance
	err := c.do(ctx, request{method: http.MethodGet, path: "/portfolio/balance", idempotent: true, needsAuth: true}, &out)
	return out, err
}

// GetOpenPositions returns every unsettled position with non-zero net
// contracts, following pagination.
func (c *Client) GetOpenPositions(ctx context.Context) (Positions, error) {
	var all Positions
	q := url.Values{"count_filter": {"position"}, "limit": {"1000"}}
	for {
		var out struct {
			Cursor  string           `json:"cursor"`
			Markets []MarketPosition `json:"market_positions"`
			Events  []EventPosition  `json:"event_positions"`
		}
		if err := c.do(ctx, request{method: http.MethodGet, path: "/portfolio/positions", query: q, idempotent: true, needsAuth: true}, &out); err != nil {
			return all, err
		}
		all.Markets = append(all.Markets, out.Markets...)
		all.Events = append(all.Events, out.Events...)
		if out.Cursor == "" {
			return all, nil
		}
		q.Set("cursor", out.Cursor)
	}
}

type Order struct {
	OrderID       string  `json:"order_id"`
	ClientOrderID string  `json:"client_order_id"`
	Ticker        string  `json:"ticker"`
	Status        string  `json:"status"`
	BookSide      string  `json:"book_side"`
	FillCount     Count   `json:"fill_count_fp"`
	Remaining     Count   `json:"remaining_count_fp"`
	TakerFees     Dollars `json:"taker_fees_dollars"`
	MakerFees     Dollars `json:"maker_fees_dollars"`
	TakerFillCost Dollars `json:"taker_fill_cost_dollars"`
	MakerFillCost Dollars `json:"maker_fill_cost_dollars"`
}

// GetOrders lists the account's orders on one market, newest page first.
func (c *Client) GetOrders(ctx context.Context, ticker string, limit int) ([]Order, error) {
	q := url.Values{"ticker": {ticker}}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out struct {
		Orders []Order `json:"orders"`
	}
	err := c.do(ctx, request{method: http.MethodGet, path: "/portfolio/orders", query: q, idempotent: true, needsAuth: true}, &out)
	return out.Orders, err
}
