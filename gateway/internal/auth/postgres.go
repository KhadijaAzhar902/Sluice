package auth

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresStore reads keys from the control plane's database. The schema is owned by
// the control plane's migrations (tenants and api_keys tables).
type PostgresStore struct {
	pool *pgxpool.Pool
}

// NewPostgresStore connects a small pool to the database.
func NewPostgresStore(ctx context.Context, url string) (*PostgresStore, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	if cfg.MaxConns > 8 {
		cfg.MaxConns = 8 // lookups are cached, a few connections are plenty
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &PostgresStore{pool: pool}, nil
}

// Ping checks the connection, for readiness.
func (s *PostgresStore) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Close releases the pool.
func (s *PostgresStore) Close() { s.pool.Close() }

const lookupSQL = `
SELECT k.id::text, k.tenant_id::text, k.name,
       COALESCE(k.rpm, t.rpm, 0), COALESCE(k.tpm, t.tpm, 0),
       COALESCE(t.monthly_budget_micros, 0),
       COALESCE(k.allowed_models, '{}'::text[]),
       t.redact_pii,
       (k.revoked_at IS NOT NULL OR t.disabled)
FROM api_keys k
JOIN tenants t ON t.id = k.tenant_id
WHERE k.key_hash = $1`

// Lookup implements Store.
func (s *PostgresStore) Lookup(ctx context.Context, hash string) (*Key, error) {
	var k Key
	err := s.pool.QueryRow(ctx, lookupSQL, hash).Scan(
		&k.ID, &k.TenantID, &k.Name, &k.RPM, &k.TPM, &k.MonthlyBudgetMicros,
		&k.AllowedModels, &k.RedactPII, &k.Disabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &k, nil
}
