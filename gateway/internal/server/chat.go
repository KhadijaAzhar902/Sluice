package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"sluice/gateway/internal/auth"
	"sluice/gateway/internal/cache"
	"sluice/gateway/internal/core"
	"sluice/gateway/internal/ratelimit"
	"sluice/gateway/internal/redact"
	"sluice/gateway/internal/router"
	"sluice/gateway/internal/usage"
)

// call carries one request through the pipeline and becomes its usage event.
type call struct {
	start   time.Time
	key     *auth.Key
	limits  ratelimit.Limits
	route   *router.Route
	ev      usage.Event
	session *redact.Session
}

func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	st := s.State()
	c := &call{start: time.Now()}
	c.ev = usage.Event{RequestID: RequestID(r.Context()), Time: c.start}
	s.Metrics.InFlight.Inc()
	defer s.Metrics.InFlight.Dec()

	key := s.authenticate(w, r)
	if key == nil {
		return
	}
	c.key = key
	c.ev.TenantID, c.ev.KeyID = key.TenantID, key.ID

	var body chatRequest
	r.Body = http.MaxBytesReader(w, r.Body, st.Config.Limits.MaxBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			s.fail(w, c, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "request body too large")
			return
		}
		s.fail(w, c, http.StatusBadRequest, "invalid_request_error", "invalid_json", "invalid JSON: "+err.Error())
		return
	}
	c.ev.Route = body.Model
	req, err := body.toCore(st.Config.Limits.MaxOutputTokens)
	if err != nil {
		s.fail(w, c, http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
		return
	}
	route, ok := st.Router.Route(body.Model)
	if !ok {
		s.fail(w, c, http.StatusNotFound, "invalid_request_error", "model_not_found", fmt.Sprintf("model %q does not exist; see GET /v1/models", body.Model))
		return
	}
	if !key.Allows(body.Model) {
		s.fail(w, c, http.StatusForbidden, "invalid_request_error", "model_not_allowed", fmt.Sprintf("this key may not use model %q", body.Model))
		return
	}
	c.route = route

	if !s.admit(w, r.Context(), c, st) {
		return
	}

	if st.Redactor != nil && key.RedactPII {
		c.session = st.Redactor.Session()
		req.System = c.session.Mask(req.System)
		for i := range req.Messages {
			req.Messages[i].Content = c.session.Mask(req.Messages[i].Content)
		}
		for kind, n := range c.session.Counts() {
			s.Metrics.Redactions.WithLabelValues(string(kind)).Add(float64(n))
			c.ev.Redactions += n
		}
	}

	var cacheKey string
	if s.Cache != nil && route.CacheTTL > 0 && !strings.EqualFold(r.Header.Get("X-Sluice-Cache"), "off") {
		cacheKey = cache.Key(key.TenantID, route.Alias, req)
		hit, found, err := s.Cache.Get(r.Context(), cacheKey)
		switch {
		case err != nil:
			s.Metrics.CacheResults.WithLabelValues("error").Inc()
			s.Log.Warn("cache get failed", "request_id", c.ev.RequestID, "err", err)
		case found:
			s.Metrics.CacheResults.WithLabelValues("hit").Inc()
			c.ev.CacheHit = true
			s.serveCached(w, c, req, hit, body.StreamOptions != nil && body.StreamOptions.IncludeUsage)
			return
		default:
			s.Metrics.CacheResults.WithLabelValues("miss").Inc()
		}
	}

	if req.Stream {
		s.stream(w, r.Context(), c, st, req, cacheKey, body.StreamOptions != nil && body.StreamOptions.IncludeUsage)
		return
	}
	resp, res, err := st.Router.Complete(r.Context(), route.Alias, req)
	s.noteResult(w, c, res)
	if err != nil {
		s.upstreamFailed(w, c, err)
		return
	}
	if cacheKey != "" && cache.Cacheable(resp) {
		s.store(cacheKey, resp, route.CacheTTL)
	}
	if c.session != nil {
		resp.Text = c.session.Restore(resp.Text)
	}
	w.Header().Set("X-Sluice-Cache", cacheHeader(cacheKey, false))
	w.Header().Set("X-Sluice-Cost-Micros", strconv.FormatInt(st.Config.Cost(c.ev.Model, resp.Usage.InputTokens, resp.Usage.OutputTokens), 10))
	writeJSON(w, http.StatusOK, completion(c.ev.RequestID, route.Alias, resp))
	s.finish(c, st, http.StatusOK, resp.Usage, resp.StopReason, resp.Model)
}

