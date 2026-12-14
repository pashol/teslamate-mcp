package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v3"
	"github.com/ory/fosite"
	"github.com/ory/fosite/compose"
	"github.com/ory/fosite/handler/oauth2"
	bolt "go.etcd.io/bbolt"
	xo "golang.org/x/oauth2"
	"golang.org/x/time/rate"
)

//go:embed consent.html
var consentPage string
var consent = template.Must(template.New("consent").Parse(consentPage))
var scopes = []string{"openid", "email", "offline_access", "https://www.googleapis.com/auth/userinfo.email"}

const browserCookie = "__Host-teslamate"

type login struct {
	ID, CSRF, Redirect, Issuer, Host, Client, RedirectHost string
	browser, nonce, verifier                               string
	expires                                                time.Time
	params                                                 url.Values
	provider                                               *providerConfig
}
type broker struct {
	keys chatGPTKeys
	*store
	server        fosite.OAuth2Provider
	strategy      *oauth2.HMACSHAStrategy
	client        *http.Client
	registrations *rate.Limiter
	mu            sync.Mutex
	pending       map[string]login
}

func newBroker(ctx context.Context, cfg *providerConfig) (*broker, error) {
	s, err := openStore(cfg)
	if err != nil {
		return nil, err
	}
	config := &fosite.Config{GlobalSecret: []byte(cfg.signing), EnforcePKCE: true, RefreshTokenScopes: []string{}, AccessTokenLifespan: time.Hour, AuthorizeCodeLifespan: 2 * time.Minute, RefreshTokenLifespan: refreshLife}
	config.TokenURL = cfg.base + "/token"
	strategy := compose.NewOAuth2HMACStrategy(config)
	server := compose.Compose(config, s, strategy, compose.OAuth2AuthorizeExplicitFactory, compose.OAuth2RefreshTokenGrantFactory, compose.OAuth2PKCEFactory, compose.OAuth2TokenRevocationFactory)
	config.ClientAuthenticationStrategy = func(ctx context.Context, r *http.Request, form url.Values) (fosite.Client, error) {
		if c, ok := ctx.Value(authenticatedClient{}).(fosite.Client); ok {
			return c, nil
		}
		return server.(*fosite.Fosite).DefaultClientAuthenticationStrategy(ctx, r, form)
	}
	return &broker{store: s, server: server, strategy: strategy, client: client(), pending: map[string]login{}, registrations: rate.NewLimiter(rate.Every(time.Minute), 12)}, nil
}
func (b *broker) valid(ctx context.Context, token string) bool {
	if len(token) > 1024 {
		return false
	}
	return b.db.View(func(tx *bolt.Tx) error {
		ctx = context.WithValue(ctx, txKey{}, tx)
		r, err := b.load(ctx, "access", b.strategy.AccessTokenSignature(ctx, token))
		if err != nil {
			return err
		}
		return b.strategy.ValidateAccessToken(ctx, r, token)
	}) == nil
}

