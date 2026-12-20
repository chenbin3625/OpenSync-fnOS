package provider

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultPacerCooldownBase = 2 * time.Second
	defaultPacerCooldownMax  = 2 * time.Minute
	defaultPacerMinQPS       = 0.2
	defaultPacerRecoveryStep = 10
	unlimitedFallbackQPS     = 2.0
	unlimitedRecoverCeiling  = 8.0
)

// MaxInlineRetryAfter bounds the cooldown a request or sync run waits through.
const MaxInlineRetryAfter = 5 * time.Second

// ParseRetryAfter accepts HTTP delay-seconds and HTTP-date values.
func ParseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil {
		return time.Duration(min(seconds, uint64(math.MaxInt64/int64(time.Second)))) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(0, at.Sub(now))
	}
	return 0
}

// RateLimitRetryAfter extracts the hint from a classified error.
func RateLimitRetryAfter(err error) time.Duration {
	var limited *RateLimitError
	if errors.As(err, &limited) {
		return limited.RetryAfter
	}
	return 0
}

type rateLimitFeedback struct {
	error
	pacer *AdaptivePacer
}

func (e *rateLimitFeedback) Unwrap() error { return e.error }

// RecordRateLimit counts a throttled request on this pacer. Return its result
// so other layers can pass the same error through without counting it again.
func (p *AdaptivePacer) RecordRateLimit(err error) error {
	if p == nil || !errors.Is(err, ErrRateLimited) {
		return err
	}
	var feedback *rateLimitFeedback
	if errors.As(err, &feedback) && feedback.pacer == p {
		return err
	}
	p.OnRateLimit(RateLimitRetryAfter(err))
	return &rateLimitFeedback{error: err, pacer: p}
}

// PacerProvider is optionally implemented by Backend instances that are backed
// by a shared account-level AdaptivePacer.
type PacerProvider interface {
	Pacer() *AdaptivePacer
}

// AdaptivePacer provides shared QPS pacing,
// cross-goroutine 429 cooldown synchronization, AIMD rate adaptation, and
// optional concurrent transfer slot limiting.
type AdaptivePacer struct {
	unlimited       atomic.Bool
	cooldownUntilNS atomic.Int64

	mu             sync.Mutex
	baseQPS        float64
	currentQPS     float64
	burst          float64
	tokens         float64
	last           time.Time
	cooldownUntil  time.Time
	consecutive429 int
	consecutiveOK  int
	nowFn          func() time.Time
	jitterFn       func(time.Duration) time.Duration

	slotCh chan struct{}
}

// NewAdaptivePacer creates an account-level pacer.
// baseQPS <= 0 disables fixed QPS throttling under normal operation while still
// coordinating global cooldown and AIMD backoff whenever 429 responses occur.
// maxTransferSlots <= 0 disables transfer slot limiting.
func NewAdaptivePacer(baseQPS float64, maxTransferSlots int) *AdaptivePacer {
	if baseQPS < 0 {
		baseQPS = 0
	}
	burst := computeBurst(baseQPS)
	var slotCh chan struct{}
	if maxTransferSlots > 0 {
		slotCh = make(chan struct{}, maxTransferSlots)
	}
	nowFn := time.Now
	p := &AdaptivePacer{
		baseQPS:    baseQPS,
		currentQPS: baseQPS,
		burst:      burst,
		tokens:     burst,
		last:       nowFn(),
		nowFn:      nowFn,
		jitterFn:   JitterDuration,
		slotCh:     slotCh,
	}
	p.unlimited.Store(baseQPS <= 0)
	return p
}

func (p *AdaptivePacer) syncAtomicsLocked() {
	p.unlimited.Store(p.currentQPS <= 0 && p.consecutive429 == 0)
	if p.cooldownUntil.IsZero() {
		p.cooldownUntilNS.Store(0)
	} else {
		p.cooldownUntilNS.Store(p.cooldownUntil.UnixNano())
	}
}

func computeBurst(qps float64) float64 {
	if qps <= 0 {
		return 0
	}
	b := math.Ceil(qps)
	if b < 1 {
		b = 1
	}
	return b
}

