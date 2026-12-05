package bot

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"kalshi-claude-bot/internal/budget"
	"kalshi-claude-bot/internal/config"
	"kalshi-claude-bot/internal/forecaster"
	"kalshi-claude-bot/internal/kalshi"
	"kalshi-claude-bot/internal/store"
)

var testNow = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

type fakeMarket struct {
	ticker, event  string
	yesBid, yesAsk string
	volume24h      string
	expires        time.Time
	shard          int
	// result, when set, makes the market finalized with that outcome.
	result string
}

func (m fakeMarket) json() map[string]any {
	bid, _ := kalshi.ParsePrice(m.yesBid)
	ask, _ := kalshi.ParsePrice(m.yesAsk)
	status := "active"
	if m.result != "" {
		status = "finalized"
	}
	return map[string]any{
		"ticker": m.ticker, "event_ticker": m.event, "market_type": "binary", "status": status, "result": m.result,
		"title": "Will " + m.ticker + " happen?", "yes_sub_title": "Yes",
		"rules_primary":            "Resolves Yes if it happens.",
		"close_time":               m.expires.Add(72 * time.Hour).Format(time.RFC3339),
		"expected_expiration_time": m.expires.Format(time.RFC3339),
		"yes_bid_dollars":          m.yesBid, "yes_ask_dollars": m.yesAsk,
		"no_bid_dollars": ask.Complement().String(), "no_ask_dollars": bid.Complement().String(),
		"yes_bid_size_fp": "500.00", "yes_ask_size_fp": "500.00",
		"volume_24h_fp": m.volume24h, "exchange_index": m.shard,
	}
}

// fakeKalshi serves just enough of the Trade API for a full bot cycle.
type fakeKalshi struct {
	t  *testing.T
	mu sync.Mutex

	markets      []fakeMarket
	balanceCents int64
	// shardCents, when set, is served as the per-shard split of the balance.
	shardCents     map[int]int64
	transferBodies []map[string]any
	deposits       []map[string]any
	withdrawals    []map[string]any
	transferStatus int
	positions      []map[string]any
	remoteOrders   []map[string]any
	orderStatus    int

	orderBodies  []map[string]any
	unsignedHits []string
	// sportsEvents are served as belonging to a series in the Sports category.
	sportsEvents map[string]bool
	// eventTags gives an event a series of its own carrying these tags.
	eventTags map[string][]string
}

func (f *fakeKalshi) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/trade-api/v2")
	if strings.HasPrefix(path, "/portfolio/") && r.Header.Get(kalshi.HeaderAccessSignature) == "" {
		f.unsignedHits = append(f.unsignedHits, path)
	}
	reply := func(v any) { json.NewEncoder(w).Encode(v) }

	switch {
	case path == "/markets":
		var out []map[string]any
		for _, m := range f.markets {
			out = append(out, m.json())
		}
		reply(map[string]any{"markets": out, "cursor": ""})
	case strings.HasSuffix(path, "/orderbook"):
		ticker := strings.TrimSuffix(strings.TrimPrefix(path, "/markets/"), "/orderbook")
		for _, m := range f.markets {
			if m.ticker == ticker {
				ask, _ := kalshi.ParsePrice(m.yesAsk)
				reply(map[string]any{"orderbook_fp": map[string]any{
					"yes_dollars": [][]string{{"0.0100", "10.00"}, {m.yesBid, "500.00"}},
					"no_dollars":  [][]string{{"0.0100", "10.00"}, {ask.Complement().String(), "500.00"}},
				}})
				return
			}
		}
		reply(map[string]any{"orderbook_fp": map[string]any{"yes_dollars": []any{}, "no_dollars": []any{}}})
	case strings.HasPrefix(path, "/markets/"):
		for _, m := range f.markets {
			if m.ticker == strings.TrimPrefix(path, "/markets/") {
				reply(map[string]any{"market": m.json()})
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	case strings.HasPrefix(path, "/events/"):
		event, series := strings.TrimPrefix(path, "/events/"), "SER"
		if f.sportsEvents[event] {
			series = "SPORT"
		}
		if _, ok := f.eventTags[event]; ok {
			series = "SER-" + event
		}
		reply(map[string]any{"event": map[string]any{
			"event_ticker": event, "series_ticker": series, "title": "The event",
			"settlement_sources": []map[string]string{{"name": "Official source", "url": "https://example.test"}},
		}})
	case path == "/series/SER":
		reply(map[string]any{"series": map[string]any{"ticker": "SER", "title": "The series", "category": "Test", "fee_type": "quadratic", "fee_multiplier": 1}})
	case f.eventTags[strings.TrimPrefix(path, "/series/SER-")] != nil:
		reply(map[string]any{"series": map[string]any{"ticker": strings.TrimPrefix(path, "/series/"), "title": "The series", "category": "Test",
			"tags": f.eventTags[strings.TrimPrefix(path, "/series/SER-")], "fee_type": "quadratic", "fee_multiplier": 1}})
	case path == "/series/SPORT":
		reply(map[string]any{"series": map[string]any{"ticker": "SPORT", "title": "The league", "category": "Sports", "fee_type": "quadratic", "fee_multiplier": 1}})
	case path == "/portfolio/balance":
		bal := map[string]any{"balance": f.balanceCents, "portfolio_value": 0}
		if f.shardCents != nil {
			var total int64
			shards := []map[string]any{}
			for _, i := range slices.Sorted(maps.Keys(f.shardCents)) {
				total += f.shardCents[i]
				shards = append(shards, map[string]any{"exchange_index": i, "balance": fmt.Sprintf("%.4f", float64(f.shardCents[i])/100)})
			}
			bal["balance"], bal["balance_breakdown"] = total, shards
		}
		reply(bal)
	case path == "/portfolio/intra_exchange_instance_transfer" && r.Method == http.MethodPost:
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.transferBodies = append(f.transferBodies, body)
		if f.transferStatus != 0 {
			w.WriteHeader(f.transferStatus)
			io.WriteString(w, `{"error":{"code":"permission_denied","message":"permission denied"}}`)
			return
		}
		cents := int64(body["amount"].(float64)) / 100
		f.shardCents[int(body["source_exchange_shard"].(float64))] -= cents
		f.shardCents[int(body["destination_exchange_shard"].(float64))] += cents
		reply(map[string]any{"transfer_id": "tr-1"})
	case path == "/portfolio/deposits":
		reply(map[string]any{"deposits": f.deposits, "cursor": ""})
	case path == "/portfolio/withdrawals":
		reply(map[string]any{"withdrawals": f.withdrawals, "cursor": ""})
	case path == "/portfolio/positions":
		reply(map[string]any{"market_positions": f.positions, "event_positions": []any{}, "cursor": ""})
	case path == "/portfolio/orders" && r.Method == http.MethodGet:
		reply(map[string]any{"orders": f.remoteOrders, "cursor": ""})
	case path == "/portfolio/events/orders" && r.Method == http.MethodPost:
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.orderBodies = append(f.orderBodies, body)
		if f.orderStatus != 0 {
			w.WriteHeader(f.orderStatus)
			io.WriteString(w, `{"error":{"code":"internal_server_error","message":"boom"}}`)
			return
		}
		w.WriteHeader(http.StatusCreated)
		reply(map[string]any{
			"order_id": "order-1", "client_order_id": body["client_order_id"],
			"fill_count": body["count"], "remaining_count": "0.00",
			"average_fill_price": body["price"], "average_fee_paid": "0.017300", "ts_ms": 1,
		})
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeKalshi) orders() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.orderBodies...)
}

type stubForecaster struct {
	mu        sync.Mutex
	err       error
	forecasts map[string]forecaster.Forecast
	calls     []string
	contexts  []forecaster.MarketContext
}

