// Package router sends a request to the targets of a route in order, failing over to
// the next target only on technical failures. A refusal from a model is a final answer
// and is never retried on another model.
package router

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
	"time"

	"sluice/gateway/internal/config"
	"sluice/gateway/internal/core"
	"sluice/gateway/internal/metrics"
)

// ErrUnknownModel is returned for an alias that is not configured.
var ErrUnknownModel = errors.New("unknown model")

// NoHealthyTargetError is returned when every target of a route failed or is open.
type NoHealthyTargetError struct {
	Alias  string
	Errors []error
}

func (e *NoHealthyTargetError) Error() string {
	if len(e.Errors) == 0 {
		return fmt.Sprintf("no healthy target for %q: all circuit breakers are open", e.Alias)
	}
	return fmt.Sprintf("no healthy target for %q: %v", e.Alias, errors.Join(e.Errors...))
}

func (e *NoHealthyTargetError) Unwrap() []error { return e.Errors }

// Target is a provider and model with its breaker.
type Target struct {
	Provider core.Provider
	Model    string
	breaker  *Breaker
}

// Key identifies the target in metrics and logs.
func (t *Target) Key() string { return t.Provider.Name() + "/" + t.Model }

// Route is a resolved alias.
type Route struct {
	Alias    string
	CacheTTL time.Duration
	Targets  []*Target
}

// Result describes how a request was served.
type Result struct {
	Target    *Target
	Attempts  int // targets tried, including the one that answered
	Failovers int
}

// Router holds the resolved routes. It is safe for concurrent use and can be swapped
// atomically on config reload by building a new Router.
type Router struct {
	routes  map[string]*Route
	metrics *metrics.Registry
}

// New builds routes from cfg using the given providers. Breakers are shared per
// provider/model across routes, so an outage seen through one alias protects all.
func New(cfg *config.Config, providers map[string]core.Provider, m *metrics.Registry) (*Router, error) {
	r := &Router{routes: map[string]*Route{}, metrics: m}
	breakers := map[string]*Breaker{}
	for _, rc := range cfg.Routes {
		route := &Route{Alias: rc.Alias, CacheTTL: rc.CacheTTL}
		for _, tc := range rc.Targets {
			p, ok := providers[tc.Provider]
			if !ok {
				return nil, fmt.Errorf("route %q: provider %q not built", rc.Alias, tc.Provider)
			}
			key := tc.Provider + "/" + tc.Model
			b, ok := breakers[key]
			if !ok {
				b = NewBreaker(cfg.Breaker.FailureThreshold, cfg.Breaker.Cooldown, func(s State) {
					if m != nil {
						m.BreakerState.WithLabelValues(key).Set(float64(s))
					}
				})
				breakers[key] = b
				if m != nil {
					m.BreakerState.WithLabelValues(key).Set(0)
				}
			}
			route.Targets = append(route.Targets, &Target{Provider: p, Model: tc.Model, breaker: b})
		}
		r.routes[rc.Alias] = route
	}
	return r, nil
}

// Route returns the route for alias.
func (r *Router) Route(alias string) (*Route, bool) {
	rt, ok := r.routes[alias]
	return rt, ok
}

