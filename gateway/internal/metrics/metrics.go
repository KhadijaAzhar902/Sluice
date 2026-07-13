// Package metrics defines the gateway's Prometheus metrics.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// Registry holds every gateway metric. A fresh registry per gateway instance keeps
// tests independent.
type Registry struct {
	Reg *prometheus.Registry

	Requests     *prometheus.CounterVec   // route, status
	Duration     *prometheus.HistogramVec // route, stream
	TTFB         *prometheus.HistogramVec // route
	Upstream     *prometheus.HistogramVec // provider, outcome
	Tokens       *prometheus.CounterVec   // route, direction
	CostMicros   *prometheus.CounterVec   // route
	Failovers    *prometheus.CounterVec   // route
	BreakerState *prometheus.GaugeVec     // target (0 closed, 1 half-open, 2 open)
	RateLimited  *prometheus.CounterVec   // kind
	CacheResults *prometheus.CounterVec   // result
	UsageDropped prometheus.Counter
	Redactions   *prometheus.CounterVec // kind
	InFlight     prometheus.Gauge
}

// New creates and registers all metrics.
func New() *Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	latency := []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120}
	m := &Registry{
		Reg: reg,
		Requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sluice_requests_total", Help: "Chat requests by route and HTTP status.",
		}, []string{"route", "status"}),
		Duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "sluice_request_duration_seconds", Help: "Total request time at the gateway.", Buckets: latency,
		}, []string{"route", "stream"}),
		TTFB: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "sluice_time_to_first_token_seconds", Help: "Time until the first streamed token.", Buckets: latency,
		}, []string{"route"}),
		Upstream: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "sluice_upstream_duration_seconds", Help: "Upstream call time by provider and outcome.", Buckets: latency,
		}, []string{"provider", "outcome"}),
		Tokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sluice_tokens_total", Help: "Tokens by route and direction (input, output).",
		}, []string{"route", "direction"}),
		CostMicros: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sluice_cost_microdollars_total", Help: "Estimated upstream cost in millionths of a dollar.",
		}, []string{"route"}),
		Failovers: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sluice_failovers_total", Help: "Requests moved to a later target after a technical failure.",
		}, []string{"route"}),
		BreakerState: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "sluice_breaker_state", Help: "Circuit breaker state per target: 0 closed, 1 half-open, 2 open.",
		}, []string{"target"}),
		RateLimited: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sluice_rate_limited_total", Help: "Requests rejected by a limit.",
		}, []string{"kind"}),
		CacheResults: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sluice_cache_total", Help: "Response cache lookups by result (hit, miss, error).",
		}, []string{"result"}),
		UsageDropped: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "sluice_usage_events_dropped_total", Help: "Usage events dropped because the buffer was full.",
		}),
		Redactions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "sluice_redactions_total", Help: "PII values masked before leaving the gateway.",
		}, []string{"kind"}),
		InFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "sluice_in_flight_requests", Help: "Chat requests being served.",
		}),
	}
	reg.MustRegister(m.Requests, m.Duration, m.TTFB, m.Upstream, m.Tokens, m.CostMicros, m.Failovers,
		m.BreakerState, m.RateLimited, m.CacheResults, m.UsageDropped, m.Redactions, m.InFlight)
	return m
}
