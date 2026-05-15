package auth

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestPostgresStoreAgainstMigratedSchema checks the contract between this query and
// the control plane's Alembic migrations. It runs when SLUICE_TEST_DATABASE_URL points
// at a database migrated with `alembic upgrade head` (CI does this).
func TestPostgresStoreAgainstMigratedSchema(t *testing.T) {
	url := os.Getenv("SLUICE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("SLUICE_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`DELETE FROM tenants WHERE name LIKE 'gotest-%'`)
	t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM tenants WHERE name LIKE 'gotest-%'`) })

	exec(`INSERT INTO tenants (id, name, rpm, tpm, monthly_budget_micros, redact_pii)
	      VALUES ('11111111-1111-1111-1111-111111111111', 'gotest-acme', 100, 5000, 2500000, true)`)
	exec(`INSERT INTO api_keys (id, tenant_id, name, prefix, key_hash, rpm, allowed_models)
	      VALUES ('22222222-2222-2222-2222-222222222222', '11111111-1111-1111-1111-111111111111',
	              'backend', 'sk-sluice-abc', $1, 7, ARRAY['smart','fast'])`, Hash("sk-sluice-gotest-1"))
	exec(`INSERT INTO api_keys (id, tenant_id, name, prefix, key_hash, revoked_at)
	      VALUES ('33333333-3333-3333-3333-333333333333', '11111111-1111-1111-1111-111111111111',
	              'old', 'sk-sluice-old', $1, now())`, Hash("sk-sluice-gotest-2"))

	store, err := NewPostgresStore(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	k, err := store.Lookup(ctx, Hash("sk-sluice-gotest-1"))
	if err != nil {
		t.Fatal(err)
	}
	want := Key{ID: "22222222-2222-2222-2222-222222222222", TenantID: "11111111-1111-1111-1111-111111111111",
		Name: "backend", RPM: 7, TPM: 5000, MonthlyBudgetMicros: 2_500_000, RedactPII: true}
	if k.ID != want.ID || k.TenantID != want.TenantID || k.RPM != 7 || k.TPM != 5000 ||
		k.MonthlyBudgetMicros != want.MonthlyBudgetMicros || !k.RedactPII || k.Disabled || len(k.AllowedModels) != 2 {
		t.Fatalf("got %+v", k)
	}
	if old, err := store.Lookup(ctx, Hash("sk-sluice-gotest-2")); err != nil || !old.Disabled {
		t.Fatalf("revoked key: %+v %v", old, err)
	}
	if _, err := store.Lookup(ctx, Hash("nope")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown key: %v", err)
	}
	exec(`UPDATE tenants SET disabled = true WHERE name = 'gotest-acme'`)
	if k, _ := store.Lookup(ctx, Hash("sk-sluice-gotest-1")); !k.Disabled {
		t.Fatal("disabled tenant must disable its keys")
	}
}
