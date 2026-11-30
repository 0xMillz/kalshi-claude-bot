package kalshi

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Price is a dollar price in units of $0.0001, the finest tick Kalshi quotes.
// Keeping prices as integers means an order is sent at exactly the level read
// from the book rather than at a float approximation of it.
type Price int64

// PriceOne is the $1.00 payout of a winning contract.
const PriceOne Price = 10000

func ParsePrice(s string) (Price, error) {
	v, err := parseFixed(s, 4)
	return Price(v), err
}

func (p Price) String() string { return formatFixed(int64(p), 4) }

func (p Price) Float() float64 { return float64(p) / float64(PriceOne) }

// Complement converts between the YES and NO price of the same level.
func (p Price) Complement() Price { return PriceOne - p }

func (p Price) MarshalJSON() ([]byte, error) { return json.Marshal(p.String()) }

func (p *Price) UnmarshalJSON(b []byte) error {
	s, ok, err := jsonString(b)
	if err != nil || !ok {
		return err
	}
	v, err := ParsePrice(s)
	if err != nil {
		return err
	}
	*p = v
	return nil
}

// Count is a contract quantity in hundredths of a contract.
type Count int64

func ParseCount(s string) (Count, error) {
	v, err := parseFixed(s, 2)
	return Count(v), err
}

func CountFromWhole(n int64) Count { return Count(n * 100) }

func (c Count) String() string { return formatFixed(int64(c), 2) }

func (c Count) Float() float64 { return float64(c) / 100 }

// Whole truncates toward zero; the bot only trades whole contracts because
// fractional sizes are rejected on markets that do not enable them.
func (c Count) Whole() int64 { return int64(c) / 100 }

func (c Count) MarshalJSON() ([]byte, error) { return json.Marshal(c.String()) }

func (c *Count) UnmarshalJSON(b []byte) error {
	s, ok, err := jsonString(b)
	if err != nil || !ok {
		return err
	}
	v, err := ParseCount(s)
	if err != nil {
		return err
	}
	*c = v
	return nil
}

// Dollars is a monetary amount that is only ever reported, never sent back,
// so float precision is sufficient. Kalshi emits these with up to 6 decimals.
type Dollars float64

func (d *Dollars) UnmarshalJSON(b []byte) error {
	s, ok, err := jsonString(b)
	if err != nil || !ok {
		return err
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("parse dollars %q: %w", s, err)
	}
	*d = Dollars(v)
	return nil
}

// Time tolerates the null and empty-string timestamps Kalshi returns for
// fields that are not yet populated.
type Time struct{ time.Time }

func (t *Time) UnmarshalJSON(b []byte) error {
	s, ok, err := jsonString(b)
	if err != nil || !ok {
		return err
	}
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return fmt.Errorf("parse time %q: %w", s, err)
	}
	t.Time = v
	return nil
}

// jsonString unwraps a JSON string, reporting ok=false for null and "".
func jsonString(b []byte) (string, bool, error) {
	if string(b) == "null" {
		return "", false, nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return "", false, err
	}
	return s, s != "", nil
}

func parseFixed(s string, decimals int) (int64, error) {
	orig := s
	neg := false
	if strings.HasPrefix(s, "-") {
		neg, s = true, s[1:]
	}
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" && frac == "" {
		return 0, fmt.Errorf("parse fixed-point %q: empty", orig)
	}
	if len(frac) > decimals {
		if strings.Trim(frac[decimals:], "0") != "" {
			return 0, fmt.Errorf("parse fixed-point %q: more than %d decimals", orig, decimals)
		}
		frac = frac[:decimals]
	}
	frac += strings.Repeat("0", decimals-len(frac))
	if whole == "" {
		whole = "0"
	}
	v, err := strconv.ParseInt(whole+frac, 10, 64)
	if err != nil || strings.ContainsAny(whole+frac, "+-") {
		return 0, fmt.Errorf("parse fixed-point %q: not a decimal number", orig)
	}
	if neg {
		v = -v
	}
	return v, nil
}

func formatFixed(v int64, decimals int) string {
	sign := ""
	if v < 0 {
		sign, v = "-", -v
	}
	scale := int64(1)
	for range decimals {
		scale *= 10
	}
	return fmt.Sprintf("%s%d.%0*d", sign, v/scale, decimals, v%scale)
}
