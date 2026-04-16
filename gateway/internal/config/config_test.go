package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "sluice.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const sample = `
listen: ":9000"
providers:
  anthropic:
    type: anthropic
    base_url: https://api.anthropic.com/
    api_key_env: TEST_SLUICE_KEY
    timeout: 45s
routes:
  - alias: smart
    targets:
      - {provider: anthropic, model: claude-opus-5-5}
      - {provider: anthropic, model: claude-sonnet-5-5}
breaker:
  cooldown: 5s
`

func TestLoadParsesDurationsAndDefaults(t *testing.T) {
	t.Setenv("TEST_SLUICE_KEY", "secret")
	cfg, err := Load(write(t, sample))
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Providers["anthropic"]
	if p.Timeout != 45*time.Second || p.BaseURL != "https://api.anthropic.com" || p.Key() != "secret" {
		t.Fatalf("provider = %+v", p)
	}
	if cfg.Breaker.Cooldown != 5*time.Second {
		t.Fatalf("durations not parsed: %+v", cfg.Breaker)
	}
	if cfg.Breaker.FailureThreshold != 5 {
		t.Fatalf("defaults not applied: %+v", cfg.Breaker)
	}
}

func TestEnvOverridesFile(t *testing.T) {
	t.Setenv("SLUICE_LISTEN", ":7777")
	cfg, err := Load(write(t, sample))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":7777" {
		t.Fatalf("listen = %q", cfg.Listen)
	}
}

func TestValidateReportsEveryProblem(t *testing.T) {
	_, err := Load(write(t, `
providers:
  x: {type: grpc, base_url: ""}
routes:
  - alias: a
    targets: [{provider: missing, model: m}]
  - alias: a
    targets: []
`))
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{"unknown type", "base_url is required", "unknown provider", "defined twice", "no targets"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}
