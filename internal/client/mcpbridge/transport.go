// Package mcpbridge bridges a local stdio MCP client (such as Google
// Antigravity) to a toolgate gateway's Streamable HTTP /mcp endpoint,
// attaching fresh authentication, workspace, attestation, tool-search, and
// optional session headers on every request.
package mcpbridge

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/solidDoWant/toolgate/internal/auth"
)

// MaxRequestBodyBytes bounds how large a request body may be buffered in
// memory so a 401 response can be retried once with refreshed credentials.
const MaxRequestBodyBytes = 16 << 20

// maxDrainBytes bounds how much of a 401 response body is drained before
// retrying so the underlying HTTP connection can be reused cleanly.
const maxDrainBytes = 4 << 10

// Credentials holds the HTTP header values attached to gateway requests.
type Credentials struct {
	AccessToken string
	Attestation string
	Workspace   string
	Session     string
	ToolSearch  string
}

// Provider supplies gateway credentials for outgoing HTTP requests.
// Refresh is invoked once after an HTTP 401 response and should invalidate
// any cached token or re-sign an attestation assertion before returning
// updated credentials.
type Provider interface {
	Credentials(ctx context.Context) (Credentials, error)
	Refresh(ctx context.Context) (Credentials, error)
}

// RoundTripper is an http.RoundTripper that attaches dynamic toolgate headers
// to every request and retries once on HTTP 401 after calling Provider.Refresh.
type RoundTripper struct {
	Base     http.RoundTripper
	Provider Provider
	Log      *slog.Logger
}

// RoundTrip attaches credentials, executes the request, and retries once if
// the gateway answers with HTTP 401.
func (rt *RoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if rt.Provider == nil {
		return nil, fmt.Errorf("mcpbridge: credential provider is required")
	}

	base := rt.Base
	if base == nil {
		base = http.DefaultTransport
	}

	replay, err := prepareReplay(request)
	if err != nil {
		return nil, err
	}

	creds, err := rt.Provider.Credentials(request.Context())
	if err != nil {
		return nil, fmt.Errorf("mcpbridge: load credentials: %w", err)
	}

	attempt, err := cloneWithBody(request, replay)
	if err != nil {
		return nil, fmt.Errorf("mcpbridge: clone request body: %w", err)
	}

	applyHeaders(attempt.Header, creds)

	response, err := base.RoundTrip(attempt)
	if err != nil || response.StatusCode != http.StatusUnauthorized {
		return response, err
	}

	// Drain a bounded prefix and close before retrying so the connection
	// can be reused and no file descriptor leaks.
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxDrainBytes))
	_ = response.Body.Close()

	if rt.Log != nil {
		rt.Log.Info("gateway returned 401; refreshing credentials and retrying once")
	}

	fresh, err := rt.Provider.Refresh(request.Context())
	if err != nil {
		return nil, fmt.Errorf("mcpbridge: refresh credentials after 401: %w", err)
	}

	retry, err := cloneWithBody(request, replay)
	if err != nil {
		return nil, fmt.Errorf("mcpbridge: replay request body after 401: %w", err)
	}

	applyHeaders(retry.Header, fresh)

	return base.RoundTrip(retry)
}

type bodyReplayer func() (io.ReadCloser, error)

func prepareReplay(request *http.Request) (bodyReplayer, error) {
	if request.Body == nil || request.Body == http.NoBody {
		return nil, nil
	}

	if request.GetBody != nil {
		return request.GetBody, nil
	}

	data, err := io.ReadAll(io.LimitReader(request.Body, MaxRequestBodyBytes+1))
	_ = request.Body.Close()

	if err != nil {
		return nil, fmt.Errorf("mcpbridge: buffer request body: %w", err)
	}

	if len(data) > MaxRequestBodyBytes {
		return nil, fmt.Errorf("mcpbridge: request body exceeds %d bytes", MaxRequestBodyBytes)
	}

	return func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	}, nil
}

func cloneWithBody(request *http.Request, replay bodyReplayer) (*http.Request, error) {
	clone := request.Clone(request.Context())

	if replay != nil {
		body, err := replay()
		if err != nil {
			return nil, err
		}

		clone.Body = body
		clone.GetBody = replay
	}

	return clone, nil
}

func applyHeaders(header http.Header, creds Credentials) {
	if creds.AccessToken != "" {
		header.Set("Authorization", "Bearer "+creds.AccessToken)
	} else {
		header.Del("Authorization")
	}

	setOrDelete(header, auth.WorkspaceHeader, creds.Workspace)
	setOrDelete(header, auth.AttestationHeader, creds.Attestation)
	setOrDelete(header, auth.ToolSearchHeader, creds.ToolSearch)
	setOrDelete(header, auth.SessionHeader, creds.Session)
}

func setOrDelete(header http.Header, name, value string) {
	if value != "" {
		header.Set(name, value)
	} else {
		header.Del(name)
	}
}
