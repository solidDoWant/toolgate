package ingest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"

	"github.com/solidDoWant/toolgate/internal/auth"
	"github.com/solidDoWant/toolgate/internal/telemetry/antigravitymetric"
	"github.com/solidDoWant/toolgate/internal/telemetry/pricing"
)

type staticPricing map[string]pricing.Rates

func (s staticPricing) Lookup(model string) (pricing.Rates, bool) {
	rates, ok := s[model]

	return rates, ok
}

func testIdentity() auth.Identity {
	return auth.Identity{
		Principal: "user-123",
		Email:     "dev@example.com",
		Workspace: "ws-abc",
	}
}

func buildAntigravityMetrics(start, end time.Time) pmetric.Metrics {
	metrics := pmetric.NewMetrics()
	scope := metrics.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty()
	metric := scope.Metrics().AppendEmpty()
	metric.SetName(antigravitymetric.Name)
	metric.SetUnit(antigravitymetric.Unit)

	sum := metric.SetEmptySum()
	sum.SetIsMonotonic(true)
	sum.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

	add := func(sessionID, model, tokenType string, val int64) {
		point := sum.DataPoints().AppendEmpty()
		point.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
		point.SetTimestamp(pcommon.NewTimestampFromTime(end))
		point.SetIntValue(val)
		point.Attributes().PutStr(antigravitymetric.AttributeSessionID, sessionID)
		point.Attributes().PutStr(antigravitymetric.AttributeModel, model)
		point.Attributes().PutStr(antigravitymetric.AttributeType, tokenType)
	}

	add("sess-1", "gemini-4-neon-high", antigravitymetric.TypeInput, 1_000_000)
	add("sess-1", "gemini-4-neon-high", antigravitymetric.TypeOutput, 500_000)
	add("sess-1", "gemini-4-neon-high", antigravitymetric.TypeCacheRead, 2_000_000)
	add("sess-1", "gemini-4-neon-high", antigravitymetric.TypeCacheCreation, 1_000_000)
	add("sess-1", "gemini-helium-low", antigravitymetric.TypeInput, 1_000_000)
	add("sess-1", "unknown-model", antigravitymetric.TypeInput, 1_000_000)

	return metrics
}

func findCostMetric(t *testing.T, metrics pmetric.Metrics) (pmetric.Metric, bool) {
	t.Helper()

	scope := metrics.ResourceMetrics().At(0).ScopeMetrics().At(0)
	for idx := range scope.Metrics().Len() {
		metric := scope.Metrics().At(idx)
		if metric.Name() == antigravitymetric.CostName {
			return metric, true
		}
	}

	return pmetric.Metric{}, false
}

func TestDeriveAntigravityCost(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	end := start.Add(5 * time.Minute)
	rates := staticPricing{
		// cacheWrite unset -> falls back to input rate (3.0)
		"gemini-4-neon-high": {Input: 3.0, Output: 15.0, CacheRead: 0.15},
		"gemini-helium-low":  {Input: 1.5, Output: 7.5, CacheRead: 0.075, CacheWrite: 2.0},
	}

	metrics := buildAntigravityMetrics(start, end)
	s := stamper{identity: testIdentity(), pricing: rates}
	s.metrics(metrics)

	costMetric, ok := findCostMetric(t, metrics)
	require.True(t, ok)
	assert.Equal(t, antigravitymetric.CostUnit, costMetric.Unit())
	assert.Equal(t, pmetric.MetricTypeSum, costMetric.Type())
	assert.True(t, costMetric.Sum().IsMonotonic())
	assert.Equal(t, pmetric.AggregationTemporalityCumulative, costMetric.Sum().AggregationTemporality())

	points := costMetric.Sum().DataPoints()
	require.Equal(t, 2, points.Len())

	got := map[string]pmetric.NumberDataPoint{}

	for idx := range points.Len() {
		point := points.At(idx)
		model, _ := point.Attributes().Get(antigravitymetric.AttributeModel)
		got[model.Str()] = point
	}

	neon := got["gemini-4-neon-high"]
	// 1M*3 + 0.5M*15 + 2M*0.15 + 1M*3 (cacheCreation fallback to input) = 13.8
	assert.InDelta(t, 13.8, neon.DoubleValue(), 1e-9)
	_, hasType := neon.Attributes().Get(antigravitymetric.AttributeType)
	assert.False(t, hasType)

	userID, _ := neon.Attributes().Get(attributeUserID)
	assert.Equal(t, "user-123", userID.Str())

	email, _ := neon.Attributes().Get(attributeUserEmail)
	assert.Equal(t, "dev@example.com", email.Str())

	workspace, _ := neon.Attributes().Get(attributeWorkspaceID)
	assert.Equal(t, "ws-abc", workspace.Str())

	helium := got["gemini-helium-low"]
	assert.InDelta(t, 1.5, helium.DoubleValue(), 1e-9)
}

