package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func fakeHistoryServer(t *testing.T, drivesJSON, chargesJSON string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case len(r.URL.Path) >= 6 && r.URL.Path[len(r.URL.Path)-6:] == "drives":
			// note: also matches /charges substring checks below via else branch order
			w.Write([]byte(drivesJSON))
		default:
			w.Write([]byte(chargesJSON))
		}
	}))
}

const statsDrivesJSON = `{"data":{"drives":[
{"drive_id":2,"start_date":"2026-01-31T10:00:00+01:00","end_date":"2026-01-31T10:30:00+01:00","start_address":"B","end_address":"C","odometer_details":{"odometer_start":117,"odometer_end":147,"odometer_distance":30},"duration_min":30,"energy_consumed_net":5,"outside_temp_avg":null},
{"drive_id":3,"start_date":"2026-01-15T09:00:00+01:00","end_date":"2026-01-15T09:14:00+01:00","start_address":"A","end_address":"B","odometer_details":{"odometer_start":110,"odometer_end":117,"odometer_distance":7},"duration_min":14,"energy_consumed_net":null,"outside_temp_avg":2},
{"drive_id":1,"start_date":"2026-01-01T00:30:00+01:00","end_date":"2026-01-01T00:40:00+01:00","start_address":"Home","end_address":"A","odometer_details":{"odometer_start":100,"odometer_end":110,"odometer_distance":10},"duration_min":10,"energy_consumed_net":2,"outside_temp_avg":1}
],"units":{"unit_of_length":"km","unit_of_temperature":"C"}}}`

const statsChargesJSON = `{"data":{"charges":[
{"charge_id":1,"start_date":"2026-01-05T20:00:00+01:00","end_date":"2026-01-05T22:00:00+01:00","address":"Home","charge_energy_added":20,"charge_energy_used":21,"cost":5,"duration_min":120},
{"charge_id":2,"start_date":"2026-01-20T20:00:00+01:00","end_date":"2026-01-20T21:00:00+01:00","address":"Home","charge_energy_added":10,"charge_energy_used":10.2,"cost":2.5,"duration_min":60},
{"charge_id":3,"start_date":"2026-02-01T20:00:00+01:00","end_date":"2026-02-01T20:00:00+01:00","address":"Office","charge_energy_added":0,"charge_energy_used":0,"cost":0,"duration_min":0}
],"units":{"unit_of_length":"km","unit_of_temperature":"C"}}}`

func structuredMap(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func structuredField(t *testing.T, result any, key string) json.RawMessage {
	t.Helper()
	m, ok := result.(map[string]json.RawMessage)
	if !ok {
		t.Fatalf("structured content type %T, want map[string]json.RawMessage", result)
	}
	v, ok := m[key]
	if !ok {
		t.Fatalf("missing structured field %q", key)
	}
	return v
}

func TestDrivingStatisticsMonthlyWeightedConsumption(t *testing.T) {
	s := fakeHistoryServer(t, statsDrivesJSON, statsChargesJSON)
	defer s.Close()
	cfg := Config{base: s.URL}

	result := drivingStatistics(context.Background(), cfg, client(), json.RawMessage(`{"car_id":1,"start_date":"2026-01-01T00:00:00+01:00","end_date":"2026-02-01T00:00:00+01:00","group_by":"month"}`))
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(result))
	}
	groupsRaw := structuredField(t, result.StructuredContent, "groups")
	var groups []struct {
		Period               string   `json:"period"`
		Drives               int      `json:"drives"`
		Distance             float64  `json:"distance"`
		DurationMin          int      `json:"duration_min"`
		EnergyKWh            float64  `json:"energy_consumed_net_kwh"`
		ConsumptionPerDist   *float64 `json:"consumption_per_distance"`
		AvgSpeed             *float64 `json:"avg_speed"`
		OdometerStart        float64  `json:"odometer_start"`
		OdometerEnd          float64  `json:"odometer_end"`
		MissingEnergyCount   int      `json:"missing_energy_count"`
	}
	if err := json.Unmarshal(groupsRaw, &groups); err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 {
		t.Fatalf("groups=%d want 1 (local January, incl. 2026-01-01T00:30+01:00)", len(groups))
	}
	g := groups[0]
	if g.Period != "2026-01" || g.Drives != 3 {
		t.Fatalf("group=%+v", g)
	}
	if g.Distance != 47 {
		t.Fatalf("distance=%v want 47 (all drives)", g.Distance)
	}
	if g.EnergyKWh != 7 {
		t.Fatalf("energy=%v want 7", g.EnergyKWh)
	}
	if g.ConsumptionPerDist == nil || *g.ConsumptionPerDist != 175 {
		t.Fatalf("consumption=%v want weighted 175 Wh/km (7000/40, energy-bearing drives only)", g.ConsumptionPerDist)
	}
	if g.MissingEnergyCount != 1 {
		t.Fatalf("missing_energy_count=%d want 1", g.MissingEnergyCount)
	}
	if g.OdometerStart != 100 || g.OdometerEnd != 147 {
		t.Fatalf("odometer %v..%v want 100..147 (chronological)", g.OdometerStart, g.OdometerEnd)
	}
	if g.AvgSpeed == nil || *g.AvgSpeed < 52.2 || *g.AvgSpeed > 52.23 {
		t.Fatalf("avg_speed=%v want ~52.22 (47km/0.9h)", g.AvgSpeed)
	}
	if bu := structuredField(t, result.StructuredContent, "unit_of_length"); string(bu) != `"km"` {
		t.Fatalf("unit_of_length=%s", bu)
	}
}

