package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"sluice/gateway/internal/core"
)

// OpenAI talks to any OpenAI-compatible /chat/completions endpoint, such as vLLM,
// Ollama, LM Studio or a hosted service. baseURL includes the version path, for
// example http://localhost:11434/v1.
type OpenAI struct {
	name    string
	baseURL string
	apiKey  string
	timeout time.Duration
	client  *http.Client
}

// NewOpenAI returns an OpenAI-compatible provider.
func NewOpenAI(name, baseURL, apiKey string, timeout time.Duration, maxIdle int) *OpenAI {
	return &OpenAI{name: name, baseURL: baseURL, apiKey: apiKey, timeout: timeout, client: newHTTPClient(maxIdle)}
}

func (o *OpenAI) Name() string { return o.name }

type oaMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type oaRequest struct {
	Model         string      `json:"model"`
	Messages      []oaMessage `json:"messages"`
	MaxTokens     int         `json:"max_tokens,omitempty"`
	Temperature   *float64    `json:"temperature,omitempty"`
	Stream        bool        `json:"stream,omitempty"`
	StreamOptions *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options,omitempty"`
	User string `json:"user,omitempty"`
}

type oaUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

func oaStop(reason string) core.StopReason {
	switch reason {
	case "stop", "tool_calls", "function_call":
		return core.StopEnd
	case "length":
		return core.StopLength
	case "content_filter":
		return core.StopRefusal
	}
	return core.StopUnknown
}

func (o *OpenAI) do(ctx context.Context, req *core.Request, stream bool) (*http.Response, error) {
	out := oaRequest{Model: req.Model, MaxTokens: req.MaxTokens, Temperature: req.Temperature, Stream: stream, User: req.User}
	if req.System != "" {
		out.Messages = append(out.Messages, oaMessage{Role: "system", Content: req.System})
	}
	for _, m := range req.Messages {
		out.Messages = append(out.Messages, oaMessage{Role: string(m.Role), Content: m.Content})
	}
	if stream {
		out.StreamOptions = &struct {
			IncludeUsage bool `json:"include_usage"`
		}{IncludeUsage: true}
	}
	body, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, o.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	if o.apiKey != "" {
		hreq.Header.Set("Authorization", "Bearer "+o.apiKey)
	}
	resp, err := o.client.Do(hreq)
	if err != nil {
		return nil, networkError(o.name, ctx, err)
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, statusError(o.name, resp)
	}
	return resp, nil
}

// Complete sends a non-streaming request.
func (o *OpenAI) Complete(ctx context.Context, req *core.Request) (*core.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	resp, err := o.do(ctx, req, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var r struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			Message      oaMessage `json:"message"`
			FinishReason string    `json:"finish_reason"`
		} `json:"choices"`
		Usage oaUsage `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, decodeError(o.name, err)
	}
	if len(r.Choices) == 0 {
		return nil, decodeError(o.name, io.ErrUnexpectedEOF)
	}
	return &core.Response{
		ID:         r.ID,
		Model:      r.Model,
		Text:       r.Choices[0].Message.Content,
		StopReason: oaStop(r.Choices[0].FinishReason),
		Usage:      core.Usage{InputTokens: r.Usage.PromptTokens, OutputTokens: r.Usage.CompletionTokens},
	}, nil
}

// Stream sends a streaming request.
func (o *OpenAI) Stream(ctx context.Context, req *core.Request) (core.Stream, error) {
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	resp, err := o.do(ctx, req, true)
	if err != nil {
		cancel()
		return nil, err
	}
	return &oaStream{name: o.name, body: resp.Body, sse: newSSEReader(resp.Body), cancel: cancel}, nil
}

type oaStream struct {
	name   string
	body   io.ReadCloser
	sse    *sseReader
	cancel context.CancelFunc
	model  string
	usage  core.Usage
	stop   core.StopReason
	done   bool
}

func (s *oaStream) finish() core.Chunk {
	s.done = true
	if s.stop == "" {
		s.stop = core.StopUnknown
	}
	return core.Chunk{Done: true, StopReason: s.stop, Usage: s.usage, Model: s.model}
}

func (s *oaStream) Next(ctx context.Context) (core.Chunk, error) {
	if s.done {
		return core.Chunk{}, io.EOF
	}
	for {
		ev, err := s.sse.Next()
		if err != nil {
			if err == io.EOF && s.stop != "" {
				return s.finish(), nil // some servers omit [DONE]
			}
			if err == io.EOF {
				return core.Chunk{}, &core.UpstreamError{Provider: s.name, Kind: "truncated_stream", Message: "stream ended early", Retryable: true}
			}
			return core.Chunk{}, networkError(s.name, ctx, err)
		}
		if string(ev.Data) == "[DONE]" {
			return s.finish(), nil
		}
		if len(ev.Data) == 0 {
			continue
		}
		var c struct {
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *oaUsage `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(ev.Data, &c); err != nil {
			return core.Chunk{}, decodeError(s.name, err)
		}
		if c.Error != nil {
			return core.Chunk{}, &core.UpstreamError{Provider: s.name, Kind: "stream_error", Message: c.Error.Message, Retryable: true}
		}
		if c.Model != "" {
			s.model = c.Model
		}
		if c.Usage != nil {
			s.usage = core.Usage{InputTokens: c.Usage.PromptTokens, OutputTokens: c.Usage.CompletionTokens}
		}
		if len(c.Choices) > 0 {
			ch := c.Choices[0]
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				s.stop = oaStop(*ch.FinishReason)
			}
			if ch.Delta.Content != "" {
				return core.Chunk{Text: ch.Delta.Content, Model: s.model}, nil
			}
		}
	}
}

func (s *oaStream) Close() error {
	s.cancel()
	return s.body.Close()
}
