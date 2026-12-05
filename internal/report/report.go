// Package report scores the bot's forecasts and trades against how their
// markets resolved.
package report

import (
	"cmp"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"
)

// Forecast is one forecast of a market that has since resolved.
type Forecast struct {
	Ticker   string
	Category string
	// Probability is the model's probability of YES; MarketMid is the YES
	// mid price when the forecast was made.
	Probability float64
	MarketMid   float64
	Yes         bool
	At          time.Time
}

// Trade is one filled order on a market that has since resolved.
type Trade struct {
	Ticker string
	Paper  bool
	Sell   bool
	// Side is "yes" or "no".
	Side      string
	Contracts float64
	// USD is what a buy cost or a sell fetched, before the fee.
	USD    float64
	FeeUSD float64
	// Won reports whether Side was the winning outcome.
	Won bool
}

// Weight is how far forecasts are trusted against market prices on one set
// of resolved markets.
type Weight struct {
	Category string
	N        int
	// Fitted is the weight that would have scored best on these markets;
	// Used is what the bot trades on after allowing for the sample size.
	Fitted, Used float64
	// Closed marks a category the bot has stopped forecasting and buying in
	// because the market price clearly beat the forecasts there. KeptOpen
	// marks one that record would have closed but for the configuration.
	Closed, KeptOpen bool
}

// Trust is the weighting between forecast and price that orders are sized on.
type Trust struct {
	// Fixed is set when the weight is a configured constant, in which case
	// the fitted figures are shown for comparison only.
	Fixed        bool
	FixedWeight  float64
	Prior        float64
	PriorMarkets float64
	Overall      Weight
	Categories   []Weight
}

type Input struct {
	GeneratedAt time.Time
	// Trust is nil when the weighting is not being reported.
	Trust *Trust
	// Forecasts must be ordered oldest first.
	Forecasts []Forecast
	Trades    []Trade

	// TotalForecasts and TotalMarkets count everything forecast so far,
	// resolved or not.
	TotalForecasts int
	TotalMarkets   int
	FirstForecast  time.Time
	LastForecast   time.Time
	// ModelCostUSD is what all of those forecasts cost; negative if unknown.
	ModelCostUSD float64
}

// Scores compares the model with the market price on one set of forecasts.
// Brier is the mean squared error of a probability against the 0-or-1
// outcome: 0 is perfect and always saying 50% scores 0.25.
type Scores struct {
	N           int
	Brier       float64
	MarketBrier float64
	LogLoss     float64
	MarketLog   float64
	// Closer counts forecasts that ended nearer the outcome than the market
	// price did; Ties counts those equally near.
	Closer, Ties int
	// Edge is MarketBrier minus Brier, positive when the model beat the
	// market, and EdgeCI the half-width of its 95% confidence interval.
	Edge, EdgeCI float64
}

type Bucket struct {
	Low, High float64
	N         int
	// MeanForecast is the average probability given; YesRate is how often
	// those markets resolved YES. A calibrated forecaster has them equal.
	MeanForecast, YesRate float64
}

type CategoryScores struct {
	Category string
	Scores
}

// Trading totals positions on resolved markets for live or paper orders.
type Trading struct {
	Positions, Wins int
	StakedUSD       float64
	PnLUSD          float64
}

type Report struct {
	Input
	Markets     Scores
	All         Scores
	Calibration []Bucket
	Categories  []CategoryScores
	Live, Paper Trading
}

const (
	bucketWidth = 0.2
	// probClip keeps a log score finite when a price sat at 0 or 1.
	probClip = 0.01
)