// admit applies rate limits and the budget. It writes the rejection and returns
// false when the request may not proceed.
func (s *Server) admit(w http.ResponseWriter, ctx context.Context, c *call, st *State) bool {
	rpm, tpm := c.key.RPM, c.key.TPM
	if rpm == 0 {
		rpm = st.Config.Limits.DefaultRPM
	}
	if tpm == 0 {
		tpm = st.Config.Limits.DefaultTPM
	}
	c.limits = ratelimit.Limits{KeyID: c.key.ID, TenantID: c.key.TenantID, RPM: rpm, TPM: tpm, BudgetMicros: c.key.MonthlyBudgetMicros}
	d, err := s.Limiter.Admit(ctx, c.limits)
	if err != nil {
		s.Metrics.RateLimited.WithLabelValues("backend_error").Inc()
		s.Log.Error("rate limiter unavailable", "request_id", c.ev.RequestID, "err", err, "fail_open", s.FailOpen)
		if s.FailOpen {
			return true
		}
		s.fail(w, c, http.StatusServiceUnavailable, "server_error", "limiter_unavailable", "rate limiter unavailable, try again")
		return false
	}
	w.Header().Set("X-RateLimit-Limit-Requests", strconv.Itoa(rpm))
	w.Header().Set("X-RateLimit-Remaining-Requests", strconv.Itoa(d.Remaining))
	if d.Allowed() {
		return true
	}
	s.Metrics.RateLimited.WithLabelValues(d.Reason.String()).Inc()
	w.Header().Set("Retry-After", strconv.Itoa(int(max(d.RetryAfter.Round(time.Second)/time.Second, 1))))
	if d.Reason == ratelimit.Budget {
		s.fail(w, c, http.StatusPaymentRequired, "insufficient_quota", "budget_exceeded", "the monthly budget for this tenant is used up")
		return false
	}
	s.fail(w, c, http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded", "rate limit exceeded: "+d.Reason.String())
	return false
}

func cacheHeader(key string, hit bool) string {
	switch {
	case hit:
		return "hit"
	case key != "":
		return "miss"
	}
	return "bypass"
}

func completion(id, alias string, resp *core.Response) chatResponse {
	out := chatResponse{ID: "chatcmpl-" + id, Object: "chat.completion", Created: time.Now().Unix(), Model: alias, Usage: toUsage(resp.Usage)}
	out.Choices = make([]struct {
		Index   int `json:"index"`
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	}, 1)
	out.Choices[0].Message.Role = "assistant"
	out.Choices[0].Message.Content = resp.Text
	out.Choices[0].FinishReason = finishReason(resp.StopReason)
	return out
}

func (s *Server) noteResult(w http.ResponseWriter, c *call, res router.Result) {
	c.ev.Failovers = res.Failovers
	if res.Failovers > 0 {
		s.Metrics.Failovers.WithLabelValues(c.route.Alias).Add(float64(res.Failovers))
	}
	if res.Target != nil {
		c.ev.Provider = res.Target.Provider.Name()
		c.ev.Model = res.Target.Model
		w.Header().Set("X-Sluice-Provider", c.ev.Provider)
		w.Header().Set("X-Sluice-Model", c.ev.Model)
	}
	w.Header().Set("X-Sluice-Failovers", strconv.Itoa(res.Failovers))
}

func (s *Server) serveCached(w http.ResponseWriter, c *call, req *core.Request, resp *core.Response, includeUsage bool) {
	text := resp.Text
	if c.session != nil {
		text = c.session.Restore(text)
	}
	w.Header().Set("X-Sluice-Cache", "hit")
	// A cache hit costs nothing upstream: no tokens charged, zero cost.
	st := s.State()
	if !req.Stream {
		out := *resp
		out.Text = text
		out.Usage = core.Usage{} // usage reports what was billed: nothing
		writeJSON(w, http.StatusOK, completion(c.ev.RequestID, c.route.Alias, &out))
		s.finish(c, st, http.StatusOK, core.Usage{}, core.StopEnd, resp.Model)
		return
	}
	sw := newSSE(w, c.ev.RequestID, c.route.Alias)
	sw.delta(text)
	sw.end(core.StopEnd, core.Usage{}, includeUsage)
	s.finish(c, st, http.StatusOK, core.Usage{}, core.StopEnd, resp.Model)
}

func (s *Server) store(key string, resp *core.Response, ttl time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Cache.Set(ctx, key, resp, ttl); err != nil {
		s.Log.Warn("cache set failed", "err", err)
	}
}

// sse writes OpenAI-style chunks.
type sse struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	id      string
	model   string
	created int64
	started bool
}

