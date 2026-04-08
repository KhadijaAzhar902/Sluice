package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"sluice/gateway/internal/core"
)

// AnthropicVersion is the Messages API version the gateway speaks. From this version
// the API rejects sampling parameters (temperature, top_p, top_k), so they are not sent.
const AnthropicVersion = "2026-10-21"

// Anthropic talks to the Anthropic Messages API (or anything that speaks it, such as
// the bundled mock upstream).
type Anthropic struct {
	name    string
	baseURL string
	apiKey  string
	timeout time.Duration
	client  *http.Client
}

// NewAnthropic returns a provider for baseURL (for example https://api.anthropic.com).
func NewAnthropic(name, baseURL, apiKey string, timeout time.Duration, maxIdle int) *Anthropic {
	return &Anthropic{name: name, baseURL: baseURL, apiKey: apiKey, timeout: timeout, client: newHTTPClient(maxIdle)}
}

func (a *Anthropic) Name() string { return a.name }

type anthropicMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type anthropicRequest struct {
	Model     string             `json:"model"`
	MaxTokens int                `json:"max_tokens"`
	System    string             `json:"system,omitempty"`
	Messages  []anthropicMessage `json:"messages"`
	Stream    bool               `json:"stream,omitempty"`
	Metadata  *struct {
		UserID string `json:"user_id,omitempty"`
	} `json:"metadata,omitempty"`
}

type anthropicUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

type anthropicResponse struct {
	ID         string `json:"id"`
	Model      string `json:"model"`
	StopReason string `json:"stop_reason"`
	Content    []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Usage anthropicUsage `json:"usage"`
}

func anthropicStop(reason string) core.StopReason {
	switch reason {
	case "end_turn", "stop_sequence", "tool_use", "pause_turn":
		return core.StopEnd
	case "max_tokens", "model_context_window_exceeded":
		return core.StopLength
	case "refusal":
		return core.StopRefusal
	}
	return core.StopUnknown
}

func (a *Anthropic) body(req *core.Request, stream bool) ([]byte, error) {
	out := anthropicRequest{Model: req.Model, MaxTokens: req.MaxTokens, System: req.System, Stream: stream}
	for _, m := range req.Messages {
		out.Messages = append(out.Messages, anthropicMessage{Role: string(m.Role), Content: m.Content})
	}
	if req.User != "" {
		out.Metadata = &struct {
			UserID string `json:"user_id,omitempty"`
		}{UserID: req.User}
	}
	return json.Marshal(out)
}

func (a *Anthropic) do(ctx context.Context, req *core.Request, stream bool) (*http.Response, error) {
	body, err := a.body(req, stream)
	if err != nil {
		return nil, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("anthropic-version", AnthropicVersion)
	hreq.Header.Set("x-api-key", a.apiKey)
	if stream {
		hreq.Header.Set("Accept", "text/event-stream")
	}
	resp, err := a.client.Do(hreq)
	if err != nil {
		return nil, networkError(a.name, ctx, err)
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, statusError(a.name, resp)
	}
	return resp, nil
}

// Complete sends a non-streaming request.
func (a *Anthropic) Complete(ctx context.Context, req *core.Request) (*core.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	resp, err := a.do(ctx, req, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var ar anthropicResponse
	if err := json.NewDecoder(resp.Body).Decode(&ar); err != nil {
		return nil, decodeError(a.name, err)
	}
	var text strings.Builder
	for _, c := range ar.Content {
		if c.Type == "text" {
			text.WriteString(c.Text)
		}
	}
	return &core.Response{
		ID:         ar.ID,
		Model:      ar.Model,
		Text:       text.String(),
		StopReason: anthropicStop(ar.StopReason),
		Usage:      core.Usage{InputTokens: ar.Usage.InputTokens, OutputTokens: ar.Usage.OutputTokens},
	}, nil
}

// Stream sends a streaming request and returns its chunks.
func (a *Anthropic) Stream(ctx context.Context, req *core.Request) (core.Stream, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	resp, err := a.do(ctx, req, true)
	if err != nil {
		cancel()
		return nil, err
	}
	return &anthropicStream{name: a.name, body: resp.Body, sse: newSSEReader(resp.Body), cancel: cancel}, nil
}

type anthropicStream struct {
	name   string
	body   io.ReadCloser
	sse    *sseReader
	cancel context.CancelFunc
	model  string
	usage  core.Usage
	stop   core.StopReason
	done   bool
}

func (s *anthropicStream) Next(ctx context.Context) (core.Chunk, error) {
	if s.done {
		return core.Chunk{}, io.EOF
	}
	for {
		ev, err := s.sse.Next()
		if err != nil {
			if err == io.EOF {
				// The upstream closed without message_stop: a truncated stream.
				return core.Chunk{}, &core.UpstreamError{Provider: s.name, Kind: "truncated_stream", Message: "stream ended before message_stop", Retryable: true}
			}
			return core.Chunk{}, networkError(s.name, ctx, err)
		}
		switch ev.Event {
		case "message_start":
			var m struct {
				Message struct {
					Model string         `json:"model"`
					Usage anthropicUsage `json:"usage"`
				} `json:"message"`
			}
			if err := json.Unmarshal(ev.Data, &m); err != nil {
				return core.Chunk{}, decodeError(s.name, err)
			}
			s.model = m.Message.Model
			s.usage.InputTokens = m.Message.Usage.InputTokens
		case "content_block_delta":
			var d struct {
				Delta struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"delta"`
			}
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				return core.Chunk{}, decodeError(s.name, err)
			}
			if d.Delta.Type == "text_delta" && d.Delta.Text != "" {
				return core.Chunk{Text: d.Delta.Text, Model: s.model}, nil
			}
		case "message_delta":
			var d struct {
				Delta struct {
					StopReason string `json:"stop_reason"`
				} `json:"delta"`
				Usage struct {
					InputTokens  *int `json:"input_tokens"`
					OutputTokens int  `json:"output_tokens"`
				} `json:"usage"`
			}
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				return core.Chunk{}, decodeError(s.name, err)
			}
			if d.Delta.StopReason != "" {
				s.stop = anthropicStop(d.Delta.StopReason)
			}
			s.usage.OutputTokens = d.Usage.OutputTokens
			if d.Usage.InputTokens != nil {
				s.usage.InputTokens = *d.Usage.InputTokens
			}
		case "message_stop":
			s.done = true
			if s.stop == "" {
				s.stop = core.StopUnknown
			}
			return core.Chunk{Done: true, StopReason: s.stop, Usage: s.usage, Model: s.model}, nil
		case "error":
			var e struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = json.Unmarshal(ev.Data, &e)
			retry := e.Error.Type == "overloaded_error" || e.Error.Type == "api_error" || e.Error.Type == "rate_limit_error"
			return core.Chunk{}, &core.UpstreamError{Provider: s.name, Kind: e.Error.Type, Message: e.Error.Message, Retryable: retry}
		}
		// ping, content_block_start/stop, thinking deltas: nothing to forward.
	}
}

func (s *anthropicStream) Close() error {
	s.cancel()
	return s.body.Close()
}
