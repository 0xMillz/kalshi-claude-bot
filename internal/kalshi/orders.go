package kalshi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
)

// Side is the outcome a position pays out on.
type Side string

const (
	SideYes Side = "yes"
	SideNo  Side = "no"
)

const (
	bookSideBid = "bid"
	bookSideAsk = "ask"

	timeInForceIOC         = "immediate_or_cancel"
	selfTradeTakerAtCross  = "taker_at_cross"
	ordersPath             = "/portfolio/events/orders"
	clientOrderIDPrefix    = "kcb-"
	clientOrderIDHashChars = 40
)

// createOrderRequest is the V2 body for POST /portfolio/events/orders. The V2
// book is quoted from the YES leg only, so buying NO is expressed as an ask.
type createOrderRequest struct {
	Ticker                  string `json:"ticker"`
	ClientOrderID           string `json:"client_order_id"`
	Side                    string `json:"side"`
	Count                   Count  `json:"count"`
	Price                   Price  `json:"price"`
	TimeInForce             string `json:"time_in_force"`
	SelfTradePreventionType string `json:"self_trade_prevention_type"`
	ReduceOnly              bool   `json:"reduce_only,omitempty"`
}

// BuyOrder is a marketable limit order to open a position on one outcome.
type BuyOrder struct {
	Ticker string
	Side   Side
	// Price is the most the buyer pays per contract on Side, i.e. the YES
	// price for SideYes and the NO price for SideNo.
	Price         Price
	Contracts     int64
	ClientOrderID string
}

func (o BuyOrder) validate() error {
	switch {
	case o.Ticker == "":
		return fmt.Errorf("kalshi: order has no ticker")
	case o.Side != SideYes && o.Side != SideNo:
		return fmt.Errorf("kalshi: order side %q is not yes or no", o.Side)
	case o.Price <= 0 || o.Price >= PriceOne:
		return fmt.Errorf("kalshi: order price %s is outside (0, 1)", o.Price)
	case o.Contracts < 1:
		return fmt.Errorf("kalshi: order for %d contracts", o.Contracts)
	case o.ClientOrderID == "":
		return fmt.Errorf("kalshi: order has no client_order_id")
	}
	return nil
}

func (o BuyOrder) request() createOrderRequest {
	r := createOrderRequest{
		Ticker:                  o.Ticker,
		ClientOrderID:           o.ClientOrderID,
		Side:                    bookSideBid,
		Count:                   CountFromWhole(o.Contracts),
		Price:                   o.Price,
		TimeInForce:             timeInForceIOC,
		SelfTradePreventionType: selfTradeTakerAtCross,
	}
	if o.Side == SideNo {
		r.Side = bookSideAsk
		r.Price = o.Price.Complement()
	}
	return r
}

// SellOrder is a marketable limit order to close contracts held on one
// outcome. Its fields mean the same as BuyOrder's, with Price the least the
// seller accepts per contract on Side.
type SellOrder BuyOrder

// Selling is the opposite book side from buying. ReduceOnly makes the
// exchange cap the order at the position held, so a stale position count
// cannot open a position on the other outcome.
func (o SellOrder) request() createOrderRequest {
	r := createOrderRequest{
		Ticker:                  o.Ticker,
		ClientOrderID:           o.ClientOrderID,
		Side:                    bookSideAsk,
		Count:                   CountFromWhole(o.Contracts),
		Price:                   o.Price,
		TimeInForce:             timeInForceIOC,
		SelfTradePreventionType: selfTradeTakerAtCross,
		ReduceOnly:              true,
	}
	if o.Side == SideNo {
		r.Side = bookSideBid
		r.Price = o.Price.Complement()
	}
	return r
}

// OrderResult is the exchange's immediate answer. A 201 means the order was
// accepted, not that it traded: FillCount says how much actually executed.
type OrderResult struct {
	OrderID          string  `json:"order_id"`
	ClientOrderID    string  `json:"client_order_id"`
	FillCount        Count   `json:"fill_count"`
	RemainingCount   Count   `json:"remaining_count"`
	AverageFillPrice Dollars `json:"average_fill_price"`
	AverageFeePaid   Dollars `json:"average_fee_paid"`
}

// PlaceBuyOrder submits an immediate-or-cancel limit order, so nothing is
// left resting on the book. It is retried only on 429. Any error wrapping
// ErrOutcomeUnknown means the order may have executed and must be reconciled
// with GetOrders rather than resubmitted.
func (c *Client) PlaceBuyOrder(ctx context.Context, o BuyOrder) (OrderResult, error) {
	var out OrderResult
	if err := o.validate(); err != nil {
		return out, err
	}
	err := c.do(ctx, request{method: http.MethodPost, path: ordersPath, body: o.request(), needsAuth: true}, &out)
	return out, err
}

// PlaceSellOrder submits an immediate-or-cancel limit order that can only
// reduce an existing position. Errors carry the same meaning as for
// PlaceBuyOrder.
func (c *Client) PlaceSellOrder(ctx context.Context, o SellOrder) (OrderResult, error) {
	var out OrderResult
	if err := BuyOrder(o).validate(); err != nil {
		return out, err
	}
	err := c.do(ctx, request{method: http.MethodPost, path: ordersPath, body: o.request(), needsAuth: true}, &out)
	return out, err
}

// ClientOrderID derives a stable ID from the facts that identify a trading
// decision. Re-deriving it after a crash or an ambiguous response yields the
// same ID, which lets both the local store and the exchange reject a
// duplicate submission of the same decision.
func ClientOrderID(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x1f")))
	return clientOrderIDPrefix + hex.EncodeToString(sum[:])[:clientOrderIDHashChars]
}