func newSSE(w http.ResponseWriter, id, model string) *sse {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	return &sse{w: w, rc: http.NewResponseController(w), id: "chatcmpl-" + id, model: model, created: time.Now().Unix()}
}

func (s *sse) send(v any) error {
	raw, _ := json.Marshal(v)
	if _, err := fmt.Fprintf(s.w, "data: %s\n\n", raw); err != nil {
		return err
	}
	return s.rc.Flush()
}

func (s *sse) chunk() chatChunk {
	return chatChunk{ID: s.id, Object: "chat.completion.chunk", Created: s.created, Model: s.model, Choices: []chunkChoice{{}}}
}

func (s *sse) delta(text string) error {
	c := s.chunk()
	if !s.started {
		c.Choices[0].Delta.Role = "assistant"
		s.started = true
	}
	if text == "" && c.Choices[0].Delta.Role == "" {
		return nil
	}
	c.Choices[0].Delta.Content = text
	return s.send(c)
}

func (s *sse) end(stop core.StopReason, u core.Usage, includeUsage bool) {
	if !s.started {
		s.delta("")
	}
	c := s.chunk()
	fr := finishReason(stop)
	c.Choices[0].FinishReason = &fr
	s.send(c)
	if includeUsage {
		uj := toUsage(u)
		s.send(chatChunk{ID: s.id, Object: "chat.completion.chunk", Created: s.created, Model: s.model, Choices: []chunkChoice{}, Usage: &uj})
	}
	fmt.Fprint(s.w, "data: [DONE]\n\n")
	s.rc.Flush()
}

func (s *sse) fail(msg string) {
	var e apiError
	e.Error.Message, e.Error.Type, e.Error.Code = msg, "upstream_error", "stream_interrupted"
	s.send(e)
	fmt.Fprint(s.w, "data: [DONE]\n\n")
	s.rc.Flush()
}

func (s *Server) stream(w http.ResponseWriter, ctx context.Context, c *call, st *State, req *core.Request, cacheKey string, includeUsage bool) {
	c.ev.Stream = true
	upstream, res, err := st.Router.Stream(ctx, c.route.Alias, req)
	s.noteResult(w, c, res)
	if err != nil {
		s.upstreamFailed(w, c, err)
		return
	}
	defer upstream.Close()
	w.Header().Set("X-Sluice-Cache", cacheHeader(cacheKey, false))
	out := newSSE(w, c.ev.RequestID, c.route.Alias)
	var restorer *redact.StreamRestorer
	if c.session != nil && !c.session.Empty() {
		restorer = c.session.Stream()
	}
	var full strings.Builder
	first := true
	for {
		ch, err := upstream.Next(ctx)
		if err != nil {
			if ctx.Err() != nil {
				s.finish(c, st, 499, core.Usage{}, "", "") // client closed the connection
				return
			}
			s.Log.Warn("stream interrupted", "request_id", c.ev.RequestID, "err", err)
			out.fail("the upstream stream was interrupted")
			c.ev.Error = err.Error()
			s.finish(c, st, http.StatusBadGateway, core.Usage{}, "", "")
			return
		}
		if first {
			c.ev.TTFTMS = time.Since(c.start).Milliseconds()
			s.Metrics.TTFB.WithLabelValues(c.route.Alias).Observe(time.Since(c.start).Seconds())
			first = false
		}
		if ch.Text != "" {
			full.WriteString(ch.Text)
			text := ch.Text
			if restorer != nil {
				text = restorer.Write(text)
			}
			if text != "" {
				if err := out.delta(text); err != nil {
					s.finish(c, st, 499, core.Usage{}, "", "")
					return
				}
			}
		}
		if ch.Done {
			if restorer != nil {
				if rest := restorer.Flush(); rest != "" {
					out.delta(rest)
				}
			}
			out.end(ch.StopReason, ch.Usage, includeUsage)
			resp := &core.Response{ID: c.ev.RequestID, Model: ch.Model, Text: full.String(), StopReason: ch.StopReason, Usage: ch.Usage}
			if cacheKey != "" && cache.Cacheable(resp) {
				s.store(cacheKey, resp, c.route.CacheTTL)
			}
			s.finish(c, st, http.StatusOK, ch.Usage, ch.StopReason, ch.Model)
			return
		}
	}
}

