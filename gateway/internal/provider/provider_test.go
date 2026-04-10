package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sluice/gateway/internal/core"
)

func req() *core.Request {
	return &core.Request{Model: "m", System: "be brief", MaxTokens: 100,
		Messages: []core.Message{{Role: core.RoleUser, Content: "hi"}}}
}

func TestAnthropicCompleteSendsHeadersAndParses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("anthropic-version") != AnthropicVersion || r.Header.Get("x-api-key") != "k" {
			t.Errorf("bad request: %s %v", r.URL.Path, r.Header)
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["system"] != "be brief" || body["max_tokens"].(float64) != 100 {
			t.Errorf("body = %v", body)
		}
		if _, ok := body["temperature"]; ok {
			t.Error("temperature must not be sent to the Messages API")
		}
		fmt.Fprint(w, `{"id":"msg_1","model":"m","stop_reason":"end_turn","content":[{"type":"thinking","thinking":""},{"type":"text","text":"Hel"},{"type":"text","text":"lo"}],"usage":{"input_tokens":5,"output_tokens":2}}`)
	}))
	defer srv.Close()
	temp := 0.2
	r := req()
	r.Temperature = &temp
	got, err := NewAnthropic("a", srv.URL, "k", 5*time.Second, 4).Complete(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != "Hello" || got.StopReason != core.StopEnd || got.Usage.InputTokens != 5 || got.Usage.OutputTokens != 2 {
		t.Fatalf("got %+v", got)
	}
}

func TestAnthropicRefusalIsAResponseNotAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":"msg_2","model":"m","stop_reason":"refusal","content":[],"usage":{"input_tokens":5,"output_tokens":0}}`)
	}))
	defer srv.Close()
	got, err := NewAnthropic("a", srv.URL, "k", time.Second, 4).Complete(context.Background(), req())
	if err != nil {
		t.Fatal(err)
	}
	if got.StopReason != core.StopRefusal {
		t.Fatalf("stop = %s", got.StopReason)
	}
}

func TestStatusErrorsAreClassified(t *testing.T) {
	cases := []struct {
		status    int
		retryable bool
	}{{400, false}, {401, false}, {404, false}, {429, true}, {500, true}, {529, true}}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(c.status)
			fmt.Fprint(w, `{"type":"error","error":{"type":"some_error","message":"nope"}}`)
		}))
		_, err := NewAnthropic("a", srv.URL, "k", time.Second, 4).Complete(context.Background(), req())
		srv.Close()
		var ue *core.UpstreamError
		if !errors.As(err, &ue) {
			t.Fatalf("%d: err = %v", c.status, err)
		}
		if ue.Retryable != c.retryable || ue.Kind != "some_error" || ue.Message != "nope" || ue.RetryAfter != 7*time.Second {
			t.Errorf("%d: %+v", c.status, ue)
		}
	}
}

func TestNetworkFailureIsRetryable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	_, err := NewAnthropic("a", url, "k", time.Second, 4).Complete(context.Background(), req())
	if !core.IsRetryable(err) {
		t.Fatalf("err = %v, want retryable", err)
	}
}

const anthropicSSE = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":9,\"output_tokens\":1}}}\n\n" +
	": keep-alive\n\n" +
	"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\"}}\n\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"\"}}\n\n" +
	"event: ping\ndata: {\"type\":\"ping\"}\n\n" +
	"event: content_block_delta\r\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hi\"}}\r\n\r\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\" there\"}}\n\n" +
	"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":{\"output_tokens\":12}}\n\n" +
	"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

func collect(t *testing.T, s core.Stream) (string, core.Chunk, error) {
	t.Helper()
	defer s.Close()
	var text strings.Builder
	for {
		c, err := s.Next(context.Background())
		if err != nil {
			return text.String(), core.Chunk{}, err
		}
		text.WriteString(c.Text)
		if c.Done {
			return text.String(), c, nil
		}
	}
}

func TestAnthropicStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["stream"] != true {
			t.Error("stream flag not sent")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, anthropicSSE)
	}))
	defer srv.Close()
	s, err := NewAnthropic("a", srv.URL, "k", time.Second, 4).Stream(context.Background(), req())
	if err != nil {
		t.Fatal(err)
	}
	text, last, err := collect(t, s)
	if err != nil {
		t.Fatal(err)
	}
	if text != "Hi there" || last.StopReason != core.StopLength || last.Usage != (core.Usage{InputTokens: 9, OutputTokens: 12}) {
		t.Fatalf("text=%q last=%+v", text, last)
	}
}

func TestAnthropicStreamErrors(t *testing.T) {
	for name, body := range map[string]string{
		"truncated":  strings.Split(anthropicSSE, "event: message_delta")[0],
		"overloaded": "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}\n\n",
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
		s, err := NewAnthropic("a", srv.URL, "k", time.Second, 4).Stream(context.Background(), req())
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = collect(t, s)
		srv.Close()
		if !core.IsRetryable(err) {
			t.Errorf("%s: err = %v, want retryable", name, err)
		}
	}
}

func TestOpenAICompleteAndStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("bad request %s %v", r.URL.Path, r.Header)
		}
		var body struct {
			Messages []oaMessage `json:"messages"`
			Stream   bool        `json:"stream"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Messages[0].Role != "system" {
			t.Errorf("system prompt not first: %+v", body.Messages)
		}
		if !body.Stream {
			fmt.Fprint(w, `{"id":"c1","model":"llama","choices":[{"message":{"role":"assistant","content":"yo"},"finish_reason":"content_filter"}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`)
			return
		}
		io.WriteString(w, "data: {\"model\":\"llama\",\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"+
			"data: {\"choices\":[{\"delta\":{\"content\":\"b\"},\"finish_reason\":\"stop\"}]}\n\n"+
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":2}}\n\n"+
			"data: [DONE]\n\n")
	}))
	defer srv.Close()
	p := NewOpenAI("o", srv.URL+"/v1", "k", time.Second, 4)
	got, err := p.Complete(context.Background(), req())
	if err != nil || got.Text != "yo" || got.StopReason != core.StopRefusal || got.Usage.InputTokens != 3 {
		t.Fatalf("complete: %+v %v", got, err)
	}
	s, err := p.Stream(context.Background(), req())
	if err != nil {
		t.Fatal(err)
	}
	text, last, err := collect(t, s)
	if err != nil || text != "ab" || last.StopReason != core.StopEnd || last.Usage.OutputTokens != 2 || last.Model != "llama" {
		t.Fatalf("stream: %q %+v %v", text, last, err)
	}
}