func (s *stubForecaster) Forecast(_ context.Context, m forecaster.MarketContext) (forecaster.Forecast, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, m.Ticker)
	s.contexts = append(s.contexts, m)
	if s.err != nil {
		return forecaster.Forecast{}, s.err
	}
	f, ok := s.forecasts[m.Ticker]
	if !ok {
		return forecaster.Forecast{}, fmt.Errorf("no stub forecast for %s", m.Ticker)
	}
	f.Model = "stub-model"
	return f, nil
}

func (s *stubForecaster) called() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func forecast(p float64) forecaster.Forecast {
	return forecaster.Forecast{Probability: p, SettlementRisk: forecaster.Low, Confidence: forecaster.High, Reasoning: "stub"}
}

type harness struct {
	bot    *Bot
	kalshi *fakeKalshi
	fc     *stubForecaster
	store  *store.Store
	clock  *time.Time
}

func testConfig(dryRun bool) config.Config {
	return config.Config{
		Model:                "stub-model",
		ForecastWeight:       1,
		BankrollUSD:          1000,
		MinEdge:              0.05,
		MaxEdge:              0.30,
		KellyFraction:        0.25,
		MaxBetPct:            0.05,
		MaxTotalExposurePct:  0.50,
		MaxDailyLossUSD:      10,
		TakerFeeRate:         0.07,
		MaxSpread:            0.10,
		MinTimeToExpiry:      time.Hour,
		MaxTimeToExpiry:      30 * 24 * time.Hour,
		MinVolume24h:         100,
		PollInterval:         time.Minute,
		ReevalInterval:       6 * time.Hour,
		StalePriceMove:       0.05,
		OrderCooldown:        24 * time.Hour,
		MaxForecastsPerCycle: 10,
		MaxForecastsPerDay:   100,
		MaxForecastsPerEvent: 2,
		MaxMarketsPerScan:    1000,
		DryRun:               dryRun,
	}
}

