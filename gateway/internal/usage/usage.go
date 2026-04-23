// Package usage defines the event recorded for every request and where it goes.
package usage

import (
	"context"
	"time"
)

// Event describes one finished request.
type Event struct {
	RequestID    string    `json:"request_id"`
	Time         time.Time `json:"ts"`
	TenantID     string    `json:"tenant_id"`
	KeyID        string    `json:"key_id"`
	Route        string    `json:"route"`
	Provider     string    `json:"provider,omitempty"`
	Model        string    `json:"model,omitempty"`
	Status       int       `json:"status"`
	Error        string    `json:"error,omitempty"`
	Stream       bool      `json:"stream"`
	CacheHit     bool      `json:"cache_hit"`
	InputTokens  int       `json:"input_tokens"`
	OutputTokens int       `json:"output_tokens"`
	CostMicros   int64     `json:"cost_micros"`
	LatencyMS    int64     `json:"latency_ms"`
	TTFTMS       int64     `json:"ttft_ms,omitempty"`
	Failovers    int       `json:"failovers"`
	StopReason   string    `json:"stop_reason,omitempty"`
}

// Sink receives events.
type Sink interface {
	Publish(Event)
	Close(ctx context.Context) error
}

// Discard drops events (used when no Redis is configured).
type Discard struct{}

func (Discard) Publish(Event)               {}
func (Discard) Close(context.Context) error { return nil }