func send(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}
func bad(w http.ResponseWriter) { send(w, 400, map[string]string{"error": "invalid_request"}) }
func unique(v url.Values) bool {
	for _, values := range v {
		if len(values) != 1 {
			return false
		}
	}
	return true
}
func (b *broker) serve(w http.ResponseWriter, r *http.Request) bool {
	base := b.cfg.base
	path := r.URL.Path
	switch path {
	case "/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource", "/.well-known/oauth-authorization-server", "/register", "/authorize", "/consent", "/auth/callback", "/token", "/revoke":
	default:
		return false
	}
	if r.Host != strings.TrimPrefix(base, "https://") && r.Host != "127.0.0.1:8000" {
		http.Error(w, "Invalid Host", 421)
		return true
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	// Chromium applies form-action to the redirect to the HTTPS identity provider too.
	csp := "default-src 'none'; frame-ancestors 'none'; form-action 'self' https:; base-uri 'none'"
	if path == "/consent" { // inline styles only; no scripts or external resources
		csp = "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; form-action 'self' https:; base-uri 'none'"
	}
	w.Header().Set("Content-Security-Policy", csp)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Body != nil {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 65536))
		if err != nil {
			http.Error(w, "Request too large", 413)
			return true
		}
		r.Body = io.NopCloser(strings.NewReader(string(body)))
	}
	switch r.Method + " " + path {
	case "GET /.well-known/oauth-protected-resource/mcp", "GET /.well-known/oauth-protected-resource":
		send(w, 200, map[string]any{"resource": base + "/mcp", "authorization_servers": []string{base}, "scopes_supported": scopes, "bearer_methods_supported": []string{"header"}})
	case "GET /.well-known/oauth-authorization-server":
		send(w, 200, map[string]any{
			"issuer": base, "registration_endpoint": base + "/register",
			"authorization_endpoint": base + "/authorize", "token_endpoint": base + "/token",
			"revocation_endpoint": base + "/revoke", "revocation_endpoint_auth_methods_supported": []string{"none", "private_key_jwt"},
			"token_endpoint_auth_methods_supported": []string{"none", "private_key_jwt"}, "response_types_supported": []string{"code"},
			"token_endpoint_auth_signing_alg_values_supported": []string{"RS256"},
			"grant_types_supported":                            []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported":                 []string{"S256"}, "scopes_supported": scopes,
		})
	case "POST /register":
		b.register(w, r)
	case "GET /authorize":
		b.authorize(w, r)
	case "GET /consent", "POST /consent":
		b.approve(w, r)
	case "GET /auth/callback":
		b.callback(w, r)
	case "POST /token":
		b.token(w, r)
	case "POST /revoke":
		if r.ParseForm() != nil || !b.prepareAssertion(r) {
			bad(w)
			return true
		}
		err := b.update(r.Context(), func(ctx context.Context) error { return b.server.NewRevocationRequest(ctx, r) })
		b.server.WriteRevocationResponse(r.Context(), w, err)
	default:
		http.Error(w, "Method not allowed", 405)
	}
	return true
}
func (b *broker) register(w http.ResponseWriter, r *http.Request) {
	var reg struct {
		URIs   []string `json:"redirect_uris"`
		Method string   `json:"token_endpoint_auth_method"`
	}
	if json.NewDecoder(r.Body).Decode(&reg) != nil || len(reg.URIs) == 0 || len(reg.URIs) > 8 || reg.Method != "" && reg.Method != "none" {
		bad(w)
		return
	}
	for _, s := range reg.URIs {
		u, err := url.Parse(s)
		if err != nil || len(s) > 2048 || u.Hostname() == "" || u.User != nil || strings.ContainsAny(s, "#\\") || u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1" || u.Hostname() == "localhost")) {
			bad(w)
			return
		}
	}
	if !b.registrations.Allow() {
		http.Error(w, "Try later", 429)
		return
	}
	c := &fosite.DefaultClient{ID: rand.Text(), Public: true, RedirectURIs: reg.URIs, Scopes: scopes, GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"}}
	err := b.update(r.Context(), func(ctx context.Context) error { return b.put(txFrom(ctx), "client", c.ID, c, 90*24*time.Hour) })
	if err != nil {
		http.Error(w, "Registration unavailable", 503)
		return
	}
	send(w, 201, map[string]any{"client_id": c.ID, "redirect_uris": c.RedirectURIs, "token_endpoint_auth_method": "none", "grant_types": c.GrantTypes, "response_types": c.ResponseTypes})
}

