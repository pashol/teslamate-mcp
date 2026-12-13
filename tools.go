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
	"net/url"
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
		q := url.Values{"page": {strconv.Itoa(page)}, "show": {strconv.Itoa(size)}}
		if a.Location != nil {
			q.Set("location", *a.Location)
		}
		var start time.Time
		for i, value := range []*string{a.Start, a.End} {
			if value == nil {
				continue
			}
			t, err := time.Parse(time.RFC3339, *value)
			if err != nil {
				return "", errors.New("Dates must be RFC3339 timestamps with a timezone")
			}
			if i == 0 {
				start = t
			} else if a.Start != nil && start.After(t) {
				return "", errors.New("start_date must not be after end_date")
			}
			layout := "2006-01-02T15:04:05Z"
			if t.Nanosecond() >= 1000 {
				layout = "2006-01-02T15:04:05.000000Z"
			}
			q.Set([]string{"startDate", "endDate"}[i], t.UTC().Format(layout))
		}
		if name == "list_charges" {
			return car + "/charges?" + q.Encode(), nil
		}
		if a.Min != nil && a.Max != nil && *a.Min > *a.Max {
			return "", errors.New("min_distance must not exceed max_distance")
		}
		for k, d := range map[string]*float64{"minDistance": a.Min, "maxDistance": a.Max} {
			if d != nil {
				if *d < 0 {
					return "", invalid
				}
				value := strconv.FormatFloat(*d, 'f', -1, 64)
				if !strings.Contains(value, ".") {
					value += ".0"
				}
				q.Set(k, value)
			}
		}
		return car + "/drives?" + q.Encode(), nil
	}
	return "", invalid
}

func client() *http.Client {
	return &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DisableCompression: true, IdleConnTimeout: 60 * time.Second}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
func failure(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}
}
func fetch(ctx context.Context, c Config, cl *http.Client, path string) *mcp.CallToolResult {
	const unavailable = "TeslaMateAPI unavailable or timed out"
	req, err := http.NewRequestWithContext(ctx, "GET", c.base+path, nil)
	if err != nil {
		return failure(unavailable)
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
		return failure(unavailable)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return failure(fmt.Sprintf("TeslaMateAPI returned HTTP %d", res.StatusCode))
	}
	if enc := res.Header.Values("Content-Encoding"); len(enc) > 1 || len(enc) == 1 && !strings.EqualFold(enc[0], "identity") {
		return failure("TeslaMateAPI returned a compressed response; uncompressed data is required")
	}
	const limit = 4 << 20
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return failure(unavailable)
	}
	if len(b) > limit {
		return failure("TeslaMateAPI response too large; use a narrower date range")
	}
	b = bytes.TrimSpace(b)
	if !utf8.Valid(b) || !json.Valid(b) {
		return failure("TeslaMateAPI returned invalid JSON")
	}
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
