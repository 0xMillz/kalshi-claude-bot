package report

import (
	"math"
	"strings"
	"testing"
	"time"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestBuildScoresEachMarketOnItsFirstForecast(t *testing.T) {
	r := Build(Input{Forecasts: []Forecast{
		{Ticker: "A", Category: "Economics", Probability: 0.9, MarketMid: 0.6, Yes: true},
		{Ticker: "B", Category: "Economics", Probability: 0.2, MarketMid: 0.5, Yes: false},
		{Ticker: "C", Category: "Politics", Probability: 0.7, MarketMid: 0.3, Yes: false},
		// A later forecast of A, which must not change the headline.
		{Ticker: "A", Category: "Economics", Probability: 0.1, MarketMid: 0.6, Yes: true},
	}})

	if r.Markets.N != 3 || r.All.N != 4 {
		t.Fatalf("N = %d markets, %d forecasts", r.Markets.N, r.All.N)
	}
	// (0.01 + 0.04 + 0.49) / 3 and (0.16 + 0.25 + 0.09) / 3.
	if !near(r.Markets.Brier, 0.18) || !near(r.Markets.MarketBrier, 0.5/3) {
		t.Errorf("Brier = %v model, %v market", r.Markets.Brier, r.Markets.MarketBrier)
	}
	if r.Markets.Closer != 2 || r.Markets.Ties != 0 {
		t.Errorf("closer = %d, ties = %d", r.Markets.Closer, r.Markets.Ties)
	}
	if !near(r.Markets.Edge, 0.5/3-0.18) || r.Markets.EdgeCI <= 0 {
		t.Errorf("edge = %v ± %v", r.Markets.Edge, r.Markets.EdgeCI)
	}
	if len(r.Categories) != 2 || r.Categories[0].Category != "Economics" || r.Categories[0].N != 2 {
		t.Errorf("categories = %+v", r.Categories)
	}

	low, high := r.Calibration[1], r.Calibration[4]
	if low.N != 1 || !near(low.MeanForecast, 0.2) || low.YesRate != 0 {
		t.Errorf("20-40%% bucket = %+v", low)
	}
	if high.N != 1 || !near(high.MeanForecast, 0.9) || high.YesRate != 1 {
		t.Errorf("80-100%% bucket = %+v", high)
	}
}

func TestLogLossStaysFiniteAtTheEdges(t *testing.T) {
	s := score([]Forecast{{Ticker: "A", Probability: 0, MarketMid: 1, Yes: true}})
	if math.IsInf(s.LogLoss, 0) || math.IsInf(s.MarketLog, 0) || s.LogLoss <= s.MarketLog {
		t.Errorf("log loss = %v model, %v market", s.LogLoss, s.MarketLog)
	}
}

func TestTradingNetsBuysSalesAndSettlement(t *testing.T) {
	r := Build(Input{Trades: []Trade{
		// Held to a win: 10 contracts for $4.10 pay $10.
		{Ticker: "A", Side: "yes", Contracts: 10, USD: 4, FeeUSD: 0.10, Won: true},
		// Held to a loss.
		{Ticker: "B", Side: "no", Contracts: 5, USD: 3, FeeUSD: 0.05, Won: false},
		// Half sold early, the rest lost: $2.05 in, $1.45 back.
		{Ticker: "C", Side: "yes", Contracts: 10, USD: 2, FeeUSD: 0.05, Won: false},
		{Ticker: "C", Side: "yes", Sell: true, Contracts: 5, USD: 1.50, FeeUSD: 0.05, Won: false},
		{Ticker: "D", Paper: true, Side: "no", Contracts: 4, USD: 2, FeeUSD: 0, Won: true},
	}})

	if r.Live.Positions != 3 || r.Live.Wins != 1 {
		t.Errorf("live = %+v", r.Live)
	}
	if !near(r.Live.StakedUSD, 9.20) || !near(r.Live.PnLUSD, 5.90-3.05-0.60) {
		t.Errorf("live staked %v, profit %v", r.Live.StakedUSD, r.Live.PnLUSD)
	}
	if r.Paper.Positions != 1 || !near(r.Paper.PnLUSD, 2) {
		t.Errorf("paper = %+v", r.Paper)
	}
}

func TestRenderWarnsAboutASmallSample(t *testing.T) {
	now := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	var out strings.Builder
	err := Render(&out, Build(Input{
		GeneratedAt: now, TotalForecasts: 5, TotalMarkets: 4, FirstForecast: now, LastForecast: now, ModelCostUSD: 0.5,
		Forecasts: []Forecast{{Ticker: "A", Category: "Economics", Probability: 0.9, MarketMid: 0.6, Yes: true}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Small sample", "1 of 4", "| Brier score | 0.0100 | 0.1600 |", "| Economics | 1 |", "$0.50"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report is missing %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	if err := Render(&out, Build(Input{GeneratedAt: now, TotalForecasts: 3, TotalMarkets: 3, FirstForecast: now, LastForecast: now})); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "nothing to score") {
		t.Errorf("empty report = %s", out.String())
	}
}

func TestRenderSetsModelCostAgainstProfit(t *testing.T) {
	now := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	in := Input{
		GeneratedAt: now, TotalForecasts: 2, TotalMarkets: 1, FirstForecast: now, LastForecast: now, ModelCostUSD: 1.25,
		Forecasts: []Forecast{{Ticker: "A", Probability: 0.9, MarketMid: 0.6, Yes: true}},
		Trades:    []Trade{{Ticker: "A", Side: "yes", Contracts: 10, USD: 6, FeeUSD: 0.2, Won: true}},
	}
	var out strings.Builder
	if err := Render(&out, Build(in)); err != nil {
		t.Fatal(err)
	}
	// Ten contracts pay $10 against $6.20 paid in; the model cost $1.25.
	for _, want := range []string{"| Live | 1 | 1 | $6.20 | +$3.80 |", "**Live profit less model cost:** +$2.55"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report is missing %q:\n%s", want, out.String())
		}
	}

	in.ModelCostUSD = -1
	out.Reset()
	if err := Render(&out, Build(in)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "less model cost") {
		t.Errorf("an unknown model cost was set against profit:\n%s", out.String())
	}
}
