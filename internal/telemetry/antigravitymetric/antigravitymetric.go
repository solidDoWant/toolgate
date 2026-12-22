// Package antigravitymetric builds cumulative OTLP token usage metrics for
// Google Antigravity sessions.
package antigravitymetric

import (
	"maps"
	"slices"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
)

const (
	// Name is the cumulative monotonic token counter name.
	Name = "antigravity.token.usage"
	// Unit is the metric unit reported to OTLP receivers.
	Unit = "tokens"
	// CostName is the cumulative monotonic estimated cost counter name.
	CostName = "antigravity.cost.usage"
	// CostUnit is the currency unit reported for estimated costs.
	CostUnit = "USD"
	// AttributeSessionID holds the Antigravity conversation ID.
	AttributeSessionID = "session.id"
	// AttributeModel holds the model identifier for a token count.
	AttributeModel = "model"
	// AttributeType holds the token category (input, output, cacheRead).
	AttributeType = "type"
	// ServiceName is the resource's service.name.
	ServiceName = "toolgate-plugin"

	// TypeInput counts prompt input tokens.
	TypeInput = "input"
	// TypeOutput counts model output tokens (including thinking tokens).
	TypeOutput = "output"
	// TypeCacheRead counts tokens served from the prompt cache.
	TypeCacheRead = "cacheRead"
	// TypeCacheCreation counts tokens written to the prompt cache.
	TypeCacheCreation = "cacheCreation"
)

// Metrics returns a cumulative monotonic Sum metric carrying the session's
// running token totals grouped by model and token type.
func Metrics(sessionID string, totals map[string]map[string]int64, startedAt, now time.Time) pmetric.Metrics {
	metrics := pmetric.NewMetrics()

	resource := metrics.ResourceMetrics().AppendEmpty()
	resource.Resource().Attributes().PutStr("service.name", ServiceName)

	metric := resource.ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
	metric.SetName(Name)
	metric.SetUnit(Unit)

	sum := metric.SetEmptySum()
	sum.SetIsMonotonic(true)
	sum.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

	start := startedAt
	if start.IsZero() {
		start = now
	}

	startTimestamp := pcommon.NewTimestampFromTime(start)
	timestamp := pcommon.NewTimestampFromTime(now)

	models := slices.Sorted(maps.Keys(totals))
	for _, model := range models {
		byType := totals[model]
		for _, tokenType := range slices.Sorted(maps.Keys(byType)) {
			value := byType[tokenType]
			if value <= 0 {
				continue
			}

			point := sum.DataPoints().AppendEmpty()
			point.SetStartTimestamp(startTimestamp)
			point.SetTimestamp(timestamp)
			point.SetIntValue(value)
			point.Attributes().PutStr(AttributeSessionID, sessionID)
			point.Attributes().PutStr(AttributeModel, model)
			point.Attributes().PutStr(AttributeType, tokenType)
		}
	}

	return metrics
}