// JitterDuration adds a small random jitter (0..25%) to d to prevent
// synchronized thundering-herd retries across concurrent workers.
func JitterDuration(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	extraMax := d / 4
	if extraMax <= 0 {
		return d
	}
	extra := time.Duration(rand.Int64N(int64(extraMax) + 1))
	return d + min(extra, time.Duration(math.MaxInt64)-d)
}

// UpdateBaseQPS dynamically updates the configured sustained QPS limit.
func (p *AdaptivePacer) UpdateBaseQPS(qps float64) {
	if p == nil {
		return
	}
	if qps < 0 {
		qps = 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.baseQPS == qps {
		return
	}
	p.baseQPS = qps
	if qps == 0 {
		if p.consecutive429 == 0 {
			p.currentQPS = 0
			p.burst = 0
			p.tokens = 0
		}
		p.syncAtomicsLocked()
		return
	}
	if p.currentQPS <= 0 || p.currentQPS > qps || p.consecutive429 == 0 {
		p.currentQPS = qps
	}
	p.burst = computeBurst(p.currentQPS)
	if p.tokens > p.burst {
		p.tokens = p.burst
	}
	p.last = p.nowFn()
	p.syncAtomicsLocked()
}

// BaseQPS returns the configured baseline QPS.
func (p *AdaptivePacer) BaseQPS() float64 {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.baseQPS
}

// CurrentQPS returns the effective QPS after AIMD adaptation (0 means unlimited).
func (p *AdaptivePacer) CurrentQPS() float64 {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.currentQPS
}

// ConsecutiveRateLimits returns how many consecutive 429 events have occurred
// since the last successful request.
func (p *AdaptivePacer) ConsecutiveRateLimits() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.consecutive429
}

// CooldownRemaining returns the remaining global cooldown duration (>= 0).
func (p *AdaptivePacer) CooldownRemaining() time.Duration {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	now := p.nowFn()
	until := p.cooldownUntil
	p.mu.Unlock()
	if until.After(now) {
		return until.Sub(now)
	}
	return 0
}

// EffectiveConcurrency scales down requested concurrency while the remote is
// actively experiencing rate limiting.
func (p *AdaptivePacer) EffectiveConcurrency(requested int) int {
	if requested <= 1 || p == nil {
		return max(requested, 1)
	}
	p.mu.Lock()
	c429 := p.consecutive429
	base := p.baseQPS
	cur := p.currentQPS
	p.mu.Unlock()

	if c429 > 0 {
		return 1
	}
	if base > 0 && cur > 0 && cur < base*0.75 {
		scaled := int(math.Floor(float64(requested) * (cur / base)))
		if scaled < 1 {
			scaled = 1
		}
		return scaled
	}
	return requested
}

