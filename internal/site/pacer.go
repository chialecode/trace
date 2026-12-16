package site

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"io"
	"sync"
	"time"
)

// PacerOptions configures a reusable serial API request pacer with optional
// cryptographically random jitter and injectable clock/sleep hooks for tests.
type PacerOptions struct {
	MinInterval time.Duration                                    // <=0 disables pacing
	JitterMax   time.Duration                                    // <=0 disables jitter
	JitterFunc  func(maxJitter time.Duration) time.Duration      // optional custom jitter source; clamped to [0, maxJitter]
	Entropy     io.Reader                                        // defaults to crypto/rand.Reader
	Now         func() time.Time                                 // defaults to time.Now
	Sleep       func(ctx context.Context, d time.Duration) error // defaults to ContextSleep
}

// Pacer coordinates minimum spacing and bounded random jitter between outbound
// API requests. All methods are safe for concurrent use and never hold the
// pacer mutex while sleeping.
type Pacer struct {
	mu          sync.Mutex
	minInterval time.Duration
	jitterMax   time.Duration
	lastReqAt   time.Time
	jitterFunc  func(maxJitter time.Duration) time.Duration
	entropy     io.Reader
	nowFn       func() time.Time
	sleepFn     func(ctx context.Context, d time.Duration) error
}

// NewPacer constructs a Pacer with normalized non-negative intervals and
// standard library defaults for entropy, clock, and context-aware sleep.
func NewPacer(opts PacerOptions) *Pacer {
	minInterval := opts.MinInterval
	if minInterval < 0 {
		minInterval = 0
	}
	jitterMax := opts.JitterMax
	if jitterMax < 0 {
		jitterMax = 0
	}
	ent := opts.Entropy
	if ent == nil {
		ent = rand.Reader
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = ContextSleep
	}
	return &Pacer{
		minInterval: minInterval,
		jitterMax:   jitterMax,
		jitterFunc:  opts.JitterFunc,
		entropy:     ent,
		nowFn:       nowFn,
		sleepFn:     sleepFn,
	}
}

// ContextSleep waits for duration d or returns ctx.Err() if ctx is canceled first.
func ContextSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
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

// Set updates the minimum request interval and random jitter upper bound live.
// Negative durations are clamped to 0.
func (p *Pacer) Set(minInterval, jitterMax time.Duration) {
	if p == nil {
		return
	}
	if minInterval < 0 {
		minInterval = 0
	}
	if jitterMax < 0 {
		jitterMax = 0
	}
	p.mu.Lock()
	p.minInterval = minInterval
	p.jitterMax = jitterMax
	p.mu.Unlock()
}

// Pacing returns the current minimum request interval and random jitter upper bound.
func (p *Pacer) Pacing() (time.Duration, time.Duration) {
	if p == nil {
		return 0, 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.minInterval, p.jitterMax
}

// RandomDuration draws a bounded duration in [0, maxDur] from the pacer's entropy source.
// Returns 0 when maxDur <= 0 or the entropy source cannot supply 8 bytes.
func (p *Pacer) RandomDuration(maxDur time.Duration) time.Duration {
	if p == nil || maxDur <= 0 {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.randomDurationLocked(maxDur)
}

func (p *Pacer) randomDurationLocked(maxDur time.Duration) time.Duration {
	if maxDur <= 0 {
		return 0
	}
	ent := p.entropy
	if ent == nil {
		ent = rand.Reader
	}
	var b [8]byte
	if _, err := io.ReadFull(ent, b[:]); err != nil {
		return 0
	}
	v := binary.LittleEndian.Uint64(b[:])
	maxNs := uint64(maxDur.Nanoseconds()) + 1
	return time.Duration(v % maxNs)
}

func (p *Pacer) nextJitterLocked(maxJitter time.Duration) time.Duration {
	if maxJitter <= 0 {
		return 0
	}
	var jitter time.Duration
	if p.jitterFunc != nil {
		jitter = p.jitterFunc(maxJitter)
	} else {
		jitter = p.randomDurationLocked(maxJitter)
	}
	if jitter < 0 {
		return 0
	}
	if jitter > maxJitter {
		return maxJitter
	}
	return jitter
}

// Wait enforces the pacer's configured minimum interval plus bounded jitter
// since the previous completed request. When pacing is disabled (minInterval <= 0),
// Wait returns nil immediately without updating the last-request timestamp.
func (p *Pacer) Wait(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	minInterval := p.minInterval
	return p.waitLocked(ctx, minInterval)
}

// WaitWithMinInterval enforces a caller-supplied effective minimum interval
// (such as dynamic rate-limit slowdown) paired with the pacer's configured jitter.
func (p *Pacer) WaitWithMinInterval(ctx context.Context, minInterval time.Duration) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	return p.waitLocked(ctx, minInterval)
}

func (p *Pacer) waitLocked(ctx context.Context, minInterval time.Duration) error {
	if minInterval <= 0 {
		p.mu.Unlock()
		return nil
	}
	nowFn := p.nowFn
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := p.sleepFn
	if sleepFn == nil {
		sleepFn = ContextSleep
	}
	now := nowFn()
	var wait time.Duration
	if !p.lastReqAt.IsZero() {
		target := p.lastReqAt.Add(minInterval + p.nextJitterLocked(p.jitterMax))
		if target.After(now) {
			wait = target.Sub(now)
		}
	}
	p.mu.Unlock()

	if wait > 0 {
		if err := sleepFn(ctx, wait); err != nil {
			return err
		}
	}

	p.mu.Lock()
	p.lastReqAt = nowFn()
	p.mu.Unlock()
	return nil
}
