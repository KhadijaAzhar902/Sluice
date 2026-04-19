package auth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
