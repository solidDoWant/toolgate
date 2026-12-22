// Package pricing loads and refreshes LLM API token pricing from a remote
// models.dev-compatible JSON catalog so the gateway can estimate cost for
// clients that report token counts without dollar amounts.
package pricing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultRefresh is how often the catalog refreshes when not set.
	DefaultRefresh = 24 * time.Hour
	// MinRefresh is the shortest allowed refresh interval.
	MinRefresh = 5 * time.Minute

	fetchTimeout      = 15 * time.Second
	maxBodyBytes      = 32 << 20
	initialRetryDelay = time.Minute
)

// canonicalProviders are loaded first so first-party list prices win over
// resellers that expose the same model ID with marked-up or discounted rates.
var canonicalProviders = []string{"google", "anthropic", "openai"}

// effortSuffixes are trailing reasoning-effort tags stripped during fallback
// lookup when a client appends an effort level to the base model ID.
var effortSuffixes = []string{"-none", "-low", "-medium", "-high", "-xhigh", "-max"}

// Rates holds USD prices per 1,000,000 tokens for one model.
type Rates struct {
	Input      float64
	Output     float64
	CacheRead  float64
	CacheWrite float64
}

// Lookup resolves token pricing for a model ID.
type Lookup interface {
	Lookup(model string) (Rates, bool)
}

// Options configures a Catalog.
type Options struct {
	URL     string
	Refresh time.Duration
	Client  *http.Client
	Logger  *slog.Logger
}

// Catalog holds an in-memory pricing table refreshed from a remote JSON URL.
// Lookups are lock-free; refreshes keep the previous table on any failure.
type Catalog struct {
	url     string
	refresh time.Duration
	client  *http.Client
	logger  *slog.Logger

	table atomic.Pointer[map[string]Rates]

	mu   sync.Mutex
	etag string
}

// NewCatalog creates a Catalog with the given options. Call RefreshOnce or
// Start to populate it.
func NewCatalog(opts Options) *Catalog {
	refresh := opts.Refresh
	if refresh <= 0 {
		refresh = DefaultRefresh
	}

	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: fetchTimeout}
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	return &Catalog{
		url:     opts.URL,
		refresh: refresh,
		client:  client,
		logger:  logger,
	}
}

// Lookup returns the pricing rates for model, trying exact match, effort
// suffix stripping, and provider prefix stripping.
func (c *Catalog) Lookup(model string) (Rates, bool) {
	tablePtr := c.table.Load()
	if tablePtr == nil {
		return Rates{}, false
	}

	table := *tablePtr

	name := strings.ToLower(strings.TrimSpace(model))
	if name == "" {
		return Rates{}, false
	}

	if rates, ok := lookupCandidate(table, name); ok {
		return rates, true
	}

	if idx := strings.LastIndexByte(name, '/'); idx >= 0 && idx+1 < len(name) {
		return lookupCandidate(table, name[idx+1:])
	}

	return Rates{}, false
}

func lookupCandidate(table map[string]Rates, name string) (Rates, bool) {
	if rates, ok := table[name]; ok {
		return rates, true
	}

	if base, ok := stripEffortSuffix(name); ok {
		if rates, found := table[base]; found {
			return rates, true
		}
	}

	return Rates{}, false
}

func stripEffortSuffix(name string) (string, bool) {
	for _, suffix := range effortSuffixes {
		if strings.HasSuffix(name, suffix) {
			base := strings.TrimSuffix(name, suffix)
			if base != "" {
				return base, true
			}
		}
	}

	return "", false
}

// RefreshOnce fetches the remote catalog and replaces the in-memory table on
// success. A 304 Not Modified leaves the existing table unchanged and returns
// nil. Any fetch or parse error leaves the existing table unchanged.
func (c *Catalog) RefreshOnce(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	reqCtx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.url, nil)
	if err != nil {
		return fmt.Errorf("create pricing request: %w", err)
	}

	if c.etag != "" {
		req.Header.Set("If-None-Match", c.etag)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("fetch pricing catalog: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

		return nil
	}

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

		return fmt.Errorf("fetch pricing catalog: unexpected status %d", resp.StatusCode)
	}

	limited := io.LimitReader(resp.Body, maxBodyBytes+1)

	body, err := io.ReadAll(limited)
	if err != nil {
		return fmt.Errorf("read pricing catalog: %w", err)
	}

	if len(body) > maxBodyBytes {
		return fmt.Errorf("pricing catalog exceeded %d bytes", maxBodyBytes)
	}

	next, err := parseModelsDevBytes(body)
	if err != nil {
		return err
	}

	c.table.Store(&next)

	if etag := resp.Header.Get("ETag"); etag != "" {
		c.etag = etag
	}

	c.logger.Info("updated model pricing catalog", "models", len(next))

	return nil
}

// Start fetches the catalog immediately in a background goroutine and
// refreshes it periodically until ctx is canceled.
func (c *Catalog) Start(ctx context.Context) {
	go c.run(ctx)
}

func (c *Catalog) run(ctx context.Context) {
	backoff := initialRetryDelay

	for {
		wait := c.refresh

		err := c.RefreshOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}

			if c.table.Load() == nil {
				wait = min(backoff, c.refresh)
				backoff = min(backoff*2, c.refresh)
			}

			c.logger.Warn("failed to refresh model pricing catalog", "error", err, "retryIn", wait)
		} else {
			backoff = initialRetryDelay
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()

			return
		case <-timer.C:
		}
	}
}

type modelsDevProvider struct {
	Models map[string]modelsDevModel `json:"models"`
}

type modelsDevModel struct {
	Cost *modelsDevCost `json:"cost"`
}

type modelsDevCost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
}

var errEmptyCatalog = errors.New("pricing catalog contained no valid model rates")

func parseModelsDevBytes(data []byte) (map[string]Rates, error) {
	var raw map[string]modelsDevProvider
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode pricing catalog: %w", err)
	}

	result := make(map[string]Rates)
	seen := make(map[string]bool, len(canonicalProviders))

	for _, provider := range canonicalProviders {
		seen[provider] = true
		if entry, ok := raw[provider]; ok {
			mergeProvider(result, entry.Models)
		}
	}

	otherProviders := slices.Sorted(maps.Keys(raw))
	for _, provider := range otherProviders {
		if seen[provider] {
			continue
		}

		mergeProvider(result, raw[provider].Models)
	}

	if len(result) == 0 {
		return nil, errEmptyCatalog
	}

	return result, nil
}

func mergeProvider(dest map[string]Rates, models map[string]modelsDevModel) {
	for _, modelID := range slices.Sorted(maps.Keys(models)) {
		key := strings.ToLower(strings.TrimSpace(modelID))
		if key == "" {
			continue
		}

		if _, exists := dest[key]; exists {
			continue
		}

		cost := models[modelID].Cost
		if cost == nil || !validRates(cost) {
			continue
		}

		dest[key] = Rates{
			Input:      cost.Input,
			Output:     cost.Output,
			CacheRead:  cost.CacheRead,
			CacheWrite: cost.CacheWrite,
		}
	}
}

func validRates(cost *modelsDevCost) bool {
	values := []float64{cost.Input, cost.Output, cost.CacheRead, cost.CacheWrite}
	anyPositive := false

	for _, v := range values {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return false
		}

		if v > 0 {
			anyPositive = true
		}
	}

	return anyPositive
}
