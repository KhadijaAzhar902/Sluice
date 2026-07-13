// Package server is the gateway's HTTP layer: an OpenAI-compatible chat completions
// endpoint in front of the router, with authentication, limits, redaction, caching,
// usage events and metrics.
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"sluice/gateway/internal/auth"
	"sluice/gateway/internal/cache"
	"sluice/gateway/internal/config"
	"sluice/gateway/internal/core"
	"sluice/gateway/internal/metrics"
	"sluice/gateway/internal/provider"
	"sluice/gateway/internal/ratelimit"
	"sluice/gateway/internal/redact"
	"sluice/gateway/internal/router"
	"sluice/gateway/internal/usage"
)

// State is everything derived from the config file. It is swapped atomically when
// the file changes.
type State struct {
	Config   *config.Config
	Router   *router.Router
	Redactor *redact.Redactor // nil when redaction is disabled
}

// BuildState constructs providers, routes and the redactor from cfg.
func BuildState(cfg *config.Config, m *metrics.Registry) (*State, error) {
	providers := map[string]core.Provider{}
	for name, p := range cfg.Providers {
		switch p.Type {
		case "anthropic":
			providers[name] = provider.NewAnthropic(name, p.BaseURL, p.Key(), p.Timeout, p.MaxIdleConns)
		case "openai":
			providers[name] = provider.NewOpenAI(name, p.BaseURL, p.Key(), p.Timeout, p.MaxIdleConns)
		}
	}
	rt, err := router.New(cfg, providers, m)
	if err != nil {
		return nil, err
	}
	st := &State{Config: cfg, Router: rt}
	if cfg.Redaction.Enabled {
		if st.Redactor, err = redact.New(cfg.Redaction.Kinds); err != nil {
			return nil, err
		}
	}
	return st, nil
}

// Deps are the long-lived collaborators of the server.
type Deps struct {
	Keys     auth.Store
	Limiter  ratelimit.Limiter
	FailOpen bool        // admit requests when the limiter's backend is unavailable
	Cache    cache.Cache // nil disables caching
	Usage    usage.Sink
	Metrics  *metrics.Registry
	Log      *slog.Logger
	Ready    func(ctx context.Context) error // extra readiness checks (Redis, database)
}

// Server serves the gateway API.
type Server struct {
	Deps
	state atomic.Pointer[State]
}

// New returns a server with an initial state.
func New(st *State, d Deps) *Server {
	if d.Usage == nil {
		d.Usage = usage.Discard{}
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	s := &Server{Deps: d}
	s.state.Store(st)
	return s
}

// SetState swaps in a new configuration (hot reload).
func (s *Server) SetState(st *State) { s.state.Store(st) }

// State returns the current configuration.
func (s *Server) State() *State { return s.state.Load() }

// Handler returns the HTTP handler with all routes and middleware.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.chat)
	mux.HandleFunc("GET /v1/models", s.models)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("GET /readyz", s.ready)
	mux.Handle("GET /metrics", promhttp.HandlerFor(s.Metrics.Reg, promhttp.HandlerOpts{}))
	return s.middleware(mux)
}

type ctxKey int

const requestIDKey ctxKey = 0

func newID() string {
	var b [12]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// RequestID returns the request id stored in ctx.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey).(string)
	return id
}

// statusWriter records the status for the access log. Unwrap lets
// http.ResponseController reach the underlying writer's Flush.
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		id := r.Header.Get("X-Request-Id")
		if id == "" || len(id) > 128 {
			id = newID()
		}
		w.Header().Set("X-Request-Id", id)
		sw := &statusWriter{ResponseWriter: w}
		ctx := context.WithValue(r.Context(), requestIDKey, id)
		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					panic(rec)
				}
				s.Log.Error("panic", "request_id", id, "panic", fmt.Sprint(rec), "stack", string(debug.Stack()))
				if sw.status == 0 {
					writeError(sw, http.StatusInternalServerError, "server_error", "internal_error", "internal error")
				}
			}
			if r.URL.Path != "/healthz" && r.URL.Path != "/metrics" {
				s.Log.Info("request", "request_id", id, "method", r.Method, "path", r.URL.Path,
					"status", sw.status, "bytes", sw.bytes, "duration_ms", time.Since(start).Milliseconds())
			}
		}()
		next.ServeHTTP(sw, r.WithContext(ctx))
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, typ, code, msg string) {
	var e apiError
	e.Error.Message, e.Error.Type, e.Error.Code = msg, typ, code
	writeJSON(w, status, e)
}

func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) *auth.Key {
	raw := auth.FromHeader(r.Header.Get("Authorization"))
	if raw == "" {
		raw = r.Header.Get("x-api-key")
	}
	if raw == "" {
		writeError(w, http.StatusUnauthorized, "invalid_request_error", "missing_api_key", "missing API key (use Authorization: Bearer sk-sluice-...)")
		return nil
	}
	key, err := s.Keys.Lookup(r.Context(), auth.Hash(raw))
	if err != nil && err != auth.ErrNotFound {
		s.Log.Error("key lookup failed", "request_id", RequestID(r.Context()), "err", err)
		writeError(w, http.StatusServiceUnavailable, "server_error", "auth_unavailable", "key store unavailable, try again")
		return nil
	}
	if key == nil || key.Disabled {
		writeError(w, http.StatusUnauthorized, "invalid_request_error", "invalid_api_key", "invalid or revoked API key")
		return nil
	}
	return key
}

func (s *Server) models(w http.ResponseWriter, r *http.Request) {
	key := s.authenticate(w, r)
	if key == nil {
		return
	}
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	out := struct {
		Object string  `json:"object"`
		Data   []model `json:"data"`
	}{Object: "list", Data: []model{}}
	for _, a := range s.State().Router.Aliases() {
		if key.Allows(a) {
			out.Data = append(out.Data, model{ID: a, Object: "model", OwnedBy: "sluice"})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	body := map[string]any{"status": "ready", "breakers": s.State().Router.BreakerStates()}
	status := http.StatusOK
	if s.Ready != nil {
		if err := s.Ready(ctx); err != nil {
			status = http.StatusServiceUnavailable
			body["status"] = "not ready"
			body["error"] = err.Error()
		}
	}
	writeJSON(w, status, body)
}
