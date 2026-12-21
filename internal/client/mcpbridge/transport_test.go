package mcpbridge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/solidDoWant/toolgate/internal/auth"
)

type stubProvider struct {
	credsFunc   func(ctx context.Context) (Credentials, error)
	refreshFunc func(ctx context.Context) (Credentials, error)
	credsCalls  atomic.Int32
	refreshCall atomic.Int32
}

func (p *stubProvider) Credentials(ctx context.Context) (Credentials, error) {
	p.credsCalls.Add(1)

	return p.credsFunc(ctx)
}

func (p *stubProvider) Refresh(ctx context.Context) (Credentials, error) {
	p.refreshCall.Add(1)

	return p.refreshFunc(ctx)
}

func TestRoundTripperAttachesDynamicHeaders(t *testing.T) {
	t.Parallel()

	var received http.Header

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		received = request.Header.Clone()

		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider := &stubProvider{
		credsFunc: func(_ context.Context) (Credentials, error) {
			return Credentials{
				AccessToken: "tok-1",
				Attestation: "att-1",
				Workspace:   "host/repo",
				Session:     "sess-1",
				ToolSearch:  "on",
			}, nil
		},
		refreshFunc: func(_ context.Context) (Credentials, error) {
			t.Fatal("unexpected refresh call")

			return Credentials{}, nil
		},
	}

	client := &http.Client{Transport: &RoundTripper{Base: http.DefaultTransport, Provider: provider}}

	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)

	response, err := client.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())

	assert.Equal(t, http.StatusOK, response.StatusCode)
	assert.Equal(t, "Bearer tok-1", received.Get("Authorization"))
	assert.Equal(t, "host/repo", received.Get(auth.WorkspaceHeader))
	assert.Equal(t, "att-1", received.Get(auth.AttestationHeader))
	assert.Equal(t, "sess-1", received.Get(auth.SessionHeader))
	assert.Equal(t, "on", received.Get(auth.ToolSearchHeader))
	assert.Equal(t, int32(1), provider.credsCalls.Load())
	assert.Equal(t, int32(0), provider.refreshCall.Load())
}

func TestRoundTripperOmitsOptionalHeadersWhenEmpty(t *testing.T) {
	t.Parallel()

	var received http.Header

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		received = request.Header.Clone()

		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider := &stubProvider{
		credsFunc: func(_ context.Context) (Credentials, error) {
			return Credentials{
				AccessToken: "tok-1",
				Workspace:   "host/repo",
			}, nil
		},
		refreshFunc: func(_ context.Context) (Credentials, error) {
			return Credentials{}, errors.New("unexpected")
		},
	}

	client := &http.Client{Transport: &RoundTripper{Provider: provider}}

	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	request.Header.Set(auth.SessionHeader, "stale-session")
	request.Header.Set(auth.AttestationHeader, "stale-att")

	response, err := client.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())

	assert.Equal(t, "Bearer tok-1", received.Get("Authorization"))
	assert.Equal(t, "host/repo", received.Get(auth.WorkspaceHeader))
	assert.Empty(t, received.Get(auth.AttestationHeader))
	assert.Empty(t, received.Get(auth.SessionHeader))
	assert.Empty(t, received.Get(auth.ToolSearchHeader))
}

func TestRoundTripperRetriesOnceOn401AndReplaysBody(t *testing.T) {
	t.Parallel()

	var (
		attempts   atomic.Int32
		seenBodies []string
		seenAuth   []string
		seenAtt    []string
	)

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		require.NoError(t, err)

		seenBodies = append(seenBodies, string(body))
		seenAuth = append(seenAuth, request.Header.Get("Authorization"))
		seenAtt = append(seenAtt, request.Header.Get(auth.AttestationHeader))

		if attempts.Add(1) == 1 {
			writer.WriteHeader(http.StatusUnauthorized)
			_, _ = writer.Write([]byte("expired"))

			return
		}

		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider := &stubProvider{
		credsFunc: func(_ context.Context) (Credentials, error) {
			return Credentials{AccessToken: "old-tok", Attestation: "old-att", Workspace: "host/repo"}, nil
		},
		refreshFunc: func(_ context.Context) (Credentials, error) {
			return Credentials{AccessToken: "new-tok", Attestation: "new-att", Workspace: "host/repo"}, nil
		},
	}

	rt := &RoundTripper{Provider: provider}
	payload := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, io.NopCloser(strings.NewReader(payload)))
	require.NoError(t, err)

	request.GetBody = nil

	response, err := rt.RoundTrip(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())

	assert.Equal(t, http.StatusOK, response.StatusCode)
	assert.Equal(t, int32(2), attempts.Load())
	assert.Equal(t, int32(1), provider.refreshCall.Load())
	assert.Equal(t, []string{payload, payload}, seenBodies)
	assert.Equal(t, []string{"Bearer old-tok", "Bearer new-tok"}, seenAuth)
	assert.Equal(t, []string{"old-att", "new-att"}, seenAtt)
}

