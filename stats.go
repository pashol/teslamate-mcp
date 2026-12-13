package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type aggregateHandler func(ctx context.Context, cfg Config, cl *http.Client, raw json.RawMessage) *mcp.CallToolResult

var aggregateHandlers = map[string]aggregateHandler{
	"get_driving_statistics":  drivingStatistics,
	"get_charging_statistics": chargingStatistics,
	"get_cost_per_distance":   costPerDistance,
}

type statisticsArguments struct {
	Car     int     `json:"car_id"`
	Start   *string `json:"start_date"`
	End     *string `json:"end_date"`
	GroupBy *string `json:"group_by"`
}

var validGroupBy = map[string]bool{"total": true, "day": true, "week": true, "month": true, "year": true}

func parseStatisticsArguments(raw json.RawMessage) (statisticsArguments, string, *mcp.CallToolResult) {
	var a statisticsArguments
	if len(raw) > 0 && json.Unmarshal(raw, &a) != nil {
		return a, "", failure("invalid tool arguments")
	}
	if a.Car <= 0 {
		return a, "", failure("invalid tool arguments")
	}
	groupBy := "month"
	if a.GroupBy != nil {
		groupBy = *a.GroupBy
	}
	if !validGroupBy[groupBy] {
		return a, "", failure("group_by must be one of total, day, week, month, year")
	}
	return a, groupBy, nil
}

func statisticsHistoryQuery(a statisticsArguments) (historyQuery, *mcp.CallToolResult) {
	q, err := historyQueryFromArguments(arguments{Start: a.Start, End: a.End})
	if err != nil {
		return historyQuery{}, failure(err.Error())
	}
	return q, nil
}

func structuredResult(payload any) *mcp.CallToolResult {
	b, err := json.Marshal(payload)
	if err != nil {
		return failure("TeslaMateAPI returned invalid JSON")
	}
	result := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}
	var object map[string]json.RawMessage
	if json.Unmarshal(b, &object) == nil {
		result.StructuredContent = object
	}
	return result
}

func periodKey(t time.Time, groupBy string) string {
	switch groupBy {
	case "total":
		return "total"
	case "day":
		return t.Format("2006-01-02")
	case "week":
		y, w := t.ISOWeek()
		return fmt.Sprintf("%04d-W%02d", y, w)
	case "year":
		return t.Format("2006")
	default:
		return t.Format("2006-01")
	}
}

func recordTime(s string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339, s)
	return t, err == nil
}

func floatPtr(v float64) *float64 { return &v }

type drivingGroup struct {
	Period                 string   `json:"period,omitempty"`
	Drives                 int      `json:"drives"`
	Distance               float64  `json:"distance"`
	DurationMin            int      `json:"duration_min"`
	EnergyConsumedNetKWh   float64  `json:"energy_consumed_net_kwh"`
	ConsumptionPerDistance *float64 `json:"consumption_per_distance"`
	AvgSpeed               *float64 `json:"avg_speed"`
	OdometerStart          float64  `json:"odometer_start"`
	OdometerEnd            float64  `json:"odometer_end"`
	MissingEnergyCount     int      `json:"missing_energy_count"`

	energyDistance float64
	hasOdometer    bool
}

func (g *drivingGroup) finalize() {
	if g.energyDistance > 0 {
		g.ConsumptionPerDistance = floatPtr(g.EnergyConsumedNetKWh * 1000 / g.energyDistance)
	}
	if g.DurationMin > 0 {
		g.AvgSpeed = floatPtr(g.Distance / (float64(g.DurationMin) / 60))
	}
}

func drivingStatistics(ctx context.Context, cfg Config, cl *http.Client, raw json.RawMessage) *mcp.CallToolResult {
	a, groupBy, fail := parseStatisticsArguments(raw)
	if fail != nil {
		return fail
	}
	q, fail := statisticsHistoryQuery(a)
	if fail != nil {
		return fail
	}
	records, units, fail := collectDrives(ctx, cfg, cl, a.Car, q)
	if fail != nil {
		return fail
	}
	sort.SliceStable(records, func(i, j int) bool {
		ti, oki := recordTime(records[i].StartDate)
		tj, okj := recordTime(records[j].StartDate)
		if oki && okj {
			return ti.Before(tj)
		}
		return records[i].StartDate < records[j].StartDate
	})

	groupsByKey := map[string]*drivingGroup{}
	totals := &drivingGroup{}
	add := func(g *drivingGroup, r driveRecord) {
		g.Drives++
		g.Distance += r.OdometerDetails.OdometerDistance
		g.DurationMin += r.DurationMin
		if !g.hasOdometer {
			g.OdometerStart = r.OdometerDetails.OdometerStart
			g.hasOdometer = true
		}
		g.OdometerEnd = r.OdometerDetails.OdometerEnd
		if r.EnergyConsumedNet == nil {
			g.MissingEnergyCount++
		} else {
			g.EnergyConsumedNetKWh += *r.EnergyConsumedNet
			g.energyDistance += r.OdometerDetails.OdometerDistance
		}
	}
	for _, r := range records {
		key := "unknown"
		if t, ok := recordTime(r.StartDate); ok {
			key = periodKey(t, groupBy)
		}
		g, ok := groupsByKey[key]
		if !ok {
			g = &drivingGroup{Period: key}
			groupsByKey[key] = g
		}
		add(g, r)
		add(totals, r)
	}
	keys := make([]string, 0, len(groupsByKey))
	for k := range groupsByKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	groups := []drivingGroup{}
	for _, k := range keys {
		g := groupsByKey[k]
		g.finalize()
		groups = append(groups, *g)
	}
	totals.finalize()
	payload := map[string]any{
		"car_id":            a.Car,
		"unit_of_length":    units.Length,
		"unit_of_temperature": units.Temperature,
		"period":            map[string]any{"start": a.Start, "end": a.End},
		"groups":            groups,
		"totals":            totals,
	}
	return structuredResult(payload)
}

