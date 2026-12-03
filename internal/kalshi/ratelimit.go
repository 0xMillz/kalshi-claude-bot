package kalshi

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	headerRateLimit     = "X-RateLimit-Limit"
	headerRateRemaining = "X-RateLimit-Remaining"
	headerRateCost      = "X-RateLimit-Cost"
	headerRateReset     = "X-RateLimit-Reset"

	// refillMargin pads a wait computed from the server's figures, which
	// can lag by a fraction of a second.
	refillMargin = 1.1
)

// RateLimits are the smallest gaps the client leaves between requests in
// each of Kalshi's rate-limit buckets. A zero gap turns pacing off for that
// bucket.
type RateLimits struct {
	// Read covers market data and most portfolio reads.
	Read time.Duration
	// Write covers order placement.
	Write time.Duration
	// Balance is GET /portfolio/balance, which has a bucket of its own.
	Balance time.Duration
	// Transfer is the intra-account transfer endpoint's bucket.
	Transfer time.Duration
}

// DefaultRateLimits keep every bucket inside the Basic tier, the lowest one,
// with some margin because the server measures arrival times, not send
// times. At 10 tokens a request, Basic allows 20 reads and 10 writes a
// second; the balance bucket allows one read a second with no burst, and
// the transfer bucket 60 a minute.
var DefaultRateLimits = RateLimits{
	Read:     60 * time.Millisecond,
	Write:    120 * time.Millisecond,
	Balance:  1100 * time.Millisecond,
	Transfer: 1100 * time.Millisecond,
}

// pacer spaces calls at least gap apart. It never bursts, which keeps the
// client under a token bucket of any capacity.
type pacer struct {
	mu   sync.Mutex
	gap  time.Duration
	next time.Time
}

func (p *pacer) wait(ctx context.Context) error {
	if p.gap <= 0 {
		return nil
	}
	p.mu.Lock()
	now := time.Now()
	at := p.next
	if at.Before(now) {
		at = now
	}
	p.next = at.Add(p.gap)
	p.mu.Unlock()

	if at.Equal(now) {
		return nil
	}
	timer := time.NewTimer(at.Sub(now))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// observe pushes the next call back when the server reports that its bucket
// does not hold enough tokens for another request of the same cost. The
// documented limits are only a starting point: the response headers say
// what the bucket actually holds and how fast it refills.
func (p *pacer) observe(h http.Header) {
	if p.gap <= 0 {
		return
	}
	limit, ok1 := headerNumber(h, headerRateLimit)
	left, ok2 := headerNumber(h, headerRateRemaining)
	cost, ok3 := headerNumber(h, headerRateCost)
	reset, ok4 := headerNumber(h, headerRateReset)
	if !ok1 || !ok2 || !ok3 || !ok4 || left >= cost || left >= limit || reset <= 0 {
		return
	}
	// reset is the time to refill from left to limit.
	perSecond := (limit - left) / reset
	wait := time.Duration((cost - left) / perSecond * refillMargin * float64(time.Second))
	at := time.Now().Add(wait)
	p.mu.Lock()
	if at.After(p.next) {
		p.next = at
	}
	p.mu.Unlock()
}

func headerNumber(h http.Header, name string) (float64, bool) {
	v, err := strconv.ParseFloat(h.Get(name), 64)
	return v, err == nil
}

type pacers struct {
	read, write, balance, transfer pacer
}

func newPacers(l RateLimits) *pacers {
	return &pacers{
		read:     pacer{gap: l.Read},
		write:    pacer{gap: l.Write},
		balance:  pacer{gap: l.Balance},
		transfer: pacer{gap: l.Transfer},
	}
}

// bucket picks the pacer for the rate-limit bucket Kalshi charges r to.
func (p *pacers) bucket(r request) *pacer {
	switch {
	case r.path == balancePath:
		return &p.balance
	case r.path == shardTransferPath:
		return &p.transfer
	case r.path == ordersPath && r.method == http.MethodPost:
		return &p.write
	default:
		return &p.read
	}
}