// upstreamFailed maps a routing error to a client response.
func (s *Server) upstreamFailed(w http.ResponseWriter, c *call, err error) {
	var nh *router.NoHealthyTargetError
	var ue *core.UpstreamError
	switch {
	case errors.As(err, &nh):
		w.Header().Set("Retry-After", "5")
		s.fail(w, c, http.StatusServiceUnavailable, "server_error", "no_healthy_upstream", "every upstream for this model is failing; try again shortly")
	case errors.As(err, &ue) && (ue.Status == 400 || ue.Status == 404 || ue.Status == 413 || ue.Status == 422):
		// The upstream rejected the request itself: pass that on.
		s.fail(w, c, ue.Status, "invalid_request_error", "upstream_rejected", ue.Message)
	case errors.Is(err, context.Canceled):
		s.finish(c, s.State(), 499, core.Usage{}, "", "")
	default:
		s.fail(w, c, http.StatusBadGateway, "upstream_error", "upstream_error", "the upstream failed: "+err.Error())
	}
	c.ev.Error = err.Error()
}

// fail writes an error response and records the request.
func (s *Server) fail(w http.ResponseWriter, c *call, status int, typ, code, msg string) {
	writeError(w, status, typ, code, msg)
	if c.ev.Error == "" {
		c.ev.Error = code
	}
	s.finish(c, s.State(), status, core.Usage{}, "", "")
}

// finish charges the limiter, emits metrics and the usage event. It runs once per
// request.
func (s *Server) finish(c *call, st *State, status int, u core.Usage, stop core.StopReason, model string) {
	if c.ev.Status != 0 {
		return
	}
	c.ev.Status = status
	c.ev.InputTokens, c.ev.OutputTokens = u.InputTokens, u.OutputTokens
	c.ev.StopReason = string(stop)
	if model != "" && c.ev.Model == "" {
		c.ev.Model = model
	}
	if !c.ev.CacheHit && c.ev.Model != "" {
		c.ev.CostMicros = st.Config.Cost(c.ev.Model, u.InputTokens, u.OutputTokens)
	}
	c.ev.LatencyMS = time.Since(c.start).Milliseconds()
	route := c.ev.Route
	if c.route == nil {
		route = "-" // unknown or invalid model: keep label cardinality bounded
	}
	s.Metrics.Requests.WithLabelValues(route, strconv.Itoa(status)).Inc()
	s.Metrics.Duration.WithLabelValues(route, strconv.FormatBool(c.ev.Stream)).Observe(time.Since(c.start).Seconds())
	if u.InputTokens+u.OutputTokens > 0 {
		s.Metrics.Tokens.WithLabelValues(route, "input").Add(float64(u.InputTokens))
		s.Metrics.Tokens.WithLabelValues(route, "output").Add(float64(u.OutputTokens))
		s.Metrics.CostMicros.WithLabelValues(route).Add(float64(c.ev.CostMicros))
		if c.limits.KeyID != "" {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			if err := s.Limiter.Charge(ctx, c.limits, u.InputTokens+u.OutputTokens, c.ev.CostMicros); err != nil {
				s.Log.Warn("charge failed", "request_id", c.ev.RequestID, "err", err)
			}
			cancel()
		}
	}
	if c.key != nil {
		s.Usage.Publish(c.ev)
	}
}
