package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const driveLimit = 64 << 20

type drivePage struct {
	retained int
	Page     int  `json:"page"`
	Size     int  `json:"page_size"`
	Total    int  `json:"total_points"`
	More     bool `json:"has_more"`
}

func fetchDrive(ctx context.Context, c Config, cl *http.Client, path string, args []byte) *mcp.CallToolResult {
	var a arguments
	if json.Unmarshal(args, &a) != nil {
		return failure("invalid tool arguments")
	}
	p := drivePage{Page: 1, Size: 500}
	if a.Page != nil {
		p.Page = *a.Page
	}
	if a.Size != nil {
		p.Size = *a.Size
	}
	if p.Page < 1 || p.Size < 1 || p.Size > 500 {
		return failure("invalid tool arguments")
	}

	// Share the transport without changing timeouts for concurrent tools.
	detailClient := *cl
	detailClient.Timeout = 30 * time.Second
	res, fail := openResponse(ctx, c, &detailClient, path)
	if fail != nil {
		return fail
	}
	defer res.Body.Close()
	const tooLarge = "TeslaMateAPI drive exceeds 64 MiB; use list_drives for summaries"
	if res.ContentLength > driveLimit {
		return failure(tooLarge)
	}
	var stream io.Reader = res.Body
	if a.Page == nil && a.Size == nil && res.ContentLength <= responseLimit {
		// For chunked responses replay only the bounded prefix, never refetch.
		b, err := io.ReadAll(io.LimitReader(stream, responseLimit+1))
		if err != nil {
			return failure(unavailable)
		}
		if len(b) <= responseLimit {
			if !utf8.Valid(b) || !json.Valid(b) {
				return failure("TeslaMateAPI returned invalid JSON")
			}
			return jsonResult(path, bytes.TrimSpace(b))
		}
		stream = io.MultiReader(bytes.NewReader(b), stream)
	}
	r := &io.LimitedReader{R: stream, N: driveLimit + 1}
	d := json.NewDecoder(r)
	obj, err := p.object(d, []string{"data", "drive", "drive_details"})
	if err == nil {
		if _, end := d.Token(); end != io.EOF {
			err = errors.New("invalid trailing data")
		}
	}
	if r.N == 0 {
		return failure(tooLarge)
	}
	if errors.Is(err, errPageSize) {
		return failure(errPageSize.Error())
	}
	if err != nil {
		return failure("TeslaMateAPI returned invalid drive JSON")
	}
	if _, ok := obj["error"]; ok {
		return failure("TeslaMateAPI reported an application error")
	}
	p.More = p.Total > 0 && (p.Total-1)/p.Size >= p.Page
	obj["pagination"] = p
	b, err := json.Marshal(obj)
	if err != nil || len(b) > responseLimit {
		return failure(errPageSize.Error())
	}
	return jsonResult(path, b)
}

var errPageSize = errors.New("TeslaMateAPI drive page too large; reduce page_size")
var errDriveJSON = errors.New("invalid drive JSON")

// Descend only through the known envelope. Preserve other fields verbatim,
// including units and summary fields following the array.
func (p *drivePage) object(d *json.Decoder, path []string) (map[string]any, error) {
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return nil, errDriveJSON
	}
	obj := map[string]any{}
	for d.More() {
		tok, err := d.Token()
		key, ok := tok.(string)
		if err != nil || !ok {
			return nil, errDriveJSON
		}
		if _, duplicate := obj[key]; duplicate || (len(path) == 3 && key == "pagination") {
			return nil, errDriveJSON
		}
		p.retained += len(key) + 3
		if p.retained > responseLimit {
			return nil, errPageSize
		}
		if key != path[0] {
			var v json.RawMessage
			if d.Decode(&v) != nil || !utf8.Valid(v) {
				return nil, errDriveJSON
			}
			p.retained += len(v)
			if p.retained > responseLimit {
				return nil, errPageSize
			}
			obj[key] = v
		} else if len(path) > 1 {
			obj[key], err = p.object(d, path[1:])
		} else {
			obj[key], err = p.points(d)
		}
		if err != nil {
			return nil, err
		}
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') {
		return nil, errDriveJSON
	}
	if _, ok := obj[path[0]]; !ok && !(len(path) == 3 && obj["error"] != nil) {
		return nil, errDriveJSON
	}
	return obj, nil
}

func (p *drivePage) points(d *json.Decoder) ([]json.RawMessage, error) {
	points := []json.RawMessage{}
	tok, err := d.Token()
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return points, nil
	}
	if tok != json.Delim('[') {
		return nil, errDriveJSON
	}
	var raw json.RawMessage
	for d.More() {
		if d.Decode(&raw) != nil || !utf8.Valid(raw) || raw[0] != '{' {
			return nil, errDriveJSON
		}
		if p.Total/p.Size == p.Page-1 {
			p.retained += len(raw)
			if p.retained > responseLimit {
				return nil, errPageSize
			}
			points = append(points, raw)
			raw = nil
		}
		p.Total++
	}
	_, err = d.Token()
	return points, err
}
