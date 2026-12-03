package kalshi

import (
	"context"
	"net/http"
	"sync"
	"time"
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
