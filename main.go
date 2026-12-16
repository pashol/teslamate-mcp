package main

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

//go:embed tools.json
var definitions []byte

// Set at image build time via -ldflags "-X main.version=... -X main.commit=...".
var version = "dev"
var commit string

func resolveVersion(v, c string, info *debug.BuildInfo) (string, string) {
	rev := strings.TrimSpace(c)
	dirty := false
	if info != nil {
		if (v == "" || v == "dev") && info.Main.Version != "" && info.Main.Version != "(devel)" {
			v = info.Main.Version
		}
		if rev == "" {
			for _, s := range info.Settings {
				switch s.Key {
				case "vcs.revision":
					rev = s.Value
				case "vcs.modified":
					dirty = s.Value == "true"
				}
			}
		}
	}
	if v == "" {
		v = "dev"
	}
	v = strings.Join(strings.Fields(v), "-")
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if dirty && rev != "" {
		rev += "-dirty"
	}
	return v, rev
}

func serverVersion() (string, string) {
	info, _ := debug.ReadBuildInfo()
	return resolveVersion(version, commit, info)
}

func versionLine() string {
	v, c := serverVersion()
	line := "teslamate-mcp version=" + v
	if c != "" {
		line += " commit=" + c
	}
	return line
}

// startupLine is the single config summary logged at startup. It must never
// contain tokens, credentials, allowed emails or other secret values.
func startupLine(cfg Config) string {
	oauth := "off"
	if cfg.broker != nil {
		oauth = "on"
	}
	return "teslamate-mcp listening addr=:8000 upstream=" + cfg.base + " oauth=" + oauth + " allowed_origins=" + strconv.Itoa(len(cfg.origins))
}

type Config struct {
	broker                        *broker
	token, base, apiToken, header string
	origins, hosts                map[string]bool
}

func origin(s string) (string, error) {
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || strings.ContainsAny(s, "?#") || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("expected HTTP(S) origin without credentials, query or path")
	}
	return u.Host, nil
}

func config() (Config, error) {
	c := Config{token: os.Getenv("MCP_BEARER_TOKEN"), apiToken: os.Getenv("TESLAMATE_API_TOKEN"), header: os.Getenv("TESLAMATE_API_TOKEN_HEADER"), origins: map[string]bool{}, hosts: map[string]bool{}}
	if len([]rune(c.token)) < 32 || strings.IndexFunc(c.token, unicode.IsSpace) >= 0 || c.token == c.apiToken {
		return c, errors.New("MCP_BEARER_TOKEN must be strong and separate from API credentials")
	}
	if c.header == "" {
		c.header = "Authorization"
	}
	base, ok := os.LookupEnv("TESLAMATE_API_URL")
	if !ok {
		base = "http://teslamateapi:8080"
	}
	c.base = strings.TrimSuffix(base, "/")
	if _, err := origin(c.base); err != nil {
		return c, err
	}
	for _, v := range strings.Split(os.Getenv("MCP_ALLOWED_ORIGINS"), ",") {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		host, err := origin(v)
		if err != nil {
			return c, err
		}
		c.hosts[host] = true
		c.origins[v] = true
	}
	return c, nil
}

func newHandler(cfg Config, client *http.Client) (http.Handler, error) {
	sv, _ := serverVersion()
	server := mcp.NewServer(&mcp.Implementation{Name: "TeslaMate", Version: sv}, &mcp.ServerOptions{
		Instructions: "Read-only TeslaMate telemetry and history. Values use the upstream TeslaMate settings; never assume units. Prefer narrow date ranges for history. Status is last logged data, not necessarily live. No tools wake or control the car.",
	})
	var tools []*mcp.Tool
	if err := json.Unmarshal(definitions, &tools); err != nil {
		return nil, err
	}
	for _, tool := range tools {
		server.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if handler, ok := aggregateHandlers[tool.Name]; ok {
				return handler(ctx, cfg, client, req.Params.Arguments), nil
			}
			path, err := route(tool.Name, req.Params.Arguments)
			if err != nil {
				return failure(err.Error()), nil
			}
			if tool.Name == "get_drive" {
				return fetchDrive(ctx, cfg, client, path, req.Params.Arguments), nil
			}
			return fetch(ctx, cfg, client, path), nil
		})
	}
	transport := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 65536,
		// Enforce our explicit host allowlist even behind a loopback reverse proxy.
		DisableLocalhostProtection: true,
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" && r.Method == "GET" {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"status":"ok"}`))
			return
		}
		if cfg.broker != nil && cfg.broker.serve(w, r) {
			return
		}
		if v := r.Header.Values("Origin"); len(v) > 1 || len(v) == 1 && !cfg.origins[v[0]] {
			http.Error(w, "Origin not allowed", 403)
			return
		}
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if len(r.Header.Values("Authorization")) != 1 || !strings.EqualFold(scheme, "Bearer") || token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(cfg.token)) != 1 && (cfg.broker == nil || !cfg.broker.valid(r.Context(), token)) {
			challenge := `Bearer realm="teslamate-mcp"`
			if cfg.broker != nil {
				challenge += `, resource_metadata="` + cfg.broker.cfg.base + `/.well-known/oauth-protected-resource/mcp"`
			}
			w.Header().Set("WWW-Authenticate", challenge)
			http.Error(w, "Bearer authentication required", 401)
			return
		}
		host, _, _ := net.SplitHostPort(r.Host)
		if !cfg.hosts[r.Host] && host != "localhost" && host != "127.0.0.1" && host != "teslamate-mcp" {
			http.Error(w, "Invalid Host", 421)
			return
		}
		if r.URL.Path != "/mcp" {
			http.NotFound(w, r)
			return
		}
		if r.ContentLength > 65536 {
			http.Error(w, "Request too large", 413)
			return
		}
		transport.ServeHTTP(w, r)
	}), nil
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		r, err := (&http.Client{Timeout: 3 * time.Second}).Get("http://127.0.0.1:8000/healthz")
		if err != nil || r.StatusCode != 200 {
			os.Exit(1)
		}
		r.Body.Close()
		return
	}
	if len(os.Args) == 2 && (os.Args[1] == "version" || os.Args[1] == "--version" || os.Args[1] == "-version") {
		fmt.Println(versionLine())
		return
	}
	log.Print(versionLine())
	cfg, err := config()
	if err != nil {
		log.Fatal(err)
	}
	provider, err := loadProvider()
	if err != nil {
		log.Fatal(err)
	}
	if provider != nil {
		cfg.broker, err = newBroker(context.Background(), provider)
		if err != nil {
			log.Fatal(err)
		}
	}
	h, err := newHandler(cfg, client())
	if err != nil {
		log.Fatal(err)
	}
	srv := http.Server{Addr: ":8000", Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second, WriteTimeout: 45 * time.Second, MaxHeaderBytes: 65536}
	log.Print(startupLine(cfg))
	log.Fatal(srv.ListenAndServe())
}
