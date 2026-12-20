package main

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

func TestValidateLoopbackListenAddr(t *testing.T) {
	tests := []struct {
		name    string
		addr    string
		wantErr require.ErrorAssertionFunc
	}{
		{name: "ipv4 loopback with port", addr: "127.0.0.1:4318", wantErr: require.NoError},
		{name: "ipv4 loopback ephemeral port", addr: "127.0.0.1:0", wantErr: require.NoError},
		{name: "wildcard ipv4 refused", addr: "0.0.0.0:4318", wantErr: require.Error},
		{name: "wildcard ipv6 refused", addr: "[::]:4318", wantErr: require.Error},
		{name: "ipv6 loopback refused", addr: "[::1]:4318", wantErr: require.Error},
		{name: "lan ip refused", addr: "192.168.1.10:4318", wantErr: require.Error},
		{name: "hostname refused", addr: "localhost:4318", wantErr: require.Error},
		{name: "missing port refused", addr: "127.0.0.1", wantErr: require.Error},
		{name: "empty port refused", addr: "127.0.0.1:", wantErr: require.Error},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			err := validateLoopbackListenAddr(testCase.addr)
			testCase.wantErr(t, err)
		})
	}
}

func TestOTLPProxyForwardsTracesAndLogsWithFreshHeaders(t *testing.T) {
	for _, path := range []string{"/v1/traces", "/v1/logs"} {
		t.Run(path, func(t *testing.T) {
			var (
				gotPath        string
				gotAuth        string
				gotWorkspace   string
				gotAttestation string
				gotContentType string
				gotEncoding    string
				gotBody        []byte
			)

			upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				gotPath = request.URL.Path
				gotAuth = request.Header.Get("Authorization")
				gotWorkspace = request.Header.Get(auth.WorkspaceHeader)
				gotAttestation = request.Header.Get(auth.AttestationHeader)
				gotContentType = request.Header.Get("Content-Type")
				gotEncoding = request.Header.Get("Content-Encoding")
				gotBody, _ = io.ReadAll(request.Body)

				writer.Header().Set("Content-Type", "application/json")
				writer.WriteHeader(http.StatusOK)
				_, _ = writer.Write([]byte(`{}`))
			}))
			defer upstream.Close()

			proxy := newOTLPProxy(upstream.URL, io.Discard, func(string) string { return "" })
			proxy.headers = func(context.Context) (map[string]string, error) {
				return map[string]string{
					"Authorization":        "Bearer fresh-token",
					auth.WorkspaceHeader:   "workspace-abc",
					auth.AttestationHeader: "attest-xyz",
				}, nil
			}

			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(`{"ok":true}`))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Content-Encoding", "gzip")
			// Client-supplied identity headers must be overwritten.
			request.Header.Set("Authorization", "Bearer spoofed")
			request.Header.Set(auth.WorkspaceHeader, "spoofed-workspace")
			request.Header.Set(auth.AttestationHeader, "spoofed-attestation")

			recorder := httptest.NewRecorder()
			proxy.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusOK, recorder.Code)
			assert.Equal(t, path, gotPath)
			assert.Equal(t, "Bearer fresh-token", gotAuth)
			assert.Equal(t, "workspace-abc", gotWorkspace)
			assert.Equal(t, "attest-xyz", gotAttestation)
			assert.Equal(t, "application/json", gotContentType)
			assert.Equal(t, "gzip", gotEncoding)
			assert.Equal(t, `{"ok":true}`, string(gotBody))
			assert.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
			assert.Equal(t, `{}`, recorder.Body.String())
		})
	}
}

func TestOTLPProxyRefreshesOnceOnUnauthorized(t *testing.T) {
	var attempts atomic.Int32

	var bodies []string

	var authHeaders []string

	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		attempt := attempts.Add(1)
		body, _ := io.ReadAll(request.Body)
		bodies = append(bodies, string(body))
		authHeaders = append(authHeaders, request.Header.Get("Authorization"))

		if attempt == 1 {
			writer.WriteHeader(http.StatusUnauthorized)

			return
		}

		writer.Header().Set("Content-Type", "application/x-protobuf")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte("ok"))
	}))
	defer upstream.Close()

	var refreshCalls atomic.Int32

	proxy := newOTLPProxy(upstream.URL, io.Discard, func(string) string { return "" })
	proxy.headers = func(context.Context) (map[string]string, error) {
		return map[string]string{
			"Authorization":      "Bearer stale-token",
			auth.WorkspaceHeader: "ws-1",
		}, nil
	}
	proxy.refresh = func(context.Context) (string, error) {
		refreshCalls.Add(1)

		return "refreshed-token", nil
	}

	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/traces", strings.NewReader("payload-bytes"))
	request.Header.Set("Content-Type", "application/x-protobuf")

	recorder := httptest.NewRecorder()
	proxy.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, int32(2), attempts.Load())
	assert.Equal(t, int32(1), refreshCalls.Load())
	assert.Equal(t, []string{"Bearer stale-token", "Bearer refreshed-token"}, authHeaders)
	assert.Equal(t, []string{"payload-bytes", "payload-bytes"}, bodies)
}

func TestOTLPProxyStopsAfterSingleUnauthorizedRetry(t *testing.T) {
	var attempts atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		writer.WriteHeader(http.StatusUnauthorized)
	}))
	defer upstream.Close()

	proxy := newOTLPProxy(upstream.URL, io.Discard, func(string) string { return "" })
	proxy.headers = func(context.Context) (map[string]string, error) {
		return map[string]string{"Authorization": "Bearer expired"}, nil
	}
	proxy.refresh = func(context.Context) (string, error) {
		return "", errors.New("no token command")
	}

	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/logs", strings.NewReader("{}"))
	recorder := httptest.NewRecorder()
	proxy.ServeHTTP(recorder, request)

	assert.Equal(t, http.StatusUnauthorized, recorder.Code)
	assert.Equal(t, int32(2), attempts.Load())
}

func TestOTLPProxyRejectsDisallowedPathsMethodsAndLargeBodies(t *testing.T) {
	proxy := newOTLPProxy("http://127.0.0.1:1", io.Discard, func(string) string { return "" })

	t.Run("metrics path rejected", func(t *testing.T) {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/metrics", strings.NewReader("{}"))
		recorder := httptest.NewRecorder()
		proxy.ServeHTTP(recorder, request)
		assert.Equal(t, http.StatusNotFound, recorder.Code)
	})

	t.Run("get method rejected", func(t *testing.T) {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/traces", nil)
		recorder := httptest.NewRecorder()
		proxy.ServeHTTP(recorder, request)
		assert.Equal(t, http.StatusMethodNotAllowed, recorder.Code)
		assert.Equal(t, http.MethodPost, recorder.Header().Get("Allow"))
	})

	t.Run("oversized body rejected", func(t *testing.T) {
		oversized := bytes.NewReader(make([]byte, maxOTLPProxyBodyBytes+1))
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/traces", oversized)
		recorder := httptest.NewRecorder()
		proxy.ServeHTTP(recorder, request)
		assert.Equal(t, http.StatusRequestEntityTooLarge, recorder.Code)
	})
}

func TestRunOTLPProxyRefusesNonLoopbackAddress(t *testing.T) {
	var stderr bytes.Buffer

	code := runContext(t.Context(), func(string) string { return "" }, []string{
		"otlp-proxy",
		"--listen", "0.0.0.0:4318",
		"--gateway", "https://toolgate.example.com",
	}, io.Discard, &stderr)

	assert.Equal(t, 2, code)
	assert.Contains(t, stderr.String(), "127.0.0.1")
}
