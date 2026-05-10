// Package cache stores complete answers in Redis keyed by a hash of the request, so
// identical requests (same tenant, model alias, prompt and parameters) are answered
// without calling the upstream.
package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"sluice/gateway/internal/core"
)

// Cache is a response cache.
type Cache interface {
	Get(ctx context.Context, key string) (*core.Response, bool, error)
	Set(ctx context.Context, key string, resp *core.Response, ttl time.Duration) error
}

// Key returns the cache key for a request. The tenant is part of the key: tenants
// never see each other's answers.
func Key(tenant, alias string, req *core.Request) string {
	h := sha256.New()
	w := func(s string) {
		h.Write([]byte(strconv.Itoa(len(s))))
		h.Write([]byte{':'})
		h.Write([]byte(s))
	}
	w(tenant)
	w(alias)
	w(req.System)
	w(strconv.Itoa(req.MaxTokens))
	if req.Temperature != nil {
		w(strconv.FormatFloat(*req.Temperature, 'g', -1, 64))
	} else {
		w("-")
	}
	for _, m := range req.Messages {
		w(string(m.Role))
		w(m.Content)
	}
	return "sluice:cache:" + hex.EncodeToString(h.Sum(nil))
}

// Cacheable reports whether an answer may be stored: only complete answers, never
// refusals or truncated ones.
func Cacheable(r *core.Response) bool { return r.StopReason == core.StopEnd }

// Redis is a Cache in Redis.
type Redis struct{ rdb *redis.Client }

// NewRedis returns a Redis cache.
func NewRedis(rdb *redis.Client) *Redis { return &Redis{rdb: rdb} }

type stored struct {
	ID    string `json:"id"`
	Model string `json:"model"`
	Text  string `json:"text"`
	In    int    `json:"in"`
	Out   int    `json:"out"`
}

// Get implements Cache.
func (c *Redis) Get(ctx context.Context, key string) (*core.Response, bool, error) {
	raw, err := c.rdb.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var s stored
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, false, err
	}
	return &core.Response{ID: s.ID, Model: s.Model, Text: s.Text, StopReason: core.StopEnd,
		Usage: core.Usage{InputTokens: s.In, OutputTokens: s.Out}}, true, nil
}

// Set implements Cache.
func (c *Redis) Set(ctx context.Context, key string, r *core.Response, ttl time.Duration) error {
	raw, err := json.Marshal(stored{ID: r.ID, Model: r.Model, Text: r.Text, In: r.Usage.InputTokens, Out: r.Usage.OutputTokens})
	if err != nil {
		return err
	}
	return c.rdb.Set(ctx, key, raw, ttl).Err()
}
