package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func costPerDistance(ctx context.Context, cfg Config, cl *http.Client, raw json.RawMessage) *mcp.CallToolResult {
	var a statisticsArguments
	if len(raw) > 0 && json.Unmarshal(raw, &a) != nil {
		return failure("invalid tool arguments")
	}
	if a.Car <= 0 {
		return failure("invalid tool arguments")
	}
	q, fail := statisticsHistoryQuery(a)
	if fail != nil {
		return fail
	}
	drives, units, fail := collectDrives(ctx, cfg, cl, a.Car, q)
	if fail != nil {
		return fail
	}
	charges, _, fail := collectCharges(ctx, cfg, cl, a.Car, q)
	if fail != nil {
		return fail
	}
	var totalDistance, totalCost float64
	for _, d := range drives {
		totalDistance += d.OdometerDetails.OdometerDistance
	}
	for _, c := range charges {
		if c.Cost != nil {
			totalCost += *c.Cost
		}
	}
	if totalDistance <= 0 {
		return failure("no driven distance in period")
	}
	fieldName := "cost_per_100"
	if units.Length != "" {
		fieldName += strings.ToLower(units.Length)
	}
	method := "total charging cost in period / total driven distance in period; " +
		"charging and driving in the same calendar period are not the same energy, " +
		"so this is an estimate. Cost is in the upstream-reported currency units (TeslaMateAPI returns no currency field)."
	payload := map[string]any{
		"car_id":              a.Car,
		"period":              map[string]any{"start": a.Start, "end": a.End},
		"total_cost":          totalCost,
		"total_distance":      totalDistance,
		"cost_per_100":        totalCost / totalDistance * 100,
		"field_name":          fieldName,
		"unit_of_length":      units.Length,
		"unit_of_temperature": units.Temperature,
		"estimate":            true,
		"method":              method,
	}
	return structuredResult(payload)
}
