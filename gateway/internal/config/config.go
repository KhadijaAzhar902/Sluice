// Package config loads the gateway configuration from a YAML file with environment overrides.
package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the whole gateway configuration.
type Config struct {
	Listen      string              `yaml:"listen"`
	RedisURL    string              `yaml:"redis_url"`
	DatabaseURL string              `yaml:"database_url"`
	KeysFile    string              `yaml:"keys_file"`
	Providers   map[string]Provider `yaml:"providers"`
	Routes      []Route             `yaml:"routes"`
	Prices      map[string]Price    `yaml:"prices"`
	Limits      Limits              `yaml:"limits"`
	Breaker     Breaker             `yaml:"breaker"`
	Redaction   Redaction           `yaml:"redaction"`
	Server      Server              `yaml:"server"`
}

// Provider describes one upstream.
type Provider struct {
	Type      string        `yaml:"type"` // anthropic | openai
	BaseURL   string        `yaml:"base_url"`
	APIKey    string        `yaml:"api_key"`
	APIKeyEnv string        `yaml:"api_key_env"`
	Timeout   time.Duration `yaml:"timeout"`
	// MaxIdleConns caps pooled connections to this upstream.
	MaxIdleConns int `yaml:"max_idle_conns"`
}

// Key returns the API key, reading the environment variable if one is named.
func (p Provider) Key() string {
	if p.APIKeyEnv != "" {
		return os.Getenv(p.APIKeyEnv)
	}
	return p.APIKey
}

// Target is one upstream model a route can send to.
type Target struct {
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
}

// Route maps a public model alias to an ordered list of targets. The first healthy
// target answers; later targets are used only on technical failures.
type Route struct {
	Alias    string        `yaml:"alias"`
	Targets  []Target      `yaml:"targets"`
	CacheTTL time.Duration `yaml:"cache_ttl"`
}

// Price is USD per million tokens.
type Price struct {
	Input  float64 `yaml:"input"`
	Output float64 `yaml:"output"`
}

// Limits are defaults for keys that do not set their own.
type Limits struct {
	DefaultRPM      int   `yaml:"default_rpm"`
	DefaultTPM      int   `yaml:"default_tpm"`
	RedisFailOpen   bool  `yaml:"redis_fail_open"`
	MaxBodyBytes    int64 `yaml:"max_body_bytes"`
	MaxOutputTokens int   `yaml:"max_output_tokens"`
}

// Breaker configures the per-target circuit breaker.
type Breaker struct {
	FailureThreshold int           `yaml:"failure_threshold"`
	Cooldown         time.Duration `yaml:"cooldown"`
}

// Redaction configures PII masking of prompts before they leave the gateway.
type Redaction struct {
	Enabled bool     `yaml:"enabled"`
	Kinds   []string `yaml:"kinds"` // email, phone, card, ssn, ipv4; empty means all
}

// Server holds HTTP server timeouts.
type Server struct {
	ReadHeaderTimeout time.Duration `yaml:"read_header_timeout"`
	ShutdownTimeout   time.Duration `yaml:"shutdown_timeout"`
}

// Load reads the YAML file at path (if non-empty), applies defaults and environment
// overrides, and validates the result.
func Load(path string) (*Config, error) {
	cfg := &Config{}
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config: %w", err)
		}
		if err := yaml.Unmarshal(raw, cfg); err != nil {
			return nil, fmt.Errorf("parse config: %w", err)
		}
	}
	cfg.applyEnv()
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) applyEnv() {
	if v := os.Getenv("SLUICE_LISTEN"); v != "" {
		c.Listen = v
	}
	if v := os.Getenv("SLUICE_REDIS_URL"); v != "" {
		c.RedisURL = v
	}
	if v := os.Getenv("SLUICE_DATABASE_URL"); v != "" {
		c.DatabaseURL = v
	}
	if v := os.Getenv("SLUICE_KEYS_FILE"); v != "" {
		c.KeysFile = v
	}
}

func (c *Config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if c.Limits.DefaultRPM == 0 {
		c.Limits.DefaultRPM = 600
	}
	if c.Limits.DefaultTPM == 0 {
		c.Limits.DefaultTPM = 1_000_000
	}
	if c.Limits.MaxBodyBytes == 0 {
		c.Limits.MaxBodyBytes = 4 << 20
	}
	if c.Limits.MaxOutputTokens == 0 {
		c.Limits.MaxOutputTokens = 16_000
	}
	if c.Breaker.FailureThreshold == 0 {
		c.Breaker.FailureThreshold = 5
	}
	if c.Breaker.Cooldown == 0 {
		c.Breaker.Cooldown = 30 * time.Second
	}
	if c.Server.ReadHeaderTimeout == 0 {
		c.Server.ReadHeaderTimeout = 10 * time.Second
	}
	if c.Server.ShutdownTimeout == 0 {
		c.Server.ShutdownTimeout = 30 * time.Second
	}
	for name, p := range c.Providers {
		if p.Timeout == 0 {
			p.Timeout = 120 * time.Second
		}
		if p.MaxIdleConns == 0 {
			p.MaxIdleConns = 256
		}
		p.BaseURL = strings.TrimRight(p.BaseURL, "/")
		c.Providers[name] = p
	}
}

// Validate checks that routes point at known providers and aliases are unique.
func (c *Config) Validate() error {
	var errs []error
	for name, p := range c.Providers {
		switch p.Type {
		case "anthropic", "openai":
		default:
			errs = append(errs, fmt.Errorf("provider %q: unknown type %q (want anthropic or openai)", name, p.Type))
		}
		if p.BaseURL == "" {
			errs = append(errs, fmt.Errorf("provider %q: base_url is required", name))
		}
	}
	seen := map[string]bool{}
	for _, r := range c.Routes {
		if r.Alias == "" {
			errs = append(errs, errors.New("route without alias"))
			continue
		}
		if seen[r.Alias] {
			errs = append(errs, fmt.Errorf("route %q defined twice", r.Alias))
		}
		seen[r.Alias] = true
		if len(r.Targets) == 0 {
			errs = append(errs, fmt.Errorf("route %q has no targets", r.Alias))
		}
		for _, t := range r.Targets {
			if _, ok := c.Providers[t.Provider]; !ok {
				errs = append(errs, fmt.Errorf("route %q: unknown provider %q", r.Alias, t.Provider))
			}
			if t.Model == "" {
				errs = append(errs, fmt.Errorf("route %q: target without model", r.Alias))
			}
		}
	}
	return errors.Join(errs...)
}

// Cost returns the cost in micro-dollars (1e-6 USD) of the given token counts on model.
// Unknown models cost zero.
func (c *Config) Cost(model string, in, out int) int64 {
	p, ok := c.Prices[model]
	if !ok {
		return 0
	}
	// price is USD per 1M tokens, so tokens * price is micro-dollars.
	return int64(float64(in)*p.Input + float64(out)*p.Output + 0.5)
}
