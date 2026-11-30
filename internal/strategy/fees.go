package strategy

import "math"

// BaseTakerFeeRate is the coefficient in Kalshi's general taker fee,
// fee = rate * contracts * price * (1 - price). A series scales it with its
// fee multiplier.
const BaseTakerFeeRate = 0.07

// centEpsilon absorbs binary floating-point error so that a fee which is
// mathematically a whole number of cents is not rounded up to the next one.
const centEpsilon = 1e-9

// FeePerContract is the unrounded taker fee on one contract bought at price.
func FeePerContract(rate, price float64) float64 {
	if price <= 0 || price >= 1 {
		return 0
	}
	return rate * price * (1 - price)
}

// OrderFee is the taker fee charged on a whole order, rounded up to the next
// cent. Rounding makes the effective per-contract fee noticeably higher on
// small orders: one contract at $0.50 pays $0.02, not $0.0175.
func OrderFee(rate, price float64, contracts int64) float64 {
	if contracts <= 0 {
		return 0
	}
	raw := FeePerContract(rate, price) * float64(contracts)
	return math.Ceil(raw*100-centEpsilon) / 100
}

// NetEdge is the expected profit per contract, after the taker fee, of buying
// at price an outcome that pays $1 with probability winProb.
func NetEdge(winProb, price, rate float64) float64 {
	return winProb - price - FeePerContract(rate, price)
}

// KellyFraction is the full-Kelly share of bankroll to stake on a binary
// contract that pays $1 with probability winProb and costs cost per contract
// all-in: f* = (p - cost) / (1 - cost). It is zero when there is no edge.
func KellyFraction(winProb, cost float64) float64 {
	if cost <= 0 || cost >= 1 || winProb <= cost {
		return 0
	}
	return (winProb - cost) / (1 - cost)
}
