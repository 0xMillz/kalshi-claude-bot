// Package strategy turns a forecast and a quote into a trading decision. It
// is pure: no I/O, no clock, and prices as plain dollars, so every rule can
// be tested directly.
package strategy

import (
	"cmp"
	"fmt"
	"math"
	"time"
)

type Side string

const (
	Yes Side = "yes"
	No  Side = "no"
)

type Params struct {
	// MinEdge is the smallest fee-adjusted expected profit per contract, in
	// dollars, worth trading on.
	MinEdge float64
	// MaxEdge rejects apparent edges too large to be credible. A model that
	// disagrees with a liquid market by this much is usually missing
	// information rather than seeing something the market does not. It is
	// measured on the model's own forecast, not the blend: blending shrinks
	// every gap, and would otherwise let through only the largest ones.
	MaxEdge       float64
	KellyFraction float64
	// MaxBetPct caps a single position as a share of bankroll.
	MaxBetPct float64
	// MaxSpread is the widest bid-ask spread, in dollars, the bot trades into.
	MaxSpread float64
	// MinTimeToExpiry skips markets about to resolve, where the forecast is
	// likely to be older than the information already in the price.
	MinTimeToExpiry time.Duration
	// MaxTimeToExpiry skips markets that tie up capital for too long. Zero
	// disables the limit.
	MaxTimeToExpiry time.Duration
	MinVolume24h    float64
	// MediumRiskScale shrinks positions on markets with medium settlement risk.
	MediumRiskScale float64
}

// MarketSnapshot is the listing data the pre-filter needs. Prices are dollars.
type MarketSnapshot struct {
	Binary bool
	Active bool
	// ExpiresAt is the earliest time the market is expected to stop trading
	// or resolve.
	ExpiresAt time.Time
	YesBid    float64
	YesAsk    float64
	Volume24h float64
}

// Prefilter skip reasons. They are fixed strings so the bot can count how
// many markets each rule removes from a scan.
const (
	SkipNotBinary      = "not_binary"
	SkipInactive       = "inactive"
	SkipNoExpiry       = "no_expiry_time"
	SkipExpiresTooSoon = "expires_too_soon"
	SkipExpiresTooLate = "expires_too_late"
	SkipOneSidedQuote  = "one_sided_quote"
	SkipWideSpread     = "wide_spread"
	SkipLowVolume      = "low_volume"
)

// Prefilter applies the checks that need no forecast, so the bot does not
// spend model tokens on markets it would never trade. It returns an empty
// reason when the market passes.
func (p Params) Prefilter(m MarketSnapshot, now time.Time) (reason string) {
	switch {
	case !m.Binary:
		return SkipNotBinary
	case !m.Active:
		return SkipInactive
	case m.ExpiresAt.IsZero():
		return SkipNoExpiry
	}
	left := m.ExpiresAt.Sub(now)
	switch {
	case left < p.MinTimeToExpiry:
		return SkipExpiresTooSoon
	case p.MaxTimeToExpiry > 0 && left > p.MaxTimeToExpiry:
		return SkipExpiresTooLate
	case m.YesBid <= 0 || m.YesAsk <= 0 || m.YesAsk >= 1:
		return SkipOneSidedQuote
	case spreadExceeds(m.YesAsk-m.YesBid, p.MaxSpread):
		return SkipWideSpread
	case m.Volume24h < p.MinVolume24h:
		return SkipLowVolume
	}
	return ""
}

func spreadExceeds(spread, limit float64) bool { return spread > limit+centEpsilon }

// Quote is the top of the book from a buyer's point of view. A zero ask or
// size means that side cannot be bought.
type Quote struct {
	YesAsk     float64
	YesAskSize int64
	NoAsk      float64
	NoAskSize  int64
}

// Spread is the bid-ask spread implied by the two asks: the YES bid is one
// minus the NO ask.
func (q Quote) Spread() float64 { return q.YesAsk + q.NoAsk - 1 }

// YesMid is the midpoint of the YES bid and ask.
func (q Quote) YesMid() float64 { return (q.YesAsk + 1 - q.NoAsk) / 2 }

// BestEdge is the larger of the two sides' net edges for a probability of
// YES, before sizing and fee rounding. It is negative infinity without a
// two-sided quote.
func BestEdge(probability float64, q Quote, feeRate float64) float64 {
	if q.YesAsk <= 0 || q.YesAsk >= 1 || q.NoAsk <= 0 || q.NoAsk >= 1 {
		return math.Inf(-1)
	}
	return math.Max(NetEdge(probability, q.YesAsk, feeRate), NetEdge(1-probability, q.NoAsk, feeRate))
}

type Input struct {
	// Probability is the probability that the market resolves YES that the
	// order is sized on: the forecast, or its blend with the market price.
	Probability float64
	// Forecast is the model's own probability of YES before any blending.
	// Zero means Probability is the forecast.
	Forecast      float64
	HighRisk      bool
	MediumRisk    bool
	LowConfidence bool
	Quote         Quote
	// FeeRate is the taker fee coefficient for this market.
	FeeRate  float64
	Bankroll float64
	// AvailableCash and ExposureBudget cap the order's total cost. The first
	// is spendable balance; the second is what remains under the portfolio
	// exposure limit.
	AvailableCash  float64
	ExposureBudget float64
}

