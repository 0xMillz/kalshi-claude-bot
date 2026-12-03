package kalshi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

var fastRetry = RetryPolicy{MaxAttempts: 4, BaseDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond}

func newTestClient(t *testing.T, handler http.Handler, signer *Signer) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL+"/trade-api/v2", signer, WithRetryPolicy(fastRetry), WithRateLimits(RateLimits{}))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestFixedPoint(t *testing.T) {
	prices := map[string]Price{"0.56": 5600, "0.5600": 5600, "0.001": 10, "1": 10000, ".5": 5000, "0.123400": 1234}
	for in, want := range prices {
		got, err := ParsePrice(in)
		if err != nil || got != want {
			t.Errorf("ParsePrice(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "abc", "0.12345", "1.2.3", "+1", "1e3"} {
		if _, err := ParsePrice(bad); err == nil {
			t.Errorf("ParsePrice(%q) succeeded", bad)
		}
	}
	if got := Price(5600).String(); got != "0.5600" {
		t.Errorf("Price.String() = %q", got)
	}
	if got := Price(5600).Complement().String(); got != "0.4400" {
		t.Errorf("Complement = %q", got)
	}
	c, err := ParseCount("1552.69")
	if err != nil || c != 155269 || c.Whole() != 1552 || c.String() != "1552.69" {
		t.Errorf("ParseCount = %d (%s, whole %d), %v", c, c, c.Whole(), err)
	}
	if got := CountFromWhole(10).String(); got != "10.00" {
		t.Errorf("CountFromWhole(10) = %q", got)
	}
}

func TestMarketDecoding(t *testing.T) {
	const body = `{"ticker":"T-1","event_ticker":"E-1","market_type":"binary","status":"active",
		"close_time":"2026-12-14T00:32:00Z","expected_expiration_time":null,"latest_expiration_time":"",
		"yes_bid_dollars":"0.1500","yes_ask_dollars":"0.1700","no_bid_dollars":"0.8300","no_ask_dollars":"0.8500",
		"yes_bid_size_fp":"1552.69","yes_ask_size_fp":"0.01","volume_24h_fp":"10.00","can_close_early":true}`
	var m Market
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	if m.YesAsk != 1700 || m.NoAsk != 8500 || m.YesBidSize.Whole() != 1552 || m.YesAskSize.Whole() != 0 {
		t.Errorf("unexpected quote: %+v", m)
	}
	if m.CloseTime.IsZero() || !m.ExpectedExpirationTime.IsZero() || !m.LatestExpirationTime.IsZero() {
		t.Errorf("unexpected times: close=%v expected=%v latest=%v", m.CloseTime, m.ExpectedExpirationTime, m.LatestExpirationTime)
	}
}

func TestOrderbookImpliedAsks(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/trade-api/v2/markets/T-1/orderbook" || r.URL.Query().Get("depth") != "5" {
			t.Errorf("unexpected request %s", r.URL)
		}
		io.WriteString(w, `{"orderbook_fp":{"yes_dollars":[["0.4000","50.00"],["0.4200","30.00"]],"no_dollars":[["0.5000","10.00"],["0.5500","75.50"]]}}`)
	}), nil)

	ob, err := c.GetOrderbook(context.Background(), "T-1", 5)
	if err != nil {
		t.Fatal(err)
	}
	// Best NO bid 0.55 for 75.5 implies a YES ask of 0.45; best YES bid 0.42
	// for 30 implies a NO ask of 0.58.
	if l, ok := ob.BestYesAsk(); !ok || l.Price != 4500 || l.Size.Whole() != 75 {
		t.Errorf("BestYesAsk = %+v, %v", l, ok)
	}
	if l, ok := ob.BestNoAsk(); !ok || l.Price != 5800 || l.Size.Whole() != 30 {
		t.Errorf("BestNoAsk = %+v, %v", l, ok)
	}
	if _, ok := (Orderbook{}).BestYesAsk(); ok {
		t.Error("empty book reported an ask")
	}
}

