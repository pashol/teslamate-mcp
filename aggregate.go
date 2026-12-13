package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	collectPageSize = 500
	maxCollectPages = 20
)

type mcUnits struct {
	Length      string `json:"unit_of_length"`
	Temperature string `json:"unit_of_temperature"`
}

type odometerDetails struct {
	OdometerStart    float64 `json:"odometer_start"`
	OdometerEnd      float64 `json:"odometer_end"`
	OdometerDistance float64 `json:"odometer_distance"`
}

type driveRecord struct {
	DriveID           int             `json:"drive_id"`
	StartDate         string          `json:"start_date"`
	EndDate           string          `json:"end_date"`
	StartAddress      string          `json:"start_address"`
	EndAddress        string          `json:"end_address"`
	OdometerDetails   odometerDetails `json:"odometer_details"`
	DurationMin       int             `json:"duration_min"`
	OutsideTempAvg    *float64        `json:"outside_temp_avg"`
	InsideTempAvg     *float64        `json:"inside_temp_avg"`
	EnergyConsumedNet *float64        `json:"energy_consumed_net"`
	ConsumptionNet    *float64        `json:"consumption_net"`
}

type chargeRecord struct {
	ChargeID          int      `json:"charge_id"`
	StartDate         string   `json:"start_date"`
	EndDate           string   `json:"end_date"`
	Address           string   `json:"address"`
	ChargeEnergyAdded *float64 `json:"charge_energy_added"`
	ChargeEnergyUsed  *float64 `json:"charge_energy_used"`
	Cost              *float64 `json:"cost"`
	DurationMin       int      `json:"duration_min"`
	Odometer          *float64 `json:"odometer"`
}

type historyQuery struct {
	start       *time.Time
	end         *time.Time
	location    *string
	minDistance *float64
	maxDistance *float64
}

func parseHistoryDates(a arguments) (start, end *time.Time, err error) {
	for i, value := range []*string{a.Start, a.End} {
		if value == nil {
			continue
		}
		t, perr := time.Parse(time.RFC3339, *value)
		if perr != nil {
			return nil, nil, errors.New("Dates must be RFC3339 timestamps with a timezone")
		}
		if i == 0 {
			start = &t
		} else if a.Start != nil && start.After(t) {
			return nil, nil, errors.New("start_date must not be after end_date")
		} else {
			end = &t
		}
	}
	return start, end, nil
}

func historyQueryFromArguments(a arguments) (historyQuery, error) {
	start, end, err := parseHistoryDates(a)
	if err != nil {
		return historyQuery{}, err
	}
	return historyQuery{start: start, end: end, location: a.Location, minDistance: a.Min, maxDistance: a.Max}, nil
}

func formatUpstreamTime(t time.Time) string {
	layout := "2006-01-02T15:04:05Z"
	if t.Nanosecond() >= 1000 {
		layout = "2006-01-02T15:04:05.000000Z"
	}
	return t.UTC().Format(layout)
}

func formatDistance(d float64) string {
	value := strconv.FormatFloat(d, 'f', -1, 64)
	if !strings.Contains(value, ".") {
		value += ".0"
	}
	return value
}

func (q historyQuery) values(page, size int) url.Values {
	v := url.Values{"page": {strconv.Itoa(page)}, "show": {strconv.Itoa(size)}}
	if q.location != nil {
		v.Set("location", *q.location)
	}
	if q.start != nil {
		v.Set("startDate", formatUpstreamTime(*q.start))
	}
	if q.end != nil {
		v.Set("endDate", formatUpstreamTime(*q.end))
	}
	if q.minDistance != nil {
		v.Set("minDistance", formatDistance(*q.minDistance))
	}
	if q.maxDistance != nil {
		v.Set("maxDistance", formatDistance(*q.maxDistance))
	}
	return v
}

// hasDataEnvelope reports whether b is an object whose "data" object carries
// the given key. Upstream serializes an empty history as e.g. "drives":null
// (key present, value null), so presence — not a non-null value — is checked:
// a missing envelope must error instead of fabricating empty statistics.
func hasDataEnvelope(b []byte, key string) bool {
	var top map[string]json.RawMessage
	if json.Unmarshal(b, &top) != nil {
		return false
	}
	data, ok := top["data"]
	if !ok {
		return false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(data, &obj) != nil {
		return false
	}
	_, ok = obj[key]
	return ok
}

func hasUpstreamError(b []byte) bool {
	var probe struct {
		Error json.RawMessage `json:"error"`
	}
	return json.Unmarshal(b, &probe) == nil && probe.Error != nil
}

func collectDrives(ctx context.Context, cfg Config, cl *http.Client, carID int, q historyQuery) ([]driveRecord, mcUnits, *mcp.CallToolResult) {
	var units mcUnits
	var records []driveRecord
	prefix := fmt.Sprintf("/api/v1/cars/%d/drives", carID)
	for page := 1; page <= maxCollectPages; page++ {
		b, fail := fetchBytes(ctx, cfg, cl, prefix+"?"+q.values(page, collectPageSize).Encode())
		if fail != nil {
			return nil, mcUnits{}, fail
		}
		if hasUpstreamError(b) {
			return nil, mcUnits{}, failure("TeslaMateAPI reported an application error")
		}
		if !hasDataEnvelope(b, "drives") {
			return nil, mcUnits{}, failure("TeslaMateAPI returned invalid JSON")
		}
		var parsed struct {
			Data struct {
				Drives []driveRecord `json:"drives"`
				Units  mcUnits       `json:"units"`
			} `json:"data"`
		}
		if json.Unmarshal(b, &parsed) != nil {
			return nil, mcUnits{}, failure("TeslaMateAPI returned invalid JSON")
		}
		if page == 1 {
			units = parsed.Data.Units
		}
		records = append(records, parsed.Data.Drives...)
		if len(parsed.Data.Drives) < collectPageSize {
			if records == nil {
				records = []driveRecord{}
			}
			return records, units, nil
		}
	}
	return nil, mcUnits{}, failure("TeslaMateAPI history range too large; split it into narrower date ranges")
}

func collectCharges(ctx context.Context, cfg Config, cl *http.Client, carID int, q historyQuery) ([]chargeRecord, mcUnits, *mcp.CallToolResult) {
	var units mcUnits
	var records []chargeRecord
	prefix := fmt.Sprintf("/api/v1/cars/%d/charges", carID)
	for page := 1; page <= maxCollectPages; page++ {
		b, fail := fetchBytes(ctx, cfg, cl, prefix+"?"+q.values(page, collectPageSize).Encode())
		if fail != nil {
			return nil, mcUnits{}, fail
		}
		if hasUpstreamError(b) {
			return nil, mcUnits{}, failure("TeslaMateAPI reported an application error")
		}
		if !hasDataEnvelope(b, "charges") {
			return nil, mcUnits{}, failure("TeslaMateAPI returned invalid JSON")
		}
		var parsed struct {
			Data struct {
				Charges []chargeRecord `json:"charges"`
				Units   mcUnits        `json:"units"`
			} `json:"data"`
		}
		if json.Unmarshal(b, &parsed) != nil {
			return nil, mcUnits{}, failure("TeslaMateAPI returned invalid JSON")
		}
		if page == 1 {
			units = parsed.Data.Units
		}
		records = append(records, parsed.Data.Charges...)
		if len(parsed.Data.Charges) < collectPageSize {
			if records == nil {
				records = []chargeRecord{}
			}
			return records, units, nil
		}
	}
	return nil, mcUnits{}, failure("TeslaMateAPI history range too large; split it into narrower date ranges")
}
