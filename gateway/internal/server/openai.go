package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"sluice/gateway/internal/core"
)

// The public API is the OpenAI chat completions format, which most SDKs and tools
// already speak. These types cover the text subset the gateway supports.

type chatMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type chatRequest struct {
	Model               string        `json:"model"`
	Messages            []chatMessage `json:"messages"`
	MaxTokens           *int          `json:"max_tokens"`
	MaxCompletionTokens *int          `json:"max_completion_tokens"`
	Temperature         *float64      `json:"temperature"`
	Stream              bool          `json:"stream"`
	StreamOptions       *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	User string `json:"user"`
}

// text extracts the text of a message content, which is either a string or an array
// of parts. Only text parts are supported.
func (m chatMessage) text() (string, error) {
	if len(m.Content) == 0 || string(m.Content) == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(m.Content, &s); err == nil {
		return s, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(m.Content, &parts); err != nil {
		return "", errors.New("content must be a string or an array of parts")
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type != "text" {
			return "", fmt.Errorf("content part type %q is not supported (text only)", p.Type)
		}
		b.WriteString(p.Text)
	}
	return b.String(), nil
}

// toCore converts and validates a request. maxOut caps max_tokens.
func (r *chatRequest) toCore(maxOut int) (*core.Request, error) {
	if r.Model == "" {
		return nil, errors.New("model is required")
	}
	if len(r.Messages) == 0 {
		return nil, errors.New("messages must not be empty")
	}
	out := &core.Request{Temperature: r.Temperature, Stream: r.Stream, User: r.User}
	var system []string
	for i, m := range r.Messages {
		text, err := m.text()
		if err != nil {
			return nil, fmt.Errorf("messages[%d]: %w", i, err)
		}
		switch m.Role {
		case "system", "developer":
			system = append(system, text)
		case "user", "assistant":
			out.Messages = append(out.Messages, core.Message{Role: core.Role(m.Role), Content: text})
		default:
			return nil, fmt.Errorf("messages[%d]: role %q is not supported", i, m.Role)
		}
	}
	if len(out.Messages) == 0 {
		return nil, errors.New("at least one user message is required")
	}
	out.System = strings.Join(system, "\n\n")
	switch {
	case r.MaxCompletionTokens != nil:
		out.MaxTokens = *r.MaxCompletionTokens
	case r.MaxTokens != nil:
		out.MaxTokens = *r.MaxTokens
	default:
		out.MaxTokens = min(4096, maxOut)
	}
	if out.MaxTokens <= 0 {
		return nil, errors.New("max_tokens must be positive")
	}
	if out.MaxTokens > maxOut {
		return nil, fmt.Errorf("max_tokens %d exceeds this gateway's limit of %d", out.MaxTokens, maxOut)
	}
	if r.Temperature != nil && (*r.Temperature < 0 || *r.Temperature > 2) {
		return nil, errors.New("temperature must be between 0 and 2")
	}
	return out, nil
}

func finishReason(s core.StopReason) string {
	switch s {
	case core.StopEnd:
		return "stop"
	case core.StopLength:
		return "length"
	case core.StopRefusal:
		return "content_filter"
	}
	return "stop"
}

type usageJSON struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

func toUsage(u core.Usage) usageJSON {
	return usageJSON{u.InputTokens, u.OutputTokens, u.InputTokens + u.OutputTokens}
}

type chatResponse struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	Model   string `json:"model"`
	Choices []struct {
		Index   int `json:"index"`
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage usageJSON `json:"usage"`
}

type chunkChoice struct {
	Index int `json:"index"`
	Delta struct {
		Role    string `json:"role,omitempty"`
		Content string `json:"content,omitempty"`
	} `json:"delta"`
	FinishReason *string `json:"finish_reason"`
}

type chatChunk struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Created int64         `json:"created"`
	Model   string        `json:"model"`
	Choices []chunkChoice `json:"choices"`
	Usage   *usageJSON    `json:"usage,omitempty"`
}

type apiError struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code,omitempty"`
	} `json:"error"`
}
