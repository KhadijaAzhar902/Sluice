// Package ratelimit enforces per-key request and token rates and per-tenant monthly
// budgets. The Redis implementation is shared by every gateway instance; the local
// one is for a single instance without Redis.
package ratelimit

import (
	"context"
	"time"
)

// Reason says which limit rejected a request.
type Reason int

const (
	OK Reason = iota
	RequestRate
	TokenRate
	Budget
)

func (r Reason) String() string {
	return [...]string{"ok", "requests_per_minute", "tokens_per_minute", "monthly_budget"}[r]
}

// Limits for one request: the key's own (or default) rates and its tenant's budget.
type Limits struct {
	KeyID        string
	TenantID     string
	RPM          int
	TPM          int
	BudgetMicros int64 // 0 = no budget
}

// Decision is the outcome of Admit.
type Decision struct {
	Reason     Reason
	RetryAfter time.Duration
	Remaining  int // requests left in the current burst
}

// Allowed reports whether the request may proceed.
func (d Decision) Allowed() bool { return d.Reason == OK }

// Limiter admits requests before they are sent upstream and is charged for the tokens
// and cost afterwards. Token and budget limits are therefore checked against what was
// already used, so a single request can overshoot them; the request rate is exact.
type Limiter interface {
	Admit(ctx context.Context, l Limits) (Decision, error)
	Charge(ctx context.Context, l Limits, tokens int, costMicros int64) error
}

// window returns the current minute and month keys for a time.
func window(now time.Time) (minute int64, month string) {
	now = now.UTC()
	return now.Unix() / 60, now.Format("200601")
}

// untilNextMinute is how long a token-rate rejection should wait.
func untilNextMinute(now time.Time) time.Duration {
	return time.Duration(60-now.Unix()%60) * time.Second
}

// untilNextMonth is how long a budget rejection should wait.
func untilNextMonth(now time.Time) time.Duration {
	now = now.UTC()
	first := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	return first.Sub(now)
}