func TestRoundTripperStopsAfterSingleRetryOnRepeated401(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		writer.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	provider := &stubProvider{
		credsFunc: func(_ context.Context) (Credentials, error) {
			return Credentials{AccessToken: "old-tok"}, nil
		},
		refreshFunc: func(_ context.Context) (Credentials, error) {
			return Credentials{AccessToken: "new-tok"}, nil
		},
	}

	client := &http.Client{Transport: &RoundTripper{Provider: provider}}

	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)

	response, err := client.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())

	assert.Equal(t, http.StatusUnauthorized, response.StatusCode)
	assert.Equal(t, int32(2), attempts.Load())
	assert.Equal(t, int32(1), provider.refreshCall.Load())
}

func TestRoundTripperReturnsRefreshErrorOn401(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	provider := &stubProvider{
		credsFunc: func(_ context.Context) (Credentials, error) {
			return Credentials{AccessToken: "old-tok"}, nil
		},
		refreshFunc: func(_ context.Context) (Credentials, error) {
			return Credentials{}, errors.New("refresh denied")
		},
	}

	client := &http.Client{Transport: &RoundTripper{Provider: provider}}

	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)

	response, err := client.Do(request)
	require.ErrorContains(t, err, "refresh denied")
	assert.Nil(t, response)
}

func TestRoundTripperRejectsOversizedBody(t *testing.T) {
	t.Parallel()

	provider := &stubProvider{
		credsFunc: func(_ context.Context) (Credentials, error) {
			return Credentials{AccessToken: "tok"}, nil
		},
		refreshFunc: func(_ context.Context) (Credentials, error) {
			return Credentials{}, nil
		},
	}

	rt := &RoundTripper{Provider: provider}
	body := io.NopCloser(bytes.NewReader(make([]byte, MaxRequestBodyBytes+1)))

	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:1", body)
	require.NoError(t, err)

	request.GetBody = nil

	response, err := rt.RoundTrip(request)
	require.ErrorContains(t, err, "exceeds")
	assert.Nil(t, response)
}

func TestRoundTripperReturnsReplayError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		failOnCall      int32
		wantErrContains string
		wantAttempts    int32
		wantRefreshes   int32
	}{
		{
			name:            "initial attempt replay fails",
			failOnCall:      1,
			wantErrContains: "initial replay failed",
			wantAttempts:    0,
			wantRefreshes:   0,
		},
		{
			name:            "401 retry replay fails",
			failOnCall:      2,
			wantErrContains: "retry replay failed",
			wantAttempts:    1,
			wantRefreshes:   1,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var (
				attempts    atomic.Int32
				replayCalls atomic.Int32
			)

			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				writer.WriteHeader(http.StatusUnauthorized)
			}))
			defer server.Close()

			provider := &stubProvider{
				credsFunc: func(_ context.Context) (Credentials, error) {
					return Credentials{AccessToken: "old-tok"}, nil
				},
				refreshFunc: func(_ context.Context) (Credentials, error) {
					return Credentials{AccessToken: "new-tok"}, nil
				},
			}

			rt := &RoundTripper{Provider: provider}
			payload := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`

			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, io.NopCloser(strings.NewReader(payload)))
			require.NoError(t, err)

			request.GetBody = func() (io.ReadCloser, error) {
				call := replayCalls.Add(1)
				if call == testCase.failOnCall {
					if testCase.failOnCall == 1 {
						return nil, errors.New("initial replay failed")
					}

					return nil, errors.New("retry replay failed")
				}

				return io.NopCloser(strings.NewReader(payload)), nil
			}

			response, err := rt.RoundTrip(request)
			require.ErrorContains(t, err, testCase.wantErrContains)
			assert.Nil(t, response)
			assert.Equal(t, testCase.wantAttempts, attempts.Load())
			assert.Equal(t, testCase.wantRefreshes, provider.refreshCall.Load())
		})
	}
}
