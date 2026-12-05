package strategy

import (
	"cmp"
	"math"
	"slices"
	"strings"
)

// Blend mixes the model's probability with the market's, giving the model
// the stated weight. A weight of 1 is the model alone and 0 the market alone.
func Blend(model, market, weight float64) float64 {
	weight = min(max(weight, 0), 1)
	return weight*model + (1-weight)*market
}

// Sample is one resolved market: what the model said, what the market price
// said at that moment, and what happened.
type Sample struct {
	Category string
	Model    float64
	Market   float64
	Yes      bool
}

type CategoryWeight struct {
	Category string
	N        int
	// Fitted is the weight that would have scored best on this category's
	// own markets; Weight is that pulled toward the overall weight in
	// proportion to how few markets there are.
	Fitted float64
	Weight float64
	// Closed is set once the market price has beaten the model on this
	// category by more than chance would explain. Weight is then zero, so
	// nothing in the category is forecast or bought.
	Closed bool
	// KeptOpen is set when the record would have closed the category but
	// it was named as one never to close.
	KeptOpen bool
}

// Weights is how far the model's forecast is trusted against the market
// price, overall and per market category.
type Weights struct {
	N       int
	Fitted  float64
	Overall float64
	// Categories is ordered by market count, largest first.
	Categories []CategoryWeight
}

// For returns the weight for a category, or the overall weight for one with
// no resolved markets yet.
func (w Weights) For(category string) float64 {
	for _, c := range w.Categories {
		if strings.EqualFold(c.Category, category) {
			return c.Weight
		}
	}
	return w.Overall
}

// Closed reports whether a category has been closed to new positions.
func (w Weights) Closed(category string) bool {
	for _, c := range w.Categories {
		if strings.EqualFold(c.Category, category) {
			return c.Closed
		}
	}
	return false
}

// FitWeights finds, from resolved markets, the weight on the model that
// would have minimised the squared error of the blend. Small samples are
// pulled toward a prior: the overall weight toward prior, and each
// category's toward the overall weight, as if priorMarkets extra markets
// had been seen at that value.
//
// That pull is slow to give up on a category the model is bad at. So a
// category with at least closeAfter resolved markets is closed outright once
// the 95% interval on its Brier score against the market's lies wholly on
// the market's side. Zero never closes one, and the categories named in
// neverClose keep their weight whatever their record.
func FitWeights(samples []Sample, prior, priorMarkets float64, closeAfter int, neverClose ...string) Weights {
	prior = min(max(prior, 0), 1)
	shrink := func(n int, fitted, toward float64) float64 {
		if float64(n)+priorMarkets <= 0 {
			return toward
		}
		return (float64(n)*fitted + priorMarkets*toward) / (float64(n) + priorMarkets)
	}

	n, fitted := fit(samples)
	w := Weights{N: n, Fitted: fitted, Overall: shrink(n, fitted, prior)}

	byCategory := make(map[string][]Sample)
	names := make(map[string]string)
	for _, s := range samples {
		key := strings.ToLower(s.Category)
		byCategory[key] = append(byCategory[key], s)
		names[key] = s.Category
	}
	for key, group := range byCategory {
		n, fitted := fit(group)
		if n == 0 {
			continue
		}
		c := CategoryWeight{Category: names[key], N: n, Fitted: fitted, Weight: shrink(n, fitted, w.Overall)}
		if closeAfter > 0 && n >= closeAfter && marketClearlyBetter(group) {
			if slices.ContainsFunc(neverClose, func(name string) bool { return strings.EqualFold(name, c.Category) }) {
				c.KeptOpen = true
			} else {
				c.Closed, c.Weight = true, 0
			}
		}
		w.Categories = append(w.Categories, c)
	}
	slices.SortFunc(w.Categories, func(a, b CategoryWeight) int {
		return cmp.Or(cmp.Compare(b.N, a.N), cmp.Compare(a.Category, b.Category))
	})
	return w
}

// fit returns the least-squares weight for the samples, limited to [0, 1],
// and how many samples informed it. A sample where the model agreed with
// the market says nothing about which to trust and is not counted.
func fit(samples []Sample) (n int, weight float64) {
	var num, den float64
	for _, s := range samples {
		gap := s.Model - s.Market
		if gap == 0 {
			continue
		}
		y := 0.0
		if s.Yes {
			y = 1
		}
		num += gap * (y - s.Market)
		den += gap * gap
		n++
	}
	if n == 0 {
		return 0, 0
	}
	return n, min(max(num/den, 0), 1)
}

// marketClearlyBetter reports whether the price scored better than the model
// on these samples by more than 1.96 standard errors of the mean difference
// in squared error. Samples where the two agreed are left out, as in fit.
func marketClearlyBetter(samples []Sample) bool {
	var diffs []float64
	var sum float64
	for _, s := range samples {
		if s.Model == s.Market {
			continue
		}
		y := 0.0
		if s.Yes {
			y = 1
		}
		d := (s.Market-y)*(s.Market-y) - (s.Model-y)*(s.Model-y)
		diffs = append(diffs, d)
		sum += d
	}
	n := float64(len(diffs))
	if n < 2 {
		return false
	}
	mean := sum / n
	var ss float64
	for _, d := range diffs {
		ss += (d - mean) * (d - mean)
	}
	return mean+1.96*math.Sqrt(ss/(n-1)/n) < 0
}
