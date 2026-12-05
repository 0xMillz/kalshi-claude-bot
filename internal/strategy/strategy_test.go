package strategy

import (
	"math"
	"strings"
	"testing"
	"time"
)

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestFeePerContract(t *testing.T) {
	cases := []struct{ rate, price, want float64 }{
		{0.07, 0.50, 0.0175},
		{0.07, 0.10, 0.0063},
		{0.07, 0.90, 0.0063},
		{0.035, 0.50, 0.00875},
		{0.07, 0, 0},
		{0.07, 1, 0},
	}
	for _, c := range cases {
		if got := FeePerContract(c.rate, c.price); !approx(got, c.want) {
			t.Errorf("FeePerContract(%v, %v) = %v, want %v", c.rate, c.price, got, c.want)
		}
	}
}

func TestOrderFeeRoundsUpToTheCent(t *testing.T) {
	cases := []struct {
		rate, price float64
		contracts   int64
		want        float64
	}{
		{0.07, 0.50, 1, 0.02},   // 1.75c rounds up
		{0.07, 0.50, 100, 1.75}, // exact
		{0.07, 0.50, 4, 0.07},   // exactly 7c must not become 8c
		{0.07, 0.10, 10, 0.07},  // 6.3c rounds up
		{0.07, 0.99, 1, 0.01},   // 0.07c still costs a cent
		{0.07, 0.50, 0, 0},
		{0.07, 1.00, 10, 0},
	}
	for _, c := range cases {
		if got := OrderFee(c.rate, c.price, c.contracts); !approx(got, c.want) {
			t.Errorf("OrderFee(%v, %v, %d) = %v, want %v", c.rate, c.price, c.contracts, got, c.want)
		}
	}
}

func TestNetEdge(t *testing.T) {
	// 60% to win at a 50c ask: 10c gross, minus the 1.75c fee.
	if got := NetEdge(0.60, 0.50, 0.07); !approx(got, 0.0825) {
		t.Errorf("NetEdge = %v, want 0.0825", got)
	}
	// With no fee, net edge is just probability minus price.
	if got := NetEdge(0.60, 0.50, 0); !approx(got, 0.10) {
		t.Errorf("NetEdge without fee = %v, want 0.10", got)
	}
}

func TestKellyFraction(t *testing.T) {
	cases := []struct{ p, cost, want float64 }{
		{0.60, 0.50, 0.20},
		{0.70, 0.60, 0.25},
		{0.50, 0.50, 0},
		{0.40, 0.50, 0},
		{0.99, 1.00, 0},
		{0.50, 0, 0},
	}
	for _, c := range cases {
		if got := KellyFraction(c.p, c.cost); !approx(got, c.want) {
			t.Errorf("KellyFraction(%v, %v) = %v, want %v", c.p, c.cost, got, c.want)
		}
	}
}

func testParams() Params {
	return Params{
		MinEdge:         0.05,
		MaxEdge:         0.30,
		KellyFraction:   0.25,
		MaxBetPct:       0.05,
		MaxSpread:       0.10,
		MinTimeToExpiry: time.Hour,
		MaxTimeToExpiry: 30 * 24 * time.Hour,
		MinVolume24h:    100,
		MediumRiskScale: 0.5,
	}
}

func testInput(prob float64) Input {
	return Input{
		Probability:    prob,
		Quote:          Quote{YesAsk: 0.50, YesAskSize: 1000, NoAsk: 0.52, NoAskSize: 1000},
		FeeRate:        0.07,
		Bankroll:       1000,
		AvailableCash:  1000,
		ExposureBudget: 1000,
	}
}

