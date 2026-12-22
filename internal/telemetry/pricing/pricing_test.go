package pricing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseModelsDevPrecedenceAndFiltering(t *testing.T) {
	t.Parallel()

	raw := `{
		"reseller": {
			"models": {
				"gemini-4-neon": {"cost": {"input": 99, "output": 99}},
				"claude-opus-5-5": {"cost": {"input": 50, "output": 50}},
				"custom-model": {"cost": {"input": 1.2, "output": 3.4, "cache_read": 0.1}},
				"free-model": {"cost": {"input": 0, "output": 0}},
				"negative-model": {"cost": {"input": -1, "output": 2}}
			}
		},
		"google": {
			"models": {
				"gemini-4-neon": {"cost": {"input": 3, "output": 15, "cache_read": 0.15}},
				"gemini-helium": {"cost": {"input": 1.5, "output": 7.5, "cache_read": 0.075}}
			}
		},
		"anthropic": {
			"models": {
				"claude-opus-5-5": {"cost": {"input": 4, "output": 20, "cache_read": 0.2, "cache_write": 5}}
			}
		}
	}`

	table, err := parseModelsDevBytes([]byte(raw))
	require.NoError(t, err)

	assert.Equal(t, Rates{Input: 3, Output: 15, CacheRead: 0.15}, table["gemini-4-neon"])
	assert.Equal(t, Rates{Input: 4, Output: 20, CacheRead: 0.2, CacheWrite: 5}, table["claude-opus-5-5"])
	assert.Equal(t, Rates{Input: 1.2, Output: 3.4, CacheRead: 0.1}, table["custom-model"])
	assert.NotContains(t, table, "free-model")
	assert.NotContains(t, table, "negative-model")
}

func TestParseModelsDevEmptyErrors(t *testing.T) {
	t.Parallel()

	_, err := parseModelsDevBytes([]byte(`{}`))
	require.ErrorIs(t, err, errEmptyCatalog)
}

func TestCatalogLookupFallbacks(t *testing.T) {
	t.Parallel()

	catalog := NewCatalog(Options{URL: "https://example.invalid"})
	table := map[string]Rates{
		"gemini-4-neon":   {Input: 3, Output: 15, CacheRead: 0.15},
		"gemini-helium":   {Input: 1.5, Output: 7.5, CacheRead: 0.075},
		"claude-opus-5-5": {Input: 4, Output: 20, CacheRead: 0.2, CacheWrite: 5},
	}
	catalog.table.Store(&table)

	rates, ok := catalog.Lookup("gemini-4-neon")
	require.True(t, ok)
	assert.Equal(t, 3.0, rates.Input)

	rates, ok = catalog.Lookup("gemini-4-neon-high")
	require.True(t, ok)
	assert.Equal(t, 3.0, rates.Input)

	rates, ok = catalog.Lookup("GEMINI-HELIUM-LOW")
	require.True(t, ok)
	assert.Equal(t, 1.5, rates.Input)

	rates, ok = catalog.Lookup("anthropic/claude-opus-5-5-xhigh")
	require.True(t, ok)
	assert.Equal(t, 4.0, rates.Input)

	_, ok = catalog.Lookup("unknown-model")
	assert.False(t, ok)
}

func TestCatalogRefreshOnceETagAndErrorPreservation(t *testing.T) {
	t.Parallel()

	var mode atomic.Int32

	var lastIfNoneMatch atomic.Value

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastIfNoneMatch.Store(r.Header.Get("If-None-Match"))

		switch mode.Load() {
		case 0:
			w.Header().Set("ETag", `"v1"`)
			_, _ = w.Write([]byte(`{"google":{"models":{"gemini-4-neon":{"cost":{"input":3,"output":15}}}}}`))
		case 1:
			w.WriteHeader(http.StatusNotModified)
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
		case 3:
			_, _ = w.Write([]byte(`not json`))
		}
	}))
	defer server.Close()

	catalog := NewCatalog(Options{URL: server.URL, Client: server.Client()})

	require.NoError(t, catalog.RefreshOnce(t.Context()))
	rates, ok := catalog.Lookup("gemini-4-neon")
	require.True(t, ok)
	assert.Equal(t, 3.0, rates.Input)

	mode.Store(1)
	require.NoError(t, catalog.RefreshOnce(t.Context()))
	assert.Equal(t, `"v1"`, lastIfNoneMatch.Load())

	_, ok = catalog.Lookup("gemini-4-neon")
	assert.True(t, ok)

	mode.Store(2)
	require.Error(t, catalog.RefreshOnce(t.Context()))
	_, ok = catalog.Lookup("gemini-4-neon")
	assert.True(t, ok, "HTTP error must keep previous table")

	mode.Store(3)
	require.Error(t, catalog.RefreshOnce(t.Context()))
	_, ok = catalog.Lookup("gemini-4-neon")
	assert.True(t, ok, "malformed JSON must keep previous table")
}

func TestCatalogStartPopulatesAndStops(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"google":{"models":{"gemini-helium":{"cost":{"input":1.5,"output":7.5}}}}}`))
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	catalog := NewCatalog(Options{URL: server.URL, Client: server.Client(), Refresh: time.Hour})
	catalog.Start(ctx)

	require.Eventually(t, func() bool {
		_, ok := catalog.Lookup("gemini-helium-low")

		return ok
	}, 5*time.Second, 10*time.Millisecond)

	cancel()
}
