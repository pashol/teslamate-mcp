package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestDrivePaging(t *testing.T) {
	const path = "/api/v1/cars/1/drives/901"
	body := `{"data":{"drive":{"drive_details":[` + strings.Repeat(`{"speed":1,"pad":"`+strings.Repeat("x", 5000)+`"},`, 1000) + `{"speed":2}],"drive_id":901},"units":{"unit_of_length":"km"}}}`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != path {
			t.Error(r.URL)
		}
		w.Write([]byte(body))
	}))
	defer s.Close()
	for _, page := range []int{0, 3, 4} {
		args, _ := json.Marshal(map[string]int{"page": page, "page_size": 500})
		if page == 0 {
			args = []byte(`{}`)
		}
		res := fetchDrive(context.Background(), Config{base: s.URL}, client(), path, args)
		var got struct {
			Pagination struct {
				Total int  `json:"total_points"`
				More  bool `json:"has_more"`
			}
			Data struct {
				Drive struct {
					Points []struct{ Speed int } `json:"drive_details"`
				}
				Units map[string]string
			}
		}
		text := res.Content[0].(*mcp.TextContent).Text
		if res.IsError || json.Unmarshal([]byte(text), &got) != nil || got.Pagination.Total != 1001 || got.Pagination.More != (page == 0) || got.Data.Units["unit_of_length"] != "km" {
			t.Fatalf("page %d: %.160s", page, text)
		}
		points := got.Data.Drive.Points
		if len(points) != map[int]int{0: 500, 3: 1, 4: 0}[page] || page == 3 && points[0].Speed != 2 {
			t.Fatalf("wrong points page %d", page)
		}
	}
}

func TestDriveBoundaries(t *testing.T) {
	const body = `{"data":{"drive":{"drive_details":[{"speed":1},{"speed":2}]}}}`
	for _, tc := range []struct{ args, suffix, want string }{
		{`{}`, "", body},
		{`{"page":2,"page_size":1}`, "", `"drive_details":[{"speed":2}]`},
		{`{"page":1}`, "{}", "invalid drive JSON"},
		{`{"page_size":501}`, "", "invalid tool arguments"},
		{`{}`, "oversized", "64 MiB"},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.suffix == "oversized" {
				w.Header().Set("Content-Length", "67108865")
			}
			w.Write([]byte(body + tc.suffix))
		}))
		res := fetchDrive(context.Background(), Config{base: s.URL}, client(), "/api/v1/cars/1/drives/1", []byte(tc.args))
		s.Close()
		if text := res.Content[0].(*mcp.TextContent).Text; !strings.Contains(text, tc.want) {
			t.Errorf("%s: got %s, want %s", tc.args, text, tc.want)
		}
	}
}

