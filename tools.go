package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type arguments struct {
	Car      int      `json:"car_id"`
	Drive    int      `json:"drive_id"`
	Charge   int      `json:"charge_id"`
	Page     *int     `json:"page"`
	Size     *int     `json:"page_size"`
	Location *string  `json:"location"`
	Min      *float64 `json:"min_distance"`
	Max      *float64 `json:"max_distance"`
	Start    *string  `json:"start_date"`
	End      *string  `json:"end_date"`
}

func route(name string, raw []byte) (string, error) {
	page, size := 1, 100
	a := arguments{Page: &page, Size: &size}
	invalid := errors.New("invalid tool arguments")
	if len(raw) > 0 && json.Unmarshal(raw, &a) != nil {
		return "", invalid
	}
	const root = "/api/v1/"
	switch name {
	case "list_cars":
		return root + "cars", nil
	case "get_api_info":
		return root, nil
	case "get_global_settings":
		return root + "globalsettings", nil
	}
	if a.Car <= 0 {
		return "", invalid
	}
	car := root + "cars/" + strconv.Itoa(a.Car)
	switch name {
	case "get_car":
		return car, nil
	case "get_status":
		return car + "/status", nil
	case "get_updates":
		return car + "/updates", nil
	case "get_battery_health":
		return car + "/battery-health", nil
	case "get_current_charge":
		return car + "/charges/current", nil
	case "get_charge":
		if a.Charge > 0 {
			return car + "/charges/" + strconv.Itoa(a.Charge), nil
		}
	case "get_drive":
		if a.Drive > 0 {
			return car + "/drives/" + strconv.Itoa(a.Drive), nil
		}
	case "list_charges", "list_drives":
		if a.Page == nil || a.Size == nil || page <= 0 || size <= 0 || size > 500 {
			return "", invalid
		}
		start, end, err := parseHistoryDates(a)
		if err != nil {
			return "", err
		}
		hq := historyQuery{start: start, end: end, location: a.Location, minDistance: a.Min, maxDistance: a.Max}
		if name == "list_charges" {
			hq.minDistance, hq.maxDistance = nil, nil
			return car + "/charges?" + hq.values(page, size).Encode(), nil
		}
		if a.Min != nil && a.Max != nil && *a.Min > *a.Max {
			return "", errors.New("min_distance must not exceed max_distance")
		}
		if (a.Min != nil && *a.Min < 0) || (a.Max != nil && *a.Max < 0) {
			return "", invalid
		}
		return car + "/drives?" + hq.values(page, size).Encode(), nil
	}
	return "", invalid
}

func client() *http.Client {
	return &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DisableCompression: true, IdleConnTimeout: 60 * time.Second}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
func failure(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}
}

const unavailable = "TeslaMateAPI unavailable or timed out"
const responseLimit = 4 << 20

func openResponse(ctx context.Context, c Config, cl *http.Client, path string) (*http.Response, *mcp.CallToolResult) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.base+path, nil)
	if err != nil {
		return nil, failure(unavailable)
	}
	req.Header.Set("Accept-Encoding", "identity")
	if c.apiToken != "" {
		token := c.apiToken
		if strings.EqualFold(c.header, "Authorization") {
			token = "Bearer " + token
		}
		req.Header.Set(c.header, token)
	}
	res, err := cl.Do(req)
	if err != nil {
		return nil, failure(unavailable)
	}
	if res.StatusCode != 200 {
		res.Body.Close()
		return nil, failure(fmt.Sprintf("TeslaMateAPI returned HTTP %d", res.StatusCode))
	}
	if enc := res.Header.Values("Content-Encoding"); len(enc) > 1 || len(enc) == 1 && !strings.EqualFold(enc[0], "identity") {
		res.Body.Close()
		return nil, failure("TeslaMateAPI returned a compressed response; uncompressed data is required")
	}
	return res, nil
}

func fetchBytes(ctx context.Context, c Config, cl *http.Client, path string) ([]byte, *mcp.CallToolResult) {
	res, fail := openResponse(ctx, c, cl, path)
	if fail != nil {
		return nil, fail
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, responseLimit+1))
	if err != nil {
		return nil, failure(unavailable)
	}
	if len(b) > responseLimit {
		return nil, failure("TeslaMateAPI response too large; use a narrower date range")
	}
	if !utf8.Valid(b) || !json.Valid(b) {
		return nil, failure("TeslaMateAPI returned invalid JSON")
	}
	return bytes.TrimSpace(b), nil
}

func fetch(ctx context.Context, c Config, cl *http.Client, path string) *mcp.CallToolResult {
	b, fail := fetchBytes(ctx, c, cl, path)
	if fail != nil {
		return fail
	}
	return jsonResult(path, b)
}

func jsonResult(path string, b []byte) *mcp.CallToolResult {
	result := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}
	switch b[0] {
	case '[':
		result.StructuredContent = map[string]json.RawMessage{"result": b}
	case '{':
		var object map[string]json.RawMessage
		if json.Unmarshal(b, &object) != nil {
			return failure("TeslaMateAPI returned invalid JSON")
		}
		if v, ok := object["error"]; ok {
			var msg string
			if !strings.HasSuffix(path, "/charges/current") || json.Unmarshal(v, &msg) != nil || (msg != "No active charging in progress." && msg != "No current charge found.") {
				return failure("TeslaMateAPI reported an application error")
			}
			result.IsError = true
		}
		result.StructuredContent = object
	default:
		return failure("TeslaMateAPI returned an unexpected JSON value")
	}
	return result
}