func TestDecideBuysYesWithMaxBetCap(t *testing.T) {
	d := testParams().Decide(testInput(0.65))
	if !d.Trade {
		t.Fatalf("expected a trade, got skip: %s", d.Reason)
	}
	// Full Kelly at an all-in cost of 0.5175 is 0.1325/0.4825; a quarter of
	// that (6.9%) exceeds the 5% cap, so the stake is $50, which buys 96.
	if d.Side != Yes || d.Contracts != 96 || !approx(d.Price, 0.50) {
		t.Errorf("decision = %+v", d)
	}
	if !approx(d.KellyFull, 0.1325/0.4825) || !approx(d.StakeFraction, 0.05) {
		t.Errorf("kelly = %v, stake fraction = %v", d.KellyFull, d.StakeFraction)
	}
	if !approx(d.Fee, 1.68) || !approx(d.Cost(), 49.68) {
		t.Errorf("fee = %v, cost = %v", d.Fee, d.Cost())
	}
	if !approx(d.GrossEdge, 0.15) || !approx(d.NetEdge, 0.1325) || !approx(d.WinProb, 0.65) {
		t.Errorf("gross = %v, net = %v, winProb = %v", d.GrossEdge, d.NetEdge, d.WinProb)
	}
}

func TestDecideSizesByFractionalKellyWhenUncapped(t *testing.T) {
	p := testParams()
	p.MaxBetPct = 0.5
	d := p.Decide(testInput(0.65))
	// 0.25 * 0.27461 = 6.865% of $1000 = $68.65, which buys 132 at 0.5175 all-in.
	if !d.Trade || d.Contracts != 132 || !approx(d.StakeFraction, 0.25*0.1325/0.4825) {
		t.Errorf("decision = %+v", d)
	}
	if d.Cost() > 1000*d.StakeFraction+1e-9 {
		t.Errorf("cost %v exceeds the Kelly stake %v", d.Cost(), 1000*d.StakeFraction)
	}
}

func TestDecideBuysNoWhenForecastIsBelowMarket(t *testing.T) {
	in := testInput(0.30)
	in.Quote = Quote{YesAsk: 0.48, YesAskSize: 1000, NoAsk: 0.55, NoAskSize: 1000}
	d := testParams().Decide(in)
	if !d.Trade || d.Side != No || !approx(d.Price, 0.55) || !approx(d.WinProb, 0.70) {
		t.Fatalf("decision = %+v", d)
	}
	// (1 - 0.30) - 0.55 - 0.07*0.55*0.45
	if !approx(d.GrossEdge, 0.15) || math.Abs(d.NetEdge-0.132675) > 1e-3 {
		t.Errorf("gross = %v, net = %v", d.GrossEdge, d.NetEdge)
	}
}

func TestDecideSkips(t *testing.T) {
	p := testParams()
	cases := []struct {
		name       string
		mutate     func(*Input)
		wantReason string
	}{
		{"fee pushes a 5c gross edge under the minimum", func(in *Input) { in.Probability = 0.55 }, "under the 0.0500 minimum"},
		{"no edge on either side", func(in *Input) { in.Probability = 0.49 }, "under the 0.0500 minimum"},
		{"high settlement risk", func(in *Input) { in.HighRisk = true }, "settlement risk is high"},
		{"low confidence", func(in *Input) { in.LowConfidence = true }, "confidence is low"},
		{"spread too wide", func(in *Input) { in.Quote.YesAsk, in.Quote.NoAsk = 0.60, 0.55 }, "spread"},
		{"implausibly large edge", func(in *Input) { in.Probability = 0.90 }, "plausibility cap"},
		{"one-sided book", func(in *Input) { in.Quote.NoAsk = 0 }, "two-sided"},
		{"no size at the ask", func(in *Input) { in.Quote.YesAskSize = 0 }, "no liquidity"},
		{"exposure limit reached", func(in *Input) { in.ExposureBudget = 0 }, "no budget"},
		{"no cash", func(in *Input) { in.AvailableCash = 0 }, "no budget"},
		{"stake under one contract", func(in *Input) { in.Bankroll = 10 }, "less than one contract"},
		{"fee rounding pushes one contract over the cash limit", func(in *Input) { in.AvailableCash = 0.518 }, "less than one contract"},
		{"probability out of range", func(in *Input) { in.Probability = 1 }, "not in (0, 1)"},
		{"no bankroll", func(in *Input) { in.Bankroll = 0 }, "no bankroll"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := testInput(0.65)
			tc.mutate(&in)
			d := p.Decide(in)
			if d.Trade {
				t.Fatalf("expected a skip, got %+v", d)
			}
			if !strings.Contains(d.Reason, tc.wantReason) {
				t.Errorf("reason = %q, want it to mention %q", d.Reason, tc.wantReason)
			}
		})
	}
}