func (b *broker) remember(key string, v login) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, p := range b.pending {
		if time.Now().After(p.expires) {
			delete(b.pending, k)
		}
	}
	if len(b.pending) >= 128 {
		return false
	}
	b.pending[key] = v
	return true
}
func (b *broker) lookup(r *http.Request, key string, consume, approved bool) (login, bool) {
	cookie, err := r.Cookie(browserCookie)
	if err != nil {
		return login{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	p, ok := b.pending[key]
	if !ok || cookie.Value != p.browser || time.Now().After(p.expires) || (p.provider != nil) != approved {
		return login{}, false
	}
	if consume {
		delete(b.pending, key)
	}
	return p, true
}
func (b *broker) authorize(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(r.URL.RawQuery) > 8192 || !unique(q) || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || len(q.Get("code_challenge")) != 43 || q.Get("resource") != "" && q.Get("resource") != b.cfg.base+"/mcp" {
		bad(w)
		return
	}
	// Only forward parameters needed for the code flow. In particular no remote request_uri.
	for k := range q {
		switch k {
		case "client_id", "redirect_uri", "response_type", "state", "code_challenge", "code_challenge_method", "scope", "resource":
		default:
			delete(q, k)
		}
	}
	err = b.db.View(func(tx *bolt.Tx) error {
		c, err := b.GetClient(context.WithValue(r.Context(), txKey{}, tx), q.Get("client_id"))
		if err != nil || !slices.Contains(c.GetRedirectURIs(), q.Get("redirect_uri")) {
			return invalid
		}
		return nil
	})
	if err != nil {
		bad(w)
		return
	}
	clientName := "An app"
	if chatGPTID.MatchString(q.Get("client_id")) {
		clientName = "ChatGPT"
	}
	providerName := b.cfg.name
	if providerName == "" {
		providerName = "your identity provider"
	}
	redirectHost, _ := url.Parse(q.Get("redirect_uri"))
	p := login{ID: rand.Text(), CSRF: rand.Text(), Redirect: q.Get("redirect_uri"), Issuer: providerName, Client: clientName,
		RedirectHost: redirectHost.Hostname(),
		Host:         b.cfg.base + "/mcp", browser: rand.Text(), expires: time.Now().Add(10 * time.Minute), params: q}
	if !b.remember(p.ID, p) {
		http.Error(w, "Try later", 429)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: browserCookie, Value: p.browser, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 600})
	http.Redirect(w, r, b.cfg.base+"/consent?id="+p.ID, 302)
}
func (b *broker) approve(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("id")
	p, ok := b.lookup(r, key, false, false)
	if !ok {
		bad(w)
		return
	}
	if r.Method == "GET" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		consent.Execute(w, p)
		return
	}
	if r.ParseForm() != nil || !unique(r.PostForm) || r.PostForm.Get("txn_id") != key || r.PostForm.Get("csrf_token") != p.CSRF {
		bad(w)
		return
	}
	if _, ok = b.lookup(r, key, true, false); !ok || r.PostForm.Get("action") != "approve" {
		bad(w)
		return
	}
	var err error
	p.provider, err = b.cfg.discover(xoContext(r.Context(), b.client))
	if err != nil {
		http.Error(w, "Sign-in unavailable", 502)
		return
	}
	p.nonce, p.verifier = rand.Text(), xo.GenerateVerifier()
	state := rand.Text()
	if !b.remember(state, p) {
		http.Error(w, "Try later", 429)
		return
	}
	http.Redirect(w, r, p.provider.authURL(state, p.nonce, p.verifier), 302)
}
func xoContext(ctx context.Context, cl *http.Client) context.Context {
	return context.WithValue(ctx, xo.HTTPClient, cl)
}
func (b *broker) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p, ok := b.lookup(r, q.Get("state"), true, true)
	if !ok || !unique(q) || q.Get("code") == "" || q.Get("iss") != "" && q.Get("iss") != b.cfg.issuer {
		bad(w)
		return
	}
	ctx := xoContext(r.Context(), b.client)
	token, err := p.provider.oauth.Exchange(ctx, q.Get("code"), xo.VerifierOption(p.verifier))
	if err != nil {
		bad(w)
		return
	}
	raw, _ := token.Extra("id_token").(string)
	who, err := p.provider.verifyIdentity(ctx, raw, p.nonce)
	if err != nil {
		http.Error(w, "Account not authorized", 403)
		return
	}
	var location string
	err = b.update(ctx, func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, "GET", b.cfg.base+"/authorize?"+p.params.Encode(), nil)
		if err != nil {
			return err
		}
		ar, err := b.server.NewAuthorizeRequest(ctx, req)
		if err != nil {
			return err
		}
		for _, scope := range ar.GetRequestedScopes() {
			ar.GrantScope(scope)
		}
		resp, err := b.server.NewAuthorizeResponse(ctx, ar, &fosite.DefaultSession{Subject: who.Subject, Username: who.Email})
		if err != nil {
			return err
		}
		u := ar.GetRedirectURI()
		params := u.Query()
		params.Set("code", resp.GetCode())
		params.Set("state", ar.GetState())
		u.RawQuery = params.Encode()
		location = u.String()
		return nil
	})
	if err != nil {
		bad(w)
		return
	}
	http.Redirect(w, r, location, 302)
}

