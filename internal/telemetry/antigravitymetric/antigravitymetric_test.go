package antigravitymetric

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pmetric"
)

func TestMetricsBuildsCumulativeMonotonicTokenSum(t *testing.T) {
	t.Parallel()

	started := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	now := started.Add(2 * time.Minute)
	totals := map[string]map[string]int64{
		"gemini-4-carbon-low": {
			TypeInput:     1200,
			TypeOutput:    300,
			TypeCacheRead: 800,
		},
		"gemini-4-helium": {
			TypeInput:  500,
			TypeOutput: 0,
		},
	}

	metrics := Metrics("3c1a0758-ff40-4ddf-8de5-64b8b29ec323", totals, started, now)

	require.Equal(t, 1, metrics.ResourceMetrics().Len())
	resource := metrics.ResourceMetrics().At(0)

	service, ok := resource.Resource().Attributes().Get("service.name")
	require.True(t, ok)
	assert.Equal(t, ServiceName, service.Str())

	require.Equal(t, 1, resource.ScopeMetrics().At(0).Metrics().Len())
	metric := resource.ScopeMetrics().At(0).Metrics().At(0)
	assert.Equal(t, Name, metric.Name())
	assert.Equal(t, Unit, metric.Unit())
	assert.Equal(t, pmetric.MetricTypeSum, metric.Type())

	sum := metric.Sum()
	assert.True(t, sum.IsMonotonic())
	assert.Equal(t, pmetric.AggregationTemporalityCumulative, sum.AggregationTemporality())

	points := sum.DataPoints()
	require.Equal(t, 4, points.Len())

	type pointSummary struct {
		model string
		kind  string
		value int64
	}

	got := make([]pointSummary, 0, points.Len())
	for index := range points.Len() {
		point := points.At(index)
		assert.Equal(t, started.UnixNano(), int64(point.StartTimestamp()))
		assert.Equal(t, now.UnixNano(), int64(point.Timestamp()))

		sessionID, _ := point.Attributes().Get(AttributeSessionID)
		model, _ := point.Attributes().Get(AttributeModel)
		kind, _ := point.Attributes().Get(AttributeType)

		assert.Equal(t, "3c1a0758-ff40-4ddf-8de5-64b8b29ec323", sessionID.Str())

		got = append(got, pointSummary{
			model: model.Str(),
			kind:  kind.Str(),
			value: point.IntValue(),
		})
	}

	assert.Equal(t, []pointSummary{
		{model: "gemini-4-carbon-low", kind: TypeCacheRead, value: 800},
		{model: "gemini-4-carbon-low", kind: TypeInput, value: 1200},
		{model: "gemini-4-carbon-low", kind: TypeOutput, value: 300},
		{model: "gemini-4-helium", kind: TypeInput, value: 500},
	}, got)
}

func TestMetricsUsesNowWhenStartedAtIsZero(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 20, 1, 5, 0, 0, time.UTC)
	metrics := Metrics("3c1a0758-ff40-4ddf-8de5-64b8b29ec323", map[string]map[string]int64{
		"gemini-4-carbon-low": {TypeInput: 10},
	}, time.Time{}, now)

	point := metrics.ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().At(0).Sum().DataPoints().At(0)
	assert.Equal(t, now.UnixNano(), int64(point.StartTimestamp()))
	assert.Equal(t, now.UnixNano(), int64(point.Timestamp()))
}
