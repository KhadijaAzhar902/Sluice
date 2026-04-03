// Package core holds the provider-neutral request and response types that flow through the gateway.
package core

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Role of a chat message.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// Message is one turn of a conversation. Only text content is supported.
type Message struct {
	Role    Role
	Content string
}

// StopReason says why generation ended, in provider-neutral terms.
type StopReason string

const (
	StopEnd     StopReason = "stop"
	StopLength  StopReason = "length"
	StopRefusal StopReason = "refusal"
	StopUnknown StopReason = "unknown"
)

// Request is a chat request after the gateway has parsed and authorized it.
type Request struct {
	Model       string // upstream model id (set by the router per target)
	System      string
	Messages    []Message
	MaxTokens   int
	Temperature *float64
	Stream      bool
	User        string
}

// Clone returns a copy that can be modified per upstream target.
func (r *Request) Clone() *Request {
	c := *r
	c.Messages = append([]Message(nil), r.Messages...)
	return &c
}

// Usage counts tokens for one request.
type Usage struct {
	InputTokens  int
	OutputTokens int
}

// Response is a complete (non-streamed) answer.
type Response struct {
	ID         string
	Model      string // upstream model that answered
	Text       string
	StopReason StopReason
	Usage      Usage
}

// Chunk is one piece of a streamed answer. The last chunk has Done set and carries
// the stop reason and usage.
type Chunk struct {
	Text       string
	Done       bool
	StopReason StopReason
	Usage      Usage
	Model      string
}

// Stream yields chunks until a chunk with Done set, or an error.
type Stream interface {
	Next(ctx context.Context) (Chunk, error)
	Close() error
}

// Provider is an upstream that can answer chat requests.
type Provider interface {
	Name() string
	Complete(ctx context.Context, req *Request) (*Response, error)
	Stream(ctx context.Context, req *Request) (Stream, error)
}

// UpstreamError is a failure talking to an upstream. Retryable errors are technical
// failures (network, timeouts, 429, 5xx) that justify trying the next target.
// A refusal is never an error: it is a normal Response with StopRefusal.
type UpstreamError struct {
	Provider   string
	Status     int // HTTP status, 0 for network errors
	Kind       string
	Message    string
	Retryable  bool
	RetryAfter time.Duration
}

func (e *UpstreamError) Error() string {
	if e.Status == 0 {
		return fmt.Sprintf("%s: %s: %s", e.Provider, e.Kind, e.Message)
	}
	return fmt.Sprintf("%s: HTTP %d %s: %s", e.Provider, e.Status, e.Kind, e.Message)
}

// IsRetryable reports whether err is a technical upstream failure worth failing over.
func IsRetryable(err error) bool {
	var ue *UpstreamError
	if errors.As(err, &ue) {
		return ue.Retryable
	}
	return false
}
