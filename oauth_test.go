package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-jose/go-jose/v4"
	"golang.org/x/oauth2"
)

const redirect = "https://chatgpt.com/connector_platform/oauth/callback"

type flow struct {
	t       *testing.T
	cfg     *providerConfig
	b       *broker
	handler http.Handler
	cookie  *http.Cookie
	nonce   atomic.Value
	id      string
}

func setupFlow(t *testing.T) *flow {
	t.Helper()
	googleEnv(t)
	c, err := loadProvider()
	if err != nil {
		t.Fatal(err)
	}
	f := &flow{t: t, cfg: c}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	issuer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := "https://" + r.Host
		w.Header().Set("Content-Type", "application/json")
		var data any
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			data = map[string]string{"issuer": base, "authorization_endpoint": base + "/auth", "token_endpoint": base + "/token", "jwks_uri": base + "/keys"}
		case "/keys":
			data = jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "key1", Algorithm: "RS256", Use: "sig"}}}
		case "/token":
			if r.FormValue("code_verifier") == "" {
				t.Error("missing PKCE")
			}
			data = map[string]string{"access_token": "provider-only", "id_token": signed(t, key, claims(base, f.nonce.Load().(string)))}
		default:
			t.Error(r.URL.Path)
		}
		json.NewEncoder(w).Encode(data)
	}))
	t.Cleanup(issuer.Close)
	c.issuer = issuer.URL
	f.start(issuer.Client())
	t.Cleanup(func() { f.b.db.Close() })
	w := f.request("POST", "/register", `{"redirect_uris":["`+redirect+`"],"token_endpoint_auth_method":"none"}`, 201)
	var reg struct {
		ID string `json:"client_id"`
	}
	if json.Unmarshal(w.Body.Bytes(), &reg) != nil || reg.ID == "" {
		t.Fatal("registration")
	}
	f.id = reg.ID
	return f
}
func (f *flow) start(cl *http.Client) {
	var err error
	f.b, err = newBroker(context.Background(), f.cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	if cl != nil {
		f.b.client = cl
	}
	f.handler, err = newHandler(Config{broker: f.b, token: "static", hosts: map[string]bool{"mcp.example.org": true}}, client())
	if err != nil {
		f.t.Fatal(err)
	}
}
func (f *flow) request(method, path, body string, status int) *httptest.ResponseRecorder {
	f.t.Helper()
	if strings.HasPrefix(path, "/") {
		path = publicBase + path
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if f.cookie != nil {
		r.AddCookie(f.cookie)
	}
	if strings.HasPrefix(body, "{") {
		r.Header.Set("Content-Type", "application/json")
	} else if method == "POST" {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	if w.Code != status {
		f.t.Fatalf("%s expected %d got %d: %.200s", r.URL.Path, status, w.Code, w.Body.String())
	}
	for _, c := range w.Result().Cookies() {
		f.cookie = c
	}
	return w
}
func (f *flow) authorize() url.Values {
	return f.authorizeWith(redirect, "openid email")
}
func (f *flow) authorizeWith(redirect, scope string) url.Values {
	f.t.Helper()
	verifier := oauth2.GenerateVerifier()
	params := url.Values{"client_id": {f.id}, "response_type": {"code"}, "redirect_uri": {redirect}, "code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)}, "code_challenge_method": {"S256"}, "state": {"client-state"}, "resource": {publicBase + "/mcp"}, "scope": {scope}}
	params.Set("redirect_uri", "https://wrong.example/cb")
	f.request("GET", "/authorize?"+params.Encode(), "", 400)
	params.Set("redirect_uri", redirect)
	w := f.request("GET", "/authorize?"+params.Encode(), "", 302)
	consent := w.Header().Get("Location")
	page := f.request("GET", consent, "", 200)
	if strings.Contains(page.Header().Get("Content-Security-Policy"), "form-action 'self';") {
		f.t.Fatal("consent policy blocks cross-origin form redirects in Chromium")
	}
	if !strings.Contains(page.Header().Get("Content-Security-Policy"), "style-src 'unsafe-inline'") {
		f.t.Fatal("consent page inline styles are blocked by CSP")
	}
	for _, want := range []string{
		"wants access to your TeslaMate data", "Only continue if you started this.",
		"chatgpt.com", "Continue with Google", publicBase + "/mcp", "viewport",
		"prefers-color-scheme", "min-height:48px", `name="txn_id"`,
	} {
		if !strings.Contains(page.Body.String(), want) {
			f.t.Fatalf("consent page is missing %q", want)
		}
	}
	if strings.Contains(page.Body.String(), "http://") || strings.Contains(page.Body.String(), "https://cdn.") ||
		strings.Contains(page.Body.String(), "<script") || strings.Contains(page.Body.String(), "@import") {
		f.t.Fatal("consent page must not load external resources")
	}
	form := url.Values{"action": {"approve"}}
	for _, m := range regexp.MustCompile(`name="(txn_id|csrf_token)" value="([^"]+)"`).FindAllStringSubmatch(page.Body.String(), -1) {
		form.Set(m[1], m[2])
	}
	f.request("POST", consent, "action=approve", 400)
	w = f.request("POST", consent, form.Encode(), 302)
	up, _ := url.Parse(w.Header().Get("Location"))
	if up.Query().Get("code_challenge_method") != "S256" {
		f.t.Fatal("PKCE")
	}
	f.nonce.Store(up.Query().Get("nonce"))
	cb := "/auth/callback?code=mock&state=" + url.QueryEscape(up.Query().Get("state"))
	cookie := f.cookie
	f.cookie = nil
	f.request("GET", cb, "", 400)
	f.cookie = cookie
	w = f.request("GET", cb, "", 302)
	f.request("GET", cb, "", 400)
	down, _ := url.Parse(w.Header().Get("Location"))
	if down.Query().Get("state") != "client-state" || down.Query().Get("code") == "" {
		f.t.Fatal("redirect")
	}
	return url.Values{"grant_type": {"authorization_code"}, "client_id": {f.id}, "code": {down.Query().Get("code")}, "redirect_uri": {redirect}, "code_verifier": {verifier}, "resource": {publicBase + "/mcp"}}
}
func (f *flow) exchange(p url.Values) (string, url.Values) {
	f.t.Helper()
	w := f.request("POST", "/token", p.Encode(), 200)
	var grant struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	if json.Unmarshal(w.Body.Bytes(), &grant) != nil || grant.Access == "" || grant.Refresh == "" {
		f.t.Fatal("grant")
	}
	return grant.Access, url.Values{"grant_type": {"refresh_token"}, "client_id": {f.id}, "refresh_token": {grant.Refresh}}
}
func (f *flow) list(token string, want int) {
	f.t.Helper()
	r := httptest.NewRequest("POST", publicBase+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	if w.Code != want || want == 200 && !strings.Contains(w.Body.String(), "get_status") {
		f.t.Fatal("list", w.Code)
	}
}
func TestOAuthFlow(t *testing.T) {
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)
	f := setupFlow(t)
	f.request("GET", "/.well-known/oauth-authorization-server", "", 200)
	f.request("GET", "/.well-known/oauth-protected-resource/mcp", "", 200)
	f.request("GET", "/authorize/extra", "", 401)
	f.list("provider-only", 401)
	p := f.authorize()
	p.Set("code_verifier", oauth2.GenerateVerifier())
	f.request("POST", "/token", p.Encode(), 400)
	p = f.authorize()
	p.Set("resource", "https://other.example/mcp")
	f.request("POST", "/token", p.Encode(), 400)
	p = f.authorize()
	access, refresh := f.exchange(p)
	f.list(access, 200)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer api-only" || r.Header.Get("Cookie") != "" {
			t.Error("client credentials crossed into API request")
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	defer api.Close()
	h, err := newHandler(Config{base: api.URL, apiToken: "api-only", header: "Authorization", token: "static", broker: f.b, hosts: map[string]bool{"mcp.example.org": true}}, client())
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", publicBase+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_cars","arguments":{}}}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("Authorization", "Bearer "+access)
	r.AddCookie(&http.Cookie{Name: "test", Value: "browser"})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatal("authenticated tool request failed")
	}
	f.request("POST", "/token", p.Encode(), 400)
	f.list("invalid."+strings.Split(access, ".")[1], 401)
	access2, rotated := f.exchange(refresh)
	if rotated.Get("refresh_token") == refresh.Get("refresh_token") {
		t.Fatal("rotation")
	}
	// Reuse within the grace window replays the rotated pair instead of
	// revoking the family (parallel clients racing one rotation).
	replayed, replayedRefresh := f.exchange(refresh)
	if replayed != access2 || replayedRefresh.Get("refresh_token") != rotated.Get("refresh_token") {
		t.Fatal("grace replay must return the rotated pair")
	}
	for _, v := range []string{access, refresh.Get("refresh_token"), "provider-only", p.Get("code_verifier")} {
		if strings.Contains(logs.String(), v) {
			t.Fatal("secret logged")
		}
	}
}
func TestRestartAndSwitch(t *testing.T) {
	f := setupFlow(t)
	access, refresh := f.exchange(f.authorize())
	f.b.db.Close()
	path := filepath.Join(f.cfg.dir, "oidc-v1.db")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"user@example.org", refresh.Get("refresh_token"), access, f.id} {
		if bytes.Contains(data, []byte(s)) {
			t.Fatal("plaintext record")
		}
	}
	f.cfg.key[0]++
	if b, err := newBroker(context.Background(), f.cfg); err == nil {
		b.db.Close()
		t.Fatal("wrong key")
	}
	f.cfg.key[0]--
	f.start(nil)
	f.list(access, 200)
	access, refresh = f.exchange(refresh)
	f.b.db.Close()
	f.cfg.allowed = map[string]bool{"other@example.org": true}
	f.start(nil)
	f.list(access, 401)
	f.request("POST", "/token", refresh.Encode(), 400)
}

func TestIssuerSwitchAlone(t *testing.T) {
	f := setupFlow(t)
	access, refresh := f.exchange(f.authorize())
	f.list(access, 200)
	f.b.db.Close()
	issuer := f.cfg.issuer
	f.cfg.issuer = "https://other.example"
	f.start(nil)
	f.list(access, 401)
	f.request("POST", "/token", refresh.Encode(), 400)
	f.b.db.Close()
	f.cfg.issuer = issuer
	f.start(nil)
	f.list(access, 401)
	f.request("POST", "/token", refresh.Encode(), 400)
}

func TestRevoke(t *testing.T) {
	f := setupFlow(t)
	access, refresh := f.exchange(f.authorize())
	f.list(access, 200)
	f.request("POST", "/revoke", url.Values{"client_id": {f.id}, "token": {refresh.Get("refresh_token")}}.Encode(), 200)
	f.list(access, 401)
	f.request("POST", "/token", refresh.Encode(), 400)
}
