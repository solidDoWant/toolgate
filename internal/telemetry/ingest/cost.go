package ingest

import (
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"

	"github.com/solidDoWant/toolgate/internal/telemetry/antigravitymetric"
	"github.com/solidDoWant/toolgate/internal/telemetry/pricing"
)

const tokensPerMillion = 1e6

type costGroup struct {
	attributes pcommon.Map
	start      pcommon.Timestamp
	end        pcommon.Timestamp
	model      string
	usd        float64
}

// deriveAntigravityCost computes antigravity.cost.usage (USD) from any
// antigravity.token.usage Sum metric in scope using lookup. If the scope
// already carries antigravity.cost.usage, nothing is added.
func deriveAntigravityCost(scope pmetric.ScopeMetrics, lookup pricing.Lookup) {
	if lookup == nil {
		return
	}

	metrics := scope.Metrics()

	for idx := range metrics.Len() {
		if metrics.At(idx).Name() == antigravitymetric.CostName {
			return
		}
	}

	var (
		groups      []*costGroup
		byKey       = map[pointKey]*costGroup{}
		temporality pmetric.AggregationTemporality
		haveSource  bool
	)

	for idx := range metrics.Len() {
		metric := metrics.At(idx)
		if metric.Name() != antigravitymetric.Name || metric.Type() != pmetric.MetricTypeSum {
			continue
		}

		sum := metric.Sum()
		if !haveSource {
			temporality = sum.AggregationTemporality()
			haveSource = true
		}

		points := sum.DataPoints()
		for pIdx := range points.Len() {
			point := points.At(pIdx)

			tokens := numberAsDouble(point)
			if tokens <= 0 {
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
				continue
			}

			cost := tokenCostUSD(typeVal.Str(), tokens, rates)
			if cost <= 0 {
				continue
			}

			groupAttrs := pcommon.NewMap()
			attrs.CopyTo(groupAttrs)
			groupAttrs.Remove(antigravitymetric.AttributeType)

			key := keyOf(groupAttrs, point.StartTimestamp(), point.Timestamp())

			group, exists := byKey[key]
			if !exists {
				group = &costGroup{
					attributes: groupAttrs,
					start:      point.StartTimestamp(),
					end:        point.Timestamp(),
					model:      model,
				}
				byKey[key] = group
				groups = append(groups, group)
			}

			group.usd += cost
		}
	}

	if len(groups) == 0 {
		return
	}

	derived := metrics.AppendEmpty()
	derived.SetName(antigravitymetric.CostName)
	derived.SetUnit(antigravitymetric.CostUnit)

	sum := derived.SetEmptySum()
	sum.SetIsMonotonic(true)
	sum.SetAggregationTemporality(temporality)

	for _, group := range groups {
		if group.usd <= 0 {
			continue
		}

		point := sum.DataPoints().AppendEmpty()
		point.SetStartTimestamp(group.start)
		point.SetTimestamp(group.end)
		point.SetDoubleValue(group.usd)
		group.attributes.CopyTo(point.Attributes())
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

	return tokens * perMillion / tokensPerMillion
}
