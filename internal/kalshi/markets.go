package kalshi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

const (
	MarketStatusActive = "active"
	// A market's result is final in these statuses. "disputed" is left out:
	// the result shown then may still change.
	MarketStatusDetermined = "determined"
	MarketStatusAmended    = "amended"
	MarketStatusFinalized  = "finalized"

	// tickersPerRequest keeps a tickers filter well inside URL length limits.
	tickersPerRequest = 100
	MarketTypeBinary  = "binary"

	FeeTypeFlat = "flat"
)

// Market mirrors the fields of the Trade API Market object that the bot reads.
type Market struct {
	Ticker      string `json:"ticker"`
	EventTicker string `json:"event_ticker"`
	MarketType  string `json:"market_type"`
	Title       string `json:"title"`
	Subtitle    string `json:"subtitle"`
	YesSubTitle string `json:"yes_sub_title"`
	Status      string `json:"status"`
	OpenTime    Time   `json:"open_time"`
	CloseTime   Time   `json:"close_time"`
	// ExpectedExpirationTime is when the market is expected to resolve. For
	// markets that can close early it is often days before CloseTime.
	ExpectedExpirationTime Time `json:"expected_expiration_time"`
	LatestExpirationTime   Time `json:"latest_expiration_time"`

	YesBid     Price `json:"yes_bid_dollars"`
	YesAsk     Price `json:"yes_ask_dollars"`
	NoBid      Price `json:"no_bid_dollars"`
	NoAsk      Price `json:"no_ask_dollars"`
	YesBidSize Count `json:"yes_bid_size_fp"`
	YesAskSize Count `json:"yes_ask_size_fp"`
	LastPrice  Price `json:"last_price_dollars"`

	Volume       Count `json:"volume_fp"`
	Volume24h    Count `json:"volume_24h_fp"`
	OpenInterest Count `json:"open_interest_fp"`

	CanCloseEarly       bool   `json:"can_close_early"`
	EarlyCloseCondition string `json:"early_close_condition"`
	RulesPrimary        string `json:"rules_primary"`
	RulesSecondary      string `json:"rules_secondary"`
	MVECollectionTicker string `json:"mve_collection_ticker"`
	// ExchangeIndex is the matching-engine shard the market trades on.
	ExchangeIndex int `json:"exchange_index"`

	// Result is "yes" or "no" once the market is determined, and empty
	// before then.
	Result       string `json:"result"`
	SettlementTS Time   `json:"settlement_ts"`
}

// Resolved reports whether the market has a final yes-or-no result.
func (m Market) Resolved() bool {
	switch m.Status {
	case MarketStatusDetermined, MarketStatusAmended, MarketStatusFinalized:
		return m.Result == "yes" || m.Result == "no"
	}
	return false
}

type SettlementSource struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type Event struct {
	EventTicker           string             `json:"event_ticker"`
	SeriesTicker          string             `json:"series_ticker"`
	Title                 string             `json:"title"`
	SubTitle              string             `json:"sub_title"`
	MutuallyExclusive     bool               `json:"mutually_exclusive"`
	SettlementSources     []SettlementSource `json:"settlement_sources"`
	FeeTypeOverride       string             `json:"fee_type_override"`
	FeeMultiplierOverride *float64           `json:"fee_multiplier_override"`
}

type Series struct {
	Ticker            string             `json:"ticker"`
	Title             string             `json:"title"`
	Category          string             `json:"category"`
	Tags              []string           `json:"tags"`
	Frequency         string             `json:"frequency"`
	SettlementSources []SettlementSource `json:"settlement_sources"`
	FeeType           string             `json:"fee_type"`
	FeeMultiplier     float64            `json:"fee_multiplier"`
}

// Level is one orderbook price level, encoded by Kalshi as ["0.1500","100.00"].
type Level struct {
	Price Price
	Size  Count
}

func (l *Level) UnmarshalJSON(b []byte) error {
	var pair []string
	if err := json.Unmarshal(b, &pair); err != nil {
		return err
	}
	if len(pair) != 2 {
		return fmt.Errorf("kalshi: orderbook level has %d elements, want 2", len(pair))
	}
	p, err := ParsePrice(pair[0])
	if err != nil {
		return err
	}
	s, err := ParseCount(pair[1])
	if err != nil {
		return err
	}
	l.Price, l.Size = p, s
	return nil
}

// Orderbook holds resting bids only. Each side is sorted by ascending price,
// so the best bid is the last element. Asks are implied: a NO bid at q is a
// YES ask at 1-q for the same size, and vice versa.
type Orderbook struct {
	YesBids []Level `json:"yes_dollars"`
	NoBids  []Level `json:"no_dollars"`
}

func bestBid(levels []Level) (Level, bool) {
	if len(levels) == 0 {
		return Level{}, false
	}
	return levels[len(levels)-1], true
}

// BestYesBid is the highest price at which YES can be sold right now.
func (o Orderbook) BestYesBid() (Level, bool) { return bestBid(o.YesBids) }

// BestNoBid is the highest price at which NO can be sold right now.
func (o Orderbook) BestNoBid() (Level, bool) { return bestBid(o.NoBids) }