// ChatGPT uses a URL as its client ID rather than POST /register. Pin the
// published client profile: never fetch a URL supplied by an OAuth caller.
var chatGPTID = regexp.MustCompile(`^https://chatgpt\.com/oauth/([A-Za-z0-9_-]{1,128})/client\.json$`)

const chatGPTJWKS = "https://chatgpt.com/oauth/jwks.json"

type assertionKeys struct{}
type authenticatedClient struct{}
type chatGPTKeys struct {
	mu    sync.Mutex
	set   *jose.JSONWebKeySet
	until time.Time
}

// Fetch before opening a write transaction. Keys are attached only to this
// request; neither the key set nor the assertion is needed in stored grants.
func (b *broker) prepareAssertion(r *http.Request) bool {
	if r.PostForm.Get("client_assertion") == "" {
		return r.PostForm.Get("client_id") != "" && !chatGPTID.MatchString(r.PostForm.Get("client_id"))
	}
	if r.PostForm.Get("client_assertion_type") != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" {
		return false
	}
	k := &b.keys
	k.mu.Lock()
	defer k.mu.Unlock()
	if time.Now().After(k.until) {
		k.set = nil
		k.until = time.Now().Add(5 * time.Second)
		ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, "GET", chatGPTJWKS, nil)
		if err != nil {
			return false
		}
		res, err := b.client.Do(req)
		if err != nil {
			return false
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return false
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, 65537))
		var set jose.JSONWebKeySet
		if err != nil || len(body) > 65536 || json.Unmarshal(body, &set) != nil || len(set.Keys) == 0 {
			return false
		}
		k.set = &set
		k.until = time.Now().Add(5 * time.Minute)
	}
	if k.set == nil {
		return false
	}
	// Commit a verified assertion's single-use ID independently of the grant.
	// A failed code exchange must not roll back replay protection.
	ctx := context.WithValue(r.Context(), assertionKeys{}, k.set)
	var c fosite.Client
	err := b.update(ctx, func(ctx context.Context) error {
		var err error
		if id := r.PostForm.Get("client_id"); chatGPTID.MatchString(id) {
			// Fosite's MapClaims.Valid has no clock-skew accounting at all;
			// ChatGPT signs on its own servers, so verify its assertions
			// here with a bounded tolerance instead.
			c, err = b.verifyChatGPTAssertion(ctx, r.PostForm.Get("client_assertion"), id)
			return err
		}
		c, err = b.server.(*fosite.Fosite).DefaultClientAuthenticationStrategy(ctx, r, r.PostForm)
		return err
	})
	if err != nil {
		return false
	}
	*r = *r.WithContext(context.WithValue(r.Context(), authenticatedClient{}, c))
	return true
}
// assertionTolerance bounds how far ChatGPT's signing clock may lead ours
// on iat/nbf. exp stays strict: the jti replay record needs a live expiry.
const assertionTolerance = 30 * time.Second

