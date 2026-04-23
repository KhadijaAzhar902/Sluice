package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"sluice/gateway/internal/auth"
	"sluice/gateway/internal/core"
	"sluice/gateway/internal/router"
	"sluice/gateway/internal/usage"
)

// call carries one request through the pipeline and becomes its usage event.
type call struct {
	start time.Time
	key   *auth.Key
	route *router.Route
	ev    usage.Event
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

	resp, res, err := st.Router.Complete(r.Context(), route.Alias, req)
	s.noteResult(w, c, res)
	if err != nil {
		s.upstreamFailed(w, c, err)
		return
	}
	writeJSON(w, http.StatusOK, completion(c.ev.RequestID, route.Alias, resp))
	s.finish(c, st, http.StatusOK, resp.Usage, resp.StopReason, resp.Model)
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
	}
	if c.key != nil {
		s.Usage.Publish(c.ev)
	}
}
