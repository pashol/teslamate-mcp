package main

import (
	"context"
	"encoding/json"
	"testing"
)

const costDrivesJSON = `{"data":{"drives":[
{"drive_id":1,"start_date":"2026-01-10T10:00:00+01:00","end_date":"2026-01-10T11:00:00+01:00","odometer_details":{"odometer_start":100,"odometer_end":300,"odometer_distance":200},"duration_min":60,"energy_consumed_net":40}
],"units":{"unit_of_length":"km","unit_of_temperature":"C"}}}`

const costChargesJSON = `{"data":{"charges":[
{"charge_id":1,"start_date":"2026-01-05T20:00:00+01:00","end_date":"2026-01-05T22:00:00+01:00","address":"Home","charge_energy_added":150,"charge_energy_used":160,"cost":30,"duration_min":120}
],"units":{"unit_of_length":"km","unit_of_temperature":"C"}}}`

const costDrivesMilesJSON = `{"data":{"drives":[
{"drive_id":1,"start_date":"2026-01-10T10:00:00+00:00","end_date":"2026-01-10T11:00:00+00:00","odometer_details":{"odometer_start":100,"odometer_end":300,"odometer_distance":200},"duration_min":60,"energy_consumed_net":40}
],"units":{"unit_of_length":"mi","unit_of_temperature":"F"}}}`

const costChargesMilesJSON = `{"data":{"charges":[
{"charge_id":1,"start_date":"2026-01-05T20:00:00+00:00","end_date":"2026-01-05T22:00:00+00:00","address":"Home","charge_energy_added":150,"charge_energy_used":160,"cost":30,"duration_min":120}
],"units":{"unit_of_length":"mi","unit_of_temperature":"F"}}}`

const costZeroDrivesJSON = `{"data":{"drives":[
{"drive_id":1,"start_date":"2026-01-10T10:00:00+01:00","end_date":"2026-01-10T10:00:00+01:00","odometer_details":{"odometer_start":100,"odometer_end":100,"odometer_distance":0},"duration_min":0,"energy_consumed_net":0}
],"units":{"unit_of_length":"km","unit_of_temperature":"C"}}}`

func TestCostPerDistanceKm(t *testing.T) {
	s := fakeHistoryServer(t, costDrivesJSON, costChargesJSON)
	defer s.Close()

	result := costPerDistance(context.Background(), Config{base: s.URL}, client(), json.RawMessage(`{"car_id":1,"start_date":"2026-01-01T00:00:00+01:00","end_date":"2026-02-01T00:00:00+01:00"}`))
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(result))
	}
	var fields map[string]any
	raw := resultText(result)
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		t.Fatal(err)
	}
	if fields["total_cost"] != 30.0 || fields["total_distance"] != 200.0 || fields["cost_per_100"] != 15.0 {
		t.Fatalf("fields=%v want cost 30, distance 200, cost_per_100 15", fields)
	}
	if fields["field_name"] != "cost_per_100km" || fields["estimate"] != true {
		t.Fatalf("fields=%v want field_name cost_per_100km and estimate true", fields)
	}
	method, _ := fields["method"].(string)
	if method == "" || fields["unit_of_length"] != "km" {
		t.Fatalf("fields=%v want method and km unit", fields)
	}
}

func TestCostPerDistanceMiles(t *testing.T) {
	s := fakeHistoryServer(t, costDrivesMilesJSON, costChargesMilesJSON)
	defer s.Close()

	result := costPerDistance(context.Background(), Config{base: s.URL}, client(), json.RawMessage(`{"car_id":1}`))
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(result))
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(resultText(result)), &fields); err != nil {
		t.Fatal(err)
	}
	if fields["field_name"] != "cost_per_100mi" || fields["unit_of_length"] != "mi" || fields["cost_per_100"] != 15.0 {
		t.Fatalf("fields=%v want cost_per_100mi/mi/15", fields)
	}
}

const costNullChargesJSON = `{"data":{"charges":[
{"charge_id":1,"start_date":"2026-01-05T20:00:00+01:00","end_date":"2026-01-05T22:00:00+01:00","address":"Home","charge_energy_added":150,"charge_energy_used":160,"cost":null,"duration_min":120}
],"units":{"unit_of_length":"km","unit_of_temperature":"C"}}}`

func TestCostPerDistanceNullCosts(t *testing.T) {
	s := fakeHistoryServer(t, costDrivesJSON, costNullChargesJSON)
	defer s.Close()

	result := costPerDistance(context.Background(), Config{base: s.URL}, client(), json.RawMessage(`{"car_id":1}`))
	if result.IsError {
		t.Fatalf("unexpected error: %s", resultText(result))
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(resultText(result)), &fields); err != nil {
		t.Fatal(err)
	}
	if fields["cost_per_100"] != nil {
		t.Fatalf("cost_per_100=%v want null when no charge has a recorded cost", fields["cost_per_100"])
	}
	if fields["missing_cost_count"] != 1.0 || fields["charges"] != 1.0 || fields["drives"] != 1.0 {
		t.Fatalf("fields=%v want missing_cost_count/charges/drives = 1/1/1", fields)
	}
}

func TestCostPerDistanceInvalidGroupBy(t *testing.T) {
	result := costPerDistance(context.Background(), Config{base: "http://unused.invalid"}, client(), json.RawMessage(`{"car_id":1,"group_by":"quarter"}`))
	if !result.IsError {
		t.Fatal("expected error for invalid group_by")
	}
}

func TestCostPerDistanceZeroDistance(t *testing.T) {
	s := fakeHistoryServer(t, costZeroDrivesJSON, costChargesJSON)
	defer s.Close()

	result := costPerDistance(context.Background(), Config{base: s.URL}, client(), json.RawMessage(`{"car_id":1}`))
	if !result.IsError {
		t.Fatal("expected error for zero driven distance")
	}
}