// Aliases returns the configured aliases, sorted.
func (r *Router) Aliases() []string {
	out := make([]string, 0, len(r.routes))
	for a := range r.routes {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

// BreakerStates reports every target's breaker state, for the readiness endpoint.
func (r *Router) BreakerStates() map[string]string {
	out := map[string]string{}
	for _, rt := range r.routes {
		for _, t := range rt.Targets {
			out[t.Key()] = t.breaker.State().String()
		}
	}
	return out
}

func (r *Router) observe(t *Target, start time.Time, outcome string) {
	if r.metrics != nil {
		r.metrics.Upstream.WithLabelValues(t.Provider.Name(), outcome).Observe(time.Since(start).Seconds())
	}
}

// judge records the outcome of one attempt on the target's breaker and returns
// whether the router should move on to the next target.
func judge(ctx context.Context, t *Target, err error) (next bool) {
	switch {
	case err == nil:
		t.breaker.Success()
		return false
	case ctx.Err() != nil:
		t.breaker.Release() // our client went away: says nothing about the upstream
		return false
	case core.IsRetryable(err):
		t.breaker.Failure()
		return true
	default:
		// A client error (bad request, auth with the upstream): the upstream is
		// healthy, and another target would most likely reject it too.
		t.breaker.Success()
		return false
	}
}

// Complete serves a non-streaming request.
func (r *Router) Complete(ctx context.Context, alias string, req *core.Request) (*core.Response, Result, error) {
	route, ok := r.routes[alias]
	if !ok {
		return nil, Result{}, ErrUnknownModel
	}
	var res Result
	var errs []error
	for _, t := range route.Targets {
		if !t.breaker.Allow() {
			continue
		}
		res.Attempts++
		start := time.Now()
		tr := req.Clone()
		tr.Model = t.Model
		resp, err := t.Provider.Complete(ctx, tr)
		next := judge(ctx, t, err)
		if err == nil {
			r.observe(t, start, "ok")
			res.Target = t
			res.Failovers = res.Attempts - 1
			return resp, res, nil
		}
		r.observe(t, start, "error")
		if !next {
			return nil, res, err
		}
		errs = append(errs, err)
	}
	res.Failovers = max(res.Attempts-1, 0)
	return nil, res, &NoHealthyTargetError{Alias: alias, Errors: errs}
}

// Stream serves a streaming request. Failover is possible until the first chunk has
// been received: the returned stream has already read it, so nothing has reached the
// client before a target is committed to.
func (r *Router) Stream(ctx context.Context, alias string, req *core.Request) (core.Stream, Result, error) {
	route, ok := r.routes[alias]
	if !ok {
		return nil, Result{}, ErrUnknownModel
	}
	var res Result
	var errs []error
	for _, t := range route.Targets {
		if !t.breaker.Allow() {
			continue
		}
		res.Attempts++
		start := time.Now()
		tr := req.Clone()
		tr.Model = t.Model
		tr.Stream = true
		s, err := t.Provider.Stream(ctx, tr)
		var first core.Chunk
		if err == nil {
			first, err = s.Next(ctx)
			if err != nil {
				s.Close()
			}
		}
		if err == nil {
			r.observe(t, start, "ok")
			res.Target = t
			res.Failovers = res.Attempts - 1
			return &committedStream{inner: s, first: &first, target: t}, res, nil
		}
		next := judge(ctx, t, err)
		r.observe(t, start, "error")
		if !next {
			return nil, res, err
		}
		errs = append(errs, err)
	}
	res.Failovers = max(res.Attempts-1, 0)
	return nil, res, &NoHealthyTargetError{Alias: alias, Errors: errs}
}

// committedStream replays the first chunk and then reads the rest. Its breaker is
// told the outcome when the stream ends.
type committedStream struct {
	inner  core.Stream
	first  *core.Chunk
	target *Target
	once   sync.Once
	judged bool
}

func (c *committedStream) finish(ok bool) {
	c.once.Do(func() {
		c.judged = true
		if ok {
			c.target.breaker.Success()
		} else {
			c.target.breaker.Failure()
		}
	})
}

func (c *committedStream) Next(ctx context.Context) (core.Chunk, error) {
	if c.first != nil {
		ch := *c.first
		c.first = nil
		if ch.Done {
			c.finish(true)
		}
		return ch, nil
	}
	ch, err := c.inner.Next(ctx)
	switch {
	case err == nil && ch.Done:
		c.finish(true)
	case err != nil && err != io.EOF && ctx.Err() == nil && core.IsRetryable(err):
		c.finish(false)
	}
	return ch, err
}

func (c *committedStream) Close() error {
	if !c.judged {
		// Closed early (client went away): release a half-open probe slot.
		c.target.breaker.Release()
	}
	return c.inner.Close()
}
