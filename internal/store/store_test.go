package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestForecastCache(t *testing.T) {
	s, ctx := open(t), context.Background()

	if _, found, err := s.LatestForecast(ctx, "T"); err != nil || found {
		t.Fatalf("empty store: found=%v err=%v", found, err)
	}
	older := ForecastRecord{Ticker: "T", EventTicker: "E", Model: "m", Probability: 0.4, SettlementRisk: "low",
		Confidence: "high", Reasoning: "old", FeeRate: 0.07, YesMid: 0.45, InputTokens: 10, OutputTokens: 5, WebSearches: 1, EvaluatedAt: t0}
	newer := older
	newer.Probability, newer.Reasoning, newer.EvaluatedAt = 0.6, "new", t0.Add(time.Hour)
	for _, r := range []ForecastRecord{newer, older, {Ticker: "OTHER", Model: "m", EvaluatedAt: t0.Add(2 * time.Hour)}} {
		if err := s.SaveForecast(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	got, found, err := s.LatestForecast(ctx, "T")
	if err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	if got != newer {
		t.Errorf("latest = %+v\nwant     %+v", got, newer)
	}
}

func TestCountModelCallsSince(t *testing.T) {
	s, ctx := open(t), context.Background()
	records := []ForecastRecord{
		{Ticker: "A", Model: "m", EvaluatedAt: t0.Add(-25 * time.Hour)},
		{Ticker: "B", Model: "m", EvaluatedAt: t0},
		{Ticker: "C", Model: "m", Error: "refused", EvaluatedAt: t0.Add(time.Minute)},
		// Skipped before reaching the model, so it costs nothing.
		{Ticker: "D", Error: "unsupported fee type", EvaluatedAt: t0.Add(time.Minute)},
	}
	for _, r := range records {
		if err := s.SaveForecast(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.CountModelCallsSince(ctx, t0.Add(-time.Hour))
	if err != nil || n != 2 {
		t.Errorf("count = %d, err = %v; want 2", n, err)
	}
}

func TestOrderLifecycle(t *testing.T) {
	s, ctx := open(t), context.Background()
	rec := OrderRecord{ClientOrderID: "cid-1", Ticker: "T", EventTicker: "E", Side: "no", Price: 0.56, Contracts: 86,
		Status: OrderPending, Probability: 0.3, NetEdge: 0.12, ClosesAt: t0.Add(48 * time.Hour), CreatedAt: t0}
	if err := s.InsertOrder(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertOrder(ctx, rec); !errors.Is(err, ErrDuplicateOrder) {
		t.Fatalf("duplicate insert err = %v, want ErrDuplicateOrder", err)
	}

	unresolved, err := s.UnresolvedOrders(ctx)
	if err != nil || len(unresolved) != 1 || unresolved[0].ClientOrderID != "cid-1" {
		t.Fatalf("unresolved = %+v, err = %v", unresolved, err)
	}

	err = s.UpdateOrder(ctx, OrderUpdate{ClientOrderID: "cid-1", OrderID: "o-1", Status: OrderFilled,
		Filled: 86, CostUSD: 48.16, FeeUSD: 1.49, At: t0.Add(time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if unresolved, _ := s.UnresolvedOrders(ctx); len(unresolved) != 0 {
		t.Errorf("filled order is still unresolved: %+v", unresolved)
	}

	orders, err := s.OrdersSince(ctx, t0.Add(-time.Minute), false)
	if err != nil || len(orders) != 1 {
		t.Fatalf("orders = %+v, err = %v", orders, err)
	}
	got := orders[0]
	if got.OrderID != "o-1" || got.Status != OrderFilled || got.Filled != 86 || got.CostUSD != 48.16 || got.FeeUSD != 1.49 ||
		!got.CreatedAt.Equal(t0) || !got.UpdatedAt.Equal(t0.Add(time.Second)) || !got.ClosesAt.Equal(rec.ClosesAt) {
		t.Errorf("order = %+v", got)
	}

	// An update that carries no order ID keeps the one already stored.
	if err := s.UpdateOrder(ctx, OrderUpdate{ClientOrderID: "cid-1", Status: OrderFilled, Filled: 86, At: t0}); err != nil {
		t.Fatal(err)
	}
	if orders, _ := s.OrdersSince(ctx, t0.Add(-time.Minute), false); orders[0].OrderID != "o-1" {
		t.Errorf("order ID was cleared: %+v", orders[0])
	}

	if err := s.UpdateOrder(ctx, OrderUpdate{ClientOrderID: "missing", Status: OrderFilled, At: t0}); err == nil {
		t.Error("updating a missing order succeeded")
	}
}

func TestOrdersAreSeparatedByMode(t *testing.T) {
	s, ctx := open(t), context.Background()
	live := OrderRecord{ClientOrderID: "live", Ticker: "L", Side: "yes", Status: OrderFilled, ClosesAt: t0.Add(time.Hour), CreatedAt: t0}
	paper := OrderRecord{ClientOrderID: "paper", Ticker: "P", Side: "yes", Status: OrderDryRun, DryRun: true, ClosesAt: t0.Add(time.Hour), CreatedAt: t0}
	closed := OrderRecord{ClientOrderID: "closed", Ticker: "C", Side: "yes", Status: OrderDryRun, DryRun: true, ClosesAt: t0.Add(-time.Hour), CreatedAt: t0.Add(-48 * time.Hour)}
	for _, r := range []OrderRecord{live, paper, closed} {
		if err := s.InsertOrder(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	if got, _ := s.OrdersSince(ctx, t0.Add(-time.Hour), true); len(got) != 1 || got[0].Ticker != "P" {
		t.Errorf("dry-run cooldown set = %+v", got)
	}
	if got, _ := s.OrdersSince(ctx, t0.Add(-time.Hour), false); len(got) != 1 || got[0].Ticker != "L" {
		t.Errorf("live cooldown set = %+v", got)
	}
	if got, _ := s.OpenPaperOrders(ctx, t0); len(got) != 1 || got[0].Ticker != "P" {
		t.Errorf("open paper orders = %+v", got)
	}
	// Paper orders never need reconciling against the exchange.
	if got, _ := s.UnresolvedOrders(ctx); len(got) != 0 {
		t.Errorf("unresolved = %+v", got)
	}
}

func TestDailyEquityAndHalt(t *testing.T) {
	s, ctx := open(t), context.Background()

	d, err := s.ObserveEquity(ctx, "2026-11-29", 100000)
	if err != nil || d.StartCents != 100000 || d.LossCents() != 0 || d.Halted() {
		t.Fatalf("first observation = %+v, err = %v", d, err)
	}
	d, _ = s.ObserveEquity(ctx, "2026-11-29", 98500)
	if d.StartCents != 100000 || d.LastCents != 98500 || d.LossCents() != 1500 {
		t.Errorf("after loss = %+v", d)
	}
	d, _ = s.ObserveEquity(ctx, "2026-11-29", 101000)
	if d.LossCents() != -1000 {
		t.Errorf("after gain, loss = %d", d.LossCents())
	}

	if err := s.HaltDay(ctx, "2026-11-29", t0); err != nil {
		t.Fatal(err)
	}
	// A second halt must not move the original timestamp.
	if err := s.HaltDay(ctx, "2026-11-29", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	d, _ = s.ObserveEquity(ctx, "2026-11-29", 101000)
	if !d.Halted() || !d.HaltedAt.Equal(t0) {
		t.Errorf("halt not latched: %+v", d)
	}

	next, _ := s.ObserveEquity(ctx, "2026-11-30", 101000)
	if next.Halted() || next.StartCents != 101000 {
		t.Errorf("new day inherited state: %+v", next)
	}
}

func TestStatePersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bot.db")

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveForecast(ctx, ForecastRecord{Ticker: "T", Model: "m", Probability: 0.7, EvaluatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ObserveEquity(ctx, "2026-11-29", 5000); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got, found, _ := s.LatestForecast(ctx, "T"); !found || got.Probability != 0.7 {
		t.Errorf("forecast lost on reopen: %+v found=%v", got, found)
	}
	if d, _ := s.ObserveEquity(ctx, "2026-11-29", 4000); d.StartCents != 5000 {
		t.Errorf("day baseline lost on reopen: %+v", d)
	}
}

func TestOpenAddsActionColumnToAnOlderDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bot.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE orders DROP COLUMN action`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO orders (client_order_id, ticker, side, price, contracts, filled, status, dry_run, created_at, updated_at)
		VALUES ('old', 'T', 'no', 0.56, 3, 3, 'filled', 0, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.InsertOrder(ctx, OrderRecord{ClientOrderID: "new", Ticker: "T", Action: ActionSell, Side: "no",
		Price: 0.8, Contracts: 2, Filled: 2, Status: OrderFilled, CreatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	fills, err := s.LiveFills(ctx, "T")
	if err != nil {
		t.Fatal(err)
	}
	if len(fills) != 2 || fills[0].Action != ActionBuy || fills[1].Action != ActionSell {
		t.Errorf("fills = %+v", fills)
	}
}

func TestScreensAreKeptApartFromForecasts(t *testing.T) {
	s, ctx := open(t), context.Background()
	screen := ForecastRecord{Stage: StageScreen, Ticker: "T", Model: "small", Probability: 0.3, SettlementRisk: "low",
		Confidence: "high", InputTokens: 100, OutputTokens: 10, EvaluatedAt: t0.Add(time.Hour)}
	full := ForecastRecord{Ticker: "T", Model: "large", Probability: 0.4, SettlementRisk: "low",
		Confidence: "high", InputTokens: 1000, OutputTokens: 100, EvaluatedAt: t0}
	for _, r := range []ForecastRecord{screen, full, {Stage: StageScreen, Ticker: "SCREENED-OUT", Model: "small", EvaluatedAt: t0}} {
		if err := s.SaveForecast(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	if got, found, err := s.LatestForecast(ctx, "T"); err != nil || !found || got != full {
		t.Errorf("latest forecast = %+v, found=%v err=%v; want the full forecast despite the newer screen", got, found, err)
	}
	if got, found, err := s.LatestScreen(ctx, "T"); err != nil || !found || got != screen {
		t.Errorf("latest screen = %+v, found=%v err=%v", got, found, err)
	}
	if _, found, err := s.LatestForecast(ctx, "SCREENED-OUT"); err != nil || found {
		t.Errorf("a screened-out market has a forecast: found=%v err=%v", found, err)
	}

	totals, err := s.Totals(ctx)
	if err != nil || totals.Forecasts != 1 || totals.ForecastMarkets != 1 {
		t.Errorf("totals = %+v, err = %v; screens are not forecasts", totals, err)
	}
	pending, err := s.UnresolvedMarkets(ctx)
	if err != nil || len(pending) != 1 || pending[0].Ticker != "T" {
		t.Errorf("unresolved = %+v, err = %v; a screened-out market has nothing to score", pending, err)
	}
	// Screens are still model calls, for the daily limit and for cost.
	if n, err := s.CountModelCallsSince(ctx, t0.Add(-time.Hour)); err != nil || n != 3 {
		t.Errorf("model calls = %d, err = %v; want 3", n, err)
	}
	usage, err := s.UsageSince(ctx, t0.Add(-time.Hour))
	want := []Usage{
		{Model: "large", Calls: 1, InputTokens: 1000, OutputTokens: 100},
		{Model: "small", Stage: StageScreen, Calls: 2, InputTokens: 100, OutputTokens: 10},
	}
	if err != nil || !slices.Equal(usage, want) {
		t.Errorf("usage = %+v, err = %v\nwant    %+v", usage, err, want)
	}
}
