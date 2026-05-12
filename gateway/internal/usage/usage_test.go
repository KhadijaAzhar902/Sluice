package usage

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestEmitterBatchesIntoStream(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	e := NewEmitter(rdb, 100, 10, time.Hour, 1000, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for i := range 25 {
		e.Publish(Event{RequestID: string(rune('a' + i)), TenantID: "acme", InputTokens: i})
	}
	if err := e.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	msgs, err := rdb.XRange(context.Background(), Stream, "-", "+").Result()
	if err != nil || len(msgs) != 25 {
		t.Fatalf("got %d messages, err %v", len(msgs), err)
	}
	var ev Event
	json.Unmarshal([]byte(msgs[24].Values["e"].(string)), &ev)
	if ev.InputTokens != 24 || ev.TenantID != "acme" {
		t.Fatalf("last event = %+v", ev)
	}
}

func TestEmitterDropsWhenFullInsteadOfBlocking(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	var dropped atomic.Int32
	e := NewEmitter(rdb, 1, 1000, time.Hour, 1000, func() { dropped.Add(1) }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	start := time.Now()
	for range 10_000 {
		e.Publish(Event{})
	}
	if time.Since(start) > time.Second {
		t.Fatal("Publish blocked")
	}
	e.Close(context.Background())
	if dropped.Load() == 0 {
		t.Fatal("expected drops with a buffer of 1")
	}
}
