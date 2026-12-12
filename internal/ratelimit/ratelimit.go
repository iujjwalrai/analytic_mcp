// Package ratelimit keeps one token bucket per API key, in memory, per replica.
package ratelimit

import (
	"math"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Limiter hands out per-key token buckets. Idle buckets are dropped by Sweep.
type Limiter struct {
	perSecond rate.Limit
	burst     int

	mu      sync.Mutex
	buckets map[string]*bucket
	now     func() time.Time
}

type bucket struct {
	lim      *rate.Limiter
	lastSeen time.Time
}

// New returns a Limiter allowing perMinute sustained requests and burst at once, per key.
func New(perMinute, burst int) *Limiter {
	return &Limiter{
		perSecond: rate.Limit(float64(perMinute) / 60),
		burst:     burst,
		buckets:   make(map[string]*bucket),
		now:       time.Now,
	}
}

// Allow reports whether key may make a request now. When it may not, retryAfter is
// how long until the next token, rounded up to whole seconds (for Retry-After).
func (l *Limiter) Allow(key string) (ok bool, retryAfter time.Duration) {
	now := l.now()
	l.mu.Lock()
	b, found := l.buckets[key]
	if !found {
		b = &bucket{lim: rate.NewLimiter(l.perSecond, l.burst)}
		l.buckets[key] = b
	}
	b.lastSeen = now
	l.mu.Unlock()

	r := b.lim.ReserveN(now, 1)
	if delay := r.DelayFrom(now); delay > 0 {
		r.CancelAt(now) // do not consume a token for a refused request
		return false, time.Duration(math.Ceil(delay.Seconds())) * time.Second
	}
	return true, 0
}

// Sweep forgets buckets unused for longer than idle, bounding memory as keys come and go.
func (l *Limiter) Sweep(idle time.Duration) {
	cutoff := l.now().Add(-idle)
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, b := range l.buckets {
		if b.lastSeen.Before(cutoff) {
			delete(l.buckets, k)
		}
	}
}
