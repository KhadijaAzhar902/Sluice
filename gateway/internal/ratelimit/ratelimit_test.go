package ratelimit

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type clocked interface {
	Limiter
	setNow(func() time.Time)
}

func (r *Redis) setNow(f func() time.Time) { r.now = f }
func (m *Local) setNow(f func() time.Time) { m.now = f }

func limiters(t *testing.T) map[string]clocked {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })
	return map[string]clocked{"redis": NewRedis(rdb), "local": NewLocal()}
}

func TestRequestRateAllowsBurstThenSpacing(t *testing.T) {
	for name, l := range limiters(t) {
		now := time.Date(2030, 4, 10, 12, 0, 0, 0, time.UTC)
		l.setNow(func() time.Time { return now })
		lim := Limits{KeyID: "k", TenantID: "t", RPM: 60} // one per second, burst 60
		for i := range 60 {
			d, err := l.Admit(context.Background(), lim)
			if err != nil || !d.Allowed() {
				t.Fatalf("%s: request %d refused: %+v %v", name, i, d, err)
			}
		}
		d, _ := l.Admit(context.Background(), lim)
		if d.Reason != RequestRate || d.RetryAfter <= 0 || d.RetryAfter > time.Second {
			t.Fatalf("%s: 61st request: %+v", name, d)
		}
		now = now.Add(time.Second)
		if d, _ := l.Admit(context.Background(), lim); !d.Allowed() {
			t.Fatalf("%s: one interval later should be allowed: %+v", name, d)
		}
	}
}

func TestTokenRateUsesChargedTokens(t *testing.T) {
	for name, l := range limiters(t) {
		now := time.Date(2030, 4, 10, 12, 0, 30, 0, time.UTC)
		l.setNow(func() time.Time { return now })
		lim := Limits{KeyID: "k", TenantID: "t", RPM: 1000, TPM: 100}
		l.Admit(context.Background(), lim)
		if err := l.Charge(context.Background(), lim, 150, 0); err != nil {
			t.Fatal(err)
		}
		d, _ := l.Admit(context.Background(), lim)
		if d.Reason != TokenRate || d.RetryAfter != 30*time.Second {
			t.Fatalf("%s: %+v", name, d)
		}
		now = now.Add(31 * time.Second) // next minute window
		if d, _ := l.Admit(context.Background(), lim); !d.Allowed() {
			t.Fatalf("%s: new minute should reset tokens: %+v", name, d)
		}
	}
}

func TestBudgetIsPerTenantPerMonth(t *testing.T) {
	for name, l := range limiters(t) {
		now := time.Date(2030, 4, 30, 23, 0, 0, 0, time.UTC)
		l.setNow(func() time.Time { return now })
		a := Limits{KeyID: "k1", TenantID: "acme", RPM: 100, BudgetMicros: 1000}
		b := Limits{KeyID: "k2", TenantID: "acme", RPM: 100, BudgetMicros: 1000}
		l.Charge(context.Background(), a, 10, 1000)
		d, _ := l.Admit(context.Background(), b)
		if d.Reason != Budget || d.RetryAfter != time.Hour {
			t.Fatalf("%s: other key of same tenant: %+v", name, d)
		}
		other := Limits{KeyID: "k3", TenantID: "globex", RPM: 100, BudgetMicros: 1000}
		if d, _ := l.Admit(context.Background(), other); !d.Allowed() {
			t.Fatalf("%s: other tenant blocked: %+v", name, d)
		}
		now = now.Add(2 * time.Hour) // May
		if d, _ := l.Admit(context.Background(), b); !d.Allowed() {
			t.Fatalf("%s: new month should reset spend: %+v", name, d)
		}
	}
}

func TestRedisSpent(t *testing.T) {
	mr := miniredis.RunT(t)
	r := NewRedis(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	r.Charge(context.Background(), Limits{KeyID: "k", TenantID: "acme"}, 5, 1234)
	if got, err := r.Spent(context.Background(), "acme"); err != nil || got != 1234 {
		t.Fatalf("spent = %d, %v", got, err)
	}
}

func TestVeryHighRateToleratesOutOfOrderTimestamps(t *testing.T) {
	// Concurrent requests read the clock before their script runs, so Redis can see
	// a later timestamp first. Found by load testing with a 100M requests/min key.
	for name, l := range limiters(t) {
		base := time.Date(2030, 4, 10, 12, 0, 0, 0, time.UTC)
		lim := Limits{KeyID: "k", TenantID: "t", RPM: 100_000_000}
		for i, offset := range []time.Duration{5 * time.Microsecond, 1 * time.Microsecond, 3 * time.Microsecond, 0} {
			now := base.Add(offset)
			l.setNow(func() time.Time { return now })
			d, err := l.Admit(context.Background(), lim)
			if err != nil || !d.Allowed() || d.Remaining < 0 {
				t.Fatalf("%s: request %d refused or bad remaining: %+v %v", name, i, d, err)
			}
		}
	}
}