func TestAllMarketsPaginatesAndDeduplicates(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		if q.Get("status") != "open" || q.Get("mve_filter") != "exclude" || q.Get("limit") != "1000" {
			t.Errorf("unexpected query %s", r.URL.RawQuery)
		}
		switch q.Get("cursor") {
		case "":
			io.WriteString(w, `{"markets":[{"ticker":"A"},{"ticker":"B"}],"cursor":"page2"}`)
		case "page2":
			io.WriteString(w, `{"markets":[{"ticker":"B"},{"ticker":"C"}],"cursor":""}`)
		default:
			t.Errorf("unexpected cursor %q", q.Get("cursor"))
		}
	}), nil)

	markets, truncated, err := c.AllMarkets(context.Background(), ListMarketsParams{Status: "open", ExcludeMultivariate: true}, 0)
	if err != nil || truncated {
		t.Fatalf("err=%v truncated=%v", err, truncated)
	}
	if len(markets) != 3 || markets[0].Ticker != "A" || markets[2].Ticker != "C" {
		t.Errorf("markets = %+v", markets)
	}
	if calls.Load() != 2 {
		t.Errorf("made %d requests, want 2", calls.Load())
	}

	capped, truncated, err := c.AllMarkets(context.Background(), ListMarketsParams{Status: "open", ExcludeMultivariate: true}, 1)
	if err != nil || !truncated || len(capped) != 1 {
		t.Errorf("capped scan: len=%d truncated=%v err=%v", len(capped), truncated, err)
	}
}

func TestGetRetriesOn429And5xx(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"code":"too_many_requests","message":"too many requests"}}`)
		case 2:
			w.WriteHeader(http.StatusBadGateway)
		default:
			io.WriteString(w, `{"series":{"ticker":"S","fee_type":"quadratic","fee_multiplier":1}}`)
		}
	}), nil)

	s, err := c.GetSeries(context.Background(), "S")
	if err != nil {
		t.Fatal(err)
	}
	if s.FeeMultiplier != 1 || calls.Load() != 3 {
		t.Errorf("series=%+v calls=%d", s, calls.Load())
	}
}

func TestGetGivesUpAfterMaxAttempts(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}), nil)
	_, err := c.GetSeries(context.Background(), "S")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("err = %v", err)
	}
	if int(calls.Load()) != fastRetry.MaxAttempts {
		t.Errorf("made %d attempts, want %d", calls.Load(), fastRetry.MaxAttempts)
	}
}

func TestClientErrorIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"code":"bad_request","message":"bad request","details":"nope"}`)
	}), nil)
	_, err := c.GetSeries(context.Background(), "S")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "bad_request" || apiErr.Details != "nope" {
		t.Fatalf("err = %v", err)
	}
	if calls.Load() != 1 {
		t.Errorf("made %d attempts, want 1", calls.Load())
	}
}

func testSigner(t *testing.T) *Signer {
	t.Helper()
	s, err := NewSigner("key-id", newRSAKey(t))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPlaceBuyOrderRequestShape(t *testing.T) {
	key := newRSAKey(t)
	signer, err := NewSigner("key-id", key)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/trade-api/v2/portfolio/events/orders" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		ts := r.Header.Get(HeaderAccessTimestamp)
		verifyPSS(t, &key.PublicKey, ts+"POST/trade-api/v2/portfolio/events/orders", r.Header.Get(HeaderAccessSignature))
		json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"order_id":"o-1","client_order_id":"cid","fill_count":"7.00","remaining_count":"0.00","average_fill_price":"0.5750","average_fee_paid":"0.017500","ts_ms":1}`)
	}), signer)

	res, err := c.PlaceBuyOrder(context.Background(), BuyOrder{
		Ticker: "T-1", Side: SideNo, Price: 4200, Contracts: 10, ClientOrderID: "cid",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Buying NO at 0.42 is an ask on the YES book at 0.58.
	want := map[string]any{
		"ticker": "T-1", "client_order_id": "cid", "side": "ask", "count": "10.00", "price": "0.5800",
		"time_in_force": "immediate_or_cancel", "self_trade_prevention_type": "taker_at_cross",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("body[%q] = %v, want %v", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("body has unexpected fields: %v", got)
	}
	if res.OrderID != "o-1" || res.FillCount.Whole() != 7 || res.AverageFillPrice != 0.575 {
		t.Errorf("result = %+v", res)
	}
}

func TestPlaceBuyOrderYesSideIsBid(t *testing.T) {
	o := BuyOrder{Ticker: "T", Side: SideYes, Price: 4200, Contracts: 3, ClientOrderID: "c"}
	r := o.request()
	if r.Side != "bid" || r.Price != 4200 || r.Count != 300 {
		t.Errorf("request = %+v", r)
	}
}

func TestPlaceBuyOrderNotRetriedWhenOutcomeUnknown(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}), testSigner(t))

	_, err := c.PlaceBuyOrder(context.Background(), BuyOrder{Ticker: "T", Side: SideYes, Price: 5000, Contracts: 1, ClientOrderID: "c"})
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("err = %v, want ErrOutcomeUnknown", err)
	}
	if calls.Load() != 1 {
		t.Errorf("order was sent %d times; a 5xx must not be retried", calls.Load())
	}
}

func TestPlaceBuyOrderRetriedOn429(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"order_id":"o","fill_count":"1.00","remaining_count":"0.00","ts_ms":1}`)
	}), testSigner(t))

	res, err := c.PlaceBuyOrder(context.Background(), BuyOrder{Ticker: "T", Side: SideYes, Price: 5000, Contracts: 1, ClientOrderID: "c"})
	if err != nil || res.OrderID != "o" || calls.Load() != 2 {
		t.Errorf("res=%+v err=%v calls=%d", res, err, calls.Load())
	}
}

