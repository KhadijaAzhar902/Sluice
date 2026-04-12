// Package mockllm is a fake upstream that speaks the Anthropic Messages API. It is
// used by the gateway's tests and as the upstream for load tests, so that the
// gateway's own overhead can be measured without paying for or depending on a real
// model. Behaviour is controlled by options and by markers in the prompt:
//
//	"[[refuse]]"  -> stop_reason "refusal"
//	"[[fail]]"    -> HTTP 529 overloaded_error
//	"[[cut]]"     -> the stream is cut off halfway
package mockllm

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// Options shape the mock's behaviour.
type Options struct {
	TTFT      time.Duration // delay before the first token
	TokenRate int           // tokens per second when streaming (0 = as fast as possible)
	Words     int           // words in each answer
	ErrorRate float64       // fraction of requests that fail with 529
	Name      string        // reported model name suffix
}

// Handler serves POST /v1/messages.
type Handler struct {
	opts  Options
	Calls atomic.Int64
}

// New returns a mock handler.
func New(opts Options) *Handler {
	if opts.Words == 0 {
		opts.Words = 40
	}
	return &Handler{opts: opts}
}

type request struct {
	Model     string `json:"model"`
	MaxTokens int    `json:"max_tokens"`
	System    string `json:"system"`
	Stream    bool   `json:"stream"`
	Messages  []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
}

var vocabulary = strings.Fields("the gateway routes each request to a healthy upstream and streams tokens back while it counts usage enforces limits and records metrics for every tenant")

func (h *Handler) words(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = vocabulary[i%len(vocabulary)]
	}
	return out
}

func writeErr(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"type":"error","error":{"type":%q,"message":%q}}`, typ, msg)
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
		writeErr(w, http.StatusNotFound, "not_found_error", "not found")
		return
	}
	h.Calls.Add(1)
	if r.Header.Get("anthropic-version") == "" || r.Header.Get("x-api-key") == "" {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "missing anthropic-version or x-api-key header")
		return
	}
	var req request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.MaxTokens <= 0 || len(req.Messages) == 0 {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "model, max_tokens and messages are required")
		return
	}
	prompt := req.System
	for _, m := range req.Messages {
		prompt += "\n" + m.Content
	}
	if strings.Contains(prompt, "[[fail]]") || (h.opts.ErrorRate > 0 && rand.Float64() < h.opts.ErrorRate) {
		writeErr(w, 529, "overloaded_error", "mock upstream is overloaded")
		return
	}
	inTokens := max(1, len(strings.Fields(prompt))*4/3)
	words := h.words(min(h.opts.Words, req.MaxTokens))
	stop := "end_turn"
	if h.opts.Words > req.MaxTokens {
		stop = "max_tokens"
	}
	if strings.Contains(prompt, "[[refuse]]") {
		words, stop = nil, "refusal"
	}
	if strings.Contains(prompt, "[[echo]]") {
		// Repeat the last user message back, so tests can see what the upstream received.
		words = strings.Fields(req.Messages[len(req.Messages)-1].Content)
	}
	model := req.Model
	if h.opts.Name != "" {
		model += "-" + h.opts.Name
	}
	if h.opts.TTFT > 0 {
		select {
		case <-time.After(h.opts.TTFT):
		case <-r.Context().Done():
			return
		}
	}
	id := fmt.Sprintf("msg_mock_%d", h.Calls.Load())
	if !req.Stream {
		content := []map[string]string{}
		if len(words) > 0 {
			content = append(content, map[string]string{"type": "text", "text": strings.Join(words, " ")})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"id": id, "type": "message", "role": "assistant", "model": model, "content": content,
			"stop_reason": stop, "usage": map[string]int{"input_tokens": inTokens, "output_tokens": len(words)},
		})
		return
	}
	h.stream(w, r, id, model, words, stop, inTokens, strings.Contains(prompt, "[[cut]]"))
}

func (h *Handler) stream(w http.ResponseWriter, r *http.Request, id, model string, words []string, stop string, in int, cut bool) {
	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	send := func(event string, data any) bool {
		raw, _ := json.Marshal(data)
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	send("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": id, "type": "message", "role": "assistant", "model": model, "content": []any{},
		"usage": map[string]int{"input_tokens": in, "output_tokens": 1}}})
	send("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]string{"type": "text", "text": ""}})
	var gap time.Duration
	if h.opts.TokenRate > 0 {
		gap = time.Second / time.Duration(h.opts.TokenRate)
	}
	for i, word := range words {
		if cut && i == len(words)/2 {
			return // connection closes without message_stop
		}
		text := word
		if i > 0 {
			text = " " + word
		}
		if !send("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]string{"type": "text_delta", "text": text}}) {
			return
		}
		if gap > 0 {
			select {
			case <-time.After(gap):
			case <-r.Context().Done():
				return
			}
		}
	}
	send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	send("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop}, "usage": map[string]int{"output_tokens": len(words)}})
	send("message_stop", map[string]string{"type": "message_stop"})
}