type chargingGroup struct {
	Period             string   `json:"period,omitempty"`
	Charges            int      `json:"charges"`
	EnergyAddedKWh     float64  `json:"energy_added_kwh"`
	EnergyUsedKWh      float64  `json:"energy_used_kwh"`
	Cost               float64  `json:"cost"`
	AvgPowerKW         *float64 `json:"avg_power_kw"`
	CostPerKWh         *float64 `json:"cost_per_kwh"`
	MissingEnergyCount int      `json:"missing_energy_count"`
	MissingCostCount   int      `json:"missing_cost_count"`
	MissingUsedCount   int      `json:"missing_used_count"`

	addedDurationMin int
	// pairedCost/pairedAdded sum only charges that carry both a recorded
	// cost and recorded added energy, so cost_per_kwh never mixes a cost
	// whose energy is excluded (or vice versa).
	pairedCost  float64
	pairedAdded float64
}

func (g *chargingGroup) finalize() {
	if g.EnergyAddedKWh > 0 && g.addedDurationMin > 0 {
		g.AvgPowerKW = floatPtr(g.EnergyAddedKWh / (float64(g.addedDurationMin) / 60))
	}
	if g.pairedAdded > 0 {
		g.CostPerKWh = floatPtr(g.pairedCost / g.pairedAdded)
	}
}

type chargingAddressTotal struct {
	Address        string  `json:"address"`
	Charges        int     `json:"charges"`
	EnergyAddedKWh float64 `json:"energy_added_kwh"`
	EnergyUsedKWh  float64 `json:"energy_used_kwh"`
	Cost           float64 `json:"cost"`
}

func chargingStatistics(ctx context.Context, cfg Config, cl *http.Client, raw json.RawMessage) *mcp.CallToolResult {
	a, groupBy, fail := parseStatisticsArguments(raw)
	if fail != nil {
		return fail
	}
	q, fail := statisticsHistoryQuery(a)
	if fail != nil {
		return fail
	}
	records, units, fail := collectCharges(ctx, cfg, cl, a.Car, q)
	if fail != nil {
		return fail
	}

	groupsByKey := map[string]*chargingGroup{}
	byAddressByName := map[string]*chargingAddressTotal{}
	totals := &chargingGroup{}
	add := func(g *chargingGroup, r chargeRecord) {
		g.Charges++
		if r.ChargeEnergyAdded == nil {
			g.MissingEnergyCount++
		} else {
			g.EnergyAddedKWh += *r.ChargeEnergyAdded
			g.addedDurationMin += r.DurationMin
		}
		if r.ChargeEnergyUsed != nil {
			g.EnergyUsedKWh += *r.ChargeEnergyUsed
		} else {
			g.MissingUsedCount++
		}
		if r.Cost != nil {
			g.Cost += *r.Cost
		} else {
			g.MissingCostCount++
		}
		if r.ChargeEnergyAdded != nil && r.Cost != nil {
			g.pairedAdded += *r.ChargeEnergyAdded
			g.pairedCost += *r.Cost
		}
	}
	for _, r := range records {
		key := "unknown"
		if t, ok := recordTime(r.StartDate); ok {
			key = periodKey(t, groupBy)
		}
		g, ok := groupsByKey[key]
		if !ok {
			g = &chargingGroup{Period: key}
			groupsByKey[key] = g
		}
		add(g, r)
		add(totals, r)
		at, ok := byAddressByName[r.Address]
		if !ok {
			at = &chargingAddressTotal{Address: r.Address}
			byAddressByName[r.Address] = at
		}
		at.Charges++
		if r.ChargeEnergyAdded != nil {
			at.EnergyAddedKWh += *r.ChargeEnergyAdded
		}
		if r.ChargeEnergyUsed != nil {
			at.EnergyUsedKWh += *r.ChargeEnergyUsed
		}
		if r.Cost != nil {
			at.Cost += *r.Cost
		}
	}
	keys := make([]string, 0, len(groupsByKey))
	for k := range groupsByKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	groups := []chargingGroup{}
	for _, k := range keys {
		g := groupsByKey[k]
		g.finalize()
		groups = append(groups, *g)
	}
	totals.finalize()
	byAddress := []chargingAddressTotal{}
	for _, at := range byAddressByName {
		byAddress = append(byAddress, *at)
	}
	sort.Slice(byAddress, func(i, j int) bool {
		if byAddress[i].Cost != byAddress[j].Cost {
			return byAddress[i].Cost > byAddress[j].Cost
		}
		return byAddress[i].Address < byAddress[j].Address
	})
	payload := map[string]any{
		"car_id":              a.Car,
		"unit_of_length":      units.Length,
		"unit_of_temperature": units.Temperature,
		"period":              map[string]any{"start": a.Start, "end": a.End},
		"groups":              groups,
		"totals":              totals,
		"by_address":          byAddress,
	}
	return structuredResult(payload)
}
