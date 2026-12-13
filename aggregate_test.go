package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func resultText(r *mcp.CallToolResult) string {
	if r == nil || len(r.Content) == 0 {
		return ""
	}
	if tc, ok := r.Content[0].(*mcp.TextContent); ok {
		return tc.Text
	}
	return ""
}

func drivesPageJSON(n int, firstID int, nulls bool) string {
	var b strings.Builder
	b.WriteString(`{"data":{"drives":[`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		if nulls {
			b.WriteString(`{"drive_id":1,"start_date":"2026-01-01T00:30:00+01:00","end_date":"2026-01-01T00:40:00+01:00","odometer_details":{"odometer_start":100,"odometer_end":110,"odometer_distance":10},"duration_min":10,"energy_consumed_net":null,"outside_temp_avg":null}`)
		} else {
			fmt.Fprintf(&b, `{"drive_id":%d,"start_date":"2026-01-01T00:30:00+01:00","end_date":"2026-01-01T00:40:00+01:00","odometer_details":{"odometer_start":%d,"odometer_end":%d,"odometer_distance":10},"duration_min":10,"energy_consumed_net":2.5,"outside_temp_avg":5}`, firstID+i, 100+i*10, 110+i*10)
		}
	}
	b.WriteString(`],"units":{"unit_of_length":"km","unit_of_temperature":"C"}}}`)
	return b.String()
}

func TestCollectDrivesPagination(t *testing.T) {
	var requests atomic.Int32
	var lastQuery url.Values
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		lastQuery = r.URL.Query()
		page := r.URL.Query().Get("page")
		if page == "1" {
			w.Write([]byte(drivesPageJSON(500, 1, false)))
		} else {
			w.Write([]byte(drivesPageJSON(3, 501, false)))
		}
	}))
	defer s.Close()

	start := "2026-01-01T01:00:00+01:00"
	q, err := historyQueryFromArguments(arguments{Start: &start})
	if err != nil {
		t.Fatal(err)
	}
	records, units, fail := collectDrives(context.Background(), Config{base: s.URL}, client(), 1, q)
	if fail != nil {
		t.Fatal(fail.Content[0])
	}
	if len(records) != 503 {
		t.Fatalf("records=%d want 503", len(records))
	}
	if units.Length != "km" || units.Temperature != "C" {
		t.Fatalf("units=%+v", units)
	}
	if requests.Load() != 2 {
		t.Fatalf("requests=%d want 2", requests.Load())
	}
	if got := lastQuery.Get("startDate"); got != "2026-01-01T00:00:00Z" {
		t.Fatalf("startDate=%q want UTC conversion", got)
	}
	if got := lastQuery.Get("show"); got != "500" {
		t.Fatalf("show=%q want 500", got)
	}
}

func TestCollectDrivesTooLarge(t *testing.T) {
	var requests atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Write([]byte(drivesPageJSON(500, 1, false)))
	}))
	defer s.Close()

	records, _, fail := collectDrives(context.Background(), Config{base: s.URL}, client(), 1, historyQuery{})
	if fail == nil || !fail.IsError {
		t.Fatal("expected error result")
	}
	if records != nil {
		t.Fatalf("records=%d want nil (never partial)", len(records))
	}
	text := resultText(fail)
	if !strings.Contains(text, "range too large") {
		t.Fatalf("error=%q want range too large", text)
	}
	if requests.Load() != int32(maxCollectPages) {
		t.Fatalf("requests=%d want %d", requests.Load(), maxCollectPages)
	}
}

func TestCollectDrivesNullFields(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(drivesPageJSON(1, 1, true)))
	}))
	defer s.Close()

	records, _, fail := collectDrives(context.Background(), Config{base: s.URL}, client(), 1, historyQuery{})
	if fail != nil {
		t.Fatal(resultText(fail))
	}
	if len(records) != 1 || records[0].EnergyConsumedNet != nil || records[0].OutsideTempAvg != nil {
		t.Fatalf("records=%+v want nil energy/temp pointers", records)
	}
}

func TestCollectDrivesCompressedRejected(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Write([]byte(drivesPageJSON(1, 1, false)))
	}))
	defer s.Close()

	records, _, fail := collectDrives(context.Background(), Config{base: s.URL}, client(), 1, historyQuery{})
	if fail == nil || !fail.IsError || records != nil {
		t.Fatalf("fail=%v records=%d", fail, len(records))
	}
	if strings.Contains(resultText(fail), "drive_id") {
		t.Fatal("upstream body leaked in error")
	}
}

func TestCollectMissingDataEnvelope(t *testing.T) {
	for _, tc := range []struct{ name, body, kind string }{
		{"drives empty data object", `{"data":{}}`, "drives"},
		{"drives top-level null list", `{"drives":null}`, "drives"},
		{"charges empty data object", `{"data":{}}`, "charges"},
		{"charges top-level null list", `{"charges":null}`, "charges"},
		{"proxy junk body", `{"path":"/x","auth":"Bearer y"}`, "drives"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(tc.body))
			}))
			defer s.Close()
			cfg := Config{base: s.URL}
			var fail *mcp.CallToolResult
			var n int
			if tc.kind == "drives" {
				var recs []driveRecord
				recs, _, fail = collectDrives(context.Background(), cfg, client(), 1, historyQuery{})
				n = len(recs)
			} else {
				var recs []chargeRecord
				recs, _, fail = collectCharges(context.Background(), cfg, client(), 1, historyQuery{})
				n = len(recs)
			}
			if fail == nil || !fail.IsError || n != 0 {
				t.Fatalf("fail=%v records=%d want sanitized error, no fabricated empty success", fail, n)
			}
		})
	}
}

func TestCollectDrivesNullListIsLegitimateEmpty(t *testing.T) {
	// Upstream serializes an empty range as "drives":null with data present.
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":{"car":{"car_id":1},"drives":null,"units":{"unit_of_length":"km","unit_of_temperature":"C"}}}`))
	}))
	defer s.Close()
	records, units, fail := collectDrives(context.Background(), Config{base: s.URL}, client(), 1, historyQuery{})
	if fail != nil {
		t.Fatal(resultText(fail))
	}
	if len(records) != 0 || units.Length != "km" {
		t.Fatalf("records=%d units=%+v want legit empty success", len(records), units)
	}
}

func TestCollectDrivesApplicationError(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"error":"private failure"}`))
	}))
	defer s.Close()

	records, _, fail := collectDrives(context.Background(), Config{base: s.URL}, client(), 1, historyQuery{})
	if fail == nil || !fail.IsError || records != nil || strings.Contains(resultText(fail), "private") {
		t.Fatalf("fail=%v records=%d", fail, len(records))
	}
}