// Build scores the input. Headline figures use each market's first forecast,
// so a market that was re-forecast many times does not count many times.
func Build(in Input) Report {
	r := Report{Input: in}
	seen := make(map[string]bool)
	var first []Forecast
	for _, f := range in.Forecasts {
		if !seen[f.Ticker] {
			seen[f.Ticker] = true
			first = append(first, f)
		}
	}
	r.Markets = score(first)
	r.All = score(in.Forecasts)
	r.Calibration = calibration(first)

	byCategory := make(map[string][]Forecast)
	for _, f := range first {
		c := cmp.Or(f.Category, "Unknown")
		byCategory[c] = append(byCategory[c], f)
	}
	for c, fs := range byCategory {
		r.Categories = append(r.Categories, CategoryScores{Category: c, Scores: score(fs)})
	}
	slices.SortFunc(r.Categories, func(a, b CategoryScores) int {
		return cmp.Or(cmp.Compare(b.N, a.N), cmp.Compare(a.Category, b.Category))
	})

	r.Live, r.Paper = trading(in.Trades, false), trading(in.Trades, true)
	return r
}

func outcome(yes bool) float64 {
	if yes {
		return 1
	}
	return 0
}

func score(fs []Forecast) Scores {
	s := Scores{N: len(fs)}
	if s.N == 0 {
		return s
	}
	n := float64(s.N)
	diffs := make([]float64, 0, s.N)
	for _, f := range fs {
		y := outcome(f.Yes)
		model, market := sq(f.Probability-y), sq(f.MarketMid-y)
		s.Brier += model / n
		s.MarketBrier += market / n
		s.LogLoss += logLoss(f.Probability, y) / n
		s.MarketLog += logLoss(f.MarketMid, y) / n
		switch {
		case math.Abs(model-market) < 1e-12:
			s.Ties++
		case model < market:
			s.Closer++
		}
		diffs = append(diffs, market-model)
	}
	s.Edge = s.MarketBrier - s.Brier
	if s.N > 1 {
		var ss float64
		for _, d := range diffs {
			ss += sq(d - s.Edge)
		}
		s.EdgeCI = 1.96 * math.Sqrt(ss/(n-1)/n)
	}
	return s
}

func sq(x float64) float64 { return x * x }

func logLoss(p, y float64) float64 {
	p = min(max(p, probClip), 1-probClip)
	if y == 1 {
		return -math.Log(p)
	}
	return -math.Log(1 - p)
}

func calibration(fs []Forecast) []Bucket {
	count := int(math.Round(1 / bucketWidth))
	buckets := make([]Bucket, count)
	for i := range buckets {
		buckets[i].Low, buckets[i].High = float64(i)*bucketWidth, float64(i+1)*bucketWidth
	}
	for _, f := range fs {
		i := min(int(f.Probability/bucketWidth), count-1)
		b := &buckets[i]
		b.N++
		b.MeanForecast += f.Probability
		b.YesRate += outcome(f.Yes)
	}
	for i := range buckets {
		if n := float64(buckets[i].N); n > 0 {
			buckets[i].MeanForecast /= n
			buckets[i].YesRate /= n
		}
	}
	return buckets
}

// trading nets each market side into one position: what was paid in, what
// sales returned, and what the contracts still held paid at settlement.
func trading(trades []Trade, paper bool) Trading {
	type position struct {
		held, staked, back float64
		won                bool
	}
	positions := make(map[string]*position)
	var keys []string
	for _, t := range trades {
		if t.Paper != paper {
			continue
		}
		key := t.Ticker + "\x1f" + t.Side
		p := positions[key]
		if p == nil {
			p = &position{won: t.Won}
			positions[key] = p
			keys = append(keys, key)
		}
		if t.Sell {
			p.held -= t.Contracts
			p.back += t.USD - t.FeeUSD
		} else {
			p.held += t.Contracts
			p.staked += t.USD + t.FeeUSD
		}
	}
	var out Trading
	for _, key := range keys {
		p := positions[key]
		if p.staked <= 0 {
			continue
		}
		pnl := p.back - p.staked
		if p.won {
			pnl += max(p.held, 0)
		}
		out.Positions++
		out.StakedUSD += p.staked
		out.PnLUSD += pnl
		if pnl > 0 {
			out.Wins++
		}
	}
	return out
}

// minSample is the number of resolved markets below which the report says
// its figures are too thin to read much into.
const minSample = 100

