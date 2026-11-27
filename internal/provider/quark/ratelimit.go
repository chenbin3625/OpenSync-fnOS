package quark

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultQPS is the conservative default API rate limit for Quark Pan requests.
const DefaultQPS = 2.0

// RateLimiter is a lightweight, context-cancellable token-bucket limiter built solely on the Go standard library.
type RateLimiter struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
	now    func() time.Time
}

// NewRateLimiter constructs a token-bucket rate limiter.
// If qps <= 0, DefaultQPS (2.0) is used. If burst <= 0, burst defaults to max(1, ceil(qps)).
func NewRateLimiter(qps float64, burst int) *RateLimiter {
	if qps <= 0 {
		qps = DefaultQPS
	}
	if burst <= 0 {
		burst = int(math.Ceil(qps))
		if burst < 1 {
			burst = 1
		}
	}
	nowFn := time.Now
	return &RateLimiter{
		rate:   qps,
		burst:  float64(burst),
		tokens: float64(burst),
		last:   nowFn(),
		now:    nowFn,
	}
}

// QPS returns the configured sustained requests per second.
func (l *RateLimiter) QPS() float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rate
}

// Allow consumes one token immediately if available without blocking.
func (l *RateLimiter) Allow() bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.refillLocked(l.now())
	if l.tokens >= 1.0 {
		l.tokens -= 1.0
		return true
	}
	return false
}

// Wait blocks until a token becomes available or ctx is cancelled.
func (l *RateLimiter) Wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	l.mu.Lock()
	now := l.now()
	l.refillLocked(now)
	if l.tokens >= 1.0 {
		l.tokens -= 1.0
		l.mu.Unlock()
		return nil
	}

	// Reserve one token in advance and compute required sleep duration.
	l.tokens -= 1.0
	deficit := -l.tokens
	waitDur := time.Duration(math.Ceil((deficit / l.rate) * float64(time.Second)))
	l.mu.Unlock()

	if waitDur <= 0 {
		return nil
	}

	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		// Refund the reserved token so cancelled waiters do not starve peers.
		l.mu.Lock()
		l.tokens += 1.0
		if l.tokens > l.burst {
			l.tokens = l.burst
		}
		l.mu.Unlock()
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (l *RateLimiter) refillLocked(now time.Time) {
	if now.After(l.last) {
		elapsed := now.Sub(l.last).Seconds()
		l.tokens += elapsed * l.rate
		if l.tokens > l.burst {
			l.tokens = l.burst
		}
		l.last = now
	}
}

// BackoffConfig controls exponential backoff behavior for HTTP 429 rate-limit responses.
type BackoffConfig struct {
	Initial    time.Duration
	Multiplier float64
	Max        time.Duration
	MaxRetries int
}

// DefaultBackoffConfig returns conservative Quark anti-abuse backoff defaults (30s -> 2m -> 8m, capped at 10m).
func DefaultBackoffConfig() BackoffConfig {
	return BackoffConfig{
		Initial:    30 * time.Second,
		Multiplier: 4.0,
		Max:        10 * time.Minute,
		MaxRetries: 3,
	}
}

// NextDelay computes the backoff delay for a zero-based retry attempt, honoring Retry-After when larger.
func (b BackoffConfig) NextDelay(attempt int, retryAfter time.Duration) time.Duration {
	initial := b.Initial
	if initial <= 0 {
		initial = 30 * time.Second
	}
	mult := b.Multiplier
	if mult < 1.0 {
		mult = 2.0
	}
	maxDelay := b.Max
	if maxDelay <= 0 {
		maxDelay = 10 * time.Minute
	}
	if maxDelay < initial {
		maxDelay = initial
	}

	delay := initial
	if attempt > 0 {
		factor := math.Pow(mult, float64(attempt))
		scaled := float64(initial) * factor
		if scaled >= float64(maxDelay) || math.IsInf(scaled, 1) || math.IsNaN(scaled) {
			delay = maxDelay
		} else {
			delay = time.Duration(scaled)
		}
	}

	if retryAfter > delay {
		delay = retryAfter
	}
	if delay > maxDelay {
		delay = maxDelay
	}
	return delay
}

// SleepBackoff sleeps for d or returns early if ctx is cancelled.
func SleepBackoff(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// ParseRetryAfter parses an HTTP Retry-After header value (either delay-seconds or HTTP-date).
func ParseRetryAfter(headerVal string, now time.Time) time.Duration {
	val := strings.TrimSpace(headerVal)
	if val == "" {
		return 0
	}
	if secs, err := strconv.Atoi(val); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(val); err == nil {
		d := t.Sub(now)
		if d > 0 {
			return d
		}
	}
	return 0
}
