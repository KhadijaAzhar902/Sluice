package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"sluice/gateway/internal/auth"
	"sluice/gateway/internal/cache"
	"sluice/gateway/internal/config"
	"sluice/gateway/internal/metrics"
	"sluice/gateway/internal/mockllm"
	"sluice/gateway/internal/ratelimit"
	"sluice/gateway/internal/usage"
)

type memKeys map[string]*auth.Key

func (m memKeys) Lookup(_ context.Context, hash string) (*auth.Key, error) {
	if k, ok := m[hash]; ok {
		return k, nil
	}
	return nil, auth.ErrNotFound
}

type sink struct {
	mu     sync.Mutex
	events []usage.Event
}

func (s *sink) Publish(e usage.Event)       { s.mu.Lock(); s.events = append(s.events, e); s.mu.Unlock() }
func (s *sink) Close(context.Context) error { return nil }
func (s *sink) last() usage.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.events[len(s.events)-1]
}

// recorder wraps an upstream handler and keeps the request bodies it received.
type recorder struct {
	mu     sync.Mutex
	h      http.Handler
	bodies []string
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	b, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.bodies = append(r.bodies, string(b))
	r.mu.Unlock()
	req.Body = io.NopCloser(bytes.NewReader(b))
	r.h.ServeHTTP(w, req)
}

type env struct {
	t         *testing.T
	gw        *httptest.Server
	primary   *mockllm.Handler
	secondary *mockllm.Handler
	rec       *recorder
	usage     *sink
	keys      memKeys
}

const (
	goodKey  = "sk-sluice-good"
	piiKey   = "sk-sluice-pii"
	limitKey = "sk-sluice-limited"
	smallKey = "sk-sluice-small"
)