func newHarness(t *testing.T, cfg config.Config, authenticated bool) *harness {
	t.Helper()
	fk := &fakeKalshi{t: t, balanceCents: 100000}
	srv := httptest.NewServer(fk)
	t.Cleanup(srv.Close)

	var signer *kalshi.Signer
	if authenticated {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		if signer, err = kalshi.NewSigner("key-id", key); err != nil {
			t.Fatal(err)
		}
	}
	client, err := kalshi.NewClient(srv.URL+"/trade-api/v2", signer, kalshi.WithRateLimits(kalshi.RateLimits{}),
		kalshi.WithRetryPolicy(kalshi.RetryPolicy{MaxAttempts: 2, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	fc := &stubForecaster{forecasts: make(map[string]forecaster.Forecast)}
	clock := testNow
	b := New(cfg, client, fc, st, slog.New(slog.DiscardHandler))
	b.SetClock(func() time.Time { return clock })
	return &harness{bot: b, kalshi: fk, fc: fc, store: st, clock: &clock}
}

func (h *harness) cycle(t *testing.T) {
	t.Helper()
	if err := h.bot.RunCycle(context.Background()); err != nil {
		t.Fatalf("cycle failed: %v", err)
	}
}

func liquidMarket(ticker string) fakeMarket {
	return fakeMarket{ticker: ticker, event: "EV-" + ticker, yesBid: "0.4400", yesAsk: "0.4800", volume24h: "5000.00", expires: testNow.Add(48 * time.Hour)}
}

func TestDryRunLogsIntentWithoutPlacingOrders(t *testing.T) {
	h := newHarness(t, testConfig(true), false)
	h.kalshi.markets = []fakeMarket{
		liquidMarket("EDGE"),
		liquidMarket("FAIR"),
		{ticker: "WIDE", event: "EV-WIDE", yesBid: "0.3000", yesAsk: "0.5000", volume24h: "5000.00", expires: testNow.Add(48 * time.Hour)},
		{ticker: "SOON", event: "EV-SOON", yesBid: "0.4400", yesAsk: "0.4800", volume24h: "5000.00", expires: testNow.Add(30 * time.Minute)},
		{ticker: "THIN", event: "EV-THIN", yesBid: "0.4400", yesAsk: "0.4800", volume24h: "5.00", expires: testNow.Add(48 * time.Hour)},
	}
	h.fc.forecasts["EDGE"] = forecast(0.30)
	h.fc.forecasts["FAIR"] = forecast(0.46)

	h.cycle(t)

	if got := h.fc.called(); len(got) != 2 {
		t.Fatalf("forecaster was called for %v; only EDGE and FAIR pass the pre-filter", got)
	}
	if n := len(h.kalshi.orders()); n != 0 {
		t.Fatalf("dry run sent %d orders to the exchange", n)
	}
	if len(h.kalshi.unsignedHits) != 0 {
		t.Errorf("dry run without credentials called portfolio endpoints: %v", h.kalshi.unsignedHits)
	}

	paper, err := h.store.OpenPaperOrders(context.Background(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(paper) != 1 {
		t.Fatalf("recorded %d paper orders, want 1 (EDGE only)", len(paper))
	}
	o := paper[0]
	// Forecast 30% YES against a 56c NO ask: buy NO. $50 stake at 0.5772 all-in buys 86.
	if o.Ticker != "EDGE" || o.Side != "no" || o.Contracts != 86 || o.Price != 0.56 || o.Status != store.OrderDryRun || !o.DryRun {
		t.Errorf("paper order = %+v", o)
	}

	ctx := h.fc.contexts[0]
	if ctx.EventTitle != "The event" || ctx.SeriesTitle != "The series" || len(ctx.SettlementSources) != 1 {
		t.Errorf("forecaster context is missing event metadata: %+v", ctx)
	}

	// A second cycle reuses cached forecasts and does not repeat the order.
	h.cycle(t)
	if got := h.fc.called(); len(got) != 2 {
		t.Errorf("second cycle re-queried the model: %v", got)
	}
	if paper, _ := h.store.OpenPaperOrders(context.Background(), testNow); len(paper) != 1 {
		t.Errorf("second cycle recorded another order: %d total", len(paper))
	}
}

func TestLiveOrderPlacement(t *testing.T) {
	h := newHarness(t, testConfig(false), true)
	h.kalshi.markets = []fakeMarket{liquidMarket("EDGE")}
	h.fc.forecasts["EDGE"] = forecast(0.30)

	h.cycle(t)

	orders := h.kalshi.orders()
	if len(orders) != 1 {
		t.Fatalf("sent %d orders, want 1", len(orders))
	}
	body := orders[0]
	// Buying NO at 0.56 is an ask on the YES book at 0.44.
	if body["ticker"] != "EDGE" || body["side"] != "ask" || body["price"] != "0.4400" || body["count"] != "86.00" ||
		body["time_in_force"] != "immediate_or_cancel" {
		t.Errorf("order body = %v", body)
	}
	cid, _ := body["client_order_id"].(string)
	if !strings.HasPrefix(cid, "kcb-") {
		t.Errorf("client_order_id = %q", cid)
	}
	if len(h.kalshi.unsignedHits) != 0 {
		t.Errorf("unsigned portfolio requests: %v", h.kalshi.unsignedHits)
	}

	recorded, err := h.store.OrdersSince(context.Background(), testNow.Add(-time.Hour), false)
	if err != nil || len(recorded) != 1 {
		t.Fatalf("recorded orders = %v, err = %v", recorded, err)
	}
	o := recorded[0]
	if o.Status != store.OrderFilled || o.OrderID != "order-1" || o.Filled != 86 || o.ClientOrderID != cid {
		t.Errorf("recorded order = %+v", o)
	}
	// 86 NO contracts at 0.56 each.
	if diff := o.CostUSD - 48.16; diff > 1e-6 || diff < -1e-6 {
		t.Errorf("recorded cost = %v, want 48.16", o.CostUSD)
	}

	// The market is on cooldown, so the next cycle neither forecasts nor orders.
	h.cycle(t)
	if len(h.kalshi.orders()) != 1 || len(h.fc.called()) != 1 {
		t.Errorf("second cycle acted again: %d orders, %d forecasts", len(h.kalshi.orders()), len(h.fc.called()))
	}
}

func TestHeldPositionsAreNotForecast(t *testing.T) {
	h := newHarness(t, testConfig(false), true)
	h.kalshi.markets = []fakeMarket{liquidMarket("HELD"), liquidMarket("FREE")}
	h.kalshi.positions = []map[string]any{{"ticker": "HELD", "position_fp": "10.00", "market_exposure_dollars": "4.80"}}
	h.fc.forecasts["HELD"] = forecast(0.30)
	h.fc.forecasts["FREE"] = forecast(0.46)

	h.cycle(t)

	if got := h.fc.called(); len(got) != 1 || got[0] != "FREE" {
		t.Errorf("forecaster calls = %v; a held market must not spend tokens", got)
	}
	if len(h.kalshi.orders()) != 0 {
		t.Errorf("placed %d orders", len(h.kalshi.orders()))
	}
}

func TestForecastBudgetGoesToMostLiquidMarkets(t *testing.T) {
	cfg := testConfig(true)
	cfg.MaxForecastsPerCycle = 1
	h := newHarness(t, cfg, false)
	low, high := liquidMarket("LOWVOL"), liquidMarket("HIGHVOL")
	low.volume24h, high.volume24h = "200.00", "90000.00"
	h.kalshi.markets = []fakeMarket{low, high}
	h.fc.forecasts["LOWVOL"] = forecast(0.46)
	h.fc.forecasts["HIGHVOL"] = forecast(0.46)

	h.cycle(t)
	if got := h.fc.called(); len(got) != 1 || got[0] != "HIGHVOL" {
		t.Fatalf("forecaster calls = %v, want only HIGHVOL", got)
	}
	// The next cycle spends its single forecast on the market still uncached.
	h.cycle(t)
	if got := h.fc.called(); len(got) != 2 || got[1] != "LOWVOL" {
		t.Errorf("forecaster calls = %v, want LOWVOL second", got)
	}
}

func TestDailyForecastBudget(t *testing.T) {
	cfg := testConfig(true)
	cfg.MaxForecastsPerDay = 1
	h := newHarness(t, cfg, false)
	h.kalshi.markets = []fakeMarket{liquidMarket("A"), liquidMarket("B")}
	h.fc.forecasts["A"] = forecast(0.46)
	h.fc.forecasts["B"] = forecast(0.46)

	h.cycle(t)
	h.cycle(t)
	if got := h.fc.called(); len(got) != 1 {
		t.Fatalf("forecaster calls = %v, want 1 for the whole day", got)
	}
	*h.clock = testNow.Add(24 * time.Hour)
	h.kalshi.markets = []fakeMarket{
		{ticker: "A", event: "EV-A", yesBid: "0.4400", yesAsk: "0.4800", volume24h: "5000.00", expires: testNow.Add(72 * time.Hour)},
		{ticker: "B", event: "EV-B", yesBid: "0.4400", yesAsk: "0.4800", volume24h: "5000.00", expires: testNow.Add(72 * time.Hour)},
	}
	h.cycle(t)
	if got := h.fc.called(); len(got) != 2 {
		t.Errorf("forecaster calls = %v; the budget should reset on a new UTC day", got)
	}
}

func TestForecastIsRefreshedWhenStaleOrPriceMoves(t *testing.T) {
	h := newHarness(t, testConfig(true), false)
	h.kalshi.markets = []fakeMarket{liquidMarket("M")}
	h.fc.forecasts["M"] = forecast(0.46)

	h.cycle(t)
	*h.clock = testNow.Add(5 * time.Hour)
	h.cycle(t)
	if n := len(h.fc.called()); n != 1 {
		t.Fatalf("forecast was refreshed after 5h with a 6h interval (%d calls)", n)
	}

	// The mid moves from 0.46 to 0.53, more than the 5c staleness threshold.
	h.kalshi.markets[0].yesBid, h.kalshi.markets[0].yesAsk = "0.5100", "0.5500"
	h.cycle(t)
	if n := len(h.fc.called()); n != 2 {
		t.Fatalf("forecast was not refreshed after a 7c price move (%d calls)", n)
	}

	*h.clock = testNow.Add(12 * time.Hour)
	h.cycle(t)
	if n := len(h.fc.called()); n != 3 {
		t.Errorf("forecast was not refreshed after the re-evaluation interval (%d calls)", n)
	}
}

func TestFailedForecastIsCachedBriefly(t *testing.T) {
	h := newHarness(t, testConfig(true), false)
	h.kalshi.markets = []fakeMarket{liquidMarket("NOFORECAST")}

	h.cycle(t)
	h.cycle(t)
	if n := len(h.fc.called()); n != 1 {
		t.Fatalf("a failing market was retried immediately (%d calls)", n)
	}
	*h.clock = testNow.Add(61 * time.Minute)
	h.cycle(t)
	if n := len(h.fc.called()); n != 2 {
		t.Errorf("a failing market was not retried after an hour (%d calls)", n)
	}
}

func TestDailyLossCircuitBreaker(t *testing.T) {
	h := newHarness(t, testConfig(false), true)
	h.kalshi.markets = []fakeMarket{liquidMarket("FIRST")}
	h.fc.forecasts["FIRST"] = forecast(0.46)
	h.fc.forecasts["SECOND"] = forecast(0.30)
	h.fc.forecasts["THIRD"] = forecast(0.30)

	h.cycle(t)
	if n := len(h.fc.called()); n != 1 {
		t.Fatalf("expected 1 forecast before the drawdown, got %d", n)
	}

	// Equity falls from $1000 to $985, past the $10 daily limit.
	h.kalshi.balanceCents = 98500
	h.kalshi.markets = append(h.kalshi.markets, liquidMarket("SECOND"))
	h.cycle(t)
	if n := len(h.fc.called()); n != 1 {
		t.Errorf("the bot kept forecasting after the loss limit (%d calls)", n)
	}
	if len(h.kalshi.orders()) != 0 {
		t.Errorf("the bot placed %d orders after the loss limit", len(h.kalshi.orders()))
	}

	// Recovering intraday does not re-arm trading.
	h.kalshi.balanceCents = 100000
	h.cycle(t)
	if len(h.fc.called()) != 1 || len(h.kalshi.orders()) != 0 {
		t.Errorf("the breaker un-latched after equity recovered")
	}

	// A new UTC day starts from a fresh baseline.
	*h.clock = testNow.Add(24 * time.Hour)
	h.kalshi.markets = []fakeMarket{{ticker: "THIRD", event: "EV-THIRD", yesBid: "0.4400", yesAsk: "0.4800", volume24h: "5000.00", expires: testNow.Add(72 * time.Hour)}}
	h.cycle(t)
	if len(h.kalshi.orders()) != 1 {
		t.Errorf("trading did not resume the next day: %d orders", len(h.kalshi.orders()))
	}
}

func TestUnknownOrderOutcomeIsReconciled(t *testing.T) {
	h := newHarness(t, testConfig(false), true)
	h.kalshi.markets = []fakeMarket{liquidMarket("EDGE")}
	h.fc.forecasts["EDGE"] = forecast(0.30)
	h.kalshi.orderStatus = http.StatusInternalServerError

	h.cycle(t)

	orders := h.kalshi.orders()
	if len(orders) != 1 {
		t.Fatalf("order was sent %d times; a 5xx must not be retried", len(orders))
	}
	cid, _ := orders[0]["client_order_id"].(string)
	unresolved, _ := h.store.UnresolvedOrders(context.Background())
	if len(unresolved) != 1 || unresolved[0].Status != store.OrderUnknown {
		t.Fatalf("unresolved = %+v", unresolved)
	}

	// The order did reach the exchange and filled.
	h.kalshi.orderStatus = 0
	h.kalshi.remoteOrders = []map[string]any{{
		"order_id": "order-9", "client_order_id": cid, "ticker": "EDGE", "status": "executed",
		"fill_count_fp": "86.00", "remaining_count_fp": "0.00",
		"taker_fill_cost_dollars": "48.160000", "taker_fees_dollars": "1.490000",
		"maker_fill_cost_dollars": "0.000000", "maker_fees_dollars": "0.000000",
	}}
	*h.clock = testNow.Add(time.Minute)
	h.cycle(t)

	if unresolved, _ := h.store.UnresolvedOrders(context.Background()); len(unresolved) != 0 {
		t.Fatalf("order is still unresolved: %+v", unresolved)
	}
	recorded, _ := h.store.OrdersSince(context.Background(), testNow.Add(-time.Hour), false)
	if len(recorded) != 1 || recorded[0].Status != store.OrderFilled || recorded[0].OrderID != "order-9" || recorded[0].FeeUSD != 1.49 {
		t.Errorf("reconciled order = %+v", recorded)
	}
	if len(h.kalshi.orders()) != 1 {
		t.Errorf("the order was resubmitted: %d sends", len(h.kalshi.orders()))
	}
}

func TestExposureLimitStopsNewPositions(t *testing.T) {
	cfg := testConfig(true)
	// Each position is capped at 5% of bankroll; a 9% portfolio limit leaves
	// room for one full position and part of a second.
	cfg.MaxTotalExposurePct = 0.09
	h := newHarness(t, cfg, false)
	h.kalshi.markets = []fakeMarket{liquidMarket("A"), liquidMarket("B"), liquidMarket("C")}
	for _, m := range h.kalshi.markets {
		h.fc.forecasts[m.ticker] = forecast(0.30)
	}

	h.cycle(t)

	paper, _ := h.store.OpenPaperOrders(context.Background(), testNow)
	var total float64
	for _, o := range paper {
		total += o.CostUSD + o.FeeUSD
	}
	if total > 90+1e-6 {
		t.Errorf("total exposure $%.2f exceeds the $90 limit across %d orders", total, len(paper))
	}
	if len(paper) != 2 {
		t.Errorf("placed %d paper orders, want 2 (one full, one trimmed to the remaining budget)", len(paper))
	}
}

func TestRelatedMarketsShareOneExposureCap(t *testing.T) {
	cfg := testConfig(true)
	// A full position is 5% of bankroll, so 7% leaves a second related
	// market only the remainder and a third nothing.
	cfg.MaxRelatedExposurePct = 0.07
	h := newHarness(t, cfg, false)
	h.kalshi.markets = []fakeMarket{liquidMarket("BTC-DAILY"), liquidMarket("BTC-YEARLY"), liquidMarket("BTC-BARRIER"), liquidMarket("RAIN")}
	h.kalshi.eventTags = map[string][]string{
		"EV-BTC-DAILY":   {"Crypto", "Hourly", "BTC"},
		"EV-BTC-YEARLY":  {"Crypto", "BTC"},
		"EV-BTC-BARRIER": {"btc"},
		"EV-RAIN":        {"Weather"},
	}
	for _, m := range h.kalshi.markets {
		h.fc.forecasts[m.ticker] = forecast(0.30)
	}

	h.cycle(t)

	paper, _ := h.store.OpenPaperOrders(context.Background(), testNow)
	cost := make(map[string]float64)
	var btc float64
	for _, o := range paper {
		cost[o.Ticker] = o.CostUSD + o.FeeUSD
		if strings.HasPrefix(o.Ticker, "BTC-") {
			btc += o.CostUSD + o.FeeUSD
		}
	}
	if btc > 70+1e-6 || btc < 60 {
		t.Errorf("bitcoin exposure = $%.2f across %v, want it filled up to the $70 cap", btc, cost)
	}
	if cost["RAIN"] < 40 {
		t.Errorf("unrelated market got $%.2f, want a full position", cost["RAIN"])
	}
	if got := h.fc.called(); len(got) != 3 {
		t.Errorf("forecaster calls = %v, want none for the market the cap already rules out", got)
	}

	// The cap also holds against positions carried into a later cycle.
	*h.clock = testNow.Add(25 * time.Hour)
	h.cycle(t)
	if later, _ := h.store.OpenPaperOrders(context.Background(), *h.clock); len(later) != len(paper) {
		t.Errorf("open orders went from %d to %d, want no new related position", len(paper), len(later))
	}
}

func TestOneOrderPerEventPerCycle(t *testing.T) {
	h := newHarness(t, testConfig(true), false)
	a, b := liquidMarket("STRIKE-A"), liquidMarket("STRIKE-B")
	a.event, b.event = "SAME-EVENT", "SAME-EVENT"
	h.kalshi.markets = []fakeMarket{a, b}
	h.fc.forecasts["STRIKE-A"] = forecast(0.30)
	h.fc.forecasts["STRIKE-B"] = forecast(0.30)

	h.cycle(t)

	if paper, _ := h.store.OpenPaperOrders(context.Background(), testNow); len(paper) != 1 {
		t.Errorf("placed %d orders in one event, want 1", len(paper))
	}
}

func TestAPIFailuresAreNotCachedAgainstMarkets(t *testing.T) {
	h := newHarness(t, testConfig(true), false)
	h.kalshi.markets = []fakeMarket{liquidMarket("A"), liquidMarket("B")}
	h.fc.forecasts["A"] = forecast(0.46)
	h.fc.forecasts["B"] = forecast(0.46)

	// A bad key fails the cycle outright instead of working through the list.
	h.fc.err = fmt.Errorf("%w: invalid key", forecaster.ErrMisconfigured)
	if err := h.bot.RunCycle(context.Background()); !errors.Is(err, forecaster.ErrMisconfigured) {
		t.Fatalf("cycle err = %v, want ErrMisconfigured", err)
	}
	if n := len(h.fc.called()); n != 1 {
		t.Fatalf("the bot kept calling a misconfigured API (%d calls)", n)
	}

	// An outage stops forecasting for the cycle after the first failure.
	h.fc.err = fmt.Errorf("%w: overloaded", forecaster.ErrUnavailable)
	h.cycle(t)
	if n := len(h.fc.called()); n != 2 {
		t.Fatalf("the bot kept calling an unavailable API (%d calls)", n)
	}

	// Neither failure was held against the markets: both are forecast as
	// soon as the API works again.
	h.fc.err = nil
	h.cycle(t)
	if n := len(h.fc.called()); n != 4 {
		t.Errorf("markets were not retried after the API recovered (%d calls)", n)
	}
}

func TestSkipReasonsAreLoggedWhenNothingPassesTheFilters(t *testing.T) {
	h := newHarness(t, testConfig(true), false)
	var logs strings.Builder
	h.bot.log = slog.New(slog.NewTextHandler(&logs, nil))

	thin := liquidMarket("THIN")
	thin.volume24h = "5.00"
	wide := liquidMarket("WIDE")
	wide.yesBid, wide.yesAsk = "0.2000", "0.6000"
	h.kalshi.markets = []fakeMarket{thin, wide}
	h.cycle(t)

	for _, want := range []string{"no markets passed the filters", "low_volume:1", "wide_spread:1"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log output missing %q:\n%s", want, logs.String())
		}
	}

	logs.Reset()
	h.kalshi.markets = append(h.kalshi.markets, liquidMarket("GOOD"))
	h.cycle(t)
	if strings.Contains(logs.String(), "skipped_by_reason") {
		t.Errorf("skip breakdown logged at info level despite a candidate:\n%s", logs.String())
	}
}

func TestMonthlyBudgetPacesForecasts(t *testing.T) {
	cfg := testConfig(true)
	// $30 over November's 30 days accrues at $1 a day.
	cfg.MonthlyBudgetUSD = 30
	cfg.Model = "stub-model"
	cfg.Pricing = budget.Pricing{InputPerMTok: 2, OutputPerMTok: 10, PerSearch: 0.01}
	h := newHarness(t, cfg, false)
	var logs strings.Builder
	h.bot.log = slog.New(slog.NewTextHandler(&logs, nil))

	monthStart := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for _, ticker := range []string{"A", "B", "C"} {
		m := liquidMarket(ticker)
		m.expires = monthStart.Add(72 * time.Hour)
		h.kalshi.markets = append(h.kalshi.markets, m)
		f := forecast(0.46)
		f.InputTokens = 50_000 // $0.10 at $2 per million
		h.fc.forecasts[ticker] = f
	}

	*h.clock = monthStart.Add(15 * time.Minute)
	h.cycle(t)
	if calls := h.fc.called(); len(calls) != 0 {
		t.Fatalf("forecast %v with about a cent of allowance accrued", calls)
	}
	if !strings.Contains(logs.String(), "forecasts_deferred=3") || !strings.Contains(logs.String(), "waiting about") {
		t.Errorf("budget status not logged:\n%s", logs.String())
	}

	// Six hours in, $0.25 has accrued: enough for two $0.10 forecasts while
	// the third is still estimated at the $0.12 default.
	*h.clock = monthStart.Add(6 * time.Hour)
	h.cycle(t)
	if calls := h.fc.called(); len(calls) != 2 {
		t.Fatalf("forecast %v, want two forecasts", calls)
	}

	usage, err := h.store.UsageSince(context.Background(), monthStart)
	if err != nil {
		t.Fatal(err)
	}
	if len(usage) != 1 || usage[0].Calls != 2 || usage[0].InputTokens != 100_000 {
		t.Errorf("usage = %+v", usage)
	}
}

func TestExcludedCategoriesAreNotForecast(t *testing.T) {
	cfg := testConfig(true)
	cfg.ExcludeCategories = []string{"sports"}
	h := newHarness(t, cfg, false)
	var logs strings.Builder
	h.bot.log = slog.New(slog.NewTextHandler(&logs, nil))
	game, other := liquidMarket("GAME"), liquidMarket("RATES")
	game.volume24h = "90000.00"
	h.kalshi.markets = []fakeMarket{game, other}
	h.kalshi.sportsEvents = map[string]bool{game.event: true}
	h.fc.forecasts["GAME"] = forecast(0.46)
	h.fc.forecasts["RATES"] = forecast(0.46)

	h.cycle(t)
	if got := h.fc.called(); len(got) != 1 || got[0] != "RATES" {
		t.Errorf("forecaster calls = %v, want only RATES", got)
	}
	if !strings.Contains(logs.String(), "excluded_by_category=1") {
		t.Errorf("cycle log does not count the excluded market:\n%s", logs.String())
	}
}

func TestMarketsOnAnUnfundedShardAreSkipped(t *testing.T) {
	h := newHarness(t, testConfig(false), true)
	var logs strings.Builder
	h.bot.log = slog.New(slog.NewTextHandler(&logs, nil))
	unfunded, funded := liquidMarket("EMPTY"), liquidMarket("FUNDED")
	unfunded.volume24h = "90000.00"
	funded.shard = 2
	h.kalshi.markets = []fakeMarket{unfunded, funded}
	h.kalshi.shardCents = map[int]int64{0: 0, 2: 100000}
	h.fc.forecasts["EMPTY"] = forecast(0.30)
	h.fc.forecasts["FUNDED"] = forecast(0.30)

	h.cycle(t)
	if got := h.fc.called(); len(got) != 1 || got[0] != "FUNDED" {
		t.Errorf("forecaster calls = %v, want only FUNDED", got)
	}
	if orders := h.kalshi.orders(); len(orders) != 1 || orders[0]["ticker"] != "FUNDED" {
		t.Errorf("orders = %v, want one on FUNDED", orders)
	}
	if !strings.Contains(logs.String(), "on_unfunded_shard=1") {
		t.Errorf("cycle log does not count the unfunded market:\n%s", logs.String())
	}
}

func TestAutoTransferFundsTheOrdersShard(t *testing.T) {
	cfg := testConfig(false)
	cfg.AutoTransfer = true
	h := newHarness(t, cfg, true)
	h.bot.transferPoll = time.Millisecond
	m := liquidMarket("EDGE")
	m.shard = 2
	h.kalshi.markets = []fakeMarket{m}
	h.kalshi.shardCents = map[int]int64{0: 100000, 2: 150}
	h.fc.forecasts["EDGE"] = forecast(0.30)

	h.cycle(t)
	if len(h.kalshi.transferBodies) != 1 {
		t.Fatalf("sent %d transfers, want 1", len(h.kalshi.transferBodies))
	}
	tr := h.kalshi.transferBodies[0]
	if tr["source"] != "event_contract" || tr["destination"] != "event_contract" ||
		tr["source_exchange_shard"] != float64(0) || tr["destination_exchange_shard"] != float64(2) {
		t.Errorf("transfer body = %v", tr)
	}
	orders := h.kalshi.orders()
	if len(orders) != 1 || orders[0]["ticker"] != "EDGE" {
		t.Fatalf("orders = %v, want one on EDGE", orders)
	}
	// The transfer covers exactly what the order costs beyond the $1.50
	// already on its shard, to the cent.
	contracts, _ := strconv.ParseFloat(orders[0]["count"].(string), 64)
	moved := tr["amount"].(float64) / 10000
	if cost := contracts * 0.56; moved < cost-1.50 || moved > cost-1.50+contracts*0.02+0.01 {
		t.Errorf("moved $%.2f for an order costing $%.2f before fees", moved, cost)
	}
	if got := h.kalshi.shardCents[2]; got < 0 {
		t.Errorf("shard 2 balance = %d cents", got)
	}
}

func TestOrderIsNotSentWhenTransferIsRefused(t *testing.T) {
	cfg := testConfig(false)
	cfg.AutoTransfer = true
	h := newHarness(t, cfg, true)
	h.bot.transferPoll = time.Millisecond
	var logs strings.Builder
	h.bot.log = slog.New(slog.NewTextHandler(&logs, nil))
	m := liquidMarket("EDGE")
	m.shard = 2
	h.kalshi.markets = []fakeMarket{m}
	h.kalshi.shardCents = map[int]int64{0: 100000, 2: 0}
	h.kalshi.transferStatus = http.StatusForbidden
	h.fc.forecasts["EDGE"] = forecast(0.30)

	h.cycle(t)
	if orders := h.kalshi.orders(); len(orders) != 0 {
		t.Errorf("orders = %v, want none", orders)
	}
	if !strings.Contains(logs.String(), "Transfers scope") {
		t.Errorf("log does not explain the missing scope:\n%s", logs.String())
	}
}

// heldNo opens an 86-contract NO position on EDGE at 0.56 through the bot,
// forecast at a 70% chance of NO, and returns the harness with the position
// reported by the exchange.
func heldNo(t *testing.T, configure ...func(*config.Config)) *harness {
	t.Helper()
	cfg := testConfig(false)
	cfg.SellAboveForecast = true
	for _, f := range configure {
		f(&cfg)
	}
	h := newHarness(t, cfg, true)
	h.kalshi.markets = []fakeMarket{liquidMarket("EDGE")}
	h.fc.forecasts["EDGE"] = forecast(0.30)
	h.cycle(t)
	if n := len(h.kalshi.orders()); n != 1 {
		t.Fatalf("setup sent %d orders, want 1", n)
	}
	h.kalshi.positions = []map[string]any{{"ticker": "EDGE", "position_fp": "-86.00", "market_exposure_dollars": "48.16"}}
	return h
}

func TestPositionIsSoldWhenTheBidExceedsTheForecast(t *testing.T) {
	h := heldNo(t)
	// NO now bids 0.80, above the 70% forecast.
	h.kalshi.markets[0].yesBid, h.kalshi.markets[0].yesAsk = "0.1800", "0.2000"

	h.cycle(t)
	orders := h.kalshi.orders()
	if len(orders) != 2 {
		t.Fatalf("sent %d orders, want the buy and one sell", len(orders))
	}
	sell := orders[1]
	if sell["ticker"] != "EDGE" || sell["side"] != "bid" || sell["price"] != "0.2000" || sell["count"] != "86.00" || sell["reduce_only"] != true {
		t.Errorf("sell body = %v", sell)
	}
	fills, err := h.store.LiveFills(context.Background(), "EDGE")
	if err != nil {
		t.Fatal(err)
	}
	if len(fills) != 2 || fills[1].Action != store.ActionSell || fills[1].Filled != 86 || math.Abs(fills[1].CostUSD-68.8) > 1e-6 {
		t.Errorf("recorded fills = %+v", fills)
	}

	// Everything the bot bought is sold, so a position still reported on
	// the market is no longer its to sell.
	h.cycle(t)
	if n := len(h.kalshi.orders()); n != 2 {
		t.Errorf("sent %d orders after selling out, want 2", n)
	}
}

func TestPositionIsHeldWhenTheBidOnlyBeatsTheForecastBeforeFees(t *testing.T) {
	h := heldNo(t)
	// NO bids 0.71: above the 70% forecast, but not after the fee.
	h.kalshi.markets[0].yesBid, h.kalshi.markets[0].yesAsk = "0.2700", "0.2900"

	h.cycle(t)
	if n := len(h.kalshi.orders()); n != 1 {
		t.Errorf("sent %d orders, want only the original buy", n)
	}
}

func TestPositionsTheBotDidNotOpenAreNotSold(t *testing.T) {
	cfg := testConfig(false)
	cfg.SellAboveForecast = true
	h := newHarness(t, cfg, true)
	h.kalshi.markets = []fakeMarket{liquidMarket("MANUAL")}
	h.kalshi.positions = []map[string]any{{"ticker": "MANUAL", "position_fp": "10.00", "market_exposure_dollars": "4.80"}}
	if err := h.store.SaveForecast(context.Background(), store.ForecastRecord{
		Ticker: "MANUAL", Probability: 0.10, FeeRate: 0.07, EvaluatedAt: testNow,
	}); err != nil {
		t.Fatal(err)
	}

	h.cycle(t)
	if n := len(h.kalshi.orders()); n != 0 {
		t.Errorf("sent %d orders, want none", n)
	}
}

func withReviews(cfg *config.Config) {
	cfg.ReviewPositions = true
	cfg.ReviewIntervalShare = 0.5
	cfg.ReviewMaxInterval = 7 * 24 * time.Hour
	cfg.Pricing = budget.Pricing{InputPerMTok: 2, OutputPerMTok: 10, PerSearch: 0.01}
}

func TestReviewReason(t *testing.T) {
	cfg := testConfig(false)
	withReviews(&cfg)
	b := &Bot{cfg: cfg}
	day := 24 * time.Hour
	tests := []struct {
		name            string
		age, left       time.Duration
		failed          bool
		midThen, midNow float64
		want            string
	}{
		{name: "months out, a day old", age: day, left: 180 * day, want: ""},
		{name: "months out, at the weekly ceiling", age: 7 * day, left: 180 * day, want: reviewScheduled},
		{name: "two weeks out, six days old", age: 6 * day, left: 14 * day, want: ""},
		{name: "two days out, a day old", age: day, left: 2 * day, want: reviewScheduled},
		{name: "six hours out, two hours old", age: 2 * time.Hour, left: 6 * time.Hour, want: ""},
		{name: "six hours out, three hours old", age: 3 * time.Hour, left: 6 * time.Hour, want: reviewScheduled},
		{name: "ninety minutes out uses the one-hour floor", age: time.Hour, left: 90 * time.Minute, want: reviewScheduled},
		{name: "inside the final hour", age: 5 * time.Hour, left: 30 * time.Minute, want: ""},
		{name: "price moved on a distant market", age: 2 * time.Hour, left: 180 * day, midThen: 0.40, midNow: 0.47, want: reviewPriceMoved},
		{name: "price moved within the minimum gap", age: 20 * time.Minute, left: 180 * day, midThen: 0.40, midNow: 0.47, want: ""},
		{name: "small price move", age: 2 * time.Hour, left: 180 * day, midThen: 0.40, midNow: 0.43, want: ""},
		{name: "failed forecast is retried", age: 2 * time.Hour, left: 180 * day, failed: true, want: reviewRetry},
	}
	for _, tt := range tests {
		got := b.reviewReason(reviewInput{
			now: testNow, forecastAt: testNow.Add(-tt.age), failed: tt.failed,
			expires: testNow.Add(tt.left), midThen: tt.midThen, midNow: tt.midNow,
		})
		if got != tt.want {
			t.Errorf("%s: reason = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestScheduledReviewCanLeadToASale(t *testing.T) {
	h := heldNo(t, withReviews)
	// A day later, with a day left, the forecast is due. The new one gives
	// NO only a 40% chance while NO still bids 0.52.
	*h.clock = testNow.Add(25 * time.Hour)
	h.fc.forecasts["EDGE"] = forecast(0.60)

	h.cycle(t)
	if got := h.fc.called(); len(got) != 2 {
		t.Fatalf("forecaster calls = %v, want the buy and one review", got)
	}
	orders := h.kalshi.orders()
	if len(orders) != 2 || orders[1]["reduce_only"] != true || orders[1]["count"] != "86.00" {
		t.Errorf("orders = %v, want the buy and a sell of 86", orders)
	}
}

func TestPositionIsNotReviewedBeforeItIsDue(t *testing.T) {
	h := heldNo(t, withReviews)
	*h.clock = testNow.Add(2 * time.Hour)

	h.cycle(t)
	if got := h.fc.called(); len(got) != 1 {
		t.Errorf("forecaster calls = %v, want only the original", got)
	}
}

func TestSmallPositionIsNotReviewed(t *testing.T) {
	h := heldNo(t, withReviews, func(cfg *config.Config) { cfg.ReviewMinValueMultiple = 1000 })
	*h.clock = testNow.Add(25 * time.Hour)
	h.cycle(t)
	if got := h.fc.called(); len(got) != 1 {
		t.Fatalf("forecaster calls = %v, want no scheduled review of a small position", got)
	}

	h.kalshi.markets[0].yesBid, h.kalshi.markets[0].yesAsk = "0.3400", "0.3800"
	h.cycle(t)
	if got := h.fc.called(); len(got) != 1 {
		t.Errorf("forecaster calls = %v, want no review of a small position after a price move either", got)
	}
}

func TestPriceMoveReviewsAPositionWorthReviewing(t *testing.T) {
	h := heldNo(t, withReviews)
	*h.clock = testNow.Add(2 * time.Hour)
	h.kalshi.markets[0].yesBid, h.kalshi.markets[0].yesAsk = "0.3400", "0.3800"

	h.cycle(t)
	if got := h.fc.called(); len(got) != 2 {
		t.Errorf("forecaster calls = %v, want a review after the price move", got)
	}
}

func TestForecastWeightShrinksTheEdgeTowardThePrice(t *testing.T) {
	cfg := testConfig(false)
	cfg.ForecastWeight = 0.25
	// The 2% forecast is 42 points from the NO price.
	cfg.MaxEdge = 0.50
	h := newHarness(t, cfg, true)
	h.kalshi.markets = []fakeMarket{liquidMarket("NEAR"), liquidMarket("FAR")}
	// Against a 0.46 mid, a 30% forecast blends to 42% and a 2% one to 35%.
	// Only the second leaves NO at 0.56 worth buying after the fee.
	h.fc.forecasts["NEAR"] = forecast(0.30)
	h.fc.forecasts["FAR"] = forecast(0.02)

	h.cycle(t)
	orders := h.kalshi.orders()
	if len(orders) != 1 || orders[0]["ticker"] != "FAR" {
		t.Fatalf("orders = %v, want one on FAR", orders)
	}
	recorded, err := h.store.OrdersSince(context.Background(), testNow.Add(-time.Hour), false)
	if err != nil || len(recorded) != 1 {
		t.Fatalf("recorded orders = %v, err = %v", recorded, err)
	}
	// The order keeps the model's own probability; the edge is the blended one.
	if o := recorded[0]; o.Probability != 0.02 || o.NetEdge < 0.05 || o.NetEdge > 0.09 {
		t.Errorf("probability = %v, net edge = %v", o.Probability, o.NetEdge)
	}
}

func TestPositionIsHeldWhenThePriceIsTrustedOverTheForecast(t *testing.T) {
	h := heldNo(t)
	h.bot.cfg.ForecastWeight = 0.1
	// NO bids 0.80 against a 70% forecast, which alone would sell. Blended
	// with the 0.81 mid the position is worth 0.799, more than the bid nets.
	h.kalshi.markets[0].yesBid, h.kalshi.markets[0].yesAsk = "0.1800", "0.2000"

	h.cycle(t)
	if n := len(h.kalshi.orders()); n != 1 {
		t.Errorf("sent %d orders, want only the original buy", n)
	}
}

func TestPositionIsNotReviewedWhenNoForecastCouldSellIt(t *testing.T) {
	h := heldNo(t, withReviews)
	h.bot.cfg.ForecastWeight = 0
	*h.clock = testNow.Add(25 * time.Hour)
	h.cycle(t)
	if got := h.fc.called(); len(got) != 1 {
		t.Errorf("forecaster calls = %v, want no review while the forecast carries no weight", got)
	}
}

func TestForecastWeightIsFittedFromResolvedMarkets(t *testing.T) {
	cfg := testConfig(false)
	cfg.ForecastWeightAuto = true
	cfg.ForecastWeightPrior = 1
	cfg.ForecastWeightPriorMarkets = 2
	h := newHarness(t, cfg, true)
	h.kalshi.markets = []fakeMarket{liquidMarket("WRONG"), liquidMarket("NEXT")}
	h.fc.forecasts["WRONG"] = forecast(0.30)
	h.fc.forecasts["NEXT"] = forecast(0.30)
	h.kalshi.markets[1].expires = testNow.Add(100 * 24 * time.Hour)
	h.cycle(t)
	if n := len(h.kalshi.orders()); n != 1 {
		t.Fatalf("sent %d orders, want one while the weight is still the prior of 1", n)
	}

	// WRONG resolves YES: the 46% price was nearer than the 30% forecast,
	// so the best-fitting weight is 0.
	h.kalshi.markets[0].result = "yes"
	var out strings.Builder
	if err := h.bot.Report(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	// Overall (1*0 + 2*1)/3, and the category pulled toward that again.
	for _, want := range []string{"| Overall | 1 | 0% | 67% |", "| Test | 1 | 0% | 44% |"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report is missing %q:\n%s", want, out.String())
		}
	}

	// At 44% weight the same 30% forecast blends to 39%, too close to the
	// price to trade.
	h.kalshi.markets[1].expires = testNow.Add(48 * time.Hour)
	h.kalshi.positions = nil
	h.cycle(t)
	if n := len(h.kalshi.orders()); n != 1 {
		t.Errorf("sent %d orders, want no second order once the weight has dropped", n)
	}
}

func TestDepositsAndWithdrawalsAreNotProfitOrLoss(t *testing.T) {
	h := newHarness(t, testConfig(false), true)
	h.kalshi.markets = []fakeMarket{liquidMarket("FIRST")}
	h.fc.forecasts["FIRST"] = forecast(0.46)
	h.fc.forecasts["SECOND"] = forecast(0.46)
	h.fc.forecasts["THIRD"] = forecast(0.46)
	h.cycle(t)

	// $200 is withdrawn. Equity falls from $1000 to $800, none of it lost.
	h.kalshi.withdrawals = []map[string]any{
		{"id": "w1", "status": "pending", "amount_cents": 20000, "created_ts": testNow.Unix()},
		{"id": "w0", "status": "applied", "amount_cents": 50000, "created_ts": testNow.Add(-48 * time.Hour).Unix()},
	}
	h.kalshi.balanceCents = 80000
	h.kalshi.markets = append(h.kalshi.markets, liquidMarket("SECOND"))
	h.cycle(t)
	if n := len(h.fc.called()); n != 2 {
		t.Fatalf("forecasts = %d, want 2: a withdrawal tripped the loss limit", n)
	}

	// $500 is deposited, but $15 has been lost: $800 + $500 - $15.
	finalized := testNow.Unix()
	h.kalshi.deposits = []map[string]any{
		{"id": "d1", "status": "applied", "amount_cents": 50000, "created_ts": testNow.Add(-72 * time.Hour).Unix(), "finalized_ts": finalized},
		{"id": "d2", "status": "pending", "amount_cents": 90000, "created_ts": testNow.Unix()},
	}
	h.kalshi.balanceCents = 128500
	h.kalshi.markets = append(h.kalshi.markets, liquidMarket("THIRD"))
	h.cycle(t)
	if n := len(h.fc.called()); n != 2 {
		t.Errorf("forecasts = %d, want 2: a deposit hid a loss past the limit", n)
	}
}

func TestReportScoresForecastsOnceTheirMarketsResolve(t *testing.T) {
	h := newHarness(t, testConfig(false), true)
	h.kalshi.markets = []fakeMarket{liquidMarket("EDGE"), liquidMarket("FAIR")}
	h.fc.forecasts["EDGE"] = forecast(0.30)
	h.fc.forecasts["FAIR"] = forecast(0.46)
	h.cycle(t)

	var out strings.Builder
	if err := h.bot.Report(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "nothing to score") {
		t.Fatalf("report before any market resolved:\n%s", out.String())
	}

	// EDGE resolves NO: the 30% forecast beat the 46% mid, and the 86 NO
	// contracts bought at 0.56 pay out.
	h.kalshi.markets[0].result = "no"
	out.Reset()
	if err := h.bot.Report(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"1 of 2", "| Brier score | 0.0900 | 0.2116 |", "| Test | 1 |", "| Live | 1 | 1 | $49.65 | +$36.35 |"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report is missing %q:\n%s", want, out.String())
		}
	}

	if n, err := h.bot.UpdateOutcomes(context.Background()); err != nil || n != 0 {
		t.Errorf("second update recorded %d outcomes, err %v; want none", n, err)
	}
}

func TestMarketIsNotForecastWhenNoForecastCouldTrade(t *testing.T) {
	cfg := testConfig(true)
	cfg.ForecastWeight = 0.1
	h := newHarness(t, cfg, false)
	// At a tenth of the weight, even a 1% forecast blends to 41.5% against
	// MID's 0.46 mid, which leaves NO at 0.56 short of the minimum edge. A
	// 99% forecast of LONGSHOT blends to 12% against a 0.03 ask.
	longshot := liquidMarket("LONGSHOT")
	longshot.yesBid, longshot.yesAsk = "0.0200", "0.0300"
	h.kalshi.markets = []fakeMarket{liquidMarket("MID"), longshot}
	h.fc.forecasts["MID"] = forecast(0.01)
	h.fc.forecasts["LONGSHOT"] = forecast(0.03)

	h.cycle(t)
	if got := h.fc.called(); len(got) != 1 || got[0] != "LONGSHOT" {
		t.Errorf("forecaster calls = %v, want only LONGSHOT", got)
	}
}

func withScreener(h *harness) *stubForecaster {
	screen := &stubForecaster{forecasts: make(map[string]forecaster.Forecast)}
	h.bot.SetScreener(screen)
	return screen
}

func TestScreenDecidesWhichMarketsGetAFullForecast(t *testing.T) {
	cfg := testConfig(true)
	cfg.ScreenEdgeShare = 0.5
	h := newHarness(t, cfg, false)
	screen := withScreener(h)
	h.kalshi.markets = []fakeMarket{liquidMarket("PASS"), liquidMarket("FAIL"), liquidMarket("BROKEN")}
	screen.forecasts["PASS"] = forecast(0.20)
	screen.forecasts["FAIL"] = forecast(0.46)
	for _, ticker := range []string{"PASS", "FAIL", "BROKEN"} {
		h.fc.forecasts[ticker] = forecast(0.30)
	}

	h.cycle(t)
	if got := screen.called(); len(got) != 3 {
		t.Errorf("screening calls = %v, want one per market", got)
	}
	if got := h.fc.called(); len(got) != 1 || got[0] != "PASS" {
		t.Fatalf("full forecasts = %v, want only PASS", got)
	}
	ctx := context.Background()
	if _, found, err := h.store.LatestForecast(ctx, "FAIL"); err != nil || found {
		t.Errorf("a screen was stored as a full forecast: found=%v err=%v", found, err)
	}
	if rec, found, err := h.store.LatestScreen(ctx, "FAIL"); err != nil || !found || rec.Probability != 0.46 {
		t.Errorf("screen = %+v, found=%v err=%v", rec, found, err)
	}
	orders, err := h.store.OrdersSince(ctx, testNow.Add(-time.Hour), true)
	if err != nil || len(orders) != 1 || orders[0].Ticker != "PASS" || orders[0].Probability != 0.30 {
		t.Errorf("orders = %+v, err = %v; want one on PASS sized on the full forecast", orders, err)
	}

	h.cycle(t)
	if s, f := len(screen.called()), len(h.fc.called()); s != 3 || f != 1 {
		t.Errorf("after a second cycle: %d screens and %d full forecasts; cached screens were not reused", s, f)
	}
}

func TestScreensCountAgainstTheForecastLimits(t *testing.T) {
	cfg := testConfig(true)
	cfg.MaxForecastsPerCycle = 1
	h := newHarness(t, cfg, false)
	screen := withScreener(h)
	low, high := liquidMarket("LOWVOL"), liquidMarket("HIGHVOL")
	low.volume24h, high.volume24h = "200.00", "90000.00"
	h.kalshi.markets = []fakeMarket{low, high}
	for _, ticker := range []string{"LOWVOL", "HIGHVOL"} {
		screen.forecasts[ticker] = forecast(0.20)
		h.fc.forecasts[ticker] = forecast(0.46)
	}

	for cycle, want := range []struct{ screens, full []string }{
		{[]string{"HIGHVOL"}, nil},
		// The cached screen passes, so the cycle's one call is the full forecast.
		{[]string{"HIGHVOL"}, []string{"HIGHVOL"}},
		{[]string{"HIGHVOL", "LOWVOL"}, []string{"HIGHVOL"}},
	} {
		h.cycle(t)
		if s, f := screen.called(), h.fc.called(); !slices.Equal(s, want.screens) || !slices.Equal(f, want.full) {
			t.Fatalf("cycle %d: screens = %v, full forecasts = %v; want %v and %v", cycle+1, s, f, want.screens, want.full)
		}
	}
}

func farOffMarket(t *testing.T) *harness {
	t.Helper()
	cfg := testConfig(true)
	cfg.ReevalShare = 0.25
	cfg.ReviewMaxInterval = 7 * 24 * time.Hour
	h := newHarness(t, cfg, false)
	m := liquidMarket("M")
	m.expires = testNow.Add(20 * 24 * time.Hour)
	h.kalshi.markets = []fakeMarket{m}
	return h
}

func TestForecastOfAFarOffMarketStandsLonger(t *testing.T) {
	h := farOffMarket(t)
	h.fc.forecasts["M"] = forecast(0.46)

	h.cycle(t)
	*h.clock = testNow.Add(4 * 24 * time.Hour)
	h.cycle(t)
	if n := len(h.fc.called()); n != 1 {
		t.Fatalf("forecast of a market 20 days out was refreshed after 4 days (%d calls)", n)
	}
	// A quarter of the 20 days left when the forecast was made is 5 days.
	*h.clock = testNow.Add(5*24*time.Hour + time.Hour)
	h.cycle(t)
	if n := len(h.fc.called()); n != 2 {
		t.Errorf("forecast was not refreshed after a quarter of the time to expiry (%d calls)", n)
	}
}

func TestOldForecastIsRefreshedBeforeItIsTradedOn(t *testing.T) {
	h := farOffMarket(t)
	// 60% for NO against a 0.56 ask is under the minimum edge after the fee.
	h.fc.forecasts["M"] = forecast(0.40)
	h.cycle(t)

	// Seven hours on NO is offered at 0.53, which the old forecast would buy.
	*h.clock = testNow.Add(7 * time.Hour)
	h.kalshi.markets[0].yesBid, h.kalshi.markets[0].yesAsk = "0.4700", "0.5100"
	h.fc.forecasts["M"] = forecast(0.48)
	h.cycle(t)

	if n := len(h.fc.called()); n != 2 {
		t.Fatalf("forecaster calls = %d, want a fresh forecast before trading", n)
	}
	orders, err := h.store.OrdersSince(context.Background(), testNow.Add(-time.Hour), true)
	if err != nil || len(orders) != 0 {
		t.Errorf("orders = %+v, err = %v; the fresh forecast shows no edge", orders, err)
	}
}

func TestForecastFarFromThePriceIsNotTradedHoweverItBlends(t *testing.T) {
	cfg := testConfig(false)
	cfg.ForecastWeight = 0.25
	h := newHarness(t, cfg, true)
	h.kalshi.markets = []fakeMarket{liquidMarket("FAR")}
	// Blended with a 0.46 mid this leaves 7c on NO, but the forecast itself
	// is 42 points from the price, over the 30-point cap.
	h.fc.forecasts["FAR"] = forecast(0.02)

	h.cycle(t)
	if orders := h.kalshi.orders(); len(orders) != 0 {
		t.Errorf("orders = %v, want none", orders)
	}
}

func TestCategoryIsClosedOnceTheMarketHasClearlyBeatenIt(t *testing.T) {
	cfg := testConfig(true)
	cfg.ForecastWeightAuto = true
	cfg.ForecastWeightPrior = 1
	cfg.ForecastWeightPriorMarkets = 20
	cfg.CloseCategoryMinMarkets = 2
	h := newHarness(t, cfg, false)
	h.kalshi.markets = []fakeMarket{liquidMarket("WRONG1"), liquidMarket("WRONG2")}
	h.fc.forecasts["WRONG1"] = forecast(0.30)
	h.fc.forecasts["WRONG2"] = forecast(0.30)
	h.cycle(t)

	// Both resolve YES, so the 46% price was nearer than the 30% forecast
	// each time and by the same margin.
	h.kalshi.markets[0].result, h.kalshi.markets[1].result = "yes", "yes"
	var out strings.Builder
	if err := h.bot.Report(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if want := "| Test | 2 | 0% | closed |"; !strings.Contains(out.String(), want) {
		t.Errorf("report is missing %q:\n%s", want, out.String())
	}

	h.kalshi.markets = append(h.kalshi.markets, liquidMarket("NEXT"))
	h.fc.forecasts["NEXT"] = forecast(0.30)
	h.cycle(t)
	if got := h.fc.called(); slices.Contains(got, "NEXT") {
		t.Errorf("forecaster calls = %v; a market in a closed category was forecast", got)
	}

	// Named as never to close, the category is only weighted down, and is
	// forecast.
	h.bot.cfg.NeverCloseCategories = []string{"test"}
	h.cycle(t)
	if got := h.fc.called(); !slices.Contains(got, "NEXT") {
		t.Errorf("forecaster calls = %v; NEXT was not forecast in a category kept open", got)
	}
	out.Reset()
	if err := h.bot.Report(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if want := "(kept open) |"; !strings.Contains(out.String(), want) {
		t.Errorf("report is missing %q:\n%s", want, out.String())
	}
}
