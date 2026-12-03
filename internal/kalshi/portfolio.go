package kalshi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

// Balance amounts are in cents and cover every exchange shard.
type Balance struct {
	Balance        int64 `json:"balance"`
	PortfolioValue int64 `json:"portfolio_value"`
	// Shards splits Balance by exchange shard. An order can only spend the
	// cash on its own market's shard.
	Shards []ShardBalance `json:"balance_breakdown"`
}

type ShardBalance struct {
	ExchangeIndex int     `json:"exchange_index"`
	Balance       Dollars `json:"balance"`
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
	err := c.do(ctx, request{method: http.MethodGet, path: balancePath, idempotent: true, needsAuth: true}, &out)
	return out, err
}

const (
	balancePath       = "/portfolio/balance"
	shardTransferPath = "/portfolio/intra_exchange_instance_transfer"

	// predictionsAccount names the event-contract account in transfer requests.
	predictionsAccount = "event_contract"

	cashMovementPageLen  = 500
	cashMovementMaxPages = 10
)

type shardTransferRequest struct {
	Source           string `json:"source"`
	Destination      string `json:"destination"`
	Amount           int64  `json:"amount"`
	SourceShard      int    `json:"source_exchange_shard"`
	DestinationShard int    `json:"destination_exchange_shard"`
}

// TransferBetweenShards moves cash between two exchange shards of the
// primary account and returns Kalshi's transfer ID. The amount is in
// centicents ($0.0001). Kalshi applies the transfer asynchronously, so the
// destination balance must be read back before the cash is relied on. The
// API key needs the transfer scope.
func (c *Client) TransferBetweenShards(ctx context.Context, from, to int, centicents int64) (string, error) {
	switch {
	case from == to:
		// Kalshi would treat this as a subaccount transfer.
		return "", fmt.Errorf("kalshi: transfer source and destination are both shard %d", from)
	case centicents <= 0:
		return "", fmt.Errorf("kalshi: transfer amount %d is not positive", centicents)
	}
	body := shardTransferRequest{
		Source: predictionsAccount, Destination: predictionsAccount,
		Amount: centicents, SourceShard: from, DestinationShard: to,
	}
	var out struct {
		TransferID string `json:"transfer_id"`
	}
	err := c.do(ctx, request{method: http.MethodPost, path: shardTransferPath, body: body, needsAuth: true}, &out)
	return out.TransferID, err
}

// Cash movement statuses.
const (
	MovementPending = "pending"
	MovementApplied = "applied"
)

// CashMovement is one deposit into or withdrawal from the account.
type CashMovement struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	AmountCents int64  `json:"amount_cents"`
	CreatedTS   int64  `json:"created_ts"`
	// FinalizedTS is when the movement was applied, failed or returned;
	// nil while it is pending.
	FinalizedTS *int64 `json:"finalized_ts"`
}

func (c *Client) GetDeposits(ctx context.Context) ([]CashMovement, error) {
	return c.cashMovements(ctx, "/portfolio/deposits", "deposits")
}

func (c *Client) GetWithdrawals(ctx context.Context) ([]CashMovement, error) {
	return c.cashMovements(ctx, "/portfolio/withdrawals", "withdrawals")
}

// cashMovements reads up to cashMovementMaxPages pages of history. The API
// does not document the order of results or offer a time filter.
func (c *Client) cashMovements(ctx context.Context, path, key string) ([]CashMovement, error) {
	var all []CashMovement
	q := url.Values{"limit": {strconv.Itoa(cashMovementPageLen)}}
	for range cashMovementMaxPages {
		var out map[string]json.RawMessage
		if err := c.do(ctx, request{method: http.MethodGet, path: path, query: q, idempotent: true, needsAuth: true}, &out); err != nil {
			return nil, err
		}
		var page []CashMovement
		if raw, ok := out[key]; ok {
			if err := json.Unmarshal(raw, &page); err != nil {
				return nil, fmt.Errorf("kalshi: decode %s: %w", key, err)
			}
		}
		all = append(all, page...)
		var cursor string
		if raw, ok := out["cursor"]; ok {
			json.Unmarshal(raw, &cursor)
		}
		if cursor == "" || len(page) == 0 {
			break
		}
		q.Set("cursor", cursor)
	}
	return all, nil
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
