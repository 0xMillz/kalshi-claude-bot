package budget

import (
	"math"
	"testing"
	"time"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestCost(t *testing.T) {
	p := Pricing{InputPerMTok: 2, OutputPerMTok: 10, PerSearch: 0.01}
	if got := p.Cost(454_589, 8_608, 17); !near(got, 0.909178+0.08608+0.17) {
		t.Errorf("Cost = %v", got)
	}
	if (Pricing{PerSearch: 0.01}).Known() {
		t.Error("pricing with no token prices reported as known")
	}
}

func TestListPrice(t *testing.T) {
	for model, want := range map[string][2]float64{
		"claude-sonnet-5-5":          {2, 10},
		"claude-sonnet-5-5-20261001": {2, 10},
		"claude-sonnet-4-6":          {3, 15},
		"claude-haiku-4-5-20251001":  {1, 5},
	} {
		in, out, ok := ListPrice(model)
		if !ok || in != want[0] || out != want[1] {
			t.Errorf("ListPrice(%q) = %v, %v, %v; want %v", model, in, out, ok, want)
		}
	}
	if _, _, ok := ListPrice("some-other-model"); ok {
		t.Error("unknown model has a list price")
	}
}

func TestPace(t *testing.T) {
	// November has 30 days, so $90 accrues at $3 a day and $30 has accrued
	// after ten days.
	now := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	pace := func(month, day float64) Pace {
		return Pace{BudgetUSD: 90, MonthSpentUSD: month, DaySpentUSD: day, EstimateUSD: 0.10, Now: now}
	}

	p := pace(20, 1)
	if !near(p.AccruedUSD(), 30) || !near(p.DayCapUSD(), 6) {
		t.Fatalf("accrued %v, day cap %v; want 30 and 6", p.AccruedUSD(), p.DayCapUSD())
	}
	if got := p.Blocked(); got != "" {
		t.Errorf("spend under the allowance is blocked: %q", got)
	}
	if p.Wait() != 0 {
		t.Errorf("Wait = %v for an allowed call", p.Wait())
	}

	p = pace(29.95, 1)
	if got := p.Blocked(); got != BlockedAheadOfPace {
		t.Errorf("Blocked = %q, want %q", got, BlockedAheadOfPace)
	}
	// $0.05 short at $3 a day is 24 minutes.
	if got := p.Wait().Round(time.Second); got != 24*time.Minute {
		t.Errorf("Wait = %v, want 24m", got)
	}

	p = pace(20, 5.95)
	if got := p.Blocked(); got != BlockedCatchUpCap {
		t.Errorf("Blocked = %q, want %q", got, BlockedCatchUpCap)
	}

	p = pace(29.85, 1)
	p.Spend(0.10)
	if p.Blocked() != BlockedAheadOfPace || !near(p.DaySpentUSD, 1.10) {
		t.Errorf("after Spend: blocked %q, day spend %v", p.Blocked(), p.DaySpentUSD)
	}
}

func TestMonthBounds(t *testing.T) {
	start, end := MonthBounds(time.Date(2026, 12, 31, 23, 59, 0, 0, time.FixedZone("EST", -5*3600)))
	// 23:59 EST on Dec 31 is already January in UTC.
	if !start.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) || !end.Equal(time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("MonthBounds = %v, %v", start, end)
	}
}
