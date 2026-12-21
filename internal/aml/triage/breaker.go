package triage

import (
	"sync"
	"time"
)

// Breaker is a circuit breaker over model calls. After Threshold failures
// in a row it opens and refuses calls for Cooldown; then it lets one trial
// call through (half-open): success closes it, failure opens it again.
type Breaker struct {
	Threshold int
	Cooldown  time.Duration
	Now       func() time.Time

	mu        sync.Mutex
	failures  int
	openUntil time.Time
	trial     bool
}

// Allow reports whether a call may go ahead now.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failures < b.threshold() {
		return true
	}
	if b.now().Before(b.openUntil) || b.trial {
		return false
	}
	b.trial = true
	return true
}

// Success records a call that worked and closes the breaker.
func (b *Breaker) Success() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures, b.trial = 0, false
}

// Failure records a call that failed; at the threshold the breaker opens.
func (b *Breaker) Failure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures++
	b.trial = false
	if b.failures >= b.threshold() {
		b.openUntil = b.now().Add(b.Cooldown)
	}
}

// abort gives back a trial call that was allowed but never made.
func (b *Breaker) abort() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.trial = false
}

// Open reports whether the breaker is refusing calls.
func (b *Breaker) Open() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failures >= b.threshold() && (b.now().Before(b.openUntil) || b.trial)
}

func (b *Breaker) threshold() int {
	if b.Threshold < 1 {
		return 1
	}
	return b.Threshold
}

func (b *Breaker) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}