type Decision struct {
	Trade bool
	// Reason explains a skip; it is empty when Trade is true.
	Reason    string
	Side      Side
	Contracts int64
	// Price is the ask per contract on Side.
	Price float64
	// Fee is the rounded taker fee for the whole order.
	Fee float64
	// WinProb is the forecast probability that Side pays out.
	WinProb float64
	// GrossEdge is WinProb minus Price. NetEdge also subtracts the order's
	// actual per-contract fee, including cent rounding.
	GrossEdge float64
	NetEdge   float64
	// KellyFull is the unscaled Kelly fraction; StakeFraction is the share of
	// bankroll actually targeted after scaling and caps.
	KellyFull     float64
	StakeFraction float64
}

// Cost is the total cash the order consumes if it fills completely.
func (d Decision) Cost() float64 { return float64(d.Contracts)*d.Price + d.Fee }

func skip(format string, args ...any) Decision {
	return Decision{Reason: fmt.Sprintf(format, args...)}
}

type candidate struct {
	side    Side
	winProb float64
	price   float64
	size    int64
	netEdge float64
}

// Decide picks the side with the larger fee-adjusted edge and sizes it with
// fractional Kelly, capped by MaxBetPct, top-of-book liquidity, available
// cash, and the remaining exposure budget.
func (p Params) Decide(in Input) Decision {
	switch {
	case in.HighRisk:
		return skip("settlement risk is high")
	case in.LowConfidence:
		return skip("forecast confidence is low")
	case in.Probability <= 0 || in.Probability >= 1:
		return skip("forecast probability %.4f is not in (0, 1)", in.Probability)
	case in.Bankroll <= 0:
		return skip("no bankroll")
	}
	q := in.Quote
	yesOK := q.YesAsk > 0 && q.YesAsk < 1
	noOK := q.NoAsk > 0 && q.NoAsk < 1
	if !yesOK || !noOK {
		return skip("no two-sided quote")
	}
	if spreadExceeds(q.Spread(), p.MaxSpread) {
		return skip("spread %.4f exceeds %.4f", q.Spread(), p.MaxSpread)
	}

	yes := candidate{Yes, in.Probability, q.YesAsk, q.YesAskSize, NetEdge(in.Probability, q.YesAsk, in.FeeRate)}
	no := candidate{No, 1 - in.Probability, q.NoAsk, q.NoAskSize, NetEdge(1-in.Probability, q.NoAsk, in.FeeRate)}
	best := yes
	if no.netEdge > yes.netEdge {
		best = no
	}

	if best.netEdge < p.MinEdge {
		return skip("net edge %.4f on %s is under the %.4f minimum", best.netEdge, best.side, p.MinEdge)
	}
	forecastWin := cmp.Or(in.Forecast, in.Probability)
	if best.side == No {
		forecastWin = 1 - forecastWin
	}
	if gap := forecastWin - best.price; p.MaxEdge > 0 && gap > p.MaxEdge {
		return skip("forecast is %.4f above the %s price, over the %.4f plausibility cap", gap, best.side, p.MaxEdge)
	}
	if best.size < 1 {
		return skip("no liquidity at the %s ask", best.side)
	}

	unitCost := best.price + FeePerContract(in.FeeRate, best.price)
	kelly := KellyFraction(best.winProb, unitCost)
	fraction := kelly * p.KellyFraction
	if in.MediumRisk {
		fraction *= p.MediumRiskScale
	}
	fraction = math.Min(fraction, p.MaxBetPct)

	budget := math.Min(in.Bankroll*fraction, math.Min(in.AvailableCash, in.ExposureBudget))
	if budget <= 0 {
		return skip("no budget available for a new position")
	}
	contracts := min(int64(math.Floor(budget/unitCost+centEpsilon)), best.size)

	// Cent rounding of the order fee can push a small order over budget, so
	// shrink until the all-in cost fits.
	var fee float64
	for ; contracts >= 1; contracts-- {
		fee = OrderFee(in.FeeRate, best.price, contracts)
		if float64(contracts)*best.price+fee <= budget+centEpsilon {
			break
		}
	}
	if contracts < 1 {
		return skip("stake of $%.2f buys less than one contract at %.4f", budget, best.price)
	}

	netEdge := best.winProb - best.price - fee/float64(contracts)
	if netEdge < p.MinEdge {
		return skip("net edge %.4f on %s is under the %.4f minimum after fee rounding", netEdge, best.side, p.MinEdge)
	}

	return Decision{
		Trade:         true,
		Side:          best.side,
		Contracts:     contracts,
		Price:         best.price,
		Fee:           fee,
		WinProb:       best.winProb,
		GrossEdge:     best.winProb - best.price,
		NetEdge:       netEdge,
		KellyFull:     kelly,
		StakeFraction: fraction,
	}
}
