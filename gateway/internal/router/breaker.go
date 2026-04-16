package router

import (
	"sync"
	"time"
)

// State of a circuit breaker.
type State int

const (
	Closed State = iota
	HalfOpen
	Open
)

func (s State) String() string {
	return [...]string{"closed", "half-open", "open"}[s]
}

// Breaker is a consecutive-failure circuit breaker. After threshold failures in a row
// it opens and rejects calls for cooldown; then it lets one probe through (half-open).
// A successful probe closes it, a failed one opens it again.
type Breaker struct {
	mu        sync.Mutex
	threshold int
	cooldown  time.Duration
	now       func() time.Time
	state     State
	failures  int
	openUntil time.Time
	probing   bool
	onChange  func(State)
}

// NewBreaker returns a closed breaker.
func NewBreaker(threshold int, cooldown time.Duration, onChange func(State)) *Breaker {
	if onChange == nil {
		onChange = func(State) {}
	}
	return &Breaker{threshold: threshold, cooldown: cooldown, now: time.Now, onChange: onChange}
}

func (b *Breaker) set(s State) {
	if b.state != s {
		b.state = s
		b.onChange(s)
	}
}

// Allow reports whether a call may proceed. In half-open state only one caller at a
// time is let through.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case Closed:
		return true
	case Open:
		if b.now().Before(b.openUntil) {
			return false
		}
		b.set(HalfOpen)
		fallthrough
	default: // HalfOpen
		if b.probing {
			return false
		}
		b.probing = true
		return true
	}
}

// Success records a successful call.
func (b *Breaker) Success() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures = 0
	b.probing = false
	b.set(Closed)
}

// Failure records a technical failure.
func (b *Breaker) Failure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.probing = false
	b.failures++
	if b.state == HalfOpen || b.failures >= b.threshold {
		b.openUntil = b.now().Add(b.cooldown)
		b.set(Open)
	}
}

// Release gives back a half-open probe slot without judging the upstream (used when
// the caller went away or the error was the client's fault).
func (b *Breaker) Release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.probing = false
}

// State returns the current state.
func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}
