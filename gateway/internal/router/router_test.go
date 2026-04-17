package router

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"sluice/gateway/internal/config"
	"sluice/gateway/internal/core"
	"sluice/gateway/internal/metrics"
)

// fake is a provider whose behaviour is scripted per call.
type fake struct {
	name        string
	calls       atomic.Int32
	err         error          // returned by Complete/Stream when set
	resp        *core.Response // returned by Complete
	chunks      []core.Chunk   // returned by Stream
	streamErrAt int            // index at which the stream errors (-1 never)
}

func (f *fake) Name() string { return f.name }
func (f *fake) Complete(ctx context.Context, r *core.Request) (*core.Response, error) {
	f.calls.Add(1)
	if f.err != nil {
		return nil, f.err
	}
	out := *f.resp
	out.Model = r.Model
	return &out, nil
}
func (f *fake) Stream(ctx context.Context, r *core.Request) (core.Stream, error) {
	f.calls.Add(1)
	if f.err != nil {
		return nil, f.err
	}
	return &fakeStream{chunks: f.chunks, errAt: f.streamErrAt}, nil
}

type fakeStream struct {
	chunks []core.Chunk
	i      int
	errAt  int
}

func (s *fakeStream) Next(context.Context) (core.Chunk, error) {
	if s.errAt >= 0 && s.i == s.errAt {
		return core.Chunk{}, &core.UpstreamError{Provider: "f", Kind: "overloaded_error", Retryable: true}
	}
	if s.i >= len(s.chunks) {
		return core.Chunk{}, io.EOF
	}
	c := s.chunks[s.i]
	s.i++
	return c, nil
}
func (s *fakeStream) Close() error { return nil }

var overloaded = &core.UpstreamError{Provider: "p", Status: 529, Kind: "overloaded_error", Retryable: true}
var badRequest = &core.UpstreamError{Provider: "p", Status: 400, Kind: "invalid_request_error", Retryable: false}

