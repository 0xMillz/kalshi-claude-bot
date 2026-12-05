package strategy

import (
	"slices"
	"testing"
)

func TestBlend(t *testing.T) {
	for _, tc := range []struct{ model, market, weight, want float64 }{
		{0.90, 0.40, 1, 0.90},
		{0.90, 0.40, 0, 0.40},
		{0.90, 0.40, 0.2, 0.50},
		{0.90, 0.40, 1.5, 0.90},
		{0.90, 0.40, -1, 0.40},
	} {
		if got := Blend(tc.model, tc.market, tc.weight); !approx(got, tc.want) {
			t.Errorf("Blend(%v, %v, %v) = %v, want %v", tc.model, tc.market, tc.weight, got, tc.want)
		}
	}
}

func TestQuoteYesMid(t *testing.T) {
	// YES asks 0.48 and NO asks 0.56, so YES bids 0.44.
	if got := (Quote{YesAsk: 0.48, NoAsk: 0.56}).YesMid(); !approx(got, 0.46) {
		t.Errorf("YesMid = %v, want 0.46", got)
	}
}

func TestFitWeightsFollowsWhoWasRight(t *testing.T) {
	modelRight := []Sample{{"A", 0.9, 0.5, true}, {"A", 0.2, 0.6, false}, {"A", 0.8, 0.4, true}}
	if w := FitWeights(modelRight, 0.5, 0, 0); w.N != 3 || !approx(w.Fitted, 1) || !approx(w.Overall, 1) {
		t.Errorf("model always nearer the outcome: %+v", w)
	}
	marketRight := []Sample{{"A", 0.9, 0.2, false}, {"A", 0.1, 0.7, true}, {"A", 0.6, 0.1, false}}
	if w := FitWeights(marketRight, 0.5, 0, 0); !approx(w.Fitted, 0) || !approx(w.Overall, 0) {
		t.Errorf("market always nearer the outcome: %+v", w)
	}
	// The outcome sits between the two, a quarter of the way to the model.
	between := []Sample{{"A", 0.9, 0.5, true}, {"A", 0.9, 0.5, false}, {"A", 0.9, 0.5, false}, {"A", 0.9, 0.5, false},
		{"A", 0.9, 0.5, true}, {"A", 0.9, 0.5, true}, {"A", 0.9, 0.5, false}, {"A", 0.9, 0.5, true},
		{"A", 0.9, 0.5, true}, {"A", 0.9, 0.5, false}}
	if w := FitWeights(between, 0.5, 0, 0); !approx(w.Fitted, 0) {
		t.Errorf("half resolved YES at a 50%% price, so the price was right: fitted = %v", w.Fitted)
	}
}

func TestFitWeightsPullsSmallSamplesTowardThePrior(t *testing.T) {
	if w := FitWeights(nil, 0.5, 20, 0); w.N != 0 || !approx(w.Overall, 0.5) || !approx(w.For("Anything"), 0.5) {
		t.Errorf("no history should give the prior: %+v", w)
	}

	samples := []Sample{
		{"Crypto", 0.9, 0.2, false}, {"Crypto", 0.1, 0.7, true},
		{"Politics", 0.9, 0.5, true}, {"Politics", 0.2, 0.6, false},
		// The model agreed with the market, which says nothing about either.
		{"Politics", 0.3, 0.3, true},
	}
	w := FitWeights(samples, 0.5, 4, 0)
	// Fitted over the four informative markets: the sum of gap times the
	// market's miss, over the sum of squared gaps.
	fitted := 0.12 / 1.17
	overall := (4*fitted + 4*0.5) / 8
	if w.N != 4 || !approx(w.Fitted, fitted) || !approx(w.Overall, overall) {
		t.Errorf("overall = %+v, want fitted %v used %v", w, fitted, overall)
	}
	if len(w.Categories) != 2 || w.Categories[0].Category != "Crypto" || w.Categories[0].N != 2 || w.Categories[1].N != 2 {
		t.Fatalf("categories = %+v", w.Categories)
	}
	if got, want := w.For("crypto"), (2*0+4*overall)/6; !approx(got, want) {
		t.Errorf("crypto weight = %v, want %v", got, want)
	}
	if got, want := w.For("Politics"), (2*1+4*overall)/6; !approx(got, want) {
		t.Errorf("politics weight = %v, want %v", got, want)
	}
	if got := w.For("Weather"); !approx(got, overall) {
		t.Errorf("unseen category weight = %v, want the overall %v", got, overall)
	}
}

func TestFitWeightsClosesACategoryTheMarketClearlyBeat(t *testing.T) {
	samples := []Sample{
		// The model was far off on every one of these.
		{"Bad", 0.90, 0.10, false}, {"Bad", 0.80, 0.15, false}, {"Bad", 0.15, 0.85, true},
		{"Bad", 0.85, 0.20, false}, {"Bad", 0.20, 0.90, true},
		// Here it won two and lost three, by similar margins.
		{"Mixed", 0.80, 0.50, true}, {"Mixed", 0.20, 0.50, false}, {"Mixed", 0.80, 0.50, false},
		{"Mixed", 0.20, 0.50, true}, {"Mixed", 0.70, 0.50, false},
	}
	w := FitWeights(samples, 0.5, 20, 5)
	if !w.Closed("bad") || w.For("Bad") != 0 {
		t.Errorf("Bad: closed = %v, weight = %v; want closed at zero", w.Closed("bad"), w.For("Bad"))
	}
	if w.Closed("Mixed") || w.For("Mixed") <= 0 {
		t.Errorf("Mixed: closed = %v, weight = %v; its interval includes zero", w.Closed("Mixed"), w.For("Mixed"))
	}
	if w.Closed("Unseen") || !approx(w.For("Unseen"), w.Overall) {
		t.Errorf("a category with no record was closed or weighted apart from the overall")
	}
	kept := FitWeights(samples, 0.5, 20, 5, "bad")
	bad := slices.IndexFunc(kept.Categories, func(c CategoryWeight) bool { return c.Category == "Bad" })
	if kept.Closed("Bad") || kept.For("Bad") <= 0 || !kept.Categories[bad].KeptOpen {
		t.Errorf("Bad was named as never to close: %+v", kept.Categories)
	}
	if w := FitWeights(samples, 0.5, 20, 6); w.Closed("Bad") {
		t.Error("Bad was closed on five markets when six are required")
	}
	if w := FitWeights(samples, 0.5, 20, 0); w.Closed("Bad") {
		t.Error("Bad was closed with closing turned off")
	}
}
