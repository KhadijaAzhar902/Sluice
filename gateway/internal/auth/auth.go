// Package auth resolves API keys to tenants and their limits. Keys are never stored:
// only the SHA-256 of the key is looked up.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/big"
	"slices"
	"strings"
)

// Prefix starts every gateway key, which makes leaked keys easy to scan for.
const Prefix = "sk-sluice-"

// ErrNotFound means the key does not exist (or is malformed).
var ErrNotFound = errors.New("api key not found")

// Key is what the gateway knows about an API key and its tenant.
type Key struct {
	ID                  string
	TenantID            string
	Name                string
	RPM                 int   // requests per minute, 0 = gateway default
	TPM                 int   // tokens per minute, 0 = gateway default
	MonthlyBudgetMicros int64 // tenant spend cap in micro-dollars, 0 = none
	AllowedModels       []string
	RedactPII           bool
	Disabled            bool
}

// Allows reports whether the key may use the model alias.
func (k *Key) Allows(alias string) bool {
	return len(k.AllowedModels) == 0 || slices.Contains(k.AllowedModels, alias)
}

// Store looks up keys by hash.
type Store interface {
	Lookup(ctx context.Context, hash string) (*Key, error)
}

// Hash returns the hex SHA-256 of a key, the form stored in the database.
func Hash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// FromHeader extracts a key from an Authorization header ("Bearer <key>") or returns "".
func FromHeader(h string) string {
	scheme, token, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// Generate returns a new random key with 190 bits of entropy.
func Generate() (string, error) {
	var b strings.Builder
	b.WriteString(Prefix)
	max := big.NewInt(int64(len(alphabet)))
	for range 32 {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		b.WriteByte(alphabet[n.Int64()])
	}
	return b.String(), nil
}