func TestDrivingStatisticsInvalidGroupBy(t *testing.T) {
	result := drivingStatistics(context.Background(), Config{base: "http://unused.invalid"}, client(), json.RawMessage(`{"car_id":1,"group_by":"quarter"}`))
	if !result.IsError {
		t.Fatal("expected error for invalid group_by")
	}
}

const nullCostChargesJSON = `{"data":{"charges":[
{"charge_id":1,"start_date":"2026-01-05T20:00:00+01:00","end_date":"2026-01-05T22:00:00+01:00","address":"Home","charge_energy_added":20,"charge_energy_used":21,"cost":null,"duration_min":120},
{"charge_id":2,"start_date":"2026-01-20T20:00:00+01:00","end_date":"2026-01-20T21:00:00+01:00","address":"Home","charge_energy_added":10,"charge_energy_used":null,"cost":2.5,"duration_min":60},
{"charge_id":3,"start_date":"2026-01-25T20:00:00+01:00","end_date":"2026-01-25T20:30:00+01:00","address":"Office","charge_energy_added":null,"charge_energy_used":5,"cost":5,"duration_min":30}
],"units":{"unit_of_length":"km","unit_of_temperature":"C"}}}`

func TestChargingStatisticsNullCostPairing(t *testing.T) {
	s := fakeHistoryServer(t, statsDrivesJSON, nullCostChargesJSON)
	defer s.Close()

	result := chargingStatistics(context.Background(), Config{base: s.URL}, client(), json.RawMessage(`{"car_id":1,"group_by":"total"}`))
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(result))
	}
	var totals struct {
		Charges            int      `json:"charges"`
		EnergyAdded        float64  `json:"energy_added_kwh"`
		EnergyUsed         float64  `json:"energy_used_kwh"`
		Cost               float64  `json:"cost"`
		CostPerKWh         *float64 `json:"cost_per_kwh"`
		MissingEnergyCount int      `json:"missing_energy_count"`
		MissingCostCount   int      `json:"missing_cost_count"`
		MissingUsedCount   int      `json:"missing_used_count"`
	}
	if err := json.Unmarshal(structuredField(t, result.StructuredContent, "totals"), &totals); err != nil {
		t.Fatal(err)
	}
	if totals.Charges != 3 || totals.EnergyAdded != 30 || totals.EnergyUsed != 26 || totals.Cost != 7.5 {
		t.Fatalf("totals=%+v", totals)
	}
	if totals.CostPerKWh == nil || *totals.CostPerKWh != 0.25 {
		t.Fatalf("cost_per_kwh=%v want paired 0.25 (only charge with both added+cost: 2.5/10)", totals.CostPerKWh)
	}
	if totals.MissingEnergyCount != 1 || totals.MissingCostCount != 1 || totals.MissingUsedCount != 1 {
		t.Fatalf("missing counts e/c/u = %d/%d/%d want 1/1/1", totals.MissingEnergyCount, totals.MissingCostCount, totals.MissingUsedCount)
	}
}

func TestChargingStatisticsSumsAndByAddress(t *testing.T) {
	s := fakeHistoryServer(t, statsDrivesJSON, statsChargesJSON)
	defer s.Close()
	cfg := Config{base: s.URL}

	result := chargingStatistics(context.Background(), cfg, client(), json.RawMessage(`{"car_id":1,"group_by":"month"}`))
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(result))
	}
	var groups []struct {
		Period         string   `json:"period"`
		Charges        int      `json:"charges"`
		EnergyAdded    float64  `json:"energy_added_kwh"`
		EnergyUsed     float64  `json:"energy_used_kwh"`
		Cost           float64  `json:"cost"`
		AvgPowerKW     *float64 `json:"avg_power_kw"`
		CostPerKWh     *float64 `json:"cost_per_kwh"`
	}
	if err := json.Unmarshal(structuredField(t, result.StructuredContent, "groups"), &groups); err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 {
		t.Fatalf("groups=%d want 2 (2026-01, 2026-02)", len(groups))
	}
	jan := groups[0]
	if jan.Period != "2026-01" || jan.Charges != 2 || jan.EnergyAdded != 30 || jan.EnergyUsed != 31.2 || jan.Cost != 7.5 {
		t.Fatalf("january=%+v", jan)
	}
	if jan.AvgPowerKW == nil || *jan.AvgPowerKW != 10 {
		t.Fatalf("avg_power_kw=%v want 10 (30kWh/3h)", jan.AvgPowerKW)
	}
	if jan.CostPerKWh == nil || *jan.CostPerKWh != 0.25 {
		t.Fatalf("cost_per_kwh=%v want 0.25", jan.CostPerKWh)
	}
	if groups[1].CostPerKWh != nil {
		t.Fatalf("february cost_per_kwh=%v want null (zero added energy)", *groups[1].CostPerKWh)
	}
	var totals struct {
		EnergyAdded float64 `json:"energy_added_kwh"`
		Cost        float64 `json:"cost"`
	}
	if err := json.Unmarshal(structuredField(t, result.StructuredContent, "totals"), &totals); err != nil {
		t.Fatal(err)
	}
	if totals.EnergyAdded != 30 || totals.Cost != 7.5 {
		t.Fatalf("totals=%+v", totals)
	}
	var byAddress []struct {
		Address string  `json:"address"`
		Charges int     `json:"charges"`
		Cost    float64 `json:"cost"`
	}
	if err := json.Unmarshal(structuredField(t, result.StructuredContent, "by_address"), &byAddress); err != nil {
		t.Fatal(err)
	}
	if len(byAddress) != 2 || byAddress[0].Address != "Home" || byAddress[0].Charges != 2 || byAddress[0].Cost != 7.5 || byAddress[1].Address != "Office" {
		t.Fatalf("by_address=%+v want Home(cost 7.5) first, then Office", byAddress)
	}
}
