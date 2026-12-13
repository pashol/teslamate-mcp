package main

import (
	"context"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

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
