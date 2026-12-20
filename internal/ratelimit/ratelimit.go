// Package ratelimit limits request rates per access key with token buckets.
package ratelimit

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// PerKey keeps one token bucket per access key. Only authenticated keys get
// a bucket, so the map is bounded by the number of keys.
type PerKey struct {
	perSecond rate.Limit
	burst     int
	now       func() time.Time

	mu       sync.Mutex
	limiters map[string]*rate.Limiter
}

// New returns a limiter allowing perSecond requests per key on average,
// with bursts of up to burst. perSecond <= 0 disables limiting.
func New(perSecond float64, burst int, now func() time.Time) *PerKey {
	return &PerKey{
		perSecond: rate.Limit(perSecond), burst: max(burst, 1), now: now,
		limiters: map[string]*rate.Limiter{},
	}
}

// Allow reports whether accessKeyID may make a request now, and takes a
// token if so.
func (p *PerKey) Allow(accessKeyID string) bool {
	if p.perSecond <= 0 {
		return true
	}
	p.mu.Lock()
	l, ok := p.limiters[accessKeyID]
	if !ok {
		l = rate.NewLimiter(p.perSecond, p.burst)
		p.limiters[accessKeyID] = l
	}
	p.mu.Unlock()
	return l.AllowN(p.now(), 1)
}