func TestDecideRejectsEdgeErasedByFeeRounding(t *testing.T) {
	// 6.8c gross clears the 5c minimum against the 1.75c nominal fee, but a
	// one-contract order pays a full 2c, leaving 4.8c.
	in := testInput(0.568)
	in.Bankroll = 21
	d := testParams().Decide(in)
	if d.Trade || !strings.Contains(d.Reason, "after fee rounding") {
		t.Errorf("decision = %+v", d)
	}
}

func TestDecideAllowsSpreadExactlyAtLimit(t *testing.T) {
	in := testInput(0.70)
	in.Quote = Quote{YesAsk: 0.55, YesAskSize: 1000, NoAsk: 0.55, NoAskSize: 1000}
	if d := testParams().Decide(in); !d.Trade {
		t.Errorf("a spread equal to the limit was rejected: %s", d.Reason)
	}
}

func TestDecideCapsByLiquidityCashAndRisk(t *testing.T) {
	p := testParams()

	in := testInput(0.65)
	in.Quote.YesAskSize = 10
	if d := p.Decide(in); !d.Trade || d.Contracts != 10 {
		t.Errorf("liquidity cap: %+v", d)
	}

	in = testInput(0.65)
	in.AvailableCash = 5
	if d := p.Decide(in); !d.Trade || d.Contracts != 9 || d.Cost() > 5 {
		t.Errorf("cash cap: %+v (cost %v)", d, d.Cost())
	}

	in = testInput(0.65)
	in.ExposureBudget = 5
	if d := p.Decide(in); !d.Trade || d.Contracts != 9 {
		t.Errorf("exposure cap: %+v", d)
	}

	p.MaxBetPct = 0.5
	in = testInput(0.65)
	in.MediumRisk = true
	if d := p.Decide(in); !d.Trade || d.Contracts != 66 {
		t.Errorf("medium risk should halve the 132-contract position: %+v", d)
	}
}

func TestDecideNeverExceedsBudget(t *testing.T) {
	p := testParams()
	for _, bankroll := range []float64{11, 25, 73, 250, 999, 12345} {
		for _, prob := range []float64{0.58, 0.61, 0.66, 0.72, 0.79} {
			for _, ask := range []float64{0.07, 0.33, 0.50, 0.71} {
				in := testInput(prob)
				in.Bankroll, in.AvailableCash, in.ExposureBudget = bankroll, bankroll, bankroll
				in.Quote = Quote{YesAsk: ask, YesAskSize: 1e6, NoAsk: 1.02 - ask, NoAskSize: 1e6}
				d := p.Decide(in)
				if !d.Trade {
					continue
				}
				if limit := bankroll * p.MaxBetPct; d.Cost() > limit+1e-9 {
					t.Errorf("bankroll %v prob %v ask %v: cost %v exceeds %v", bankroll, prob, ask, d.Cost(), limit)
				}
				if d.NetEdge < p.MinEdge {
					t.Errorf("bankroll %v prob %v ask %v: traded at net edge %v", bankroll, prob, ask, d.NetEdge)
				}
			}
		}
	}
}