func TestPlaceBuyOrderRejection(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		io.WriteString(w, `{"error":{"code":"order_already_exists","message":"order already exists"}}`)
	}), testSigner(t))
	_, err := c.PlaceBuyOrder(context.Background(), BuyOrder{Ticker: "T", Side: SideYes, Price: 5000, Contracts: 1, ClientOrderID: "c"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "order_already_exists" || errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("err = %v", err)
	}
}

func TestPlaceBuyOrderValidation(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("invalid order reached the server")
	}), testSigner(t))
	bad := []BuyOrder{
		{Side: SideYes, Price: 5000, Contracts: 1, ClientOrderID: "c"},
		{Ticker: "T", Side: "maybe", Price: 5000, Contracts: 1, ClientOrderID: "c"},
		{Ticker: "T", Side: SideYes, Price: 0, Contracts: 1, ClientOrderID: "c"},
		{Ticker: "T", Side: SideYes, Price: PriceOne, Contracts: 1, ClientOrderID: "c"},
		{Ticker: "T", Side: SideYes, Price: 5000, Contracts: 0, ClientOrderID: "c"},
		{Ticker: "T", Side: SideYes, Price: 5000, Contracts: 1},
	}
	for i, o := range bad {
		if _, err := c.PlaceBuyOrder(context.Background(), o); err == nil {
			t.Errorf("case %d: expected a validation error", i)
		}
	}
}

func TestAuthenticatedEndpointsNeedSigner(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unsigned request reached the server")
	}), nil)
	if _, err := c.GetBalance(context.Background()); !errors.Is(err, ErrNoCredentials) {
		t.Errorf("GetBalance err = %v", err)
	}
	_, err := c.PlaceBuyOrder(context.Background(), BuyOrder{Ticker: "T", Side: SideYes, Price: 5000, Contracts: 1, ClientOrderID: "c"})
	if !errors.Is(err, ErrNoCredentials) {
		t.Errorf("PlaceBuyOrder err = %v", err)
	}
}

func TestPositionsPagination(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("count_filter") != "position" {
			t.Errorf("unexpected query %s", r.URL.RawQuery)
		}
		if r.URL.Query().Get("cursor") == "" {
			io.WriteString(w, `{"cursor":"next","market_positions":[{"ticker":"A","position_fp":"-5.00","market_exposure_dollars":"2.100000"}],"event_positions":[{"event_ticker":"EA","event_exposure_dollars":"2.10"}]}`)
			return
		}
		io.WriteString(w, `{"cursor":"","market_positions":[{"ticker":"B","position_fp":"3.00","market_exposure_dollars":"1.50"}],"event_positions":[]}`)
	}), testSigner(t))

	p, err := c.GetOpenPositions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Markets) != 2 || p.Markets[0].Position != -500 || p.Markets[0].MarketExposure != 2.1 || len(p.Events) != 1 {
		t.Errorf("positions = %+v", p)
	}
}