func newEnv(t *testing.T, primaryOpts mockllm.Options) *env {
	t.Helper()
	e := &env{t: t, primary: mockllm.New(primaryOpts), secondary: mockllm.New(mockllm.Options{Words: 5, Name: "backup"}), usage: &sink{}}
	e.rec = &recorder{h: e.primary}
	up1 := httptest.NewServer(e.rec)
	up2 := httptest.NewServer(e.secondary)
	t.Cleanup(up1.Close)
	t.Cleanup(up2.Close)

	cfg := &config.Config{
		Providers: map[string]config.Provider{
			"main":   {Type: "anthropic", BaseURL: up1.URL, APIKey: "k", Timeout: 5 * time.Second, MaxIdleConns: 8},
			"backup": {Type: "anthropic", BaseURL: up2.URL, APIKey: "k", Timeout: 5 * time.Second, MaxIdleConns: 8},
		},
		Routes: []config.Route{
			{Alias: "smart", Targets: []config.Target{{Provider: "main", Model: "claude-opus-5-5"}, {Provider: "backup", Model: "claude-sonnet-5-5"}}},
			{Alias: "cached", CacheTTL: time.Minute, Targets: []config.Target{{Provider: "main", Model: "claude-opus-5-5"}}},
			{Alias: "solo", Targets: []config.Target{{Provider: "main", Model: "claude-opus-5-5"}}},
		},
		Prices:    map[string]config.Price{"claude-opus-5-5": {Input: 4, Output: 20}, "claude-sonnet-5-5": {Input: 2, Output: 10}},
		Limits:    config.Limits{DefaultRPM: 1000, DefaultTPM: 1_000_000, MaxBodyBytes: 1 << 20, MaxOutputTokens: 8000},
		Breaker:   config.Breaker{FailureThreshold: 100, Cooldown: time.Second},
		Redaction: config.Redaction{Enabled: true},
	}
	m := metrics.New()
	st, err := BuildState(cfg, m)
	if err != nil {
		t.Fatal(err)
	}
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	e.keys = memKeys{
		auth.Hash(goodKey):         {ID: "k-good", TenantID: "acme"},
		auth.Hash(piiKey):          {ID: "k-pii", TenantID: "acme", RedactPII: true},
		auth.Hash(limitKey):        {ID: "k-lim", TenantID: "acme", RPM: 2, AllowedModels: []string{"smart"}},
		auth.Hash(smallKey):        {ID: "k-small", TenantID: "tiny", MonthlyBudgetMicros: 1},
		auth.Hash("sk-sluice-off"): {ID: "k-off", TenantID: "acme", Disabled: true},
	}
	srv := New(st, Deps{
		Keys: e.keys, Limiter: ratelimit.NewRedis(rdb), Cache: cache.NewRedis(rdb), Usage: e.usage, Metrics: m,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	e.gw = httptest.NewServer(srv.Handler())
	t.Cleanup(e.gw.Close)
	return e
}

func (e *env) post(key, body string, headers ...string) *http.Response {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.gw.URL+"/v1/chat/completions", strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func decode(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func chat(model, text string, extra ...string) string {
	b, _ := json.Marshal(text)
	return `{"model":"` + model + `","messages":[{"role":"system","content":"be brief"},{"role":"user","content":` + string(b) + `}]` + strings.Join(extra, "") + `}`
}

func TestCompletionHappyPath(t *testing.T) {
	e := newEnv(t, mockllm.Options{Words: 6})
	resp := e.post(goodKey, chat("smart", "hello there"))
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Sluice-Provider") != "main" || resp.Header.Get("X-Sluice-Failovers") != "0" || resp.Header.Get("X-Request-Id") == "" ||
		resp.Header.Get("X-Sluice-Cost-Micros") == "0" {
		t.Fatalf("headers %v", resp.Header)
	}
	body := decode(t, resp)
	choice := body["choices"].([]any)[0].(map[string]any)
	msg := choice["message"].(map[string]any)
	if body["object"] != "chat.completion" || body["model"] != "smart" || choice["finish_reason"] != "stop" || len(strings.Fields(msg["content"].(string))) != 6 {
		t.Fatalf("body %v", body)
	}
	ev := e.usage.last()
	if ev.Status != 200 || ev.TenantID != "acme" || ev.Provider != "main" || ev.Model != "claude-opus-5-5" || ev.OutputTokens != 6 || ev.CostMicros == 0 {
		t.Fatalf("usage event %+v", ev)
	}
}

type sseLine struct {
	raw  string
	data map[string]any
}

func readSSE(t *testing.T, r io.Reader) []sseLine {
	t.Helper()
	var out []sseLine
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		raw := strings.TrimPrefix(line, "data: ")
		l := sseLine{raw: raw}
		if raw != "[DONE]" {
			json.Unmarshal([]byte(raw), &l.data)
		}
		out = append(out, l)
	}
	return out
}

func TestStreamingTranslatesToOpenAIChunks(t *testing.T) {
	e := newEnv(t, mockllm.Options{Words: 5})
	resp := e.post(goodKey, chat("smart", "stream please", `,"stream":true,"stream_options":{"include_usage":true}`))
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status %d %v", resp.StatusCode, resp.Header)
	}
	lines := readSSE(t, resp.Body)
	if lines[len(lines)-1].raw != "[DONE]" {
		t.Fatalf("stream did not end with [DONE]: %v", lines[len(lines)-1])
	}
	var text, finish string
	var usageSeen bool
	for _, l := range lines[:len(lines)-1] {
		if l.data["object"] != "chat.completion.chunk" {
			t.Fatalf("bad chunk %s", l.raw)
		}
		if u, ok := l.data["usage"].(map[string]any); ok {
			usageSeen = u["completion_tokens"].(float64) == 5
			continue
		}
		ch := l.data["choices"].([]any)[0].(map[string]any)
		if d, ok := ch["delta"].(map[string]any)["content"].(string); ok {
			text += d
		}
		if f, ok := ch["finish_reason"].(string); ok {
			finish = f
		}
	}
	if len(strings.Fields(text)) != 5 || finish != "stop" || !usageSeen {
		t.Fatalf("text=%q finish=%q usage=%v", text, finish, usageSeen)
	}
	if ev := e.usage.last(); !ev.Stream || ev.OutputTokens != 5 {
		t.Fatalf("event %+v", ev)
	}
}

func TestAuthErrors(t *testing.T) {
	e := newEnv(t, mockllm.Options{})
	for key, code := range map[string]string{"": "missing_api_key", "sk-sluice-wrong": "invalid_api_key", "sk-sluice-off": "invalid_api_key"} {
		resp := e.post(key, chat("smart", "hi"))
		body := decode(t, resp)
		if resp.StatusCode != 401 || body["error"].(map[string]any)["code"] != code {
			t.Errorf("key %q: %d %v", key, resp.StatusCode, body)
		}
	}
	if e.primary.Calls.Load() != 0 {
		t.Fatal("unauthenticated request reached the upstream")
	}
}

func TestRequestValidation(t *testing.T) {
	e := newEnv(t, mockllm.Options{})
	cases := map[string]struct {
		body   string
		key    string
		status int
	}{
		"unknown model":   {chat("nope", "hi"), goodKey, 404},
		"not allowed":     {chat("solo", "hi"), limitKey, 403},
		"bad json":        {`{"model":`, goodKey, 400},
		"no messages":     {`{"model":"smart","messages":[]}`, goodKey, 400},
		"image part":      {`{"model":"smart","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}]}`, goodKey, 400},
		"too many tokens": {chat("smart", "hi", `,"max_tokens":99999`), goodKey, 400},
		"bad role":        {`{"model":"smart","messages":[{"role":"tool","content":"x"}]}`, goodKey, 400},
	}
	for name, c := range cases {
		if resp := e.post(c.key, c.body); resp.StatusCode != c.status {
			t.Errorf("%s: status %d, want %d", name, resp.StatusCode, c.status)
		}
	}
	if e.primary.Calls.Load() != 0 {
		t.Fatal("invalid request reached the upstream")
	}
}

func TestRateLimitAndBudget(t *testing.T) {
	e := newEnv(t, mockllm.Options{Words: 3})
	for i := range 2 {
		if resp := e.post(limitKey, chat("smart", "hi")); resp.StatusCode != 200 {
			t.Fatalf("request %d: %d", i, resp.StatusCode)
		}
	}
	resp := e.post(limitKey, chat("smart", "hi"))
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("third request: %d %v", resp.StatusCode, resp.Header)
	}
	// Budget of one micro-dollar: the first request spends it, the next is refused.
	if resp := e.post(smallKey, chat("smart", "hi")); resp.StatusCode != 200 {
		t.Fatalf("first budget request: %d", resp.StatusCode)
	}
	resp = e.post(smallKey, chat("smart", "hi"))
	if resp.StatusCode != 402 {
		t.Fatalf("over budget: %d", resp.StatusCode)
	}
}

func TestFailoverOnUpstreamOutage(t *testing.T) {
	e := newEnv(t, mockllm.Options{ErrorRate: 1})
	resp := e.post(goodKey, chat("smart", "hi"))
	if resp.StatusCode != 200 || resp.Header.Get("X-Sluice-Provider") != "backup" || resp.Header.Get("X-Sluice-Failovers") != "1" {
		t.Fatalf("status %d headers %v", resp.StatusCode, resp.Header)
	}
	if ev := e.usage.last(); ev.Failovers != 1 || ev.Model != "claude-sonnet-5-5" {
		t.Fatalf("event %+v", ev)
	}
	// A route with no other target reports the outage.
	if resp := e.post(goodKey, chat("solo", "hi")); resp.StatusCode != 503 {
		t.Fatalf("solo route: %d", resp.StatusCode)
	}
}

func TestRefusalIsNotFailedOver(t *testing.T) {
	e := newEnv(t, mockllm.Options{})
	resp := e.post(goodKey, chat("smart", "[[refuse]] please"))
	body := decode(t, resp)
	choice := body["choices"].([]any)[0].(map[string]any)
	if resp.StatusCode != 200 || choice["finish_reason"] != "content_filter" {
		t.Fatalf("%d %v", resp.StatusCode, body)
	}
	if e.secondary.Calls.Load() != 0 {
		t.Fatal("refusal was retried on another model")
	}
}

func TestCacheServesRepeatsForFree(t *testing.T) {
	e := newEnv(t, mockllm.Options{Words: 4})
	first := e.post(goodKey, chat("cached", "what is a gateway"))
	if first.Header.Get("X-Sluice-Cache") != "miss" {
		t.Fatalf("first: %v", first.Header)
	}
	second := e.post(goodKey, chat("cached", "what is a gateway"))
	body := decode(t, second)
	if second.Header.Get("X-Sluice-Cache") != "hit" || e.primary.Calls.Load() != 1 {
		t.Fatalf("second: %v calls=%d", second.Header, e.primary.Calls.Load())
	}
	if body["usage"].(map[string]any)["total_tokens"].(float64) != 0 {
		t.Fatalf("cache hit should bill nothing: %v", body["usage"])
	}
	if ev := e.usage.last(); !ev.CacheHit || ev.CostMicros != 0 {
		t.Fatalf("event %+v", ev)
	}
	// Streaming requests are served from the cache too.
	s := e.post(goodKey, chat("cached", "what is a gateway", `,"stream":true`))
	if s.Header.Get("X-Sluice-Cache") != "hit" || readSSE(t, s.Body)[0].data["choices"] == nil {
		t.Fatal("stream cache hit failed")
	}
	// The client can opt out.
	e.post(goodKey, chat("cached", "what is a gateway"), "X-Sluice-Cache", "off")
	if e.primary.Calls.Load() != 2 {
		t.Fatal("X-Sluice-Cache: off did not bypass the cache")
	}
}

func TestRedactionHidesPIIFromUpstreamAndRestoresIt(t *testing.T) {
	e := newEnv(t, mockllm.Options{})
	resp := e.post(piiKey, chat("smart", "[[echo]] contact jane@corp.example or 4111-1111-1111-1111"))
	body := decode(t, resp)
	content := body["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string)
	if !strings.Contains(content, "jane@corp.example") || !strings.Contains(content, "4111-1111-1111-1111") {
		t.Fatalf("answer not restored: %q", content)
	}
	sent := e.rec.bodies[0]
	if strings.Contains(sent, "jane@corp.example") || strings.Contains(sent, "4111") || !strings.Contains(sent, "[EMAIL_1]") {
		t.Fatalf("upstream saw PII: %s", sent)
	}
	if ev := e.usage.last(); ev.Redactions != 2 {
		t.Fatalf("event %+v", ev)
	}
	// Streamed answers are restored too.
	s := e.post(piiKey, chat("smart", "[[echo]] mail jane@corp.example", `,"stream":true`))
	var text string
	for _, l := range readSSE(t, s.Body) {
		if ch, ok := l.data["choices"].([]any); ok && len(ch) > 0 {
			if d, ok := ch[0].(map[string]any)["delta"].(map[string]any)["content"].(string); ok {
				text += d
			}
		}
	}
	if !strings.Contains(text, "jane@corp.example") {
		t.Fatalf("stream not restored: %q", text)
	}
}

func TestStreamCutMidwayReportsError(t *testing.T) {
	e := newEnv(t, mockllm.Options{Words: 10})
	resp := e.post(goodKey, chat("solo", "[[cut]]", `,"stream":true`))
	lines := readSSE(t, resp.Body)
	var sawErr bool
	for _, l := range lines {
		if _, ok := l.data["error"]; ok {
			sawErr = true
		}
	}
	if !sawErr || lines[len(lines)-1].raw != "[DONE]" {
		t.Fatalf("lines: %v", lines)
	}
	if ev := e.usage.last(); ev.Status != 502 {
		t.Fatalf("event %+v", ev)
	}
}

func TestModelsHealthAndMetrics(t *testing.T) {
	e := newEnv(t, mockllm.Options{})
	req, _ := http.NewRequest(http.MethodGet, e.gw.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+limitKey)
	resp, _ := http.DefaultClient.Do(req)
	body := decode(t, resp)
	if data := body["data"].([]any); len(data) != 1 || data[0].(map[string]any)["id"] != "smart" {
		t.Fatalf("models %v", body)
	}
	for _, path := range []string{"/healthz", "/readyz"} {
		r, _ := http.Get(e.gw.URL + path)
		if r.StatusCode != 200 {
			t.Fatalf("%s: %d", path, r.StatusCode)
		}
		r.Body.Close()
	}
	e.post(goodKey, chat("smart", "hi"))
	r, _ := http.Get(e.gw.URL + "/metrics")
	raw, _ := io.ReadAll(r.Body)
	r.Body.Close()
	for _, want := range []string{`sluice_requests_total{route="smart",status="200"} 1`, "sluice_upstream_duration_seconds", "sluice_breaker_state"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("metrics missing %q", want)
		}
	}
}