func TestDeriveAntigravityCostCacheWriteRate(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	metrics := pmetric.NewMetrics()
	sum := metrics.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
	sum.SetName(antigravitymetric.Name)
	point := sum.SetEmptySum().DataPoints().AppendEmpty()
	point.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	point.SetTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Minute)))
	point.SetIntValue(1_000_000)
	point.Attributes().PutStr(antigravitymetric.AttributeModel, "claude-opus-5-5")
	point.Attributes().PutStr(antigravitymetric.AttributeType, antigravitymetric.TypeCacheCreation)

	s := stamper{identity: testIdentity(), pricing: staticPricing{
		"claude-opus-5-5": {Input: 4.0, Output: 20.0, CacheRead: 0.2, CacheWrite: 5.0},
	}}
	s.metrics(metrics)

	costMetric, ok := findCostMetric(t, metrics)
	require.True(t, ok)
	require.Equal(t, 1, costMetric.Sum().DataPoints().Len())
	assert.InDelta(t, 5.0, costMetric.Sum().DataPoints().At(0).DoubleValue(), 1e-9)
}

func TestDeriveAntigravityCostDropSessionIDMergesPoints(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	end := start.Add(time.Minute)
	metrics := pmetric.NewMetrics()
	sum := metrics.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
	sum.SetName(antigravitymetric.Name)
	emptySum := sum.SetEmptySum()
	emptySum.SetIsMonotonic(true)
	emptySum.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

	for _, sessionID := range []string{"sess-1", "sess-2"} {
		point := emptySum.DataPoints().AppendEmpty()
		point.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
		point.SetTimestamp(pcommon.NewTimestampFromTime(end))
		point.SetIntValue(1_000_000)
		point.Attributes().PutStr(antigravitymetric.AttributeSessionID, sessionID)
		point.Attributes().PutStr(antigravitymetric.AttributeModel, "gemini-helium")
		point.Attributes().PutStr(antigravitymetric.AttributeType, antigravitymetric.TypeInput)
	}

	s := stamper{identity: testIdentity(), dropSessionID: true, pricing: staticPricing{
		"gemini-helium": {Input: 1.5},
	}}
	s.metrics(metrics)

	costMetric, ok := findCostMetric(t, metrics)
	require.True(t, ok)
	require.Equal(t, 1, costMetric.Sum().DataPoints().Len())
	point := costMetric.Sum().DataPoints().At(0)
	assert.InDelta(t, 3.0, point.DoubleValue(), 1e-9)
	_, hasSession := point.Attributes().Get(antigravitymetric.AttributeSessionID)
	assert.False(t, hasSession)
}

func TestDeriveAntigravityCostNilAndExisting(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	rates := staticPricing{"gemini-4-neon-high": {Input: 3.0}}

	// Nil pricing emits nothing.
	metrics := buildAntigravityMetrics(start, start.Add(time.Minute))
	stamper{identity: testIdentity()}.metrics(metrics)
	_, ok := findCostMetric(t, metrics)
	assert.False(t, ok)

	// Existing antigravity.cost.usage is not duplicated.
	metrics2 := buildAntigravityMetrics(start, start.Add(time.Minute))
	existing := metrics2.ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().AppendEmpty()
	existing.SetName(antigravitymetric.CostName)
	existing.SetEmptySum().DataPoints().AppendEmpty().SetDoubleValue(42.0)

	stamper{identity: testIdentity(), pricing: rates}.metrics(metrics2)

	scope := metrics2.ResourceMetrics().At(0).ScopeMetrics().At(0)
	count := 0

	for idx := range scope.Metrics().Len() {
		if scope.Metrics().At(idx).Name() == antigravitymetric.CostName {
			count++
		}
	}

	assert.Equal(t, 1, count)
}
