package cache

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"sluice/gateway/internal/core"
)

func TestKeyDependsOnEverythingThatChangesTheAnswer(t *testing.T) {
	base := &core.Request{System: "s", MaxTokens: 10, Messages: []core.Message{{Role: core.RoleUser, Content: "hi"}}}
	k := Key("t", "smart", base)
	if Key("t", "smart", base.Clone()) != k {
		t.Fatal("key not deterministic")
	}
	temp := 0.0
	variants := []func(*core.Request){
		func(r *core.Request) { r.System = "x" },
		func(r *core.Request) { r.MaxTokens = 11 },
		func(r *core.Request) { r.Temperature = &temp },
		func(r *core.Request) { r.Messages[0].Content = "hi!" },
		func(r *core.Request) { r.Messages[0].Role = core.RoleAssistant },
	}
	for i, v := range variants {
		r := base.Clone()
		v(r)
		if Key("t", "smart", r) == k {
			t.Errorf("variant %d did not change the key", i)
		}
	}
	if Key("other", "smart", base) == k || Key("t", "fast", base) == k {
		t.Error("tenant and alias must be part of the key")
	}
	// Length prefixes prevent ambiguity between field boundaries.
	a := &core.Request{System: "ab", Messages: []core.Message{{Role: core.RoleUser, Content: "c"}}}
	b := &core.Request{System: "a", Messages: []core.Message{{Role: core.RoleUser, Content: "bc"}}}
	if Key("t", "m", a) == Key("t", "m", b) {
		t.Error("field boundaries are ambiguous")
	}
}

func TestRedisRoundTripAndTTL(t *testing.T) {
	mr := miniredis.RunT(t)
	c := NewRedis(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	ctx := context.Background()
	if _, ok, err := c.Get(ctx, "k"); ok || err != nil {
		t.Fatal("empty cache returned a hit")
	}
	in := &core.Response{ID: "1", Model: "m", Text: "hello", StopReason: core.StopEnd, Usage: core.Usage{InputTokens: 3, OutputTokens: 1}}
	if err := c.Set(ctx, "k", in, time.Minute); err != nil {
		t.Fatal(err)
	}
	got, ok, err := c.Get(ctx, "k")
	if err != nil || !ok || *got != *in {
		t.Fatalf("got %+v ok=%v err=%v", got, ok, err)
	}
	mr.FastForward(2 * time.Minute)
	if _, ok, _ := c.Get(ctx, "k"); ok {
		t.Fatal("entry outlived its TTL")
	}
}

func TestOnlyCompleteAnswersAreCacheable(t *testing.T) {
	for stop, want := range map[core.StopReason]bool{core.StopEnd: true, core.StopRefusal: false, core.StopLength: false} {
		if Cacheable(&core.Response{StopReason: stop}) != want {
			t.Errorf("%s cacheable = %v", stop, !want)
		}
	}
}