func TestClientOrderID(t *testing.T) {
	a := ClientOrderID("T-1", "yes", "1700000000")
	if a != ClientOrderID("T-1", "yes", "1700000000") {
		t.Error("ID is not deterministic")
	}
	if a == ClientOrderID("T-1", "no", "1700000000") || a == ClientOrderID("T-1", "yes", "1700000001") {
		t.Error("different decisions produced the same ID")
	}
	// Joining must not let ("ab","c") collide with ("a","bc").
	if ClientOrderID("ab", "c") == ClientOrderID("a", "bc") {
		t.Error("part boundaries are ambiguous")
	}
	if len(a) > 64 {
		t.Errorf("ID is %d chars; Kalshi allows 64", len(a))
	}
	for _, r := range a {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			t.Errorf("ID contains %q, outside Kalshi's allowed characters", r)
		}
	}
}

func TestTransferBetweenShards(t *testing.T) {
	key := newRSAKey(t)
	signer, err := NewSigner("key-id", key)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/trade-api/v2/portfolio/intra_exchange_instance_transfer" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		ts := r.Header.Get(HeaderAccessTimestamp)
		verifyPSS(t, &key.PublicKey, ts+"POST/trade-api/v2/portfolio/intra_exchange_instance_transfer", r.Header.Get(HeaderAccessSignature))
		json.NewDecoder(r.Body).Decode(&got)
		io.WriteString(w, `{"transfer_id":"tr-9"}`)
	}), signer)

	// $3.10 is 31,000 centicents.
	id, err := c.TransferBetweenShards(context.Background(), 0, 2, 31000)
	if err != nil || id != "tr-9" {
		t.Fatalf("id = %q, err = %v", id, err)
	}
	want := map[string]any{
		"source": "event_contract", "destination": "event_contract", "amount": float64(31000),
		"source_exchange_shard": float64(0), "destination_exchange_shard": float64(2),
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("body[%q] = %v, want %v", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("body has unexpected fields: %v", got)
	}

	if _, err := c.TransferBetweenShards(context.Background(), 1, 1, 100); err == nil {
		t.Error("transfer within one shard was not refused")
	}
	if _, err := c.TransferBetweenShards(context.Background(), 0, 1, 0); err == nil {
		t.Error("zero transfer was not refused")
	}
}

func TestPlaceSellOrderIsReduceOnlyOnTheOppositeBookSide(t *testing.T) {
	var bodies []map[string]any
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"order_id":"o","fill_count":"5.00","remaining_count":"0.00","ts_ms":1}`)
	}), testSigner(t))

	for _, side := range []Side{SideYes, SideNo} {
		if _, err := c.PlaceSellOrder(context.Background(), SellOrder{Ticker: "T", Side: side, Price: 8000, Contracts: 5, ClientOrderID: "c"}); err != nil {
			t.Fatal(err)
		}
	}
	// Selling YES at 0.80 is an ask at 0.80; selling NO at 0.80 is a bid on
	// the YES book at 0.20.
	for i, want := range []struct{ side, price string }{{"ask", "0.8000"}, {"bid", "0.2000"}} {
		b := bodies[i]
		if b["side"] != want.side || b["price"] != want.price || b["count"] != "5.00" ||
			b["reduce_only"] != true || b["time_in_force"] != "immediate_or_cancel" {
			t.Errorf("sell body %d = %v", i, b)
		}
	}
}

func TestRequestsArePacedPerBucket(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL+"/trade-api/v2", testSigner(t), WithRateLimits(RateLimits{Balance: 60 * time.Millisecond}))
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	for range 3 {
		if _, err := c.GetBalance(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(start); took < 120*time.Millisecond {
		t.Errorf("3 balance reads took %s, want at least 120ms", took)
	}

	// Other buckets are not held up by the balance bucket.
	start = time.Now()
	for range 3 {
		if _, err := c.GetOpenPositions(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Errorf("3 unpaced reads took %s", took)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	c.GetBalance(context.Background())
	if _, err := c.GetBalance(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("paced request with an expired context: err = %v", err)
	}
}

func TestPacingFollowsRateLimitHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// An empty 10-token bucket that refills in 200ms.
		w.Header().Set("X-RateLimit-Limit", "10")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Cost", "10")
		w.Header().Set("X-RateLimit-Reset", "0.200")
		io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL+"/trade-api/v2", testSigner(t), WithRateLimits(RateLimits{Balance: time.Millisecond}))
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	for range 2 {
		if _, err := c.GetBalance(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(start); took < 200*time.Millisecond {
		t.Errorf("second balance read came after %s, before the bucket refilled", took)
	}
}
