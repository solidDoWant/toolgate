package ingest

import (
	"log/slog"
	"math"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"

	"github.com/solidDoWant/toolgate/internal/telemetry/antigravitymetric"
	"github.com/solidDoWant/toolgate/internal/telemetry/pricing"
)

const tokensPerMillion = 1e6

type costGroupKey struct {
	pointKey
	temporality pmetric.AggregationTemporality
}

type costGroup struct {
	attributes  pcommon.Map
	temporality pmetric.AggregationTemporality
	start       pcommon.Timestamp
	end         pcommon.Timestamp
	usd         float64
}

// deriveAntigravityCost computes antigravity.cost.usage (USD) from any
// antigravity.token.usage Sum metric in scope using lookup. Any incoming
// antigravity.cost.usage metric is removed first so the gateway is the single
// source of truth when pricing is enabled.
func deriveAntigravityCost(scope pmetric.ScopeMetrics, lookup pricing.Lookup, logger *slog.Logger) {
	if lookup == nil {
		return
	}

	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	metrics := scope.Metrics()
	metrics.RemoveIf(func(metric pmetric.Metric) bool {
		return metric.Name() == antigravitymetric.CostName
	})

	var (
		groups        []*costGroup
		byKey         = map[costGroupKey]*costGroup{}
		temporalities []pmetric.AggregationTemporality
		seenTemp      = map[pmetric.AggregationTemporality]bool{}
	)

	for idx := range metrics.Len() {
		metric := metrics.At(idx)
		if metric.Name() != antigravitymetric.Name || metric.Type() != pmetric.MetricTypeSum {
			continue
		}

		sum := metric.Sum()

		temporality := sum.AggregationTemporality()
		if temporality != pmetric.AggregationTemporalityCumulative && temporality != pmetric.AggregationTemporalityDelta {
			continue
		}

		points := sum.DataPoints()
		for pIdx := range points.Len() {
			point := points.At(pIdx)

			tokens := numberAsDouble(point)
			if math.IsNaN(tokens) || math.IsInf(tokens, 0) || tokens <= 0 {
				continue
			}

			attrs := point.Attributes()

			modelVal, ok := attrs.Get(antigravitymetric.AttributeModel)
			if !ok || modelVal.Type() != pcommon.ValueTypeStr {
				continue
			}

			typeVal, ok := attrs.Get(antigravitymetric.AttributeType)
			if !ok || typeVal.Type() != pcommon.ValueTypeStr {
				continue
			}

			model := modelVal.Str()

			rates, found := lookup.Lookup(model)
			if !found {
				logger.Debug("no pricing rate for Antigravity model", "model", model)

				continue
			}

			cost := tokenCostUSD(typeVal.Str(), tokens, rates)
			if math.IsNaN(cost) || math.IsInf(cost, 0) || cost <= 0 {
				continue
			}

			groupAttrs := pcommon.NewMap()
			attrs.CopyTo(groupAttrs)
			groupAttrs.Remove(antigravitymetric.AttributeType)

			key := costGroupKey{
				pointKey:    keyOf(groupAttrs, point.StartTimestamp(), point.Timestamp()),
				temporality: temporality,
			}

			group, exists := byKey[key]
			if !exists {
				group = &costGroup{
					attributes:  groupAttrs,
					temporality: temporality,
					start:       point.StartTimestamp(),
					end:         point.Timestamp(),
				}
				byKey[key] = group
				groups = append(groups, group)

				if !seenTemp[temporality] {
					seenTemp[temporality] = true
					temporalities = append(temporalities, temporality)
				}
			}

			group.usd += cost
		}
	}

	if len(groups) == 0 {
		return
	}

	for _, temporality := range temporalities {
		derived := metrics.AppendEmpty()
		derived.SetName(antigravitymetric.CostName)
		derived.SetUnit(antigravitymetric.CostUnit)

		sum := derived.SetEmptySum()
		sum.SetIsMonotonic(true)
		sum.SetAggregationTemporality(temporality)

		for _, group := range groups {
			if group.temporality != temporality || math.IsNaN(group.usd) || math.IsInf(group.usd, 0) || group.usd <= 0 {
				continue
			}

			point := sum.DataPoints().AppendEmpty()
			point.SetStartTimestamp(group.start)
			point.SetTimestamp(group.end)
			point.SetDoubleValue(group.usd)
			group.attributes.CopyTo(point.Attributes())
		}
	}
}

func tokenCostUSD(tokenType string, tokens float64, rates pricing.Rates) float64 {
	var perMillion float64

	switch tokenType {
	case antigravitymetric.TypeInput:
		perMillion = rates.Input
	case antigravitymetric.TypeOutput:
		perMillion = rates.Output
	case antigravitymetric.TypeCacheRead:
		perMillion = rates.CacheRead
	case antigravitymetric.TypeCacheCreation:
		perMillion = rates.CacheWrite
		if perMillion == 0 {
			perMillion = rates.Input
		}
	default:
		return 0
	}

	if perMillion <= 0 {
		return 0
	}

	return (tokens / tokensPerMillion) * perMillion
}
