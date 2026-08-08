package ratelimit

import (
	"context"
	"sync"
	"time"
)

// Local is an in-memory Limiter with the same semantics as Redis, for a single
// gateway instance. Limits are not shared between instances.
type Local struct {
	mu     sync.Mutex
	now    func() time.Time
	tat    map[string]time.Time
	tokens map[string]tokenWindow // by key id
	spend  map[string]spendWindow // by tenant id
}

type tokenWindow struct {
	minute int64
	n      int
}

type spendWindow struct {
	month string
	n     int64
}

// NewLocal returns an empty in-memory limiter.
func NewLocal() *Local {
	return &Local{now: time.Now, tat: map[string]time.Time{}, tokens: map[string]tokenWindow{}, spend: map[string]spendWindow{}}
}

// Admit implements Limiter.
func (m *Local) Admit(_ context.Context, l Limits) (Decision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	minute, month := window(now)
	if s := m.spend[l.TenantID]; l.BudgetMicros > 0 && s.month == month && s.n >= l.BudgetMicros {
		return Decision{Reason: Budget, RetryAfter: untilNextMonth(now)}, nil
	}
	if w := m.tokens[l.KeyID]; l.TPM > 0 && w.minute == minute && w.n >= l.TPM {
		return Decision{Reason: TokenRate, RetryAfter: untilNextMinute(now)}, nil
	}
	rpm := max(l.RPM, 1)
	interval := max(time.Minute/time.Duration(rpm), time.Nanosecond)
	tolerance := interval * time.Duration(rpm)
	tat := m.tat[l.KeyID]
	if tat.Before(now) {
		tat = now
	}
	newTAT := tat.Add(interval)
	if allowAt := newTAT.Add(-tolerance); now.Before(allowAt) {
		return Decision{Reason: RequestRate, RetryAfter: allowAt.Sub(now)}, nil
	}
	m.tat[l.KeyID] = newTAT
	if len(m.tat) > 100_000 {
		for k, t := range m.tat {
			if t.Before(now) {
				delete(m.tat, k) // fully recovered: same as no entry
			}
		}
	}
	return Decision{Remaining: max(int(now.Add(tolerance).Sub(newTAT)/interval), 0)}, nil
}

// Charge implements Limiter.
func (m *Local) Charge(_ context.Context, l Limits, tokens int, costMicros int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	minute, month := window(m.now())
	w := m.tokens[l.KeyID]
	if w.minute != minute {
		w = tokenWindow{minute: minute}
	}
	w.n += tokens
	m.tokens[l.KeyID] = w
	s := m.spend[l.TenantID]
	if s.month != month {
		s = spendWindow{month: month}
	}
	s.n += costMicros
	m.spend[l.TenantID] = s
	return nil
}