// BestYesAsk is the cheapest price at which YES can be bought right now.
func (o Orderbook) BestYesAsk() (Level, bool) {
	l, ok := bestBid(o.NoBids)
	return Level{Price: l.Price.Complement(), Size: l.Size}, ok
}

// BestNoAsk is the cheapest price at which NO can be bought right now.
func (o Orderbook) BestNoAsk() (Level, bool) {
	l, ok := bestBid(o.YesBids)
	return Level{Price: l.Price.Complement(), Size: l.Size}, ok
}

type ListMarketsParams struct {
	Status       string
	SeriesTicker string
	EventTicker  string
	// ExcludeMultivariate drops combo markets, which have no standalone rules
	// to forecast against.
	ExcludeMultivariate bool
	Limit               int
	Cursor              string
}

func (c *Client) ListMarkets(ctx context.Context, p ListMarketsParams) (markets []Market, cursor string, err error) {
	q := url.Values{}
	if p.Status != "" {
		q.Set("status", p.Status)
	}
	if p.SeriesTicker != "" {
		q.Set("series_ticker", p.SeriesTicker)
	}
	if p.EventTicker != "" {
		q.Set("event_ticker", p.EventTicker)
	}
	if p.ExcludeMultivariate {
		q.Set("mve_filter", "exclude")
	}
	if p.Limit > 0 {
		q.Set("limit", strconv.Itoa(p.Limit))
	}
	if p.Cursor != "" {
		q.Set("cursor", p.Cursor)
	}
	var out struct {
		Markets []Market `json:"markets"`
		Cursor  string   `json:"cursor"`
	}
	err = c.do(ctx, request{method: http.MethodGet, path: "/markets", query: q, idempotent: true}, &out)
	return out.Markets, out.Cursor, err
}

// AllMarkets follows the cursor until it is exhausted or max markets have
// been collected (max <= 0 means no cap). truncated reports that the cap cut
// the listing short.
func (c *Client) AllMarkets(ctx context.Context, p ListMarketsParams, max int) (markets []Market, truncated bool, err error) {
	if p.Limit <= 0 {
		p.Limit = 1000
	}
	seen := make(map[string]struct{})
	for {
		page, cursor, err := c.ListMarkets(ctx, p)
		if err != nil {
			return markets, false, err
		}
		for i, m := range page {
			// Listings can repeat a market when it moves between pages.
			if _, dup := seen[m.Ticker]; dup {
				continue
			}
			seen[m.Ticker] = struct{}{}
			markets = append(markets, m)
			if max > 0 && len(markets) >= max {
				return markets, cursor != "" || i < len(page)-1, nil
			}
		}
		if cursor == "" || len(page) == 0 {
			return markets, false, nil
		}
		p.Cursor = cursor
	}
}

func (c *Client) GetOrderbook(ctx context.Context, ticker string, depth int) (Orderbook, error) {
	q := url.Values{}
	if depth > 0 {
		q.Set("depth", strconv.Itoa(depth))
	}
	var out struct {
		Orderbook Orderbook `json:"orderbook_fp"`
	}
	err := c.do(ctx, request{method: http.MethodGet, path: "/markets/" + ticker + "/orderbook", query: q, idempotent: true}, &out)
	return out.Orderbook, err
}

// MarketsByTicker fetches the named markets in any status. Tickers Kalshi no
// longer serves from its live data set are absent from the result.
func (c *Client) MarketsByTicker(ctx context.Context, tickers []string) ([]Market, error) {
	var all []Market
	for chunk := range slices.Chunk(tickers, tickersPerRequest) {
		q := url.Values{"tickers": {strings.Join(chunk, ",")}, "limit": {"1000"}}
		for {
			var out struct {
				Markets []Market `json:"markets"`
				Cursor  string   `json:"cursor"`
			}
			if err := c.do(ctx, request{method: http.MethodGet, path: "/markets", query: q, idempotent: true}, &out); err != nil {
				return all, err
			}
			all = append(all, out.Markets...)
			if out.Cursor == "" || len(out.Markets) == 0 {
				break
			}
			q.Set("cursor", out.Cursor)
		}
	}
	return all, nil
}

func (c *Client) GetMarket(ctx context.Context, ticker string) (Market, error) {
	var out struct {
		Market Market `json:"market"`
	}
	err := c.do(ctx, request{method: http.MethodGet, path: "/markets/" + ticker, idempotent: true}, &out)
	return out.Market, err
}

func (c *Client) GetEvent(ctx context.Context, eventTicker string) (Event, error) {
	var out struct {
		Event Event `json:"event"`
	}
	q := url.Values{"exclude_markets": {"true"}}
	err := c.do(ctx, request{method: http.MethodGet, path: "/events/" + eventTicker, query: q, idempotent: true}, &out)
	return out.Event, err
}

func (c *Client) GetSeries(ctx context.Context, seriesTicker string) (Series, error) {
	var out struct {
		Series Series `json:"series"`
	}
	err := c.do(ctx, request{method: http.MethodGet, path: "/series/" + seriesTicker, idempotent: true}, &out)
	return out.Series, err
}
