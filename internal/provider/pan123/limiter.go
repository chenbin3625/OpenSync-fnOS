package pan123

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// tokenBucket implements a lightweight, dependency-free token bucket limiter.
type tokenBucket struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

func newTokenBucket(rate float64) *tokenBucket {
	if rate <= 0 {
		return nil
	}
	burst := math.Ceil(rate)
	if burst < 1 {
		burst = 1
	}
	return &tokenBucket{
		rate:   rate,
		burst:  burst,
		tokens: burst,
		last:   time.Now(),
	}
}

func (tb *tokenBucket) Wait(ctx context.Context) error {
	if tb == nil || tb.rate <= 0 {
		return ctx.Err()
	}
	for {
		tb.mu.Lock()
		now := time.Now()
		elapsed := now.Sub(tb.last).Seconds()
		if elapsed > 0 {
			tb.tokens += elapsed * tb.rate
			if tb.tokens > tb.burst {
				tb.tokens = tb.burst
			}
			tb.last = now
		}
		if tb.tokens >= 1 {
			tb.tokens -= 1
			tb.mu.Unlock()
			return nil
		}
		waitSec := (1 - tb.tokens) / tb.rate
		tb.mu.Unlock()

		waitDur := time.Duration(waitSec * float64(time.Second))
		if waitDur < 5*time.Millisecond {
			waitDur = 5 * time.Millisecond
		}
		if err := sleepContext(ctx, waitDur); err != nil {
			return err
		}
	}
}

// endpointLimiter enforces per-endpoint rate limits plus an optional global
// TPS override supplied by user configuration.
type endpointLimiter struct {
	global    *tokenBucket
	globalTPS float64
	pacer     *provider.AdaptivePacer
	defaults  map[string]float64
	fallback  float64

	mu      sync.Mutex
	buckets map[string]*tokenBucket
}

const (
	defaultPan123BaseQPS = 3.0
	downloadEndpoint     = "download"
)

func newEndpointLimiter(globalTPS float64, defaults map[string]float64, fallback float64, pacer *provider.AdaptivePacer) *endpointLimiter {
	var g *tokenBucket
	if pacer == nil && globalTPS > 0 {
		g = newTokenBucket(globalTPS)
	}
	return &endpointLimiter{
		global:    g,
		globalTPS: globalTPS,
		pacer:     pacer,
		defaults:  defaults,
		fallback:  fallback,
		buckets:   make(map[string]*tokenBucket),
	}
}

func (el *endpointLimiter) effectiveEndpointRate(endpoint string) float64 {
	rate := el.fallback
	if el.defaults != nil {
		if r, ok := el.defaults[endpoint]; ok {
			rate = r
		}
	}
	if rate <= 0 {
		return 0
	}
	if el.globalTPS <= 0 {
		return rate
	}
	// Scale per-endpoint rate proportionally relative to the default 3.0 QPS so
	// stricter write endpoints (e.g. 2.0 QPS for create/move/trash) remain
	// protected under the default global QPS while explicit high overrides scale cleanly.
	scale := el.globalTPS / defaultPan123BaseQPS
	scaled := rate * scale
	if scaled > el.globalTPS {
		scaled = el.globalTPS
	}
	return scaled
}

func (el *endpointLimiter) Wait(ctx context.Context, endpoint string) error {
	if err := ctx.Err(); err != nil || el == nil {
		return err
	}
	rate := el.effectiveEndpointRate(endpoint)
	if rate > 0 {
		el.mu.Lock()
		b, ok := el.buckets[endpoint]
		if !ok {
			b = newTokenBucket(rate)
			el.buckets[endpoint] = b
		}
		el.mu.Unlock()
		if err := b.Wait(ctx); err != nil {
			return err
		}
	}
	if el.pacer != nil {
		return el.pacer.Wait(ctx)
	}
	return el.global.Wait(ctx)
}

func sleepContext(ctx context.Context, d time.Duration) error {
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

func retryBackoff(attempt int, retryAfterHeader string) time.Duration {
	return retryBackoffDuration(attempt, parseRetryAfter(retryAfterHeader))
}

func retryBackoffDuration(attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		if retryAfter > 30*time.Second {
			retryAfter = 30 * time.Second
		}
		return provider.JitterDuration(retryAfter)
	}
	if attempt < 0 {
		attempt = 0
	}
	d := 500 * time.Millisecond << attempt
	if d > 8*time.Second {
		d = 8 * time.Second
	}
	return provider.JitterDuration(d)
}

// handleRateLimit returns nil when the caller can make another attempt.
func handleRateLimit(ctx context.Context, pacer *provider.AdaptivePacer, attempt int, retry bool, retryAfter time.Duration, message string) error {
	delay := max(retryAfter, retryBackoffDuration(attempt, retryAfter), pacer.OnRateLimit(retryAfter))
	if err := ctx.Err(); err != nil {
		return err
	}
	if retry {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > delay {
			return sleepContext(ctx, delay)
		}
	}
	if retryAfter <= 0 {
		retryAfter = delay
	}
	return &provider.RateLimitError{RetryAfter: retryAfter, Message: message}
}

func parseRetryAfter(raw string) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if secs, err := strconv.ParseUint(s, 10, 64); err == nil && secs > 0 {
		return time.Duration(min(secs, uint64(math.MaxInt64/time.Second))) * time.Second
	}
	if t, err := http.ParseTime(s); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func isRetryableHTTPStatus(status int) bool {
	return status == http.StatusRequestTimeout ||
		status == http.StatusTooManyRequests ||
		(status >= 500 && status <= 511)
}
