// Package usage publishes one event per request to a Redis stream, where the control
// plane aggregates them. Publishing never blocks a request: events go through a
// bounded buffer and are written in batches; when the buffer is full they are dropped
// and counted.
package usage

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Stream is the Redis stream events are added to.
const Stream = "sluice:usage"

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
	Redactions   int       `json:"redactions,omitempty"`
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

// Emitter batches events into a Redis stream.
type Emitter struct {
	rdb       *redis.Client
	ch        chan Event
	batch     int
	interval  time.Duration
	maxLen    int64
	onDrop    func()
	log       *slog.Logger
	wg        sync.WaitGroup
	closeOnce sync.Once
}

// NewEmitter starts an emitter. buffer bounds memory; maxLen trims the stream
// (approximately) so it cannot grow without bound if the consumer is down.
func NewEmitter(rdb *redis.Client, buffer, batch int, interval time.Duration, maxLen int64, onDrop func(), log *slog.Logger) *Emitter {
	if onDrop == nil {
		onDrop = func() {}
	}
	e := &Emitter{rdb: rdb, ch: make(chan Event, buffer), batch: batch, interval: interval, maxLen: maxLen, onDrop: onDrop, log: log}
	e.wg.Add(1)
	go e.run()
	return e
}

// Publish queues an event, or drops it if the buffer is full.
func (e *Emitter) Publish(ev Event) {
	select {
	case e.ch <- ev:
	default:
		e.onDrop()
	}
}

func (e *Emitter) run() {
	defer e.wg.Done()
	t := time.NewTicker(e.interval)
	defer t.Stop()
	buf := make([]Event, 0, e.batch)
	for {
		select {
		case ev, ok := <-e.ch:
			if !ok {
				e.flush(buf)
				return
			}
			buf = append(buf, ev)
			if len(buf) >= e.batch {
				e.flush(buf)
				buf = buf[:0]
			}
		case <-t.C:
			if len(buf) > 0 {
				e.flush(buf)
				buf = buf[:0]
			}
		}
	}
}

func (e *Emitter) flush(buf []Event) {
	if len(buf) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := e.rdb.Pipelined(ctx, func(p redis.Pipeliner) error {
		for _, ev := range buf {
			raw, _ := json.Marshal(ev)
			p.XAdd(ctx, &redis.XAddArgs{Stream: Stream, MaxLen: e.maxLen, Approx: true, Values: []any{"e", raw}})
		}
		return nil
	})
	if err != nil {
		for range buf {
			e.onDrop()
		}
		e.log.Warn("usage events lost", "count", len(buf), "err", err)
	}
}

// Close flushes queued events and stops the emitter.
func (e *Emitter) Close(ctx context.Context) error {
	e.closeOnce.Do(func() { close(e.ch) })
	done := make(chan struct{})
	go func() { e.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
