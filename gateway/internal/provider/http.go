// Package provider implements upstream LLM APIs over raw HTTP: the Anthropic Messages API
// and OpenAI-compatible chat completions (vLLM, Ollama, LM Studio and similar).
package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"sluice/gateway/internal/core"
)

// newHTTPClient returns a client with a tuned, pooled transport for one upstream.
// The overall timeout is applied per request through the context instead, so that
// long streams are not cut off by http.Client.Timeout.
func newHTTPClient(maxIdle int) *http.Client {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          maxIdle,
		MaxIdleConnsPerHost:   maxIdle,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		ResponseHeaderTimeout: 0,
	}
	return &http.Client{Transport: tr}
}

// retryableStatus reports whether an HTTP status is a technical failure worth trying
// another target for.
func retryableStatus(code int) bool {
	switch code {
	case http.StatusRequestTimeout, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout, 529:
		return true
	}
	return false
}

// networkError wraps a transport failure. Cancellation by our own caller is not
// retryable: the client went away.
func networkError(provider string, ctx context.Context, err error) error {
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return err
	}
	kind := "network_error"
	if errors.Is(err, context.DeadlineExceeded) {
		kind = "timeout"
	}
	return &core.UpstreamError{Provider: provider, Kind: kind, Message: err.Error(), Retryable: true}
}

// statusError builds an UpstreamError from a non-2xx response. The body is read up
// to 64 KiB and parsed for the common {"error": {"type", "message"}} shape.
func statusError(provider string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var parsed struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Code    any    `json:"code"`
		} `json:"error"`
	}
	ue := &core.UpstreamError{
		Provider:  provider,
		Status:    resp.StatusCode,
		Kind:      "http_error",
		Message:   string(body),
		Retryable: retryableStatus(resp.StatusCode),
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Error.Message != "" {
		ue.Message = parsed.Error.Message
		if parsed.Error.Type != "" {
			ue.Kind = parsed.Error.Type
		}
	}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if secs, err := strconv.Atoi(ra); err == nil {
			ue.RetryAfter = time.Duration(secs) * time.Second
		}
	}
	return ue
}

// decodeError reports a response we could not understand. It is retryable: a
// garbled reply is a technical failure of that upstream.
func decodeError(provider string, err error) error {
	return &core.UpstreamError{Provider: provider, Kind: "bad_response", Message: fmt.Sprint(err), Retryable: true}
}