// Render writes the report as Markdown.
func Render(w io.Writer, r Report) error {
	var b strings.Builder
	p := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }

	p("# Forecast report\n\n")
	p("Generated %s.\n\n", r.GeneratedAt.UTC().Format("2006-01-02 15:04 UTC"))
	if r.TotalForecasts == 0 {
		p("No forecasts have been recorded yet.\n")
		_, err := io.WriteString(w, b.String())
		return err
	}
	p("- **Forecasts made:** %d on %d markets, %s to %s\n", r.TotalForecasts, r.TotalMarkets,
		r.FirstForecast.Format(time.DateOnly), r.LastForecast.Format(time.DateOnly))
	p("- **Markets resolved so far:** %d of %d\n", r.Markets.N, r.TotalMarkets)
	if r.ModelCostUSD >= 0 {
		p("- **Model cost so far:** $%.2f\n", r.ModelCostUSD)
	}
	p("\n")

	if r.Markets.N == 0 {
		p("No forecast market has resolved yet, so there is nothing to score.\n")
		_, err := io.WriteString(w, b.String())
		return err
	}
	if r.Markets.N < minSample {
		p("> **Small sample.** %d resolved markets is too few to tell skill from luck. Treat every figure below as provisional until there are at least %d.\n\n",
			r.Markets.N, minSample)
	}

	p("## Model against the market\n\n")
	p("Each market is scored on its first forecast, against the YES mid price at that moment. ")
	p("The model is never shown that price. Brier score is the mean squared error against the outcome: ")
	p("0 is perfect, and always saying 50%% scores 0.25. Lower is better.\n\n")
	p("| | Model | Market price |\n| - | - | - |\n")
	p("| Brier score | %.4f | %.4f |\n", r.Markets.Brier, r.Markets.MarketBrier)
	p("| Log loss | %.4f | %.4f |\n", r.Markets.LogLoss, r.Markets.MarketLog)
	p("\n")
	p("- **Brier difference (market minus model):** %+.4f, 95%% interval %+.4f to %+.4f. ",
		r.Markets.Edge, r.Markets.Edge-r.Markets.EdgeCI, r.Markets.Edge+r.Markets.EdgeCI)
	switch {
	case r.Markets.N < 2:
		p("One market gives no interval.\n")
	case r.Markets.Edge-r.Markets.EdgeCI > 0:
		p("The model beat the market price on this sample.\n")
	case r.Markets.Edge+r.Markets.EdgeCI < 0:
		p("The market price beat the model on this sample.\n")
	default:
		p("The interval includes zero, so this sample does not separate the two.\n")
	}
	p("- **Closer to the outcome than the market:** %d of %d markets", r.Markets.Closer, r.Markets.N)
	if r.Markets.Ties > 0 {
		p(" (%d tied)", r.Markets.Ties)
	}
	p("\n")
	if r.All.N > r.Markets.N {
		p("- **Counting every re-forecast** (%d forecasts): model Brier %.4f, market %.4f\n",
			r.All.N, r.All.Brier, r.All.MarketBrier)
	}
	p("\n")

	p("## Calibration\n\n")
	p("Of the markets given a probability in each range, how many resolved YES. A calibrated forecaster's two right-hand columns match.\n\n")
	p("| Forecast | Markets | Average forecast | Resolved YES |\n| - | - | - | - |\n")
	for _, bk := range r.Calibration {
		if bk.N == 0 {
			p("| %.0f–%.0f%% | 0 | | |\n", bk.Low*100, bk.High*100)
			continue
		}
		p("| %.0f–%.0f%% | %d | %.0f%% | %.0f%% |\n", bk.Low*100, bk.High*100, bk.N, bk.MeanForecast*100, bk.YesRate*100)
	}
	p("\n")

	p("## By category\n\n")
	p("| Category | Markets | Model Brier | Market Brier | Model closer |\n| - | - | - | - | - |\n")
	for _, c := range r.Categories {
		p("| %s | %d | %.4f | %.4f | %d of %d |\n", c.Category, c.N, c.Brier, c.MarketBrier, c.Closer, c.N)
	}
	p("\n")

	if t := r.Trust; t != nil {
		p("## Weight given to the forecast\n\n")
		p("Orders are sized on a blend of the forecast and the market's mid price. A weight of 100%% trades on the forecast alone; at 0%% the bot agrees with the price and never trades. ")
		p("\"Best fit\" is the weight that would have scored best on the resolved markets. ")
		if t.Fixed {
			p("FORECAST_WEIGHT is set to %.0f%%, so that is what is used; the fitted figures are for comparison.\n\n", t.FixedWeight*100)
		} else {
			p("\"Used\" pulls that toward a starting value of %.0f%%, which counts as %.0f markets, and pulls each category toward the overall figure in the same way.\n\n",
				t.Prior*100, t.PriorMarkets)
		}
		p("| | Markets | Best fit | Used |\n| - | - | - | - |\n")
		used := func(w Weight) float64 {
			if t.Fixed {
				return t.FixedWeight
			}
			return w.Used
		}
		p("| Overall | %d | %.0f%% | %.0f%% |\n", t.Overall.N, t.Overall.Fitted*100, used(t.Overall)*100)
		closed, keptOpen := false, false
		for _, c := range t.Categories {
			if c.KeptOpen && !t.Fixed {
				keptOpen = true
				p("| %s | %d | %.0f%% | %.0f%% (kept open) |\n", cmp.Or(c.Category, "Unknown"), c.N, c.Fitted*100, used(c)*100)
				continue
			}
			if c.Closed && !t.Fixed {
				closed = true
				p("| %s | %d | %.0f%% | closed |\n", cmp.Or(c.Category, "Unknown"), c.N, c.Fitted*100)
				continue
			}
			p("| %s | %d | %.0f%% | %.0f%% |\n", cmp.Or(c.Category, "Unknown"), c.N, c.Fitted*100, used(c)*100)
		}
		p("\n")
		if closed {
			p("A closed category is one where the market price beat the forecasts by more than chance would explain (the 95%% interval on the Brier difference lies wholly on the market's side). ")
			p("Nothing in it is forecast or bought, so its record no longer changes and it stays closed until CLOSE_CATEGORY_MIN_MARKETS is raised or set to 0. Positions already held there are kept to settlement.\n\n")
		}
		if keptOpen {
			p("A category marked \"kept open\" has a record that would have closed it, and is still traded because it is listed in NEVER_CLOSE_CATEGORIES.\n\n")
		}
	}

	p("## Trading on resolved markets\n\n")
	if r.Live.Positions == 0 && r.Paper.Positions == 0 {
		p("No order has been placed on a market that has resolved.\n")
	} else {
		p("Profit is after trading fees and before model cost. Only orders the bot placed are counted, so a position sold by hand is scored as if it had been held to settlement.\n\n")
		p("| | Positions | Profitable | Staked | Profit | Return |\n| - | - | - | - | - | - |\n")
		row := func(name string, t Trading) {
			if t.Positions == 0 {
				return
			}
			p("| %s | %d | %d | $%.2f | %s | %+.1f%% |\n", name, t.Positions, t.Wins, t.StakedUSD,
				signedUSD(t.PnLUSD), t.PnLUSD/t.StakedUSD*100)
		}
		row("Live", r.Live)
		row("Paper (dry run)", r.Paper)
		if r.ModelCostUSD >= 0 {
			p("\n")
			net := func(name string, t Trading) {
				if t.Positions == 0 {
					return
				}
				p("- **%s profit less model cost:** %s\n", name, signedUSD(t.PnLUSD-r.ModelCostUSD))
			}
			net("Live", r.Live)
			net("Paper", r.Paper)
			p("\nThe $%.2f model cost is for every model call so far, including those on markets still open, while profit counts resolved markets only. The whole cost is set against each line above. Positions still open and sales on unresolved markets are not in either figure.\n",
				r.ModelCostUSD)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func signedUSD(v float64) string {
	if v < 0 {
		return fmt.Sprintf("-$%.2f", -v)
	}
	return fmt.Sprintf("+$%.2f", v)
}