// AcquireTransferSlot acquires an account-level transfer concurrency slot if configured.
func (p *AdaptivePacer) AcquireTransferSlot(ctx context.Context) error {
	if p == nil || p.slotCh == nil {
		return ctx.Err()
	}
	select {
	case p.slotCh <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ReleaseTransferSlot releases a previously acquired transfer concurrency slot.
func (p *AdaptivePacer) ReleaseTransferSlot() {
	if p == nil || p.slotCh == nil {
		return
	}
	select {
	case <-p.slotCh:
	default:
	}
}

// Wait blocks until any global 429 cooldown has elapsed and a rate-limit token
// is available, or until ctx is cancelled.
func (p *AdaptivePacer) Wait(ctx context.Context) error {
	if p == nil {
		return ctx.Err()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if p.unlimited.Load() {
			cd := p.cooldownUntilNS.Load()
			if cd == 0 || time.Now().UnixNano() >= cd {
				return nil
			}
		}

		p.mu.Lock()
		now := p.nowFn()
		if p.cooldownUntil.After(now) {
			sleepDur := p.cooldownUntil.Sub(now)
			p.mu.Unlock()
			if sleepDur > MaxInlineRetryAfter {
				return &rateLimitFeedback{error: &RateLimitError{RetryAfter: sleepDur}, pacer: p}
			}
			if err := sleepPacer(ctx, sleepDur); err != nil {
				return err
			}
			continue
		}

		if p.currentQPS <= 0 {
			p.mu.Unlock()
			return nil
		}

		p.refillLocked(now)
		if p.tokens >= 1.0 {
			p.tokens -= 1.0
			p.mu.Unlock()
			return nil
		}

		// Reserve one token in advance to preserve FIFO fairness.
		p.tokens -= 1.0
		deficit := -p.tokens
		waitDur := time.Duration(math.Ceil((deficit / p.currentQPS) * float64(time.Second)))
		cooldown := p.cooldownUntil
		p.mu.Unlock()

		if waitDur <= 0 {
			return nil
		}
		if err := sleepPacer(ctx, waitDur); err != nil {
			p.mu.Lock()
			if p.currentQPS > 0 && p.cooldownUntil.Equal(cooldown) {
				p.tokens += 1.0
				if p.tokens > p.burst {
					p.tokens = p.burst
				}
			}
			p.mu.Unlock()
			return err
		}

		// Re-check whether a peer goroutine triggered a global cooldown while we waited.
		p.mu.Lock()
		newCooldown := !p.cooldownUntil.Equal(cooldown)
		p.mu.Unlock()
		if !newCooldown {
			return nil
		}
	}
}

func (p *AdaptivePacer) refillLocked(now time.Time) {
	if now.After(p.last) {
		elapsed := now.Sub(p.last).Seconds()
		p.tokens += elapsed * p.currentQPS
		if p.tokens > p.burst {
			p.tokens = p.burst
		}
		p.last = now
	}
}

// OnRateLimit records a 429 / throttling response from any goroutine sharing
// this remote, halving currentQPS (AIMD) and advancing the global cooldownUntil
// deadline with random jitter. Returns the applied cooldown duration.
func (p *AdaptivePacer) OnRateLimit(retryAfter time.Duration) time.Duration {
	if p == nil {
		return retryAfter
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.nowFn()
	p.consecutive429++
	p.consecutiveOK = 0

	// AIMD multiplicative decrease.
	if p.currentQPS > 0 {
		minQ := defaultPacerMinQPS
		if p.baseQPS > 0 && p.baseQPS*0.1 > minQ {
			minQ = p.baseQPS * 0.1
		}
		if p.baseQPS > 0 && minQ > p.baseQPS {
			minQ = p.baseQPS
		}
		nextQ := p.currentQPS * 0.5
		if nextQ < minQ {
			nextQ = minQ
		}
		p.currentQPS = nextQ
	} else {
		p.currentQPS = unlimitedFallbackQPS
	}
	p.burst = computeBurst(p.currentQPS)
	p.tokens = 0
	p.last = now

	// Exponential cooldown respecting explicit Retry-After.
	shift := p.consecutive429 - 1
	if shift > 6 {
		shift = 6
	}
	delay := defaultPacerCooldownBase << shift
	if delay > defaultPacerCooldownMax {
		delay = defaultPacerCooldownMax
	}
	if retryAfter > delay {
		delay = retryAfter
	}
	if p.jitterFn != nil {
		delay = p.jitterFn(delay)
	}

	deadline := now.Add(delay)
	if deadline.After(p.cooldownUntil) {
		p.cooldownUntil = deadline
	}
	p.syncAtomicsLocked()
	return delay
}

// OnSuccess records a successful remote call, resetting consecutive 429 count
// and gradually recovering currentQPS toward baseQPS via AIMD additive increase.
func (p *AdaptivePacer) OnSuccess() {
	if p == nil || p.unlimited.Load() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	p.consecutive429 = 0
	if p.currentQPS <= 0 || (p.baseQPS > 0 && p.currentQPS >= p.baseQPS) {
		p.syncAtomicsLocked()
		return
	}
	p.consecutiveOK++
	if p.consecutiveOK < defaultPacerRecoveryStep {
		return
	}
	p.consecutiveOK = 0

	step := p.currentQPS * 0.15
	if step < 0.2 {
		step = 0.2
	}
	nextQ := p.currentQPS + step
	if p.baseQPS > 0 {
		if nextQ >= p.baseQPS {
			nextQ = p.baseQPS
		}
		p.currentQPS = nextQ
		p.burst = computeBurst(p.currentQPS)
	} else {
		if nextQ >= unlimitedRecoverCeiling {
			p.currentQPS = 0
			p.burst = 0
			p.tokens = 0
		} else {
			p.currentQPS = nextQ
			p.burst = computeBurst(p.currentQPS)
		}
	}
	p.syncAtomicsLocked()
}

func sleepPacer(ctx context.Context, d time.Duration) error {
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
