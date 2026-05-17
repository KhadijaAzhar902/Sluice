package auth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGenerateAndHash(t *testing.T) {
	a, _ := Generate()
	b, _ := Generate()
	if !strings.HasPrefix(a, Prefix) || len(a) != len(Prefix)+32 || a == b {
		t.Fatalf("keys %q %q", a, b)
	}
	if len(Hash(a)) != 64 || Hash(a) == Hash(b) {
		t.Fatal("bad hash")
	}
}

func TestFromHeader(t *testing.T) {
	for in, want := range map[string]string{"Bearer abc": "abc", "bearer  abc ": "abc", "Basic abc": "", "abc": ""} {
		if got := FromHeader(in); got != want {
			t.Errorf("FromHeader(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStaticStore(t *testing.T) {
	p := filepath.Join(t.TempDir(), "keys.yaml")
	os.WriteFile(p, []byte(`
keys:
  - key: sk-sluice-dev
    tenant: acme
    rpm: 5
    monthly_budget_usd: 2.5
    allowed_models: [smart]
`), 0o600)
	s, err := LoadStatic(p)
	if err != nil {
		t.Fatal(err)
	}
	k, err := s.Lookup(context.Background(), Hash("sk-sluice-dev"))
	if err != nil || k.TenantID != "acme" || k.RPM != 5 || k.MonthlyBudgetMicros != 2_500_000 {
		t.Fatalf("k=%+v err=%v", k, err)
	}
	if !k.Allows("smart") || k.Allows("fast") {
		t.Fatal("allowed models not enforced")
	}
	if _, err := s.Lookup(context.Background(), Hash("other")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

type countingStore struct {
	calls atomic.Int32
	delay time.Duration
}

func (c *countingStore) Lookup(_ context.Context, hash string) (*Key, error) {
	c.calls.Add(1)
	time.Sleep(c.delay)
	if hash == "good" {
		return &Key{ID: "k1"}, nil
	}
	return nil, ErrNotFound
}

func TestCachedStoreCachesAndCollapses(t *testing.T) {
	inner := &countingStore{delay: 20 * time.Millisecond}
	c := NewCachedStore(inner, time.Minute, time.Minute, 100)
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if k, err := c.Lookup(context.Background(), "good"); err != nil || k.ID != "k1" {
				t.Error(k, err)
			}
		}()
	}
	wg.Wait()
	if n := inner.calls.Load(); n != 1 {
		t.Fatalf("inner called %d times, want 1", n)
	}
	c.Lookup(context.Background(), "bad")
	c.Lookup(context.Background(), "bad")
	if n := inner.calls.Load(); n != 2 {
		t.Fatalf("negative result not cached: %d calls", n)
	}
	c.Invalidate("good")
	c.Lookup(context.Background(), "good")
	if n := inner.calls.Load(); n != 3 {
		t.Fatalf("invalidate did not force a reload: %d calls", n)
	}
}

func TestCachedStoreExpiresAndBounds(t *testing.T) {
	inner := &countingStore{}
	c := NewCachedStore(inner, time.Second, time.Second, 4)
	now := time.Unix(0, 0)
	c.now = func() time.Time { return now }
	c.Lookup(context.Background(), "good")
	now = now.Add(2 * time.Second)
	c.Lookup(context.Background(), "good")
	if inner.calls.Load() != 2 {
		t.Fatal("expired entry was served")
	}
	for i := range 20 {
		c.Lookup(context.Background(), string(rune('a'+i)))
	}
	if len(c.entries) > 4 {
		t.Fatalf("cache grew to %d entries", len(c.entries))
	}
}
