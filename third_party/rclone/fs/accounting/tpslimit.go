package accounting

import (
	"context"

	"github.com/rclone/rclone/fs"
	"golang.org/x/time/rate"
)

var (
	tpsBucket *rate.Limiter // for limiting number of http transactions per second
)

type tpsLimiterContextKey struct{}

// TPSLimiter is a connection-scoped transaction limiter. Keeping the limiter
// in the context avoids rclone's process-global TPS bucket mixing remotes.
type TPSLimiter struct {
	limiter *rate.Limiter
}

// NewTPSLimiter creates a transaction limiter for one rclone connection.
func NewTPSLimiter(qps float64, burst int) *TPSLimiter {
	if qps <= 0 {
		return nil
	}
	if burst < 1 {
		burst = 1
	}
	return &TPSLimiter{limiter: rate.NewLimiter(rate.Limit(qps), burst)}
}

// SetLimit updates the transaction rate of an existing connection limiter.
func (l *TPSLimiter) SetLimit(qps float64, burst int) {
	if l == nil || l.limiter == nil || qps <= 0 {
		return
	}
	if burst < 1 {
		burst = 1
	}
	l.limiter.SetLimit(rate.Limit(qps))
	l.limiter.SetBurst(burst)
}

// WithTPSLimiter adds a connection-scoped transaction limiter to ctx.
func WithTPSLimiter(ctx context.Context, limiter *TPSLimiter) context.Context {
	if limiter == nil || limiter.limiter == nil {
		return ctx
	}
	return context.WithValue(ctx, tpsLimiterContextKey{}, limiter)
}

// StartLimitTPS starts the token bucket for transactions per second
// limiting if necessary
func StartLimitTPS(ctx context.Context) {
	ci := fs.GetConfig(ctx)
	if ci.TPSLimit > 0 {
		tpsBurst := max(ci.TPSLimitBurst, 1)
		tpsBucket = rate.NewLimiter(rate.Limit(ci.TPSLimit), tpsBurst)
		fs.Infof(nil, "Starting transaction limiter: max %g transactions/s with burst %d", ci.TPSLimit, tpsBurst)
	}
}

// LimitTPS limits the number of transactions per second if enabled.
// It should be called once per transaction.
func LimitTPS(ctx context.Context) {
	if limiter, ok := ctx.Value(tpsLimiterContextKey{}).(*TPSLimiter); ok && limiter != nil && limiter.limiter != nil {
		if err := limiter.limiter.Wait(ctx); err != nil && err != context.Canceled {
			fs.Errorf(nil, "HTTP token bucket error: %v", err)
		}
		return
	}
	if tpsBucket != nil {
		tbErr := tpsBucket.Wait(ctx)
		if tbErr != nil && tbErr != context.Canceled {
			fs.Errorf(nil, "HTTP token bucket error: %v", tbErr)
		}
	}
}
