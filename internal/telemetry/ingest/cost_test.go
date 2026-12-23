package ingest

import (
	"math"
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

func findCostMetric(t *testing.T, metrics pmetric.Metrics) (pmetric.Metric, bool) {
	t.Helper()

	for rIdx := range metrics.ResourceMetrics().Len() {
		scopes := metrics.ResourceMetrics().At(rIdx).ScopeMetrics()
		for sIdx := range scopes.Len() {
			list := scopes.At(sIdx).Metrics()
			for mIdx := range list.Len() {
				if list.At(mIdx).Name() == antigravitymetric.CostName {
					return list.At(mIdx), true
				}
			}
		}
	}

	return pmetric.Metric{}, false
}

func findCostMetricsInScope(scope pmetric.ScopeMetrics) []pmetric.Metric {
	var out []pmetric.Metric

	list := scope.Metrics()
	for mIdx := range list.Len() {
		if list.At(mIdx).Name() == antigravitymetric.CostName {
			out = append(out, list.At(mIdx))
		}
	}

	return out
}

func buildAntigravityMetrics(start, end time.Time) pmetric.Metrics {
	metrics := pmetric.NewMetrics()
	sum := metrics.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
	sum.SetName(antigravitymetric.Name)
	sum.SetUnit("tokens")

	emptySum := sum.SetEmptySum()
	emptySum.SetIsMonotonic(true)
	emptySum.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

	add := func(sessionID, model, tokenType string, value int64) {
		point := emptySum.DataPoints().AppendEmpty()
		point.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
		point.SetTimestamp(pcommon.NewTimestampFromTime(end))
		point.SetIntValue(value)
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

func TestDeriveAntigravityCostGroupsAndStamps(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	end := start.Add(time.Minute)
	metrics := buildAntigravityMetrics(start, end)

	s := stamper{identity: testIdentity(), pricing: staticPricing{
		"gemini-4-neon-high": {Input: 3.0, Output: 15.0, CacheRead: 0.15, CacheWrite: 0},
		"gemini-helium-low":  {Input: 1.5, Output: 7.5, CacheRead: 0.075},
	}}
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

	// 1M*3.0 + 0.5M*15.0 + 2M*0.15 + 1M*3.0 (cacheCreation fallback to input) = 13.80
	neon := got["gemini-4-neon-high"]
	assert.InDelta(t, 13.80, neon.DoubleValue(), 1e-9)
	assert.Equal(t, pcommon.NewTimestampFromTime(start), neon.StartTimestamp())
	assert.Equal(t, pcommon.NewTimestampFromTime(end), neon.Timestamp())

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
	metric := metrics.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
	metric.SetName(antigravitymetric.Name)
	sum := metric.SetEmptySum()
	sum.SetIsMonotonic(true)
	sum.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
	point := sum.DataPoints().AppendEmpty()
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

	// Existing client-supplied antigravity.cost.usage is overwritten when pricing is enabled.
	metrics2 := buildAntigravityMetrics(start, start.Add(time.Minute))
	existing := metrics2.ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().AppendEmpty()
	existing.SetName(antigravitymetric.CostName)
	existing.SetEmptySum().DataPoints().AppendEmpty().SetDoubleValue(42.0)

	stamper{identity: testIdentity(), pricing: rates}.metrics(metrics2)

	scope := metrics2.ResourceMetrics().At(0).ScopeMetrics().At(0)
	costMetrics := findCostMetricsInScope(scope)
	require.Len(t, costMetrics, 1)
	require.Equal(t, 1, costMetrics[0].Sum().DataPoints().Len())
	assert.InDelta(t, 6.0, costMetrics[0].Sum().DataPoints().At(0).DoubleValue(), 1e-9)
}

func TestDeriveAntigravityCostInvalidValuesAndTemporality(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	end := start.Add(time.Minute)
	metrics := pmetric.NewMetrics()
	scope := metrics.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty()

	addSum := func(temp pmetric.AggregationTemporality, value float64) {
		m := scope.Metrics().AppendEmpty()
		m.SetName(antigravitymetric.Name)
		s := m.SetEmptySum()
		s.SetIsMonotonic(true)
		s.SetAggregationTemporality(temp)
		p := s.DataPoints().AppendEmpty()
		p.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
		p.SetTimestamp(pcommon.NewTimestampFromTime(end))
		p.SetDoubleValue(value)
		p.Attributes().PutStr(antigravitymetric.AttributeModel, "gemini-helium")
		p.Attributes().PutStr(antigravitymetric.AttributeType, antigravitymetric.TypeInput)
	}

	addSum(pmetric.AggregationTemporalityUnspecified, 1_000_000)
	addSum(pmetric.AggregationTemporalityCumulative, math.NaN())
	addSum(pmetric.AggregationTemporalityCumulative, math.Inf(1))
	addSum(pmetric.AggregationTemporalityCumulative, 1_000_000)
	addSum(pmetric.AggregationTemporalityDelta, 2_000_000)

	stamper{identity: testIdentity(), pricing: staticPricing{
		"gemini-helium": {Input: 1.5},
	}}.metrics(metrics)

	costMetrics := findCostMetricsInScope(scope)
	require.Len(t, costMetrics, 2)

	byTemp := map[pmetric.AggregationTemporality]float64{}

	for _, m := range costMetrics {
		require.Equal(t, 1, m.Sum().DataPoints().Len())
		byTemp[m.Sum().AggregationTemporality()] = m.Sum().DataPoints().At(0).DoubleValue()
	}

	assert.InDelta(t, 1.5, byTemp[pmetric.AggregationTemporalityCumulative], 1e-9)
	assert.InDelta(t, 3.0, byTemp[pmetric.AggregationTemporalityDelta], 1e-9)
}

func TestDeriveAntigravityCostMultipleScopesAndUnknownOnly(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	end := start.Add(time.Minute)
	metrics := pmetric.NewMetrics()
	rm := metrics.ResourceMetrics().AppendEmpty()

	scopeKnown := rm.ScopeMetrics().AppendEmpty()
	m1 := scopeKnown.Metrics().AppendEmpty()
	m1.SetName(antigravitymetric.Name)
	s1 := m1.SetEmptySum()
	s1.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
	p1 := s1.DataPoints().AppendEmpty()
	p1.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	p1.SetTimestamp(pcommon.NewTimestampFromTime(end))
	p1.SetIntValue(1_000_000)
	p1.Attributes().PutStr(antigravitymetric.AttributeModel, "gemini-helium")
	p1.Attributes().PutStr(antigravitymetric.AttributeType, antigravitymetric.TypeInput)

	scopeUnknown := rm.ScopeMetrics().AppendEmpty()
	m2 := scopeUnknown.Metrics().AppendEmpty()
	m2.SetName(antigravitymetric.Name)
	s2 := m2.SetEmptySum()
	s2.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
	p2 := s2.DataPoints().AppendEmpty()
	p2.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	p2.SetTimestamp(pcommon.NewTimestampFromTime(end))
	p2.SetIntValue(1_000_000)
	p2.Attributes().PutStr(antigravitymetric.AttributeModel, "unknown-model")
	p2.Attributes().PutStr(antigravitymetric.AttributeType, antigravitymetric.TypeInput)

	stamper{identity: testIdentity(), pricing: staticPricing{
		"gemini-helium": {Input: 2.0},
	}}.metrics(metrics)

	knownCosts := findCostMetricsInScope(scopeKnown)
	require.Len(t, knownCosts, 1)
	assert.InDelta(t, 2.0, knownCosts[0].Sum().DataPoints().At(0).DoubleValue(), 1e-9)
	assert.Empty(t, findCostMetricsInScope(scopeUnknown))
}