func (b *broker) verifyChatGPTAssertion(ctx context.Context, assertion, clientID string) (fosite.Client, error) {
	sig, err := jose.ParseSigned(assertion)
	if err != nil {
		return nil, invalid
	}
	// go-jose v3 exposes no parsed-header accessor; kid/alg only select and
	// constrain the key below, the signature check stays cryptographic.
	parts := strings.Split(assertion, ".")
	if len(parts) != 3 {
		return nil, invalid
	}
	hdrRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, invalid
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if json.Unmarshal(hdrRaw, &hdr) != nil || hdr.Alg != "RS256" {
		return nil, invalid
	}
	keys, _ := ctx.Value(assertionKeys{}).(*jose.JSONWebKeySet)
	if keys == nil {
		return nil, invalid
	}
	var key *jose.JSONWebKey
	for i := range keys.Keys {
		if keys.Keys[i].KeyID == hdr.Kid || hdr.Kid == "" && len(keys.Keys) == 1 {
			key = &keys.Keys[i]
			break
		}
	}
	if key == nil {
		return nil, invalid
	}
	payload, err := sig.Verify(key.Key)
	if err != nil {
		return nil, invalid
	}
	var claims struct {
		Iss string `json:"iss"`
		Sub string `json:"sub"`
		Aud any    `json:"aud"`
		Exp int64  `json:"exp"`
		Iat *int64 `json:"iat"`
		Nbf *int64 `json:"nbf"`
		Jti string `json:"jti"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Iss != clientID || claims.Sub != clientID || claims.Jti == "" {
		return nil, invalid
	}
	now := time.Now()
	if claims.Exp <= now.Unix() || claims.Exp-now.Unix() > 3600 {
		return nil, invalid
	}
	if claims.Iat != nil && *claims.Iat > now.Add(assertionTolerance).Unix() {
		return nil, invalid
	}
	if claims.Nbf != nil && *claims.Nbf > now.Add(assertionTolerance).Unix() {
		return nil, invalid
	}
	audOK := false
	switch aud := claims.Aud.(type) {
	case string:
		audOK = aud == b.cfg.base+"/token"
	case []any:
		for _, a := range aud {
			if a == b.cfg.base+"/token" {
				audOK = true
			}
		}
	}
	if !audOK {
		return nil, invalid
	}
	if b.ClientAssertionJWTValid(ctx, claims.Jti) != nil {
		return nil, invalid
	}
	if err := b.SetClientAssertionJWT(ctx, claims.Jti, time.Unix(claims.Exp, 0)); err != nil {
		return nil, invalid
	}
	return b.GetClient(ctx, clientID)
}

func (b *broker) token(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" || r.ParseForm() != nil || !unique(r.PostForm) || !b.prepareAssertion(r) || r.PostForm.Get("resource") != "" && r.PostForm.Get("resource") != b.cfg.base+"/mcp" {
		bad(w)
		return
	}
	var ar fosite.AccessRequester
	var resp fosite.AccessResponder
	var replay *spentRecord
	err := b.update(r.Context(), func(ctx context.Context) error {
		if r.PostForm.Get("grant_type") == "refresh_token" {
			sig := b.strategy.RefreshTokenSignature(ctx, r.PostForm.Get("refresh_token"))
			if rec, ok := b.readSpent(txFrom(ctx), sig); ok {
				if rec.Access != "" && time.Now().Unix() < rec.ReplayUntil {
					cp := rec
					replay = &cp
					return nil
				}
				return b.RevokeRefreshToken(ctx, rec.Family)
			}
		}
		var err error
		ar, err = b.server.NewAccessRequest(ctx, r, &fosite.DefaultSession{})
		if err != nil {
			return err
		}
		resp, err = b.server.NewAccessResponse(ctx, ar)
		if err != nil {
			return err
		}
		if r.PostForm.Get("grant_type") == "refresh_token" {
			m := resp.ToMap()
			refresh, _ := m["refresh_token"].(string)
			scope, _ := m["scope"].(string)
			var expiresIn int64
			switch v := m["expires_in"].(type) {
			case int:
				expiresIn = int64(v)
			case int64:
				expiresIn = v
			case float64:
				expiresIn = int64(v)
			}
			now := time.Now().Unix()
			sig := b.strategy.RefreshTokenSignature(ctx, r.PostForm.Get("refresh_token"))
			return b.put(txFrom(ctx), "spent", sig, spentRecord{
				Family: ar.GetID(), Access: resp.GetAccessToken(), Refresh: refresh,
				Scope: scope, ExpiresIn: expiresIn, At: now,
				ReplayUntil: now + int64(refreshReplayGrace/time.Second),
			}, refreshLife)
		}
		return nil
	})
	if replay != nil {
		expiresIn := replay.ExpiresIn - (time.Now().Unix() - replay.At)
		if expiresIn < 0 {
			expiresIn = 0
		}
		body := map[string]any{"access_token": replay.Access, "token_type": "Bearer", "expires_in": expiresIn, "refresh_token": replay.Refresh}
		if replay.Scope != "" {
			body["scope"] = replay.Scope
		}
		w.Header().Set("Cache-Control", "no-store")
		send(w, 200, body)
		return
	}
	if err != nil || resp == nil {
		send(w, 400, map[string]string{"error": "invalid_grant"})
		return
	}
	b.server.WriteAccessResponse(r.Context(), w, ar, resp)
}