func TestInvalidDriveEnvelope(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{"data":{"drive":{"drive_details":[{}],"drive_details":[]}}}`, "invalid drive JSON"},
		{`{"pagination":{},"data":{"drive":{"drive_details":[]}}}`, "invalid drive JSON"},
		{`{"meta":"` + strings.Repeat("x", responseLimit) + `",`, "reduce page_size"},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(tc.body)) }))
		res := fetchDrive(context.Background(), Config{base: s.URL}, client(), "/api/v1/cars/1/drives/1", []byte(`{"page":1}`))
		s.Close()
		if !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, tc.want) {
			t.Errorf("expected %s", tc.want)
		}
	}
}

func TestResolveVersion(t *testing.T) {
	info := &debug.BuildInfo{
		Main: debug.Module{Version: "v1.2.3"},
		Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: "0123456789abcdef0123"},
			{Key: "vcs.modified", Value: "true"},
		},
	}
	for _, tc := range []struct{ v, c, wantV, wantC string }{
		{"v2.0.0", "fedcba9876543210", "v2.0.0", "fedcba987654"}, // ldflags win, commit shortened
		{"dev", "", "v1.2.3", "0123456789ab-dirty"},              // buildinfo fallback
		{"", "", "v1.2.3", "0123456789ab-dirty"},
		{"dev", "", "dev", ""},
	} {
		gotV, gotC := resolveVersion(tc.v, tc.c, info)
		if tc.wantV == "dev" && tc.wantC == "" {
			gotV, gotC = resolveVersion(tc.v, tc.c, nil)
		}
		if gotV != tc.wantV || gotC != tc.wantC {
			t.Errorf("resolveVersion(%q,%q) = %q,%q want %q,%q", tc.v, tc.c, gotV, gotC, tc.wantV, tc.wantC)
		}
	}
}

func TestStartupLogLines(t *testing.T) {
	oldV, oldC := version, commit
	version, commit = "v1.2.3", "0123456789abcdef"
	defer func() { version, commit = oldV, oldC }()
	if line := versionLine(); line != "teslamate-mcp version=v1.2.3 commit=0123456789ab" {
		t.Fatal(line)
	}
	cfg := Config{token: "mcp-secret-token", apiToken: "api-secret-token", base: "http://teslamateapi:8080",
		origins: map[string]bool{"https://mcp.example.com": true, "https://other.example.com": true}}
	line := startupLine(cfg)
	for _, want := range []string{"listening addr=:8000", "upstream=http://teslamateapi:8080", "oauth=off", "allowed_origins=2"} {
		if !strings.Contains(line, want) {
			t.Fatalf("%q missing %q", line, want)
		}
	}
	for _, secret := range []string{cfg.token, cfg.apiToken, "mcp.example.com", "other.example.com"} {
		if strings.Contains(line, secret) {
			t.Fatalf("startup line leaks %q: %q", secret, line)
		}
	}
	cfg.broker = &broker{}
	if line := startupLine(cfg); !strings.Contains(line, "oauth=on") {
		t.Fatal(line)
	}
}

func TestConfig(t *testing.T) {
	t.Setenv("MCP_BEARER_TOKEN", strings.Repeat("a", 32))
	for _, base := range []string{"ftp://api", "https://secret@api", "http://api/path", "http://api?test"} {
		t.Setenv("TESLAMATE_API_URL", base)
		if _, err := config(); err == nil {
			t.Fatal(base)
		}
	}
	t.Setenv("TESLAMATE_API_URL", "http://api:8080/")
	t.Setenv("MCP_ALLOWED_ORIGINS", "https://example.test")
	cfg, err := config()
	if err != nil || cfg.base != "http://api:8080" {
		t.Fatal(err)
	}
	handler, err := newHandler(cfg, client())
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "http://evil.invalid/mcp", nil)
	r.Header.Set("Authorization", "Bearer "+cfg.token)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 421 {
		t.Fatal(w.Code)
	}
}

func TestFilters(t *testing.T) {
	if _, err := route("list_drives", []byte(`{"car_id":1,"page":null}`)); err == nil {
		t.Error("explicit null must not default to page 1")
	}
	path, err := route("list_drives", []byte(`{"car_id":2,"location":"a & b","min_distance":1.5,"page":3,"start_date":"2026-01-01T01:00:00+01:00"}`))
	if err != nil || path != "/api/v1/cars/2/drives?location=a+%26+b&minDistance=1.5&page=3&show=100&startDate=2026-01-01T00%3A00%3A00Z" {
		t.Fatal(path, err)
	}
	for _, args := range []string{`{"car_id":0}`, `{"car_id":1,"page":0}`, `{"car_id":1,"min_distance":2,"max_distance":1}`, `{"car_id":1,"start_date":"2026-02-01T00:00:00Z","end_date":"2026-01-01T00:00:00Z"}`} {
		if _, err := route("list_drives", []byte(args)); err == nil {
			t.Fatal(args)
		}
	}
}

func TestAPIResponses(t *testing.T) {
	for _, tc := range []struct {
		body, encoding      string
		wantError, preserve bool
	}{
		{`[{"id":9007199254740993}]`, "", false, true},
		{`{"error":"No current charge found."}`, "", true, true},
		{`{"error":"private"}`, "", true, false},
		{`{"private":true}`, "gzip", true, false},
		{`"private"`, "", true, false},
		{`invalid private`, "", true, false},
	} {
		t.Run(tc.body, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.Header.Get("X-API-Key") != "upstream" ||
					r.Header.Get("Authorization") != "" || r.Header.Get("Accept-Encoding") != "identity" {
					t.Error("unexpected upstream request")
				}
				if tc.encoding != "" {
					w.Header().Set("Content-Encoding", tc.encoding)
				}
				w.Write([]byte(tc.body))
			}))
			defer s.Close()
			cfg := Config{base: s.URL, apiToken: "upstream", header: "X-API-Key"}
			result := fetch(context.Background(), cfg, client(), "/api/v1/cars/1/charges/current")
			text := result.Content[0].(*mcp.TextContent).Text
			if result.IsError != tc.wantError || (result.StructuredContent != nil) != tc.preserve ||
				(tc.preserve && text != tc.body) || strings.Contains(text, "private") {
				t.Fatal(result, text)
			}
		})
	}
}

func TestNoRedirectOrLeak(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/cars" {
			t.Error("followed redirect")
		}
		http.Redirect(w, r, "/secret", 302)
	}))
	defer s.Close()
	result := fetch(context.Background(), Config{base: s.URL}, client(), "/api/v1/cars")
	if !result.IsError || strings.Contains(result.Content[0].(*mcp.TextContent).Text, "secret") {
		t.Fatal(result)
	}
}