func TestPrefilter(t *testing.T) {
	p := testParams()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	good := MarketSnapshot{
		Binary: true, Active: true, ExpiresAt: now.Add(48 * time.Hour),
		YesBid: 0.45, YesAsk: 0.50, Volume24h: 5000,
	}
	if reason := p.Prefilter(good, now); reason != "" {
		t.Fatalf("good market was filtered: %s", reason)
	}

	cases := []struct {
		name   string
		mutate func(*MarketSnapshot)
		want   string
	}{
		{"scalar market", func(m *MarketSnapshot) { m.Binary = false }, SkipNotBinary},
		{"closed market", func(m *MarketSnapshot) { m.Active = false }, SkipInactive},
		{"missing expiry", func(m *MarketSnapshot) { m.ExpiresAt = time.Time{} }, SkipNoExpiry},
		{"expires in 59 minutes", func(m *MarketSnapshot) { m.ExpiresAt = now.Add(59 * time.Minute) }, SkipExpiresTooSoon},
		{"already expired", func(m *MarketSnapshot) { m.ExpiresAt = now.Add(-time.Minute) }, SkipExpiresTooSoon},
		{"expires in 31 days", func(m *MarketSnapshot) { m.ExpiresAt = now.Add(31 * 24 * time.Hour) }, SkipExpiresTooLate},
		{"no bid", func(m *MarketSnapshot) { m.YesBid = 0 }, SkipOneSidedQuote},
		{"no ask", func(m *MarketSnapshot) { m.YesAsk = 1 }, SkipOneSidedQuote},
		{"11 cent spread", func(m *MarketSnapshot) { m.YesBid, m.YesAsk = 0.40, 0.51 }, SkipWideSpread},
		{"thin volume", func(m *MarketSnapshot) { m.Volume24h = 99 }, SkipLowVolume},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := good
			tc.mutate(&m)
			if got := p.Prefilter(m, now); got != tc.want {
				t.Errorf("reason = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("boundaries pass", func(t *testing.T) {
		m := good
		m.ExpiresAt = now.Add(time.Hour)
		m.YesBid, m.YesAsk = 0.40, 0.50
		m.Volume24h = 100
		if reason := p.Prefilter(m, now); reason != "" {
			t.Errorf("market exactly at the limits was filtered: %s", reason)
		}
	})

	t.Run("max expiry disabled", func(t *testing.T) {
		q := p
		q.MaxTimeToExpiry = 0
		m := good
		m.ExpiresAt = now.Add(400 * 24 * time.Hour)
		if reason := q.Prefilter(m, now); reason != "" {
			t.Errorf("filtered with no maximum: %s", reason)
		}
	})
}

func TestBestEdge(t *testing.T) {
	q := Quote{YesAsk: 0.48, NoAsk: 0.56}
	// NO at 0.56 with an 80% chance, less the 0.07 × 0.56 × 0.44 fee.
	if got, want := BestEdge(0.20, q, 0.07), 0.80-0.56-0.07*0.56*0.44; math.Abs(got-want) > 1e-9 {
		t.Errorf("edge on NO = %v, want %v", got, want)
	}
	if got, want := BestEdge(0.70, q, 0.07), 0.70-0.48-0.07*0.48*0.52; math.Abs(got-want) > 1e-9 {
		t.Errorf("edge on YES = %v, want %v", got, want)
	}
	if got := BestEdge(0.46, q, 0.07); got >= 0 {
		t.Errorf("edge inside the spread = %v, want negative", got)
	}
	if got := BestEdge(0.99, Quote{YesAsk: 0.48}, 0.07); !math.IsInf(got, -1) {
		t.Errorf("edge on a one-sided quote = %v, want -Inf", got)
	}
}

func TestMaxEdgeIsMeasuredOnTheForecastNotTheBlend(t *testing.T) {
	p := testParams()
	// A 95% forecast blended down to 60% leaves a 10c edge at a 0.50 ask,
	// but the forecast itself is 45 points from the price.
	in := testInput(0.60)
	in.Forecast = 0.95
	if d := p.Decide(in); d.Trade || !strings.Contains(d.Reason, "plausibility cap") {
		t.Errorf("decision = %+v, want a skip at the plausibility cap", d)
	}
	in.Forecast = 0.75
	if d := p.Decide(in); !d.Trade || d.Side != Yes || !approx(d.WinProb, 0.60) {
		t.Errorf("decision = %+v, want YES sized on the 60%% blend", d)
	}
	// On NO the gap is taken from the other side of the forecast.
	in = testInput(0.38)
	in.Forecast = 0.05
	if d := p.Decide(in); d.Trade || !strings.Contains(d.Reason, "plausibility cap") {
		t.Errorf("decision = %+v, want a skip at the plausibility cap", d)
	}
}
