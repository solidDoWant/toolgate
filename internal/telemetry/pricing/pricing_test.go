package pricing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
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
		},
		"openai": {
			"models": {
				"gpt-5": {"cost": {"input": 2.5, "output": 10, "cache_read": 0.25}}
			}
		}
	}`

	table, err := parseModelsDevBytes([]byte(raw), nil)
	require.NoError(t, err)

	assert.Equal(t, Rates{Input: 3, Output: 15, CacheRead: 0.15}, table["gemini-4-neon"])
	assert.Equal(t, Rates{Input: 4, Output: 20, CacheRead: 0.2, CacheWrite: 5}, table["claude-opus-5-5"])
	assert.Equal(t, Rates{Input: 2.5, Output: 10, CacheRead: 0.25}, table["gpt-5"])
	assert.NotContains(t, table, "custom-model")
	assert.NotContains(t, table, "free-model")
	assert.NotContains(t, table, "negative-model")
}

func TestParseModelsDevSkipsMalformedProvider(t *testing.T) {
	t.Parallel()

	raw := `{
		"google": "not-an-object",
		"anthropic": {
			"models": {
				"claude-sonnet-4-5": {"cost": {"input": 3, "output": 15, "cache_read": 0.3, "cache_write": 3.75}}
			}
		}
	}`

	table, err := parseModelsDevBytes([]byte(raw), nil)
	require.NoError(t, err)
	assert.Equal(t, Rates{Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75}, table["claude-sonnet-4-5"])
}

func TestParseModelsDevRealisticFixture(t *testing.T) {
	t.Parallel()

	raw := `{
		"google": {
			"id": "google",
			"name": "Google",
			"models": {
				"gemini-2.5-pro": {
					"id": "gemini-2.5-pro",
					"name": "Gemini 2.5 Pro",
					"cost": {"input": 1.25, "output": 10, "cache_read": 0.31}
				}
			}
		},
		"anthropic": {
			"id": "anthropic",
			"name": "Anthropic",
			"models": {
				"claude-sonnet-4-20250514": {
					"id": "claude-sonnet-4-20250514",
					"name": "Claude Sonnet 4",
					"cost": {"input": 3, "output": 15, "cache_read": 0.3, "cache_write": 3.75}
				}
			}
		},
		"openrouter": {
			"id": "openrouter",
			"name": "OpenRouter",
			"models": {
				"gemini-2.5-pro": {
					"id": "gemini-2.5-pro",
					"cost": {"input": 9.99, "output": 99.99}
				}
			}
		}
	}`

	table, err := parseModelsDevBytes([]byte(raw), nil)
	require.NoError(t, err)
	assert.Len(t, table, 2)
	assert.Equal(t, Rates{Input: 1.25, Output: 10, CacheRead: 0.31}, table["gemini-2.5-pro"])
	assert.Equal(t, Rates{Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75}, table["claude-sonnet-4-20250514"])
}

func TestParseModelsDevEmptyErrors(t *testing.T) {
	t.Parallel()

	_, err := parseModelsDevBytes([]byte(`{}`), nil)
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
	assert.True(t, ok)

	mode.Store(3)
	require.Error(t, catalog.RefreshOnce(t.Context()))

	_, ok = catalog.Lookup("gemini-4-neon")
	assert.True(t, ok)
}

func TestCatalogRefreshOnceRejectsOversizedBody(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"google":{"models":{"gemini-4-neon":{"cost":{"input":3,"output":15}}}}}`))
	}))
	defer server.Close()

	catalog := NewCatalog(Options{URL: server.URL, Client: server.Client()})
	catalog.maxBytes = 32

	err := catalog.RefreshOnce(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeded 32 bytes")
}

func TestCheckRedirectRefusesDowngradeAndCapsCount(t *testing.T) {
	t.Parallel()

	httpsURL, err := url.Parse("https://models.dev/api.json")
	require.NoError(t, err)
	httpURL, err := url.Parse("http://models.dev/api.json")
	require.NoError(t, err)

	err = checkRedirect(&http.Request{URL: httpURL}, []*http.Request{{URL: httpsURL}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "downgrade")

	via := make([]*http.Request, maxRedirects)
	for i := range via {
		via[i] = &http.Request{URL: httpsURL}
	}

	err = checkRedirect(&http.Request{URL: httpsURL}, via)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "redirects")

	require.NoError(t, checkRedirect(&http.Request{URL: httpsURL}, []*http.Request{{URL: httpsURL}}))
}

func TestNextWallClockWaitBounds(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 22, 10, 30, 0, 0, time.UTC)
	wait := nextWallClockWait(now, time.Hour)
	assert.GreaterOrEqual(t, wait, 30*time.Minute)
	assert.Less(t, wait, 30*time.Minute+maxRefreshJitter)

	shortWait := nextWallClockWait(now, 20*time.Second)
	assert.GreaterOrEqual(t, shortWait, 20*time.Second)
	assert.Less(t, shortWait, 25*time.Second)
}

func TestCatalogStartPopulatesAndStops(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"google":{"models":{"gemini-helium":{"cost":{"input":1.5,"output":7.5}}}}}`))
	}))
	defer server.Close()

	catalog := NewCatalog(Options{
		URL:     server.URL,
		Refresh: time.Hour,
		Client:  server.Client(),
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := catalog.Start(ctx)

	require.Eventually(t, func() bool {
		_, ok := catalog.Lookup("gemini-helium")

		return ok
	}, 2*time.Second, 10*time.Millisecond)

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("catalog Start goroutine did not exit after cancel")
	}
}