func build(t *testing.T, threshold int, ps ...*fake) *Router {
	t.Helper()
	cfg := &config.Config{Breaker: config.Breaker{FailureThreshold: threshold, Cooldown: time.Minute}}
	providers := map[string]core.Provider{}
	route := config.Route{Alias: "smart"}
	for _, p := range ps {
		providers[p.name] = p
		route.Targets = append(route.Targets, config.Target{Provider: p.name, Model: p.name + "-model"})
	}
	cfg.Routes = []config.Route{route}
	r, err := New(cfg, providers, metrics.New())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func ok(text string, stop core.StopReason) *core.Response {
	return &core.Response{Text: text, StopReason: stop}
}

func TestFailsOverOnTechnicalError(t *testing.T) {
	a := &fake{name: "a", err: overloaded}
	b := &fake{name: "b", resp: ok("from b", core.StopEnd)}
	resp, res, err := build(t, 5, a, b).Complete(context.Background(), "smart", &core.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != "from b" || resp.Model != "b-model" || res.Failovers != 1 || res.Target.Key() != "b/b-model" {
		t.Fatalf("resp=%+v res=%+v", resp, res)
	}
}

func TestRefusalIsFinal(t *testing.T) {
	a := &fake{name: "a", resp: ok("", core.StopRefusal)}
	b := &fake{name: "b", resp: ok("would comply", core.StopEnd)}
	resp, res, err := build(t, 5, a, b).Complete(context.Background(), "smart", &core.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StopReason != core.StopRefusal || b.calls.Load() != 0 || res.Failovers != 0 {
		t.Fatalf("refusal was worked around: resp=%+v b.calls=%d", resp, b.calls.Load())
	}
}

func TestClientErrorIsNotFailedOver(t *testing.T) {
	a := &fake{name: "a", err: badRequest}
	b := &fake{name: "b", resp: ok("x", core.StopEnd)}
	_, _, err := build(t, 5, a, b).Complete(context.Background(), "smart", &core.Request{})
	if !errors.Is(err, badRequest) || b.calls.Load() != 0 {
		t.Fatalf("err=%v b.calls=%d", err, b.calls.Load())
	}
}

func TestAllTargetsDown(t *testing.T) {
	a := &fake{name: "a", err: overloaded}
	b := &fake{name: "b", err: overloaded}
	_, _, err := build(t, 5, a, b).Complete(context.Background(), "smart", &core.Request{})
	var nh *NoHealthyTargetError
	if !errors.As(err, &nh) || len(nh.Errors) != 2 {
		t.Fatalf("err = %v", err)
	}
}

func TestBreakerSkipsFailingTarget(t *testing.T) {
	a := &fake{name: "a", err: overloaded}
	b := &fake{name: "b", resp: ok("b", core.StopEnd)}
	r := build(t, 2, a, b)
	for range 5 {
		if _, _, err := r.Complete(context.Background(), "smart", &core.Request{}); err != nil {
			t.Fatal(err)
		}
	}
	if got := a.calls.Load(); got != 2 {
		t.Fatalf("a called %d times, want 2 (breaker should open after 2 failures)", got)
	}
	if r.BreakerStates()["a/a-model"] != "open" {
		t.Fatalf("states = %v", r.BreakerStates())
	}
}

func TestUnknownAlias(t *testing.T) {
	_, _, err := build(t, 5, &fake{name: "a"}).Complete(context.Background(), "nope", &core.Request{})
	if !errors.Is(err, ErrUnknownModel) {
		t.Fatalf("err = %v", err)
	}
}

func TestStreamFailsOverBeforeFirstChunk(t *testing.T) {
	a := &fake{name: "a", chunks: []core.Chunk{{Text: "never"}}, streamErrAt: 0}
	b := &fake{name: "b", chunks: []core.Chunk{{Text: "he"}, {Text: "llo"}, {Done: true, StopReason: core.StopEnd}}, streamErrAt: -1}
	s, res, err := build(t, 5, a, b).Stream(context.Background(), "smart", &core.Request{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var text string
	for {
		c, err := s.Next(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		text += c.Text
		if c.Done {
			break
		}
	}
	if text != "hello" || res.Failovers != 1 {
		t.Fatalf("text=%q res=%+v", text, res)
	}
}

func TestMidStreamErrorReachesClient(t *testing.T) {
	a := &fake{name: "a", chunks: []core.Chunk{{Text: "par"}, {Text: "tial"}}, streamErrAt: 1}
	b := &fake{name: "b", streamErrAt: -1}
	s, _, err := build(t, 1, a, b).Stream(context.Background(), "smart", &core.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := s.Next(context.Background()); c.Text != "par" {
		t.Fatalf("first chunk = %+v", c)
	}
	if _, err := s.Next(context.Background()); !core.IsRetryable(err) {
		t.Fatalf("err = %v", err)
	}
	s.Close()
	if b.calls.Load() != 0 {
		t.Fatal("must not fail over after bytes were sent")
	}
}

func TestBreakerHalfOpenProbe(t *testing.T) {
	now := time.Unix(0, 0)
	b := NewBreaker(1, time.Second, nil)
	b.now = func() time.Time { return now }
	b.Failure()
	if b.Allow() {
		t.Fatal("open breaker allowed a call")
	}
	now = now.Add(2 * time.Second)
	if !b.Allow() {
		t.Fatal("cooldown passed but probe refused")
	}
	if b.Allow() {
		t.Fatal("second concurrent probe allowed")
	}
	b.Failure()
	if b.State() != Open {
		t.Fatalf("failed probe should reopen, state = %s", b.State())
	}
	now = now.Add(2 * time.Second)
	b.Allow()
	b.Success()
	if b.State() != Closed || !b.Allow() {
		t.Fatal("successful probe should close the breaker")
	}
}
